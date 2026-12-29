//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"clonador/motor"
)

type etapa int

const (
	etCongelar etapa = iota
	etAnalisar
	etCopiar
	etVerificar
	etOrganizar
	etMontado
	etFinalizar
)

// eventos liga o clone à janela. As funções são chamadas de outra thread.
type eventos struct {
	etapa     func(etapa)
	progresso func(feito, total int64)
	aviso     func(string)
}

type operacao struct {
	origem, destino    *Disco
	plano              *motor.Tabela
	principal          int
	simular, verificar bool
}

type resultado struct {
	simulado, usb bool
	total         int64
	duracao       time.Duration
	conferencias  []string
}

// partPrincipal é a partição que cresce: a do Windows ou, em disco de dados, a maior.
func partPrincipal(d *Disco) int {
	maior := 0
	for i, p := range d.Tabela.Particoes {
		if v := d.volumeEm(p.Inicio); v != nil && v.Sistema {
			return i
		}
		if p.Tamanho > d.Tabela.Particoes[maior].Tamanho {
			maior = i
		}
	}
	return maior
}

func ntfsMontado(d *Disco, p motor.Particao) bool {
	v := d.volumeEm(p.Inicio)
	return v != nil && v.FS == "NTFS"
}

// folgaMinima é o espaço livre que o Windows do clone precisa para trabalhar.
const folgaMinima = 3 * motor.GiB

// montarPlano calcula como o destino vai ficar. Não toca em disco nenhum.
func montarPlano(o, d *Disco, ampliar bool) (*motor.Tabela, int, error) {
	principal := partPrincipal(o)
	pp := o.Tabela.Particoes[principal]
	ntfs := ntfsMontado(o, pp) // só o NTFS sabe mudar de tamanho
	plano, err := motor.Planejar(o.Tabela, d.Tamanho, d.Setor, principal, ntfs && ampliar, ntfs)
	var falta *motor.FaltaEspacoErro
	if errors.As(err, &falta) {
		return nil, 0, fmt.Errorf("O destino é pequeno demais e %s não pode ser reduzido (faltam %s).", descrever(o, pp), motor.Tam(falta.Falta))
	}
	if err != nil {
		return nil, 0, err
	}
	if v := o.volumeEm(pp.Inicio); v != nil && v.Usado+folgaMinima > plano.Particoes[principal].Tamanho {
		return nil, 0, fmt.Errorf("Os dados não cabem: %s tem %s usados e o destino oferece %s. Libere espaço em %s.",
			v.apelido(), motor.Tam(v.Usado), motor.Tam(plano.Particoes[principal].Tamanho), v.apelido())
	}
	return plano, principal, nil
}

// validarEscolha recusa combinações que não podem dar certo.
func validarEscolha(o, d *Disco) error {
	switch {
	case o.Tabela == nil:
		return fmt.Errorf("Não dá para clonar este disco: %w", o.ErroTabela)
	case len(o.Tabela.Particoes) == 0:
		return errors.New("A origem não tem partições.")
	case o.TemWindows && !o.TemBootWin:
		return errors.New("O boot deste Windows está em outro disco; só este clone não iniciaria.")
	case d == nil:
		return nil
	case d.TemWindows || d.TemBootWin:
		return errors.New("O destino não pode ser o disco que está rodando este Windows.")
	}
	for _, v := range d.Volumes {
		if v.Partes != 1 {
			return errors.New("O destino faz parte de um volume espalhado em vários discos.")
		}
	}
	return nil
}

func registrarPlano(o, d *Disco, plano *motor.Tabela) {
	registrar("plano: disco %d (%s, %s) -> disco %d (%s, %s)", o.Num, o.Modelo, motor.Tam(o.Tamanho), d.Num, d.Modelo, motor.Tam(d.Tamanho))
	for i, p := range plano.Particoes {
		a := o.Tabela.Particoes[i]
		registrar("  %d. %s: %s em %d -> %s em %d", i+1, descrever(o, a), motor.Tam(a.Tamanho), a.Inicio, motor.Tam(p.Tamanho), p.Inicio)
	}
}

