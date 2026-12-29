package motor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"unsafe"
)

const (
	tamBloco  = 1 << 20
	numBlocos = 16
	setorIO   = 4096
	// Mais que isso de trechos ilegíveis indica disco de origem morrendo.
	maxIlegiveis = 25600 // 100 MB
)

// BufferAlinhado devolve memória alinhada a 4096, exigência de acesso direto.
func BufferAlinhado(n int) []byte {
	b := make([]byte, n+4096)
	d := int(-uintptr(unsafe.Pointer(&b[0])) & 4095)
	return b[d : d+n : d+n]
}

// Extensao é um trecho em bytes a copiar, relativo ao início da partição.
// Destino só difere de Inicio quando o volume é encolhido.
type Extensao struct{ Inicio, Tamanho, Destino int64 }

// Inteira copia a partição toda.
func Inteira(tam int64) []Extensao { return []Extensao{{Tamanho: tam}} }

// Disco é o destino, endereçado do setor 0.
type Disco interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
}

type Fonte struct {
	Nome      string
	Indice    int // posição em Tabela.Particoes (igual na origem e no destino)
	Leitor    io.ReaderAt
	Extensoes []Extensao
	// Ajustar, opcional, roda depois da cópia e da verificação, sobre a partição
	// de destino (posição 0 = início dela).
	Ajustar func(Disco) error
	// Preparar roda antes da cópia desta partição; o retorno roda depois.
	Preparar func() func()
}

func (f *Fonte) Total() (s int64) {
	for _, e := range f.Extensoes {
		s += e.Tamanho
	}
	return
}

// Etapa diz em que parte do trabalho a clonagem está.
type Etapa int

const (
	EtapaCopiar Etapa = iota
	EtapaVerificar
	EtapaOrganizar // a partir daqui não dá mais para cancelar
	EtapaMontado
	EtapaFinalizar
)

type Trabalho struct {
	Origem, Destino *Tabela
	DiscoOrigem     io.ReaderAt
	Fontes          []*Fonte
	Alvo            Disco
	Verificar       bool
	// ErroDeMidia diz se um erro de leitura é setor defeituoso (dá para seguir).
	ErroDeMidia func(error) bool
	// ConferirFontes roda após a cópia, para garantir que o instantâneo não caiu.
	ConferirFontes func() error
	// Montado é opcional: recebe o disco já com a tabela provisória gravada, para
	// o Windows ampliar ou conferir o volume. Se falhar, o clone segue válido.
	Montado   func(prov *Tabela) error
	Progresso func(fase string, feito, total int64)
	Etapa     func(Etapa)
	Registrar func(string)
}

type Resultado struct {
	Copiados    int64
	Ilegiveis   int64 // bytes trocados por zeros
	ErroMontado error
}

// bloco é uma leitura contínua da origem, gravada em um ou mais pedaços.
type bloco struct {
	buf     []byte
	pedacos []pedaco
}

type pedaco struct {
	de, n int
	off   int64 // posição no destino
}

// leitura junta trechos vizinhos numa leitura só, para poupar o HD.
type leitura struct {
	ini, tam int64
	pedacos  []pedaco
}

// planejarLeituras agrupa os trechos (em ordem de origem) em leituras de até
// tamBloco, lendo por cima de vãos pequenos sem gravá-los.
func planejarLeituras(ex []Extensao, base int64, usar func(leitura) error) error {
	var l leitura
	for _, e := range ex {
		for feito := int64(0); feito < e.Tamanho; {
			ini := e.Inicio + feito
			if len(l.pedacos) > 0 && (ini < l.ini+l.tam || ini-(l.ini+l.tam) > 256<<10 || ini-l.ini >= tamBloco) {
				if err := usar(l); err != nil {
					return err
				}
				l = leitura{}
			}
			if len(l.pedacos) == 0 {
				l.ini = ini
			}
			n := min(e.Tamanho-feito, l.ini+tamBloco-ini)
			l.pedacos = append(l.pedacos, pedaco{int(ini - l.ini), int(n), base + e.Destino + feito})
			l.tam = ini + n - l.ini
			feito += n
		}
	}
	if len(l.pedacos) > 0 {
		return usar(l)
	}
	return nil
}

type marca struct {
	off  int64
	n    int
	hash [32]byte
}

