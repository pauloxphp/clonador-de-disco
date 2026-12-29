package motor

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"unicode/utf16"
)

const (
	atrLista      = 0x20
	atrInfoVolume = 0x70
	atrDados      = 0x80
)

type NTFS struct {
	Setor, Cluster int64
	TotalSetores   int64 // sem contar o setor de boot reserva, que vem logo depois
	Clusters       int64
	mftLCN, regMFT int64
}

var ErrNaoNTFS = errors.New("o volume não é NTFS")

// LerBoot devolve o começo do volume (4096 bytes atende setores de 512 e 4K).
func LerBoot(r io.ReaderAt) ([]byte, error) {
	b := BufferAlinhado(4096)
	_, err := r.ReadAt(b, 0)
	return b, err
}

func EhBitLocker(boot []byte) bool { return bytes.Equal(boot[3:11], []byte("-FVE-FS-")) }

func LerNTFS(r io.ReaderAt) (*NTFS, error) {
	b, err := LerBoot(r)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(b[3:11], []byte("NTFS    ")) || b[510] != 0x55 || b[511] != 0xAA {
		return nil, ErrNaoNTFS
	}
	le := binary.LittleEndian
	n := &NTFS{Setor: int64(le.Uint16(b[11:])), TotalSetores: int64(le.Uint64(b[0x28:])),
		mftLCN: int64(le.Uint64(b[0x30:]))}
	switch n.Setor {
	case 512, 1024, 2048, 4096:
	default:
		return nil, fmt.Errorf("NTFS com setor de %d bytes", n.Setor)
	}
	spc := int64(b[13])
	if spc > 128 { // valores altos guardam o expoente em negativo
		spc = 1 << (256 - spc)
	}
	n.Cluster = spc * n.Setor
	if n.Cluster < 512 || n.Cluster > 2*MiB || n.Cluster&(n.Cluster-1) != 0 || n.TotalSetores <= 0 {
		return nil, errors.New("setor de boot NTFS inválido")
	}
	n.Clusters = n.TotalSetores / spc
	if c := int8(b[0x40]); c < 0 {
		n.regMFT = 1 << uint(-c)
	} else {
		n.regMFT = int64(c) * n.Cluster
	}
	if n.regMFT < 512 || n.regMFT > MiB || n.mftLCN <= 0 || n.mftLCN >= n.Clusters {
		return nil, errors.New("setor de boot NTFS inválido")
	}
	return n, nil
}

// Tamanho ocupado pelo sistema de arquivos, incluindo o boot reserva.
func (n *NTFS) Tamanho() int64 { return (n.TotalSetores + 1) * n.Setor }

// trecho é um pedaço contíguo de um arquivo. LCN -1 é buraco (arquivo esparso).
type trecho struct{ vcn, lcn, n int64 }

// abrirRegistro confere o registro da MFT e desfaz a troca que o NTFS faz nos 2
// últimos bytes de cada bloco de 512.
func abrirRegistro(reg []byte) error {
	le := binary.LittleEndian
	if !bytes.Equal(reg[:4], []byte("FILE")) {
		return errors.New("registro da MFT inválido")
	}
	usa, qtd := int(le.Uint16(reg[4:])), int(le.Uint16(reg[6:]))
	if (qtd-1)*512 != len(reg) || usa < 40 || usa+qtd*2 > 510 {
		return errors.New("registro da MFT inválido")
	}
	for i := 1; i < qtd; i++ {
		f := reg[i*512-2:]
		if f[0] != reg[usa] || f[1] != reg[usa+1] {
			return errors.New("registro da MFT corrompido")
		}
		copy(f[:2], reg[usa+2*i:][:2])
	}
	return nil
}

// fecharRegistro refaz a troca, com um novo número de sequência.
func fecharRegistro(reg []byte) {
	le := binary.LittleEndian
	usa, qtd := int(le.Uint16(reg[4:])), int(le.Uint16(reg[6:]))
	seq := le.Uint16(reg[usa:]) + 1
	if seq == 0 || seq == 0xFFFF {
		seq = 1
	}
	le.PutUint16(reg[usa:], seq)
	for i := 1; i < qtd; i++ {
		copy(reg[usa+2*i:][:2], reg[i*512-2:][:2])
		le.PutUint16(reg[i*512-2:], seq)
	}
}

// atributo é um pedaço do registro da MFT; pos é onde começa.
type atributo struct {
	pos int
	b   []byte
}

func (a atributo) tipo() uint32       { return binary.LittleEndian.Uint32(a.b) }
func (a atributo) naoResidente() bool { return a.b[8] != 0 }
func (a atributo) u64(o int) int64    { return int64(binary.LittleEndian.Uint64(a.b[o:])) }
func (a atributo) posTrechos() int    { return int(binary.LittleEndian.Uint16(a.b[32:])) }