func descrever(d *Disco, p motor.Particao) string {
	if v := d.volumeEm(p.Inicio); v != nil && len(v.Letras) > 0 {
		return v.apelido()
	}
	switch p.Tipo.String() {
	case motor.TipoEFI:
		return "Boot EFI"
	case motor.TipoMSR:
		return "Reservada"
	case motor.TipoRecuperacao:
		return "Recuperação"
	}
	if p.TipoMBR == 0x27 {
		return "Recuperação"
	}
	return "Sem letra"
}

// preparo guarda o que precisa ser fechado no fim.
type preparo struct {
	disco     *acesso
	inst      *Instantaneos
	abertos   []*acesso
	sombras   map[*acesso][]byte // início de cada instantâneo, para checar no fim
	fontes    []*motor.Fonte
	bitlocker []string
	reduzido  bool
	ev        *eventos
}

func (p *preparo) fechar() {
	for _, a := range p.abertos {
		a.Close()
	}
	p.inst.Liberar()
	if p.disco != nil {
		p.disco.Close()
	}
}

func (p *preparo) conferir() error {
	for a, antes := range p.sombras {
		if agora, err := motor.LerBoot(a); err != nil || !bytes.Equal(antes, agora) {
			return fmt.Errorf("o Windows descartou o instantâneo durante a cópia (pouco espaço livre ou muita gravação na origem); libere espaço, feche programas e tente de novo (%v)", err)
		}
	}
	return nil
}

func preparar(o *Disco, plano *motor.Tabela, ev *eventos) (pr *preparo, err error) {
	pr = &preparo{sombras: map[*acesso][]byte{}, ev: ev}
	defer func() {
		if err != nil {
			pr.fechar()
		}
	}()
	if pr.disco, err = abrir(o.caminho(), false); err != nil {
		return
	}
	var nomes []string
	var congelar []*motor.Fonte
	for i, p := range o.Tabela.Particoes {
		if p.Tipo.String() == motor.TipoMSR {
			continue // não tem conteúdo
		}
		v := o.volumeEm(p.Inicio)
		if v != nil && v.Partes != 1 {
			return pr, errors.New("volume espalhado em vários discos não é suportado")
		}
		f := &motor.Fonte{Nome: descrever(o, p), Indice: i, Leitor: io.NewSectionReader(pr.disco, p.Inicio, p.Tamanho)}
		pr.fontes = append(pr.fontes, f)
		boot, e := motor.LerBoot(f.Leitor)
		if e != nil {
			return pr, fmt.Errorf("lendo %s: %w", f.Nome, e)
		}
		cifrado := motor.EhBitLocker(boot)
		if cifrado {
			if !ntfsMontado(o, p) {
				return pr, fmt.Errorf("%s tem BitLocker e está bloqueado ou não é NTFS; desbloqueie antes", f.Nome)
			}
			pr.bitlocker = append(pr.bitlocker, f.Nome)
		}
		if v != nil && v.FS == "ReFS" {
			return pr, fmt.Errorf("%s usa ReFS, que não é suportado", f.Nome)
		}
		recuperacao := p.Tipo.String() == motor.TipoRecuperacao || p.TipoMBR == 0x27
		if ntfsMontado(o, p) && !recuperacao && (v.Sistema || cifrado || p.Tamanho >= motor.GiB) {
			nomes = append(nomes, v.Nome)
			congelar = append(congelar, f)
			continue
		}
		if plano.Particoes[i].Tamanho < p.Tamanho {
			return pr, fmt.Errorf("%s não pode ser reduzido", f.Nome)
		}
		// Partições pequenas ou sem NTFS são lidas direto, travadas se der.
		if _, f.Extensoes, e = motor.PrepararNTFS(f.Leitor, nil); errors.Is(e, motor.ErrNaoNTFS) {
			f.Extensoes = motor.Inteira(p.Tamanho)
		} else if e != nil {
			return pr, fmt.Errorf("%s: %w", f.Nome, e)
		}
		if v != nil {
			f.Preparar = func() func() { return travarParaLer(v, ev) }
		}
	}
	if len(nomes) == 0 {
		return pr, nil
	}
	if pr.inst, err = CriarInstantaneos(nomes, 10*time.Minute); err != nil {
		return pr, fmt.Errorf("criando o instantâneo (VSS): %w", err)
	}
	for i, f := range congelar {
		disp := pr.inst.Dispositivos[i]
		registrar("%s congelado em %s", f.Nome, disp)
		a, e := abrir(disp, false)
		if e != nil {
			return pr, e
		}
		pr.abertos = append(pr.abertos, a)
		n, e := motor.LerNTFS(a)
		if e != nil {
			return pr, fmt.Errorf("%s: %w", f.Nome, e)
		}
		if pr.sombras[a], e = motor.LerBoot(a); e != nil {
			return pr, e
		}
		f.Leitor = a
		if tam := plano.Particoes[f.Indice].Tamanho; n.Tamanho() > tam {
			if e := pr.encolher(f, a, tam); e != nil {
				return pr, fmt.Errorf("%s: %w", f.Nome, e)
			}
			continue
		}
		if _, f.Extensoes, e = motor.PrepararNTFS(a, bitmapDoWindows(a, n.Clusters)); e != nil {
			return pr, fmt.Errorf("%s: %w", f.Nome, e)
		}
	}
	return pr, nil
}

