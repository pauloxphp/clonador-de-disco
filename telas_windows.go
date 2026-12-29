//go:build windows

package main

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"clonador/motor"
)

type passo int

const (
	pEscolher passo = iota
	pTrabalhar
	pFim
)

var (
	fTitulo  = fonte{24, 600}
	fSecao   = fonte{15, 600}
	fNormal  = fonte{14, 400}
	fForte   = fonte{14, 600}
	fPequena = fonte{13, 400}
)

const margem = 28.0

type etapaNaTela struct {
	id       etapa
	nome     string
	ini, fim time.Time
}

type amostra struct {
	em    time.Time
	feito int64
}

// execucao é um clone ou simulação em andamento.
type execucao struct {
	op         *operacao
	etapas     []etapaNaTela
	atual      int // índice em etapas
	ini, fim   time.Time
	feito, tot atomic.Int64
	amostras   []amostra
	avisos     []string
	cancelar   context.CancelFunc
	cancelando bool
}

func (x *execucao) etapaAtual() etapa { return x.etapas[x.atual].id }
func (x *execucao) podeCancelar() bool {
	return !x.cancelando && x.etapaAtual() < etOrganizar
}

type aplicativo struct {
	j       *janela
	passo   passo
	tarefas chan func() // roda na thread do VSS

	discos     []*Disco
	carregando bool
	origem     *Disco
	destino    *Disco
	plano      *motor.Tabela
	principal  int
	erro       string
	verificar  bool
	ampliar    bool
	podeAmp    bool
	rolagem    float64
	sobra      float64 // quanto a lista passa da área visível

	confirmando bool
	digitado    string
	saindo      bool // perguntando se cancela o clone

	x       *execucao
	res     *resultado
	falha   string
	quadros int
}

func novoAplicativo(j *janela, tarefas chan func()) *aplicativo {
	a := &aplicativo{j: j, tarefas: tarefas, verificar: true, ampliar: true}
	j.desenhar, j.tecla, j.letra, j.fechar, j.tick = a.desenhar, a.tecla, a.letra, a.fechar, a.tick
	j.rolar = func(p float64) { a.rolagem = max(0, min(a.sobra, a.rolagem+p*60)) }
	j.discosMudaram = func() {
		if a.passo == pEscolher && !a.confirmando {
			u32("SetTimer", j.hwnd, timerDiscos, 1200, 0) // espera o Windows terminar de montar
		}
	}
	return a
}

// ---- Dados ----

func (a *aplicativo) carregar() {
	if a.carregando {
		return
	}
	a.carregando = true
	a.tarefas <- func() {
		ds := obterDiscos()
		a.j.noJanela(func() {
			a.carregando, a.discos = false, ds
			a.origem, a.destino = reencontrar(ds, a.origem), reencontrar(ds, a.destino)
			if a.origem == nil {
				for _, d := range ds {
					if d.TemWindows && d != a.destino {
						a.origem = d
					}
				}
			}
			a.planejar()
		})
	}
}

func reencontrar(ds []*Disco, d *Disco) *Disco {
	for _, x := range ds {
		if d != nil && x.mesmo(d) {
			return x
		}
	}
	return nil
}

func (a *aplicativo) escolher(d *Disco, comoOrigem bool) {
	este, outro := &a.destino, &a.origem
	if comoOrigem {
		este, outro = outro, este
	}
	if *este == d {
		*este = nil
	} else {
		*este = d
		if *outro == d {
			*outro = nil
		}
	}
	a.ampliar = true
	a.planejar()
}

func (a *aplicativo) planejar() {
	a.plano, a.erro, a.podeAmp = nil, "", false
	if a.origem == nil {
		return
	}
	if err := validarEscolha(a.origem, a.destino); err != nil {
		a.erro = frase(err)
		return
	}
	if a.destino == nil {
		return
	}
	plano, i, err := montarPlano(a.origem, a.destino, true)
	if err != nil {
		a.erro = frase(err)
		return
	}
	a.podeAmp = plano.Particoes[i].Tamanho > a.origem.Tabela.Particoes[i].Tamanho
	if a.podeAmp && !a.ampliar {
		if plano, i, err = montarPlano(a.origem, a.destino, false); err != nil {
			a.erro = frase(err)
			return
		}
	}
	a.plano, a.principal = plano, i
}

