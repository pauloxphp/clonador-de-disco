package motor

import (
	"bytes"
	"container/heap"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"sort"
)

// Encolhimento copia um NTFS para uma partição menor.
//
// A origem só é lida. O que está além do novo fim é gravado, no destino, em
// espaço livre, e a MFT do destino é corrigida para apontar para o lugar novo.
// Tudo é calculado antes de tocar no destino, então a falta de condições aparece
// enquanto ainda dá para desistir.
type Encolhimento struct {
	Extensoes []Extensao
	Usado     int64 // bytes em uso no destino
	Capacid   int64 // bytes que o NTFS de destino comporta
	Movidos   int   // listas de trechos que mudaram de lugar
	SemDono   int64 // bytes que o $Bitmap diz em uso, mas nenhum arquivo usa
	LogLimpo  bool  // a origem estava com o log do NTFS em dia

	n                NTFS // geometria do destino
	mft, mirr        []trecho
	logEm, bitmapEm  []trecho
	tamMirr, regsMFT int64
	mudancas         map[int64][]mudanca // por registro da MFT
	bitmap           []byte
}

// mudanca troca a lista de trechos do idx-ésimo atributo de um registro.
type mudanca struct {
	idx    int
	novos  []trecho
	tamArq int64 // se > 0, novo tamanho do arquivo ($Bitmap e $BadClus)
}

type segmento struct {
	reg    int64
	idx    int
	ts     []trecho
	novos  []trecho
	dados  int64 // clusters de verdade (sem buracos)
	tamArq int64
	copiar bool
}

var errChkdsk = errors.New("o NTFS da origem tem inconsistências; rode  chkdsk C: /f  na origem, reinicie e tente de novo")

func marcar(bm []byte, ini, n int64) (repetido bool) {
	for c := ini; c < ini+n; {
		if c&7 == 0 && c+8 <= ini+n {
			repetido = repetido || bm[c>>3] != 0
			bm[c>>3] = 0xFF
			c += 8
			continue
		}
		m := byte(1) << (c & 7)
		repetido = repetido || bm[c>>3]&m != 0
		bm[c>>3] |= m
		c++
	}
	return
}

func contar(bm []byte) (s int64) {
	for _, b := range bm {
		s += int64(bits.OnesCount8(b))
	}
	return
}

// varrer visita todos os registros em uso da MFT, já com a troca desfeita.
func (n *NTFS) varrer(r io.ReaderAt, mft []trecho, total int64, f func(num int64, reg []byte, as []atributo) error) error {
	buf := BufferAlinhado(tamBloco)
	for off := int64(0); off < total*n.regMFT; off += tamBloco {
		q := min(tamBloco, total*n.regMFT-off)
		if err := n.lerTrechos(r, mft, buf[:q], off); err != nil {
			return fmt.Errorf("lendo a MFT: %w", err)
		}
		for i := int64(0); i+n.regMFT <= q; i += n.regMFT {
			reg, num := buf[i:][:n.regMFT], (off+i)/n.regMFT
			if bytes.Equal(reg[:4], []byte{0, 0, 0, 0}) {
				continue
			}
			if !bytes.Equal(reg[:4], []byte("FILE")) {
				return fmt.Errorf("registro %d da MFT danificado: %w", num, errChkdsk)
			}
			if binary.LittleEndian.Uint16(reg[22:])&1 == 0 {
				continue // arquivo apagado
			}
			if err := abrirRegistro(reg); err != nil {
				return fmt.Errorf("registro %d: %v: %w", num, err, errChkdsk)
			}
			as, err := atributos(reg)
			if err != nil {
				return fmt.Errorf("registro %d: %v: %w", num, err, errChkdsk)
			}
			if err := f(num, reg, as); err != nil {
				return fmt.Errorf("registro %d: %w", num, err)
			}
		}
	}
	return nil
}