// encolher planeja a versão menor do volume. A origem só é lida.
func (p *preparo) encolher(f *motor.Fonte, a *acesso, tam int64) error {
	p.ev.etapa(etAnalisar)
	e, err := motor.Encolher(a, tam)
	var falta *motor.FaltaEspacoErro
	if errors.As(err, &falta) {
		return fmt.Errorf("os dados não cabem no destino, faltam %s", motor.Tam(falta.Falta))
	}
	if err != nil {
		return err
	}
	registrar("%s: %s em uso de %s, %d arquivos mudam de lugar, %d trechos, %d bytes sem dono, log limpo: %v", f.Nome,
		motor.Tam(e.Usado), motor.Tam(e.Capacid), e.Movidos, len(e.Extensoes), e.SemDono, e.LogLimpo)
	if e.Capacid-e.Usado < folgaMinima {
		return fmt.Errorf("sobrariam só %s livres no destino; libere espaço na origem", motor.Tam(e.Capacid-e.Usado))
	}
	f.Extensoes, f.Ajustar, p.reduzido = e.Extensoes, e.Ajustar, true
	return nil
}

func travarParaLer(v *Volume, ev *eventos) func() {
	a, err := abrir(v.semBarra(), true)
	if err != nil {
		registrar("abrindo %s para travar: %v", v.apelido(), err)
		return nil
	}
	if err := a.Sync(); err != nil {
		registrar("descarregando o cache de %s: %v", v.apelido(), err)
	}
	if err := a.travar(4); err != nil {
		registrar("%s copiado sem travar: %v", v.apelido(), err)
		if len(v.Letras) > 0 {
			ev.aviso(v.apelido() + " estava em uso; arquivos abertos nele podem ter saído incompletos.")
		}
	}
	return func() { a.Close() }
}