func (a *aplicativo) iniciar(simular bool) {
	a.confirmando, a.digitado = false, ""
	if a.plano == nil {
		return
	}
	op := &operacao{origem: a.origem, destino: a.destino, plano: a.plano, principal: a.principal,
		simular: simular, verificar: a.verificar}
	antes, depois := a.origem.Tabela.Particoes[a.principal], a.plano.Particoes[a.principal]
	x := &execucao{op: op, ini: time.Now()}
	por := func(id etapa, nome string, sim bool) {
		if sim {
			x.etapas = append(x.etapas, etapaNaTela{id: id, nome: nome})
		}
	}
	reduz, amplia := depois.Tamanho < antes.Tamanho, depois.Tamanho > antes.Tamanho
	por(etCongelar, "Congelar os volumes", true)
	por(etAnalisar, "Analisar os arquivos", reduz)
	por(etCopiar, "Copiar os dados", !simular)
	por(etVerificar, "Conferir a cópia", !simular && op.verificar)
	por(etOrganizar, "Organizar o disco novo", !simular)
	por(etMontado, "Conferir com o chkdsk", !simular && reduz)
	por(etMontado, "Ampliar a partição", !simular && amplia)
	por(etFinalizar, "Deixar pronto para iniciar", !simular)
	x.etapas[0].ini = x.ini

	ctx, cancelar := context.WithCancel(context.Background())
	x.cancelar = cancelar
	a.x, a.res, a.falha, a.passo, a.saindo = x, nil, "", pTrabalhar, false
	u32("SetTimer", a.j.hwnd, timerAnimar, 100, 0)

	ev := &eventos{
		etapa: func(e etapa) {
			x.feito.Store(0)
			x.tot.Store(0)
			a.j.noJanela(func() { x.irPara(e) })
		},
		progresso: func(feito, total int64) {
			x.feito.Store(feito)
			x.tot.Store(total)
		},
		aviso: func(s string) {
			registrar("aviso: %s", s)
			a.j.noJanela(func() { x.avisos = append(x.avisos, s) })
		},
	}
	registrar("início: simular=%v, conferir=%v", simular, op.verificar)
	a.tarefas <- func() {
		res, err := executarClone(ctx, op, ev)
		cancelar()
		falha := ""
		if err != nil {
			falha = explicar(err)
		}
		a.j.noJanela(func() {
			u32("KillTimer", a.j.hwnd, timerAnimar)
			x.fim = time.Now()
			a.res, a.falha, a.passo, a.saindo = res, falha, pFim, false
			a.j.foco = ""
			u32("FlashWindow", a.j.hwnd, 1)
		})
	}
}

func (x *execucao) irPara(e etapa) {
	agora := time.Now()
	for i := range x.etapas {
		if x.etapas[i].id == e && i != x.atual {
			x.etapas[x.atual].fim = agora
			x.etapas[i].ini, x.atual, x.amostras = agora, i, nil
		}
	}
}

func (a *aplicativo) tick(id uintptr) {
	if id == timerDiscos {
		u32("KillTimer", a.j.hwnd, timerDiscos)
		if a.passo == pEscolher && !a.confirmando {
			a.carregar()
			a.j.redesenhar()
		}
		return
	}
	a.quadros++
	if x := a.x; x != nil && a.quadros%5 == 0 && x.tot.Load() > 0 {
		x.amostras = append(x.amostras, amostra{time.Now(), x.feito.Load()})
		if len(x.amostras) > 20 { // velocidade dos últimos 10 segundos
			x.amostras = x.amostras[1:]
		}
	}
	a.j.redesenhar()
}

// ---- Teclado e fechamento ----

func (a *aplicativo) tecla(vk uintptr) bool {
	switch {
	case vk == vkEsc && a.confirmando:
		a.confirmando, a.digitado = false, ""
	case vk == vkEsc && a.saindo:
		a.saindo = false
	case vk == vkEnter && a.confirmando && a.digitado == palavra:
		a.iniciar(false)
	case vk == vkF5 && a.passo == pEscolher && !a.confirmando:
		a.carregar()
	default:
		return false
	}
	return true
}

const palavra = "APAGAR"

func (a *aplicativo) letra(r rune) {
	if !a.confirmando {
		return
	}
	d := []rune(a.digitado)
	switch {
	case r == 8 && len(d) > 0:
		a.digitado = string(d[:len(d)-1])
	case r > 32 && len(d) < 12:
		a.digitado += strings.ToUpper(string(r))
	}
}

// fechar diz se a janela pode ser fechada agora.
func (a *aplicativo) fechar() bool {
	if a.passo == pTrabalhar {
		a.saindo = true
		return false
	}
	return true
}

// ---- Desenho ----

func (a *aplicativo) desenhar(t *tela) {
	switch a.passo {
	case pEscolher:
		a.telaEscolher(t)
	case pTrabalhar:
		a.telaTrabalhar(t)
	case pFim:
		a.telaFim(t)
	}
}