// localizarMFT devolve os trechos da MFT e quantos registros ela tem.
func (n *NTFS) localizarMFT(r io.ReaderAt) ([]trecho, int64, error) {
	ler := func(ts []trecho, num int64) ([]atributo, error) {
		ini := num * n.regMFT
		reg := BufferAlinhado(int(n.regMFT))
		if err := n.lerTrechos(r, ts, reg, ini); err != nil {
			return nil, err
		}
		if err := abrirRegistro(reg); err != nil {
			return nil, err
		}
		return atributos(reg)
	}
	inicio := []trecho{{0, n.mftLCN, paraCima(n.regMFT, n.Cluster) / n.Cluster}}
	as, err := ler(inicio, 0)
	if err != nil {
		return nil, 0, err
	}
	var ts []trecho
	var tam, aloc int64
	var lista []byte
	for _, a := range as {
		switch {
		case a.tipo() == atrDados && a.nome() == "" && a.naoResidente() && a.u64(16) == 0:
			if ts, err = a.trechos(n.Clusters); err != nil {
				return nil, 0, err
			}
			aloc, tam = a.u64(40), a.u64(56)
		case a.tipo() == atrLista && !a.naoResidente():
			if lista, err = a.valor(); err != nil {
				return nil, 0, err
			}
		case a.tipo() == atrLista:
			lt, err := a.trechos(n.Clusters)
			if err != nil {
				return nil, 0, err
			}
			if a.u64(48) > 16*MiB || a.u64(48) > a.u64(40) {
				return nil, 0, errors.New("lista de atributos da MFT inválida")
			}
			b := BufferAlinhado(int(a.u64(40)))
			if err := n.lerTrechos(r, lt, b, 0); err != nil {
				return nil, 0, err
			}
			lista = b[:a.u64(48)]
		}
	}
	if len(ts) == 0 {
		return nil, 0, errors.New("MFT sem dados")
	}
	// MFT muito fragmentada: o resto da lista fica em outros registros dela mesma.
	le := binary.LittleEndian
	for p := 0; p+26 <= len(lista); {
		e := lista[p:]
		q := int(le.Uint16(e[4:]))
		if q < 26 {
			return nil, 0, errors.New("lista de atributos da MFT inválida")
		}
		p += q
		num := int64(le.Uint64(e[16:]) & (1<<48 - 1))
		if le.Uint32(e) != atrDados || e[6] != 0 || num == 0 {
			continue
		}
		as, err := ler(ts, num)
		if err != nil {
			return nil, 0, err
		}
		achou := false
		for _, a := range as {
			if a.tipo() == atrDados && a.nome() == "" && a.naoResidente() && a.u64(16) == int64(le.Uint64(e[8:])) {
				mais, err := a.trechos(n.Clusters)
				if err != nil {
					return nil, 0, err
				}
				ts, achou = append(ts, mais...), true
			}
		}
		if !achou {
			return nil, 0, errors.New("pedaço da MFT não encontrado")
		}
	}
	var vcn int64
	for _, t := range ts {
		if t.vcn != vcn || t.lcn < 0 {
			return nil, 0, errors.New("MFT com pedaços faltando")
		}
		vcn += t.n
	}
	if vcn*n.Cluster != aloc || tam > aloc {
		return nil, 0, errors.New("MFT com pedaços faltando")
	}
	return ts, tam / n.regMFT, nil
}