// clonar faz a simulação ou o clone inteiro. Roda sempre na thread do VSS.
func clonar(ctx context.Context, op *operacao, ev *eventos) (*resultado, error) {
	manterAcordado(true)
	defer manterAcordado(false)
	o, d, plano := op.origem, op.destino, op.plano
	ini := time.Now()
	registrarPlano(o, d, plano)

	ev.etapa(etCongelar)
	pr, err := preparar(o, plano, ev)
	if err != nil {
		return nil, err
	}
	defer pr.fechar()
	res := &resultado{simulado: op.simular}
	for _, f := range pr.fontes {
		res.total += f.Total()
		registrar("%s: %s a copiar em %d trechos", f.Nome, motor.Tam(f.Total()), len(f.Extensoes))
	}
	if len(pr.bitlocker) > 0 {
		ev.aviso(strings.Join(pr.bitlocker, ", ") + " usa BitLocker: o clone sai sem criptografia. Reative depois.")
	}
	if err := ctx.Err(); err != nil {
		return nil, errAntesDeGravar
	}
	if op.simular {
		res.duracao = time.Since(ini)
		return res, nil
	}

	// O disco pode ter sido trocado enquanto a janela estava aberta.
	atual := (*Disco)(nil)
	for _, x := range listarDiscos() {
		if x.mesmo(d) && !x.TemWindows && !x.TemBootWin {
			atual = x
		}
	}
	if atual == nil {
		return nil, errors.New("o disco de destino mudou ou foi desconectado; nada foi alterado")
	}
	alvo, err := prepararDestino(atual)
	if err != nil {
		return nil, err
	}
	defer alvo.Close()

	tr := &motor.Trabalho{Origem: o.Tabela, Destino: plano, DiscoOrigem: pr.disco, Fontes: pr.fontes,
		Alvo: alvo, Verificar: op.verificar, ErroDeMidia: erroDeMidia, ConferirFontes: pr.conferir,
		Progresso: func(_ string, feito, total int64) { ev.progresso(feito, total) },
		Registrar: func(s string) { registrar("%s", s) },
		Etapa: func(e motor.Etapa) {
			ev.etapa(map[motor.Etapa]etapa{motor.EtapaCopiar: etCopiar, motor.EtapaVerificar: etVerificar,
				motor.EtapaOrganizar: etOrganizar, motor.EtapaMontado: etMontado, motor.EtapaFinalizar: etFinalizar}[e])
		}}
	codChkdsk := 0
	switch pp := plano.Particoes[op.principal]; {
	case pr.reduzido:
		tr.Montado = func(*motor.Tabela) error {
			return comCloneMontado(alvo, d.Num, pp, func(v *Volume) (err error) {
				codChkdsk, err = rodarChkdsk(v)
				return err
			})
		}
	case pp.Tamanho > o.Tabela.Particoes[op.principal].Tamanho:
		tr.Montado = func(*motor.Tabela) error {
			return comCloneMontado(alvo, d.Num, pp, func(v *Volume) error { return ampliarNTFS(v, pp.Tamanho, d.Setor) })
		}
	}
	r, err := tr.Executar(ctx)
	if err != nil {
		if e := alvo.atributos(0, atribOffline); e != nil {
			registrar("destino online: %v", e)
		}
		return nil, err
	}

	res.duracao, res.total, res.usb = time.Since(ini), r.Copiados, d.Barramento == busUSB
	if r.Ilegiveis > 0 {
		ev.aviso(fmt.Sprintf("%d KB da origem estavam ilegíveis e viraram zeros. Algum arquivo pode estar corrompido; o disco antigo está com defeito.", r.Ilegiveis/1024))
	}
	switch {
	case pr.reduzido && r.ErroMontado != nil:
		registrar("chkdsk: %v", r.ErroMontado)
		ev.aviso("O chkdsk não rodou agora. O Windows vai conferir o disco sozinho na primeira inicialização; deixe terminar.")
	case pr.reduzido && codChkdsk == 1:
		ev.aviso("O chkdsk precisou fazer correções no clone. Veja o registro antes de confiar nele.")
	case pr.reduzido:
		res.conferencias = append(res.conferencias, "Estrutura conferida pelo chkdsk, sem erros")
	case r.ErroMontado != nil:
		registrar("ampliar: %v", r.ErroMontado)
		ev.aviso("O clone está bom, mas a partição não foi ampliada. Depois de iniciar por ele, rode no Prompt como administrador: diskpart, select volume C, extend filesystem.")
	}
	if op.verificar {
		res.conferencias = append(res.conferencias, "Dados relidos do disco novo e iguais aos copiados")
	}
	registrar("concluído em %s, %s copiados", res.duracao.Round(time.Second), motor.Tam(r.Copiados))
	return res, nil
}

var errAntesDeGravar = errors.New("cancelado antes de gravar; nada foi alterado")

func explicar(err error) string {
	registrar("erro: %v", err)
	switch {
	case errors.Is(err, context.Canceled):
		return "Você cancelou. O destino ficou vazio e a origem não foi alterada."
	case errors.Is(err, VSS_E_INSUFFICIENT_STORAGE):
		return "Pouco espaço livre na origem para congelar os volumes. Libere alguns GB e tente de novo."
	case errors.Is(err, VSS_E_FLUSH_WRITES_TIMEOUT), errors.Is(err, VSS_E_HOLD_WRITES_TIMEOUT):
		return "O disco de origem está ocupado demais. Feche programas e tente de novo."
	}
	return frase(err)
}

// frase transforma um erro em texto com maiúscula no começo e ponto no fim.
func frase(err error) string {
	s := []rune(err.Error())
	return strings.ToUpper(string(s[:1])) + strings.TrimSuffix(string(s[1:]), ".") + "."
}