func (a *aplicativo) telaEscolher(t *tela) {
	k, l, alt := t.tema, t.j.larg, t.j.alt
	larg := l - 2*margem
	t.texto(ret{margem, 20, larg - 120, 34}, "Clonador de Disco", fTitulo, k.texto, dtLeft)
	t.texto(ret{margem, 53, larg - 120, 22}, "Copia o Windows em uso para outro disco, sem desligar o PC.", fNormal, k.suave, dtLeft)
	nome, acao := "Atualizar", a.carregar
	if a.carregando {
		nome, acao = "Lendo...", nil
	}

	// Lista de discos: ocupa o que sobrar entre o título e o resultado.
	const altLinha, altResultado, altRodape = 96.0, 196.0, 74.0
	topo := 94.0
	area := ret{margem, topo, larg, alt - topo - altResultado - altRodape - 40}
	if len(a.discos) == 0 {
		s := "Nenhum disco encontrado."
		if a.carregando {
			s = "Procurando os discos..."
		}
		t.texto(ret{area.x, area.y, area.l, 60}, s, fNormal, k.suave, dtLeft)
	}
	a.sobra = max(0, float64(len(a.discos))*(altLinha+8)-8-area.a)
	a.rolagem = min(a.rolagem, a.sobra)
	for i, d := range a.discos {
		r := ret{area.x, area.y - a.rolagem + float64(i)*(altLinha+8), area.l, altLinha}
		if a.sobra > 0 {
			r.l -= 14
		}
		if r.y > area.y-altLinha && r.y < area.y+area.a {
			a.linhaDisco(t, r, d)
		}
	}
	if a.sobra > 0 { // cobre o que passou da área e mostra a posição
		t.caixa(ret{0, 0, l, topo - 4}, 0, k.fundo)
		t.caixa(ret{0, area.y + area.a, l, alt}, 0, k.fundo)
		t.texto(ret{margem, 20, larg - 120, 34}, "Clonador de Disco", fTitulo, k.texto, dtLeft)
		t.texto(ret{margem, 53, larg - 120, 22}, "Copia o Windows em uso para outro disco, sem desligar o PC.", fNormal, k.suave, dtLeft)
		h := area.a * area.a / (area.a + a.sobra)
		t.caixa(ret{area.x + area.l - 6, area.y + (area.a-h)*a.rolagem/a.sobra, 5, h}, 2.5, k.borda)
		for i := range t.j.zonas { // a parte escondida não recebe clique
			z := &t.j.zonas[i]
			ini, fim := max(z.r.y, area.y), min(z.r.y+z.r.a, area.y+area.a)
			z.r.y, z.r.a = ini, max(0, fim-ini)
		}
	}
	t.botao("atualizar", ret{margem + larg - 104, 26, 104, 34}, nome, false, 0, acao)

	y := area.y + area.a + 20
	a.painelResultado(t, ret{margem, y, larg, altResultado})

	y = alt - altRodape + 14
	t.texto(ret{margem, y, larg - 320, 20}, "A simulação testa tudo sem gravar nada.", fPequena, k.suave, dtLeft)
	t.texto(ret{margem, y + 19, larg - 320, 20}, "Criado por "+autor+", versão "+versao, fPequena, k.suave, dtLeft)
	var simular, clonar func()
	if a.plano != nil && !a.carregando {
		simular = func() { a.iniciar(true) }
		clonar = func() { a.confirmando, a.digitado = true, "" }
	}
	t.botao("simular", ret{margem + larg - 280, y, 130, 38}, "Simular", false, 0, simular)
	t.botao("clonar", ret{margem + larg - 140, y, 140, 38}, "Clonar disco", true, k.origem, clonar)

	if a.confirmando {
		a.avisoApagar(t)
	}
}