// Executar faz a clonagem inteira. A tabela de partições definitiva é a última
// coisa gravada: se algo falhar antes, o destino fica vazio e não "meio clonado".
func (t *Trabalho) Executar(ctx context.Context) (*Resultado, error) {
	if t.Registrar == nil {
		t.Registrar = func(string) {}
	}
	if t.Progresso == nil {
		t.Progresso = func(string, int64, int64) {}
	}
	if t.Etapa == nil {
		t.Etapa = func(Etapa) {}
	}
	var total int64
	for _, f := range t.Fontes {
		p := t.Destino.Particoes[f.Indice]
		for _, e := range f.Extensoes {
			if e.Inicio < 0 || e.Destino < 0 || e.Tamanho <= 0 || e.Destino+e.Tamanho > p.Tamanho {
				return nil, fmt.Errorf("%s: conteúdo não cabe na partição de destino", f.Nome)
			}
		}
		total += f.Total()
	}
	if err := t.Destino.Validar(); err != nil {
		return nil, err
	}

	t.Registrar("apagando a tabela de partições do destino")
	if err := ApagarTabela(t.Alvo, t.Destino.TamanhoDisco, t.Destino.Setor); err != nil {
		return nil, err
	}

	t.Etapa(EtapaCopiar)
	res := &Resultado{}
	var marcas []marca
	for _, f := range t.Fontes {
		t.Registrar(fmt.Sprintf("copiando %s: %s em %d trechos", f.Nome, Tam(f.Total()), len(f.Extensoes)))
		if err := t.copiarFonte(ctx, f, res, total, &marcas); err != nil {
			return res, fmt.Errorf("copiando %s: %w", f.Nome, err)
		}
	}
	if err := t.copiarVaoMBR(); err != nil {
		return res, err
	}
	if err := t.Alvo.Sync(); err != nil {
		return res, fmt.Errorf("descarregando o cache do destino: %w", err)
	}
	if t.ConferirFontes != nil {
		if err := t.ConferirFontes(); err != nil {
			return res, err
		}
	}
	if t.Verificar {
		t.Etapa(EtapaVerificar)
		t.Registrar("verificando a cópia")
		if err := t.verificar(ctx, marcas, total); err != nil {
			return res, err
		}
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	t.Etapa(EtapaOrganizar)
	for _, f := range t.Fontes {
		if f.Ajustar != nil {
			p := t.Destino.Particoes[f.Indice]
			t.Registrar("reorganizando o NTFS de " + f.Nome)
			if err := f.Ajustar(&secao{t.Alvo, p.Inicio, p.Tamanho}); err != nil {
				return res, fmt.Errorf("reorganizando %s: %w", f.Nome, err)
			}
		}
		if err := CorrigirBoot(t.Alvo, t.Destino.Particoes[f.Indice], t.Destino.Setor); err != nil {
			return res, fmt.Errorf("ajustando o setor de boot de %s: %w", f.Nome, err)
		}
	}
	if t.Montado != nil {
		t.Etapa(EtapaMontado)
		prov := t.Destino.ComIDsTemporarios()
		if err := prov.Escrever(t.Alvo); err != nil {
			return res, err
		}
		res.ErroMontado = t.Montado(prov)
	}
	t.Etapa(EtapaFinalizar)
	t.Registrar("gravando a tabela de partições definitiva")
	if err := t.Destino.Escrever(t.Alvo); err != nil {
		return res, err
	}
	if err := t.Alvo.Sync(); err != nil {
		return res, err
	}
	lida, err := LerTabela(t.Alvo, t.Destino.TamanhoDisco, t.Destino.Setor)
	if err != nil {
		return res, fmt.Errorf("conferindo a tabela gravada: %w", err)
	}
	if len(lida.Particoes) != len(t.Destino.Particoes) {
		return res, errors.New("a tabela gravada não confere")
	}
	for i := range lida.Particoes {
		if lida.Particoes[i] != t.Destino.Particoes[i] {
			return res, errors.New("a tabela gravada não confere")
		}
	}
	return res, nil
}

// ApagarTabela zera o primeiro e o último MiB do disco.
func ApagarTabela(w io.WriterAt, tamanho, setor int64) error {
	z := BufferAlinhado(int(MiB))
	for _, off := range []int64{0, tamanho/setor*setor - MiB} {
		if _, err := w.WriteAt(z, off); err != nil {
			return fmt.Errorf("apagando a tabela do destino: %w", err)
		}
	}
	return nil
}

func (t *Trabalho) copiarFonte(ctx context.Context, f *Fonte, res *Resultado, total int64, marcas *[]marca) error {
	if f.Preparar != nil {
		if fim := f.Preparar(); fim != nil {
			defer fim()
		}
	}
	base := t.Destino.Particoes[f.Indice].Inicio
	livres := make(chan []byte, numBlocos)
	for i := 0; i < numBlocos; i++ {
		livres <- BufferAlinhado(tamBloco)
	}
	cheios := make(chan bloco, numBlocos)
	erroLeitura := make(chan error, 1)
	ctx, cancelar := context.WithCancel(ctx)
	defer cancelar()

	go func() {
		defer close(cheios)
		erroLeitura <- func() error {
			return planejarLeituras(f.Extensoes, base, func(l leitura) error {
				var buf []byte
				select {
				case buf = <-livres:
				case <-ctx.Done():
					return ctx.Err()
				}
				if err := t.ler(f, buf[:l.tam], l.ini, res); err != nil {
					return err
				}
				select {
				case cheios <- bloco{buf, l.pedacos}:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}()
	}()

	var erroEscrita error
	for b := range cheios {
		if erroEscrita != nil {
			continue
		}
		for _, p := range b.pedacos {
			dados := b.buf[p.de:][:p.n]
			if _, err := t.Alvo.WriteAt(dados, p.off); err != nil {
				erroEscrita = fmt.Errorf("gravando no destino (posição %d): %w", p.off, err)
				cancelar()
				break
			}
			if t.Verificar {
				*marcas = append(*marcas, marca{p.off, p.n, sha256.Sum256(dados)})
			}
			res.Copiados += int64(p.n)
		}
		t.Progresso("Copiando", res.Copiados, total)
		livres <- b.buf
	}
	err := <-erroLeitura
	if erroEscrita != nil {
		return erroEscrita
	}
	return err
}

// ler lê um bloco; se houver setor defeituoso, salva o que der em pedaços de
// 4 KB e preenche o resto com zeros.
func (t *Trabalho) ler(f *Fonte, buf []byte, off int64, res *Resultado) error {
	_, err := f.Leitor.ReadAt(buf, off)
	if err == nil {
		return nil
	}
	if t.ErroDeMidia == nil || !t.ErroDeMidia(err) {
		return fmt.Errorf("lendo a origem (posição %d): %w", off, err)
	}
	for i := 0; i < len(buf); i += setorIO {
		fim := i + setorIO
		if fim > len(buf) {
			fim = len(buf)
		}
		p := buf[i:fim]
		if _, err := f.Leitor.ReadAt(p, off+int64(i)); err != nil {
			if !t.ErroDeMidia(err) {
				return fmt.Errorf("lendo a origem (posição %d): %w", off+int64(i), err)
			}
			for j := range p {
				p[j] = 0
			}
			res.Ilegiveis += int64(len(p))
			t.Registrar(fmt.Sprintf("setor ilegível em %s, posição %d", f.Nome, off+int64(i)))
			if res.Ilegiveis/setorIO > maxIlegiveis {
				return errors.New("setores defeituosos demais na origem; o disco está falhando")
			}
		}
	}
	return nil
}

func (t *Trabalho) verificar(ctx context.Context, marcas []marca, total int64) error {
	buf := BufferAlinhado(tamBloco)
	var feito int64
	for _, m := range marcas {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := t.Alvo.ReadAt(buf[:m.n], m.off); err != nil {
			return fmt.Errorf("relendo o destino (posição %d): %w", m.off, err)
		}
		if sha256.Sum256(buf[:m.n]) != m.hash {
			return fmt.Errorf("verificação falhou na posição %d: o destino não guardou o que foi gravado (disco ou cabo com defeito)", m.off)
		}
		feito += int64(m.n)
		t.Progresso("Verificando", feito, total)
	}
	return nil
}

// copiarVaoMBR copia o espaço entre o MBR e a primeira partição, onde alguns
// carregadores de boot antigos guardam código.
func (t *Trabalho) copiarVaoMBR() error {
	if t.Origem.Estilo != MBR || t.DiscoOrigem == nil {
		return nil
	}
	fim := t.Destino.Particoes[0].Inicio
	if fim > MiB {
		fim = MiB
	}
	n := fim - t.Origem.Setor
	if n <= 0 {
		return nil
	}
	b := BufferAlinhado(int(n))
	if _, err := t.DiscoOrigem.ReadAt(b, t.Origem.Setor); err != nil {
		return fmt.Errorf("lendo a área de boot: %w", err)
	}
	_, err := t.Alvo.WriteAt(b, t.Origem.Setor)
	return err
}

// PrepararNTFS calcula o que copiar de um volume NTFS. usoExtra é um segundo
// bitmap opcional; o que estiver em uso em qualquer um dos dois é copiado.
func PrepararNTFS(r io.ReaderAt, usoExtra []byte) (*NTFS, []Extensao, error) {
	n, err := LerNTFS(r)
	if err != nil {
		return nil, nil, err
	}
	bm, err := n.Bitmap(r)
	switch {
	case err != nil && int64(len(usoExtra)) >= (n.Clusters+7)/8:
		bm = append([]byte(nil), usoExtra...)
	case err != nil:
		// Sem bitmap confiável, copia tudo: mais lento, mas correto.
		return n, Inteira(n.Clusters * n.Cluster), nil
	default:
		for i := range bm {
			if i < len(usoExtra) {
				bm[i] |= usoExtra[i]
			}
		}
	}
	bm[0] |= 1 // o setor de boot sempre vai
	return n, n.Extensoes(bm, 256<<10), nil
}

// secao é uma partição do destino vista como um disco próprio.
type secao struct {
	d        Disco
	ini, tam int64
}

func (s *secao) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(b)) > s.tam {
		return 0, io.ErrUnexpectedEOF
	}
	return s.d.ReadAt(b, s.ini+off)
}

func (s *secao) WriteAt(b []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(b)) > s.tam {
		return 0, errors.New("gravação fora da partição")
	}
	return s.d.WriteAt(b, s.ini+off)
}

func (s *secao) Sync() error { return s.d.Sync() }