// Encolher planeja a cópia do volume para uma partição de tamPart bytes.
func Encolher(r io.ReaderAt, tamPart int64) (*Encolhimento, error) {
	n, err := LerNTFS(r)
	if err != nil {
		return nil, err
	}
	velho, err := n.Bitmap(r)
	if err != nil {
		return nil, fmt.Errorf("%v: %w", err, errChkdsk)
	}
	mft, total, err := n.localizarMFT(r)
	if err != nil {
		return nil, fmt.Errorf("%v: %w", err, errChkdsk)
	}
	e := &Encolhimento{n: *n, mudancas: map[int64][]mudanca{}, regsMFT: total}
	e.n.TotalSetores = tamPart/n.Setor - 1 // o último setor é o boot reserva
	e.n.Clusters = e.n.TotalSetores / (n.Cluster / n.Setor)
	fim := e.n.Clusters
	if fim >= n.Clusters {
		return nil, errors.New("a partição de destino não é menor que o NTFS")
	}
	if fim < 1024 {
		return nil, errors.New("a partição de destino é pequena demais")
	}
	e.Capacid = fim * n.Cluster
	tamBitmap := (fim + 63) / 64 * 8

	dono := make([]byte, (n.Clusters+7)/8) // em uso na origem, segundo a MFT
	novo := make([]byte, (fim+7)/8)        // em uso no destino
	var mover []*segmento
	var segBitmap, segLog *segmento
	var mirr []trecho

	err = n.varrer(r, mft, total, func(num int64, reg []byte, as []atributo) error {
		base := int64(binary.LittleEndian.Uint64(reg[32:]) & (1<<48 - 1))
		for i, a := range as {
			if !a.naoResidente() {
				continue
			}
			if base == 6 || base == 8 {
				return errors.New("$Bitmap ou $BadClus fragmentado demais; não suportado")
			}
			ts, err := a.trechos(n.Clusters)
			if err != nil {
				return fmt.Errorf("%v: %w", err, errChkdsk)
			}
			s := &segmento{reg: num, idx: i, ts: ts, copiar: true}
			precisa := false
			for _, t := range ts {
				if t.lcn < 0 {
					continue
				}
				if marcar(dono, t.lcn, t.n) {
					return fmt.Errorf("dois arquivos usam o mesmo espaço: %w", errChkdsk)
				}
				s.dados += t.n
				precisa = precisa || t.lcn+t.n > fim
			}
			semNome := a.tipo() == atrDados && a.nome() == ""
			switch {
			case num == 6 && semNome:
				q := (tamBitmap + n.Cluster - 1) / n.Cluster
				s.ts, s.dados, s.copiar, s.tamArq = []trecho{{0, 0, q}}, q, false, tamBitmap
				segBitmap, precisa = s, true
			case num == 8 && a.tipo() == atrDados && a.nome() == "$Bad":
				// Defeitos anotados são do disco antigo; no novo a lista começa vazia.
				e.mudancas[8] = append(e.mudancas[8], mudanca{i, []trecho{{0, -1, fim}}, fim * n.Cluster})
				continue
			case num == 2 && semNome:
				s.copiar = false // o log cita posições antigas; no destino vai em branco
				e.LogLimpo = n.logLimpo(r, ts)
				segLog = s
			case num == 1 && semNome:
				mirr, e.tamMirr = ts, a.u64(48)
			}
			if precisa {
				mover = append(mover, s)
				continue
			}
			s.novos = ts
			for _, t := range ts {
				if t.lcn >= 0 {
					marcar(novo, t.lcn, t.n)
					if s.copiar {
						e.Extensoes = append(e.Extensoes, Extensao{t.lcn, t.n, t.lcn})
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if segBitmap == nil || segLog == nil || mirr == nil || len(e.mudancas[8]) != 1 {
		return nil, fmt.Errorf("arquivos internos do NTFS não encontrados: %w", errChkdsk)
	}

	for c := int64(0); c < n.Clusters; c++ {
		if c&7 == 0 && velho[c>>3]&^dono[c>>3] == 0 {
			c += 7
			continue
		}
		if velho[c>>3]&^dono[c>>3]>>(c&7)&1 == 1 {
			e.SemDono += n.Cluster
		}
	}
	if e.SemDono > 256*MiB {
		return nil, fmt.Errorf("%s em uso sem arquivo correspondente: %w", Tam(e.SemDono), errChkdsk)
	}

	if err := alocar(mover, novo, fim); err != nil {
		var f *FaltaEspacoErro
		if errors.As(err, &f) {
			f.Falta *= n.Cluster
		}
		return nil, err
	}
	for _, s := range mover {
		e.mudancas[s.reg] = append(e.mudancas[s.reg], mudanca{s.idx, s.novos, s.tamArq})
		if s.copiar {
			e.Extensoes = append(e.Extensoes, parear(s.ts, s.novos)...)
		}
	}
	e.Movidos = len(mover)
	e.Extensoes = juntar(e.Extensoes)
	if e.mft, err = mapear(mft, e.Extensoes); err != nil {
		return nil, err
	}
	if e.mirr, err = mapear(mirr, e.Extensoes); err != nil {
		return nil, err
	}
	if e.mft[0].n*n.Cluster < 16*n.regMFT { // o boot lê o começo da MFT sem consultar a lista
		return nil, errors.New("o destino não tem espaço contínuo para a MFT")
	}
	e.logEm, e.bitmapEm = segLog.novos, segBitmap.novos
	e.n.mftLCN = e.mft[0].lcn

	// Ensaia as mudanças agora, enquanto o destino ainda está intacto.
	if err := e.ensaiar(n, r, mft); err != nil {
		return nil, err
	}

	e.Usado = contar(novo) * n.Cluster
	e.bitmap = make([]byte, tamBitmap)
	copy(e.bitmap, novo)
	marcar(e.bitmap, fim, tamBitmap*8-fim) // além do fim conta como ocupado
	for i := range e.Extensoes {
		x := &e.Extensoes[i]
		x.Inicio, x.Tamanho, x.Destino = x.Inicio*n.Cluster, x.Tamanho*n.Cluster, x.Destino*n.Cluster
	}
	return e, nil
}

// pilhaLivres entrega sempre o maior espaço livre, para não fragmentar.
type pilhaLivres []trecho

func (h pilhaLivres) Len() int           { return len(h) }
func (h pilhaLivres) Less(i, j int) bool { return h[i].n > h[j].n }
func (h pilhaLivres) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *pilhaLivres) Push(x any)        { *h = append(*h, x.(trecho)) }
func (h *pilhaLivres) Pop() any {
	v := (*h)[len(*h)-1]
	*h = (*h)[:len(*h)-1]
	return v
}

// alocar dá lugar novo, contínuo sempre que possível, a cada segmento.
func alocar(mover []*segmento, uso []byte, fim int64) error {
	var h pilhaLivres
	var livre, precisa int64
	for c := int64(0); c < fim; {
		if uso[c>>3]>>(c&7)&1 == 1 {
			c++
			continue
		}
		ini := c
		for c < fim && uso[c>>3]>>(c&7)&1 == 0 {
			if c&7 == 0 && uso[c>>3] == 0 && c+8 <= fim {
				c += 8
			} else {
				c++
			}
		}
		h = append(h, trecho{0, ini, c - ini})
		livre += c - ini
	}
	heap.Init(&h)
	sort.SliceStable(mover, func(i, j int) bool { return mover[i].dados > mover[j].dados })
	for _, s := range mover {
		precisa += s.dados
	}
	if precisa > livre {
		return &FaltaEspacoErro{precisa - livre} // em clusters; quem chama converte
	}
	for _, s := range mover {
		var lugares []trecho
		for falta := s.dados; falta > 0; {
			l := &h[0]
			q := min(falta, l.n)
			lugares = append(lugares, trecho{0, l.lcn, q})
			marcar(uso, l.lcn, q)
			l.lcn, l.n, falta = l.lcn+q, l.n-q, falta-q
			if l.n == 0 {
				heap.Pop(&h)
			} else {
				heap.Fix(&h, 0)
			}
		}
		for _, t := range s.ts {
			if t.lcn < 0 {
				s.novos = append(s.novos, t)
				continue
			}
			for vcn, falta := t.vcn, t.n; falta > 0; {
				l := &lugares[0]
				q := min(falta, l.n)
				if u := len(s.novos) - 1; u >= 0 && s.novos[u].lcn >= 0 && s.novos[u].lcn+s.novos[u].n == l.lcn {
					s.novos[u].n += q
				} else {
					s.novos = append(s.novos, trecho{vcn, l.lcn, q})
				}
				l.lcn, l.n, vcn, falta = l.lcn+q, l.n-q, vcn+q, falta-q
				if l.n == 0 {
					lugares = lugares[1:]
				}
			}
		}
	}
	return nil
}

// parear liga cada pedaço antigo ao lugar novo (em clusters).
func parear(velhos, novos []trecho) (ex []Extensao) {
	for i, j := 0, 0; i < len(velhos) && j < len(novos); {
		v, o := velhos[i], novos[j]
		ini, fim := max(v.vcn, o.vcn), min(v.vcn+v.n, o.vcn+o.n)
		if ini < fim && v.lcn >= 0 && o.lcn >= 0 {
			ex = append(ex, Extensao{v.lcn + ini - v.vcn, fim - ini, o.lcn + ini - o.vcn})
		}
		if v.vcn+v.n <= fim {
			i++
		}
		if o.vcn+o.n <= fim {
			j++
		}
	}
	return
}

// juntar ordena pela origem (leitura sequencial no HD) e une vizinhos.
func juntar(ex []Extensao) []Extensao {
	sort.Slice(ex, func(i, j int) bool { return ex[i].Inicio < ex[j].Inicio })
	out := ex[:0]
	for _, x := range ex {
		if u := len(out) - 1; u >= 0 && out[u].Inicio+out[u].Tamanho == x.Inicio && out[u].Destino+out[u].Tamanho == x.Destino {
			out[u].Tamanho += x.Tamanho
		} else {
			out = append(out, x)
		}
	}
	return out
}

// mapear traduz trechos da origem para a posição no destino (em clusters).
func mapear(ts []trecho, ex []Extensao) (out []trecho, err error) {
	for _, t := range ts {
		for feito := int64(0); feito < t.n; {
			c := t.lcn + feito
			i := sort.Search(len(ex), func(i int) bool { return ex[i].Inicio+ex[i].Tamanho > c })
			if i == len(ex) || ex[i].Inicio > c {
				return nil, errors.New("trecho da MFT fora do plano")
			}
			q := min(t.n-feito, ex[i].Inicio+ex[i].Tamanho-c)
			lcn := ex[i].Destino + c - ex[i].Inicio
			if u := len(out) - 1; u >= 0 && out[u].lcn+out[u].n == lcn {
				out[u].n += q
			} else {
				out = append(out, trecho{t.vcn + feito, lcn, q})
			}
			feito += q
		}
	}
	return
}

// codificar monta a lista de trechos no formato do NTFS.
func codificar(ts []trecho) []byte {
	bytesDe := func(v int64) (n int) { // menor número de bytes que guarda v com sinal
		for n = 1; v < -1<<(8*n-1) || v >= 1<<(8*n-1); n++ {
		}
		return
	}
	var out []byte
	var ant int64
	for _, t := range ts {
		nl, no := bytesDe(t.n), 0
		desl := t.lcn - ant
		if t.lcn >= 0 {
			no, ant = bytesDe(desl), t.lcn
		}
		out = append(out, byte(no<<4|nl))
		for i := 0; i < nl; i++ {
			out = append(out, byte(t.n>>(8*i)))
		}
		for i := 0; i < no; i++ {
			out = append(out, byte(desl>>(8*i)))
		}
	}
	return append(out, 0)
}

// mudarRegistro troca as listas de trechos de um registro já aberto.
func mudarRegistro(reg []byte, ms []mudanca, cluster int64) error {
	le := binary.LittleEndian
	for _, crescem := range []bool{false, true} { // primeiro as que liberam espaço
		for _, m := range ms {
			as, err := atributos(reg)
			if err != nil {
				return err
			}
			if m.idx >= len(as) || !as[m.idx].naoResidente() {
				return errors.New("registro mudou durante a cópia")
			}
			a := as[m.idx]
			lista := codificar(m.novos)
			tam := int(paraCima(int64(a.posTrechos()+len(lista)), 8))
			dif := tam - len(a.b)
			if (dif > 0) != crescem {
				continue
			}
			uso := int(le.Uint32(reg[24:]))
			if uso+dif > len(reg) {
				return errors.New("arquivo fragmentado demais para mudar de lugar; desfragmente a origem (defrag C:) e tente de novo")
			}
			fimA := a.pos + len(a.b)
			copy(reg[fimA+dif:], reg[fimA:uso])
			if dif < 0 {
				clear(reg[uso+dif : uso])
			}
			le.PutUint32(reg[24:], uint32(uso+dif))
			b := reg[a.pos:][:tam]
			le.PutUint32(b[4:], uint32(tam))
			clear(b[a.posTrechos():])
			copy(b[a.posTrechos():], lista)
			if m.tamArq > 0 {
				u := m.novos[len(m.novos)-1]
				le.PutUint64(b[24:], uint64(u.vcn+u.n-1))
				le.PutUint64(b[40:], uint64((u.vcn+u.n)*cluster))
				le.PutUint64(b[48:], uint64(m.tamArq))
				if ini := le.Uint64(b[56:]); ini != 0 {
					le.PutUint64(b[56:], uint64(m.tamArq))
				}
			}
		}
	}
	return nil
}

// ensaiar aplica as mudanças em memória, só para saber se todas cabem.
func (e *Encolhimento) ensaiar(n *NTFS, r io.ReaderAt, mft []trecho) error {
	return e.percorrerMudancas(func(off int64, buf []byte) error {
		return n.lerTrechos(r, mft, buf, off)
	}, nil)
}

// percorrerMudancas passa pelos registros alterados, em blocos.
func (e *Encolhimento) percorrerMudancas(ler, gravar func(off int64, buf []byte) error) error {
	nums := []int64{3} // o $Volume recebe o aviso de "verificar no próximo boot"
	for k := range e.mudancas {
		if k != 3 {
			nums = append(nums, k)
		}
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	buf := BufferAlinhado(tamBloco)
	porBloco := tamBloco / e.n.regMFT
	for i := 0; i < len(nums); {
		b := nums[i] / porBloco
		q := buf[:min(tamBloco, (e.regsMFT-b*porBloco)*e.n.regMFT)]
		if err := ler(b*tamBloco, q); err != nil {
			return err
		}
		for ; i < len(nums) && nums[i]/porBloco == b; i++ {
			reg := q[nums[i]%porBloco*e.n.regMFT:][:e.n.regMFT]
			err := abrirRegistro(reg)
			if err == nil {
				err = mudarRegistro(reg, e.mudancas[nums[i]], e.n.Cluster)
			}
			if err == nil && nums[i] == 3 {
				err = marcarSujo(reg)
			}
			if err != nil {
				return fmt.Errorf("registro %d: %w", nums[i], err)
			}
			fecharRegistro(reg)
		}
		if gravar != nil {
			if err := gravar(b*tamBloco, q); err != nil {
				return err
			}
		}
	}
	return nil
}

func marcarSujo(reg []byte) error {
	as, err := atributos(reg)
	if err != nil {
		return err
	}
	for _, a := range as {
		if a.tipo() == atrInfoVolume && !a.naoResidente() {
			if v, err := a.valor(); err == nil && len(v) >= 12 {
				v[10] |= 1
				return nil
			}
		}
	}
	return errors.New("$Volume sem informações")
}

// logLimpo diz se o log do NTFS não tinha operações pendentes.
func (n *NTFS) logLimpo(r io.ReaderAt, ts []trecho) bool {
	b := BufferAlinhado(int(max(4096, n.Cluster)))
	if n.lerTrechos(r, ts, b, 0) != nil {
		return false
	}
	le := binary.LittleEndian
	o := int(le.Uint16(b[24:]))
	if bytes.Equal(b[:4], []byte{255, 255, 255, 255}) {
		return true
	}
	return bytes.Equal(b[:4], []byte("RSTR")) && o+16 <= 4096 &&
		(le.Uint16(b[o+12:]) == 0xFFFF || le.Uint16(b[o+14:])&2 != 0)
}

// guidVSS marca o cabeçalho das cópias de sombra, dentro da área de boot.
var guidVSS = []byte{0x6B, 0x87, 0x08, 0x38, 0x76, 0xC1, 0x48, 0x4E, 0xB7, 0xAE, 0x04, 0x04, 0x6E, 0x6C, 0xC7, 0x52}

// Ajustar grava no destino a MFT corrigida e os arquivos internos do tamanho
// novo e depois relê tudo para conferir.
func (e *Encolhimento) Ajustar(d Disco) error {
	n := &e.n
	if err := e.percorrerMudancas(
		func(off int64, b []byte) error { return n.lerTrechos(d, e.mft, b, off) },
		func(off int64, b []byte) error { return n.gravarTrechos(d, e.mft, b, off) }); err != nil {
		return err
	}
	esp := BufferAlinhado(int(e.tamMirr))
	if err := n.lerTrechos(d, e.mft, esp, 0); err != nil {
		return err
	}
	if err := n.gravarTrechos(d, e.mirr, esp, 0); err != nil {
		return err
	}
	bm := BufferAlinhado(int(paraCima(int64(len(e.bitmap)), n.Cluster)))
	copy(bm, e.bitmap)
	if err := n.gravarTrechos(d, e.bitmapEm, bm, 0); err != nil {
		return err
	}
	ff := BufferAlinhado(tamBloco)
	for i := range ff {
		ff[i] = 0xFF
	}
	for _, t := range e.logEm {
		for o := int64(0); o < t.n*n.Cluster; o += tamBloco {
			if _, err := d.WriteAt(ff[:min(tamBloco, t.n*n.Cluster-o)], t.lcn*n.Cluster+o); err != nil {
				return err
			}
		}
	}
	boot := BufferAlinhado(8192)
	if _, err := d.ReadAt(boot, 0); err != nil {
		return err
	}
	// Pontos de restauração guardam posições antigas: o clone começa sem eles.
	if bytes.Equal(boot[0x1E00:0x1E10], guidVSS) {
		clear(boot[0x1E00:0x2000])
	}
	le := binary.LittleEndian
	le.PutUint64(boot[0x28:], uint64(n.TotalSetores))
	le.PutUint64(boot[0x30:], uint64(n.mftLCN))
	le.PutUint64(boot[0x38:], uint64(e.mirr[0].lcn))
	if _, err := d.WriteAt(boot, 0); err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		return err
	}
	return e.conferir(d)
}

// conferir relê o NTFS do destino do zero, como se não soubesse do plano.
func (e *Encolhimento) conferir(d Disco) error {
	n, err := LerNTFS(d)
	if err != nil {
		return err
	}
	if n.Clusters != e.n.Clusters {
		return errors.New("conferência: tamanho do volume errado")
	}
	mft, total, err := n.localizarMFT(d)
	if err != nil {
		return fmt.Errorf("conferência: %w", err)
	}
	if total != e.regsMFT {
		return errors.New("conferência: MFT com tamanho errado")
	}
	uso := make([]byte, len(e.bitmap))
	err = n.varrer(d, mft, total, func(num int64, _ []byte, as []atributo) error {
		for _, a := range as {
			if !a.naoResidente() {
				continue
			}
			ts, err := a.trechos(n.Clusters)
			if err != nil {
				return err
			}
			for _, t := range ts {
				if t.lcn >= 0 && marcar(uso, t.lcn, t.n) {
					return errors.New("espaço usado por dois arquivos")
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("conferência: %v", err)
	}
	marcar(uso, n.Clusters, int64(len(uso))*8-n.Clusters)
	lido := BufferAlinhado(int(paraCima(int64(len(uso)), n.Cluster)))
	if err := n.lerTrechos(d, e.bitmapEm, lido, 0); err != nil {
		return err
	}
	if !bytes.Equal(lido[:len(uso)], uso) {
		return errors.New("conferência: mapa de espaço não confere com os arquivos")
	}
	return nil
}