func (a *aplicativo) linhaDisco(t *tela, r ret, d *Disco) {
	k := t.tema
	c := cor(0)
	switch d {
	case a.origem:
		c = k.origem
	case a.destino:
		c = k.destino
	}
	t.caixa(r, 8, k.cartao)
	if c != 0 {
		t.borda(r, 8, 2, c)
	} else {
		t.borda(r, 8, 1, k.borda)
	}
	const bot = 92.0
	x, larg := r.x+18, r.l-36-2*bot-30
	lm, _ := t.medir(d.Modelo, fSecao, 0)
	lm = min(lm, larg-150)
	t.texto(ret{x, r.y + 10, lm, 22}, d.Modelo, fSecao, k.texto, dtLeft)
	if d.TemWindows {
		s := "Windows em uso"
		ls, _ := t.medir(s, fonte{12, 600}, 0)
		q := ret{x + lm + 10, r.y + 12, ls + 16, 20}
		t.caixa(q, 4, mistura(k.cartao, k.origem, .18))
		t.texto(q, s, fonte{12, 600}, mistura(k.origem, k.texto, .25), dtCenter)
	}
	info := []string{fmt.Sprintf("Disco %d", d.Num), motor.Tam(d.Tamanho)}
	if d.Tipo != "" {
		info = append(info, d.Tipo)
	}
	for _, v := range d.Volumes {
		if len(v.Letras) > 0 {
			s := v.apelido()
			if v.Rotulo != "" {
				s += " " + v.Rotulo
			}
			info = append(info, s+" com "+motor.Tam(v.Usado)+" usados")
		}
	}
	t.texto(ret{x, r.y + 33, larg, 20}, strings.Join(info, "   "), fPequena, k.suave, dtLeft)
	if c == 0 {
		c = k.neutro
	}
	a.mapa(t, ret{x, r.y + 64, larg, 14}, d, d.Tabela, c, 1, false)

	bx := r.x + r.l - 18 - 2*bot - 8
	a.papel(t, fmt.Sprintf("origem%d", d.Num), ret{bx, r.y + 30, bot, 36}, "Origem", k.origem, a.origem == d, func() { a.escolher(d, true) })
	var acao func()
	if !d.TemWindows && !d.TemBootWin {
		acao = func() { a.escolher(d, false) }
	}
	a.papel(t, fmt.Sprintf("destino%d", d.Num), ret{bx + bot + 8, r.y + 30, bot, 36}, "Destino", k.destino, a.destino == d, acao)
}

// papel é o botão que marca um disco como origem ou destino.
func (a *aplicativo) papel(t *tela, id string, r ret, s string, c cor, marcado bool, acao func()) {
	t.botao(id, r, s, marcado, c, acao)
}

// mapa desenha as partições em escala, com a parte usada mais forte. Só a fração
// feito (0 a 1) aparece colorida, o resto fica apagado.
func (a *aplicativo) mapa(t *tela, r ret, d *Disco, tab *motor.Tabela, c cor, feito float64, rotulos bool) {
	k := t.tema
	vazio := mistura(k.cartao, k.borda, .55)
	if tab == nil || len(tab.Particoes) == 0 {
		t.caixa(r, 3, vazio)
		return
	}
	const vao = 2.0
	minimo := 5.0
	n := len(tab.Particoes)
	livre := tab.TamanhoDisco - tab.Particoes[n-1].Fim()
	pesos := make([]float64, 0, n+1)
	for _, p := range tab.Particoes {
		pesos = append(pesos, float64(p.Tamanho))
	}
	if livre > tab.TamanhoDisco/100 {
		pesos = append(pesos, float64(livre))
	}
	util := r.l - float64(len(pesos)-1)*vao - float64(len(pesos))*minimo
	soma := 0.0
	for _, p := range pesos {
		soma += p
	}
	type pedaco struct {
		q, uso ret
		i      int
	}
	var ps []pedaco
	x := r.x
	for i, p := range pesos {
		q := ret{x, r.y, minimo + util*p/soma, r.a}
		x += q.l + vao
		u := ret{q.x, q.y, 0, q.a}
		if i < n {
			u.l = q.l
			if v := a.volumeDe(d, tab, i); v != nil && v.FS != "" {
				u.l = min(q.l, max(3, q.l*float64(v.Usado)/p))
			}
		}
		ps = append(ps, pedaco{q, u, i})
	}
	for _, p := range ps {
		f := vazio
		if p.i < n {
			f = mistura(k.cartao, c, .28)
		}
		t.caixa(p.q, 3, f)
	}
	cheio := 0.0
	for _, p := range ps {
		cheio += p.uso.l
	}
	cheio *= feito // enche na proporção dos dados, da esquerda para a direita
	for _, p := range ps {
		if p.uso.l = min(p.uso.l, cheio); p.uso.l > 0 {
			t.recorte(p.uso, func() { t.caixa(p.q, 3, c) })
			cheio -= p.uso.l
		}
	}
	if !rotulos {
		return
	}
	for _, p := range ps {
		if p.i >= n {
			continue
		}
		s := descrever(a.origem, a.origem.Tabela.Particoes[p.i]) + " " + motor.Tam(tab.Particoes[p.i].Tamanho)
		if l, _ := t.medir(s, fPequena, 0); l < p.q.l-12 {
			t.texto(ret{p.q.x, p.q.y + p.q.a + 4, p.q.l, 20}, s, fPequena, k.texto, dtLeft)
		}
	}
}

// volumeDe acha o volume da partição i. No destino planejado, os dados são os da origem.
func (a *aplicativo) volumeDe(d *Disco, tab *motor.Tabela, i int) *Volume {
	if tab != d.Tabela {
		return a.origem.volumeEm(a.origem.Tabela.Particoes[i].Inicio)
	}
	return d.volumeEm(tab.Particoes[i].Inicio)
}