func (a atributo) nome() string {
	n, o := int(a.b[9]), int(binary.LittleEndian.Uint16(a.b[10:]))
	if n == 0 || o+2*n > len(a.b) {
		return ""
	}
	u := make([]uint16, n)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(a.b[o+2*i:])
	}
	return string(utf16.Decode(u))
}

// valor devolve o conteúdo de um atributo residente.
func (a atributo) valor() ([]byte, error) {
	n, o := int(binary.LittleEndian.Uint32(a.b[16:])), int(binary.LittleEndian.Uint16(a.b[20:]))
	if n < 0 || o+n > len(a.b) {
		return nil, errors.New("atributo residente inválido")
	}
	return a.b[o:][:n], nil
}

func atributos(reg []byte) ([]atributo, error) {
	le := binary.LittleEndian
	uso := int(le.Uint32(reg[24:]))
	if uso > len(reg) {
		return nil, errors.New("registro da MFT inválido")
	}
	var as []atributo
	for p := int(le.Uint16(reg[20:])); p+4 <= uso; {
		if le.Uint32(reg[p:]) == 0xFFFFFFFF {
			return as, nil
		}
		if p+24 > uso {
			break
		}
		tam := int(le.Uint32(reg[p+4:]))
		a := atributo{pos: p}
		if tam < 24 || tam&7 != 0 || p+tam > uso {
			break
		}
		a.b = reg[p:][:tam:tam]
		if a.naoResidente() && (tam < 64 || a.posTrechos() < 64 || a.posTrechos() >= tam) {
			break
		}
		as = append(as, a)
		p += tam
	}
	return nil, errors.New("atributo inválido na MFT")
}

// trechos decodifica a lista de trechos de um atributo não residente.
func (a atributo) trechos(clusters int64) ([]trecho, error) {
	var ts []trecho
	vcn, fim := a.u64(16), a.u64(24)+1
	runs := a.b[a.posTrechos():]
	var lcn int64
	for len(runs) > 0 && runs[0] != 0 {
		tl, to := int(runs[0]&15), int(runs[0]>>4)
		if tl == 0 || tl > 8 || to > 8 || len(runs) < 1+tl+to {
			return nil, errors.New("lista de trechos inválida")
		}
		t := trecho{vcn: vcn, lcn: -1}
		for i := 0; i < tl; i++ {
			t.n |= int64(runs[1+i]) << (8 * i)
		}
		if t.n <= 0 || t.n > 1<<48 {
			return nil, errors.New("lista de trechos inválida")
		}
		if to > 0 {
			var desl int64
			for i := 0; i < to; i++ {
				desl |= int64(runs[1+tl+i]) << (8 * i)
			}
			s := 64 - 8*to // o deslocamento tem sinal
			lcn += desl << s >> s
			t.lcn = lcn
			if lcn < 0 || t.n > clusters || lcn > clusters-t.n {
				return nil, errors.New("trecho fora do volume")
			}
		}
		runs = runs[1+tl+to:]
		vcn += t.n
		ts = append(ts, t)
	}
	if len(runs) == 0 || vcn != fim {
		return nil, errors.New("lista de trechos incompleta")
	}
	return ts, nil
}

// lerTrechos lê a faixa [off, off+len(b)) de um arquivo. Buracos viram zeros.
func (n *NTFS) lerTrechos(r io.ReaderAt, ts []trecho, b []byte, off int64) error {
	return n.percorrer(ts, off, int64(len(b)), func(disco, de, ate int64) error {
		if disco < 0 {
			clear(b[de:ate])
			return nil
		}
		_, err := r.ReadAt(b[de:ate], disco)
		return err
	})
}

func (n *NTFS) gravarTrechos(w io.WriterAt, ts []trecho, b []byte, off int64) error {
	return n.percorrer(ts, off, int64(len(b)), func(disco, de, ate int64) error {
		if disco < 0 {
			return errors.New("gravação em buraco de arquivo esparso")
		}
		_, err := w.WriteAt(b[de:ate], disco)
		return err
	})
}

func (n *NTFS) percorrer(ts []trecho, off, tam int64, f func(disco, de, ate int64) error) error {
	i := sort.Search(len(ts), func(i int) bool { return (ts[i].vcn+ts[i].n)*n.Cluster > off })
	for feito := int64(0); feito < tam; i++ {
		if i >= len(ts) || ts[i].vcn*n.Cluster > off+feito {
			return errors.New("faixa fora do arquivo")
		}
		dentro := off + feito - ts[i].vcn*n.Cluster
		q := min(ts[i].n*n.Cluster-dentro, tam-feito)
		disco := int64(-1)
		if ts[i].lcn >= 0 {
			disco = ts[i].lcn*n.Cluster + dentro
		}
		if err := f(disco, feito, feito+q); err != nil {
			return err
		}
		feito += q
	}
	return nil
}