func (a *aplicativo) painelResultado(t *tela, r ret) {
	k := t.tema
	switch {
	case a.erro != "":
		t.texto(ret{r.x, r.y, r.l, 24}, "Esta escolha não funciona", fSecao, k.perigo, dtLeft)
		t.paragrafo(r.x, r.y+30, r.l, a.erro, fNormal, k.texto)
		return
	case a.plano == nil:
		s := "Marque o disco de destino para ver como o clone vai ficar."
		if a.origem == nil {
			s = "Marque um disco como origem e outro como destino."
		}
		if len(a.discos) == 1 {
			s = "Ligue o disco novo no PC. Ele aparece aqui sozinho."
		}
		if len(a.discos) > 0 {
			t.texto(ret{r.x, r.y, r.l, 24}, s, fNormal, k.suave, dtLeft)
		}
		return
	}
	d := a.destino
	t.texto(ret{r.x, r.y, r.l, 24}, "Como o "+d.Modelo+" vai ficar", fSecao, k.texto, dtLeft)
	a.mapa(t, ret{r.x, r.y + 34, r.l, 26}, d, a.plano, k.destino, 1, true)

	antes, depois := a.origem.Tabela.Particoes[a.principal], a.plano.Particoes[a.principal]
	nome := descrever(a.origem, antes)
	s := nome + " continua com " + motor.Tam(depois.Tamanho)
	if depois.Tamanho != antes.Tamanho {
		s = nome + " passa de " + motor.Tam(antes.Tamanho) + " para " + motor.Tam(depois.Tamanho)
	}
	if v := a.origem.volumeEm(antes.Inicio); v != nil {
		s += ", com " + motor.Tam(depois.Tamanho-v.Usado) + " livres"
	}
	if depois.Tamanho < antes.Tamanho {
		s += ". A origem não muda"
	}
	y := r.y + 92
	t.texto(ret{r.x, y, r.l, 22}, s+".", fNormal, k.texto, dtLeft)
	t.texto(ret{r.x, y + 24, r.l, 22}, "Tudo o que está nele será apagado"+a.conteudo(d)+".", fNormal, k.perigo, dtLeft)
	if a.plano.Estilo == motor.MBR && a.plano.TamanhoDisco > int64(1<<32)*a.plano.Setor {
		t.texto(ret{r.x, y + 46, r.l, 20}, "Disco no padrão MBR: só os primeiros 2 TB podem ser usados.", fPequena, k.suave, dtLeft)
	}
	y = r.y + r.a - 28
	w := t.opcao("verificar", r.x, y, "Conferir a cópia no final (recomendado)", a.verificar, func() { a.verificar = !a.verificar })
	if a.podeAmp {
		t.opcao("ampliar", r.x+w+28, y, "Ampliar "+nome+" para usar o disco todo", a.ampliar, func() {
			a.ampliar = !a.ampliar
			a.planejar()
		})
	}
}

// conteudo lista o que existe no disco, para ninguém apagar por engano.
func (a *aplicativo) conteudo(d *Disco) string {
	var vs []string
	com := 0
	for _, v := range d.Volumes {
		if len(v.Letras) > 0 {
			com++
			vs = append(vs, strings.TrimSpace(v.apelido()+" "+v.Rotulo)+" ("+motor.Tam(v.Usado)+")")
		}
	}
	if d.Tabela != nil {
		if n := len(d.Tabela.Particoes) - com; n == 1 {
			vs = append(vs, "1 partição sem letra")
		} else if n > 1 {
			vs = append(vs, fmt.Sprintf("%d partições sem letra", n))
		}
	}
	if len(vs) == 0 {
		return ""
	}
	return ": " + strings.Join(vs, ", ")
}

// aviso escurece a tela e abre um cartão no meio.
func (t *tela) aviso(larg, alt float64) ret {
	t.bloquear()
	t.caixaAlfa(ret{0, 0, t.j.larg + 1, t.j.alt + 1}, 0, 0x000000, 150)
	r := ret{(t.j.larg - larg) / 2, (t.j.alt - alt) / 2, larg, alt}
	t.caixa(r, 10, t.tema.cartao)
	t.borda(r, 10, 1, t.tema.borda)
	return r
}

func (a *aplicativo) avisoApagar(t *tela) {
	k, d := t.tema, a.destino
	texto := fmt.Sprintf("Disco %d, %s, série %s. Tudo nele será apagado%s. Não dá para desfazer.",
		d.Num, motor.Tam(d.Tamanho), strings.TrimSuffix(d.Serie, "."), a.conteudo(d))
	if d.Serie == "" {
		texto = strings.Replace(texto, ", série ", "", 1)
	}
	_, at := t.medir(texto, fNormal, 452)
	r := t.aviso(500, 224+at)
	x, y := r.x+24, r.y+20
	t.texto(ret{x, y, 452, 28}, "Apagar o "+d.Modelo+"?", fonte{18, 600}, k.texto, dtLeft)
	t.paragrafo(x, y+38, 452, texto, fNormal, k.texto)
	y += 38 + at + 18
	t.texto(ret{x, y, 452, 20}, "Digite "+palavra+" para confirmar:", fNormal, k.suave, dtLeft)
	campo := ret{x, y + 26, 452, 38}
	t.caixa(campo, 6, k.fundo)
	certo := a.digitado == palavra
	c := k.origem
	if certo {
		c = k.perigo
	}
	t.borda(campo, 6, 1.5, c)
	l, _ := t.medir(a.digitado, fForte, 0)
	t.texto(ret{campo.x + 12, campo.y, 420, 38}, a.digitado, fForte, k.texto, dtLeft)
	if a.digitado == "" {
		l = 0
	}
	t.caixa(ret{campo.x + 13 + l, campo.y + 10, 1.5, 18}, 0, k.texto)
	var ok func()
	if certo {
		ok = func() { a.iniciar(false) }
	}
	by := r.y + r.a - 58
	t.botao("voltar", ret{r.x + r.l - 24 - 160 - 10 - 100, by, 100, 38}, "Voltar", false, 0, func() { a.confirmando, a.digitado = false, "" })
	t.botao("apagar", ret{r.x + r.l - 24 - 160, by, 160, 38}, "Apagar e clonar", true, k.perigo, ok)
}

func duracao(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dmin %02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh %02dmin", s/3600, s%3600/60)
}

// ritmo devolve a velocidade recente (bytes/s) e quanto falta.
func (x *execucao) ritmo() (float64, time.Duration) {
	if len(x.amostras) < 6 {
		return 0, 0
	}
	p, u := x.amostras[0], x.amostras[len(x.amostras)-1]
	v := float64(u.feito-p.feito) / u.em.Sub(p.em).Seconds()
	media := float64(u.feito) / u.em.Sub(x.etapas[x.atual].ini).Seconds()
	if v <= 0 || media <= 0 {
		return v, 0
	}
	return v, time.Duration(float64(x.tot.Load()-u.feito) / ((v + media) / 2) * float64(time.Second))
}

var explicacoes = map[etapa]string{
	etCongelar:  "O Windows está tirando um retrato dos discos. Pode levar alguns minutos.",
	etAnalisar:  "O destino é menor: calculando onde cada arquivo vai caber.",
	etCopiar:    "Você pode usar o PC, mas o que mudar agora não entra no clone.",
	etVerificar: "Relendo o disco novo para comparar com o que foi copiado.",
	etOrganizar: "Não desligue o PC.",
	etMontado:   "O Windows está trabalhando no disco novo. Não desligue o PC. Se aparecer um aviso para formatar, cancele.",
	etFinalizar: "Quase lá. Não desligue o PC.",
}