// Bitmap lê o $Bitmap (registro 6 da MFT): 1 bit por cluster, 1 = em uso.
func (n *NTFS) Bitmap(r io.ReaderAt) ([]byte, error) {
	ini := n.mftLCN*n.Cluster + 6*n.regMFT
	base := paraBaixo(ini, 4096)
	buf := BufferAlinhado(int(paraCima(ini+n.regMFT, 4096) - base))
	if _, err := r.ReadAt(buf, base); err != nil {
		return nil, err
	}
	reg := buf[ini-base:][:n.regMFT]
	if err := abrirRegistro(reg); err != nil {
		return nil, err
	}
	as, err := atributos(reg)
	if err != nil {
		return nil, err
	}
	precisa := (n.Clusters + 7) / 8
	for _, a := range as {
		if a.tipo() != atrDados || a.nome() != "" {
			continue
		}
		if !a.naoResidente() { // volume minúsculo
			v, err := a.valor()
			if err != nil || int64(len(v)) < precisa {
				return nil, errors.New("$Bitmap incompleto")
			}
			return append([]byte(nil), v[:precisa]...), nil
		}
		if a.u64(48) < precisa || a.u64(16) != 0 {
			return nil, errors.New("$Bitmap incompleto")
		}
		ts, err := a.trechos(n.Clusters)
		if err != nil {
			return nil, err
		}
		out := BufferAlinhado(int(paraCima(precisa, n.Cluster)))
		if err := n.lerTrechos(r, ts, out, 0); err != nil {
			return nil, err
		}
		return out[:precisa], nil
	}
	return nil, errors.New("$Bitmap sem dados no registro principal")
}

// Extensoes converte o bitmap em trechos a copiar. Buracos livres menores que
// folga são copiados junto, porque sai mais rápido do que pular.
func (n *NTFS) Extensoes(bitmap []byte, folga int64) []Extensao {
	var ex []Extensao
	for c := int64(0); c < n.Clusters; {
		b := bitmap[c>>3]
		if c&7 == 0 && b == 0 {
			c += 8
			continue
		}
		if b>>(c&7)&1 == 0 {
			c++
			continue
		}
		ini := c
		for c < n.Clusters && bitmap[c>>3]>>(c&7)&1 == 1 {
			if c&7 == 0 && bitmap[c>>3] == 0xFF && c+8 <= n.Clusters {
				c += 8
			} else {
				c++
			}
		}
		e := Extensao{Inicio: ini * n.Cluster, Tamanho: (c - ini) * n.Cluster}
		if u := len(ex) - 1; u >= 0 && e.Inicio-(ex[u].Inicio+ex[u].Tamanho) <= folga {
			ex[u].Tamanho = e.Inicio + e.Tamanho - ex[u].Inicio
		} else {
			ex = append(ex, e)
		}
	}
	for i := range ex {
		ex[i].Destino = ex[i].Inicio
	}
	return ex
}

// CorrigirBoot atualiza o campo "setores ocultos" (posição da partição) e, no
// NTFS, regrava o setor de boot reserva que fica após o último cluster.
func CorrigirBoot(w interface {
	io.ReaderAt
	io.WriterAt
}, p Particao, setor int64) error {
	sec := io.NewSectionReader(w, p.Inicio, p.Tamanho)
	b, err := LerBoot(sec)
	if err != nil {
		return err
	}
	b = b[:setor]
	oc := uint32(p.Inicio / setor)
	if n, err := LerNTFS(sec); err == nil {
		binary.LittleEndian.PutUint32(b[0x1C:], oc)
		if n.Tamanho() > p.Tamanho {
			return errors.New("NTFS maior que a partição")
		}
		if n.Setor == setor {
			if _, err := w.WriteAt(b, p.Inicio+n.TotalSetores*n.Setor); err != nil {
				return err
			}
		}
		_, err = w.WriteAt(b, p.Inicio)
		return err
	} else if !errors.Is(err, ErrNaoNTFS) {
		return err
	}
	if bytes.Equal(b[0x52:0x57], []byte("FAT32")) {
		binary.LittleEndian.PutUint32(b[0x1C:], oc)
		if bk := int64(binary.LittleEndian.Uint16(b[0x32:])); bk > 0 && bk < 32 {
			if _, err := w.WriteAt(b, p.Inicio+bk*setor); err != nil {
				return err
			}
		}
		_, err = w.WriteAt(b, p.Inicio)
		return err
	}
	return nil
}