func (a *aplicativo) telaTrabalhar(t *tela) {
	k, x := t.tema, a.x
	larg := t.j.larg - 2*margem
	titulo := "Clonando"
	if x.op.simular {
		titulo = "Simulando, sem gravar nada"
	}
	t.texto(ret{margem, 20, larg, 34}, titulo, fTitulo, k.texto, dtLeft)

	// Os dois discos, um sobre o outro; o de baixo enche conforme a cópia anda.
	e := x.etapaAtual()
	feito, tot := float64(x.feito.Load()), float64(x.tot.Load())
	frac := 0.0
	if tot > 0 {
		frac = feito / tot
	}
	enche := 0.0
	if e == etCopiar {
		enche = frac
	} else if e > etCopiar {
		enche = 1
	}
	y := 76.0
	cartao := ret{margem, y, larg, 150}
	t.caixa(cartao, 8, k.cartao)
	t.borda(cartao, 8, 1, k.borda)
	par := func(y float64, rot string, d *Disco, tab *motor.Tabela, c cor, f float64) {
		t.texto(ret{margem + 20, y, 60, 20}, rot, fForte, c, dtLeft)
		t.texto(ret{margem + 94, y, larg - 270, 20}, d.Modelo, fForte, k.texto, dtLeft)
		t.texto(ret{margem + larg - 170, y, 150, 20}, motor.Tam(d.Tamanho), fPequena, k.suave, dtRight)
		a.mapa(t, ret{margem + 20, y + 26, larg - 40, 16}, d, tab, c, f, false)
	}
	par(y+16, "Origem", x.op.origem, x.op.origem.Tabela, k.origem, 1)
	par(y+84, "Destino", x.op.destino, x.op.plano, k.destino, enche)

	// À esquerda, as etapas; à direita, o que está acontecendo.
	y += 178
	const colEtapas = 320.0
	for i, s := range x.etapas {
		a.linhaEtapa(t, margem, y+float64(i)*34, colEtapas-20, i, s)
	}
	dx, dl := margem+colEtapas+20, larg-colEtapas-20
	t.texto(ret{dx, y - 2, dl, 26}, x.etapas[x.atual].nome, fonte{18, 600}, k.texto, dtLeft)
	dy := y + 34
	if tot > 0 {
		t.texto(ret{dx - 2, dy, dl, 64}, fmt.Sprintf("%d%%", int(math.Floor(frac*100))), fonte{54, 600}, k.texto, dtLeft)
		dy += 74
		b := ret{dx, dy, dl, 10}
		t.caixa(b, 5, mistura(k.fundo, k.borda, .8))
		if frac > 0 {
			t.caixa(ret{b.x, b.y, max(10, b.l*frac), b.a}, 5, k.destino)
		}
		dy += 22
		s := motor.Tam(x.feito.Load()) + " de " + motor.Tam(x.tot.Load())
		if v, falta := x.ritmo(); v > 0 {
			s += fmt.Sprintf("   %.0f MB/s", v/float64(motor.MiB))
			if falta > 0 {
				s += "   faltam " + duracao(falta)
			}
		}
		t.texto(ret{dx, dy, dl, 22}, s, fNormal, k.texto, dtLeft)
		dy += 32
	}
	dy += t.paragrafo(dx, dy, dl, explicacoes[e], fNormal, k.suave) + 12
	for _, s := range x.avisos {
		dy += t.paragrafo(dx, dy, dl, s, fPequena, k.destino) + 6
	}

	y = t.j.alt - 60
	t.texto(ret{margem, y, larg - 200, 38}, "Tempo total: "+duracao(time.Since(x.ini)), fPequena, k.suave, dtLeft)
	nome, acao := "Cancelar", func() { a.saindo = true }
	if x.cancelando {
		nome = "Cancelando..."
	}
	if !x.podeCancelar() {
		acao = nil
	}
	t.botao("cancelar", ret{margem + larg - 130, y, 130, 38}, nome, false, 0, acao)
	if a.saindo {
		a.avisoSair(t)
	}
}

func (a *aplicativo) linhaEtapa(t *tela, x, y, larg float64, i int, s etapaNaTela) {
	k := t.tema
	c := ret{x, y + 1, 20, 20}
	f, txt := fNormal, k.suave
	tempo := ""
	switch {
	case i < a.x.atual:
		t.caixa(c, 10, k.ok)
		t.linhas(k.sobre, 2, c.x+5.5, c.y+10.5, c.x+8.8, c.y+13.8, c.x+14.5, c.y+6.8)
		txt, tempo = k.texto, duracao(s.fim.Sub(s.ini))
	case i == a.x.atual:
		t.arco(c.dentro(1.5), 2.5, 0, 359.9, mistura(k.fundo, k.borda, .9))
		t.arco(c.dentro(1.5), 2.5, float64(a.quadros*30%360), 90, k.destino)
		f, txt, tempo = fForte, k.texto, duracao(time.Since(s.ini))
	default:
		t.arco(c.dentro(1.5), 2, 0, 359.9, k.borda)
	}
	t.texto(ret{x + 32, y, larg - 110, 22}, s.nome, f, txt, dtLeft)
	t.texto(ret{x + larg - 80, y, 80, 22}, tempo, fPequena, k.suave, dtRight)
}

func (a *aplicativo) avisoSair(t *tela) {
	k, x := t.tema, a.x
	titulo, texto := "Cancelar agora?", "O destino vai ficar vazio. A origem não é alterada."
	if x.op.simular {
		texto = "Nada foi gravado até aqui."
	}
	if !x.podeCancelar() {
		titulo, texto = "Falta pouco", "Nesta etapa não dá para parar com segurança. Espere terminar para fechar."
		if x.cancelando {
			titulo, texto = "Cancelando", "Espere a etapa atual parar. A janela avisa quando terminar."
		}
	}
	_, at := t.medir(texto, fNormal, 392)
	r := t.aviso(440, 138+at)
	t.texto(ret{r.x + 24, r.y + 20, 392, 28}, titulo, fonte{18, 600}, k.texto, dtLeft)
	t.paragrafo(r.x+24, r.y+56, 392, texto, fNormal, k.texto)
	by, dir := r.y+r.a-58, r.x+r.l-24
	if x.podeCancelar() {
		t.botao("sim", ret{dir - 150, by, 150, 38}, "Cancelar tudo", true, k.perigo, func() {
			x.cancelando, a.saindo = true, false
			registrar("cancelamento pedido")
			x.cancelar()
		})
		dir -= 160
	}
	t.botao("nao", ret{dir - 120, by, 120, 38}, "Continuar", false, 0, func() { a.saindo = false })
}

func (a *aplicativo) telaFim(t *tela) {
	k, x := t.tema, a.x
	larg := t.j.larg - 2*margem
	cx := margem
	c := ret{cx, 34, 44, 44}
	titulo, sub, cc := "", "", k.ok
	switch {
	case a.falha != "" && x.cancelando:
		titulo, sub, cc = "Cancelado", a.falha, k.neutro
	case a.falha != "":
		titulo, sub, cc = "Não foi concluído", a.falha, k.perigo
	case a.res.simulado:
		titulo = "Simulação concluída"
		sub = motor.Tam(a.res.total) + " para copiar. O clone pode ser feito e nada foi gravado."
	default:
		titulo = "Clone concluído"
		sub = motor.Tam(a.res.total) + " copiados em " + duracao(a.res.duracao) + "."
	}
	t.caixa(c, 22, cc)
	if a.falha != "" {
		t.linhas(k.sobre, 3.5, c.x+15, c.y+15, c.x+29, c.y+29)
		t.linhas(k.sobre, 3.5, c.x+29, c.y+15, c.x+15, c.y+29)
	} else {
		t.linhas(k.sobre, 3.5, c.x+13, c.y+23, c.x+19.5, c.y+29.5, c.x+31.5, c.y+15.5)
	}
	tx, tl := cx+62, larg-62
	t.texto(ret{tx, 26, tl, 34}, titulo, fTitulo, k.texto, dtLeft)
	y := 62 + t.paragrafo(tx, 62, tl, sub, fNormal, k.texto) + 22

	if a.falha != "" && !x.cancelando {
		y += t.paragrafo(tx, y-8, tl, "O disco de origem não foi alterado. Se o erro se repetir, abra o registro para ver os detalhes.", fNormal, k.suave)
	}
	if a.falha == "" {
		for _, s := range a.res.conferencias {
			t.linhas(k.ok, 2.2, tx+2, y+12, tx+6.5, y+16.5, tx+15, y+7)
			t.texto(ret{tx + 26, y, tl - 26, 24}, s, fNormal, k.texto, dtLeft)
			y += 28
		}
	}
	for _, s := range x.avisos {
		at := t.paragrafo(tx+14, y+2, tl-14, s, fNormal, k.texto)
		t.caixa(ret{tx, y + 2, 3, at}, 1.5, k.destino)
		y += at + 14
	}
	if a.falha == "" && !a.res.simulado {
		y += 14
		t.texto(ret{tx, y, tl, 26}, "Para usar o disco novo", fSecao, k.texto, dtLeft)
		y += 34
		passos := []string{
			"Desligue o PC e solte o cabo do " + x.op.origem.Modelo + " (o disco antigo).",
			"Ligue o PC. Se ele não iniciar sozinho, escolha o " + x.op.destino.Modelo + " no boot da BIOS.",
			"Guarde o disco antigo sem apagar nada até ter certeza de que está tudo certo.",
		}
		if a.res.usb {
			passos[0] += " Coloque o novo dentro do PC: o Windows não inicia por USB."
		}
		for i, s := range passos {
			t.texto(ret{tx, y, 24, 20}, fmt.Sprintf("%d.", i+1), fForte, k.origem, dtLeft)
			y += t.paragrafo(tx+26, y, tl-26, s, fNormal, k.texto) + 10
		}
		y += 8
		t.paragrafo(tx, y, tl, "Não deixe o disco novo \"Online\" no Gerenciamento de Disco deste Windows: isso muda a identificação dele e o clone não inicia mais.", fPequena, k.suave)
	}

	by := t.j.alt - 60
	if logArq != nil {
		t.botao("registro", ret{margem, by, 130, 38}, "Abrir registro", false, 0, abrirRegistro)
	}
	dir := margem + larg
	if a.falha == "" && !a.res.simulado {
		t.botao("fechar", ret{dir - 120, by, 120, 38}, "Fechar", true, k.origem, func() { u32("PostMessageW", t.j.hwnd, wmClose, 0, 0) })
		return
	}
	voltar := func() {
		a.passo, a.x = pEscolher, nil
		a.carregar()
	}
	if a.falha == "" {
		t.botao("clonar", ret{dir - 140, by, 140, 38}, "Clonar disco", true, k.origem, func() {
			a.passo, a.x, a.confirmando, a.digitado = pEscolher, nil, true, ""
		})
		dir -= 150
	}
	t.botao("voltar", ret{dir - 110, by, 110, 38}, "Voltar", false, 0, voltar)
}
