package motor

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	mrand "math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func roda(t *testing.T, nome string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath(nome); err != nil {
		t.Skipf("%s não instalado", nome)
	}
	out, err := exec.Command(nome, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", nome, args, err, out)
	}
	return string(out)
}

func arquivo(t *testing.T, nome string, tam int64) *os.File {
	t.Helper()
	f, err := os.OpenFile(nome, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(tam); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// extrai uma partição para um arquivo, para examinar com as ferramentas NTFS.
func extrai(t *testing.T, disco *os.File, p Particao, nome string) {
	t.Helper()
	o := arquivo(t, nome, p.Tamanho)
	if _, err := io.Copy(io.NewOffsetWriter(o, 0), io.NewSectionReader(disco, p.Inicio, p.Tamanho)); err != nil {
		t.Fatal(err)
	}
}

func insere(t *testing.T, disco *os.File, p Particao, nome string) {
	t.Helper()
	b, err := os.ReadFile(nome)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(b)) > p.Tamanho {
		t.Fatalf("%s maior que a partição", nome)
	}
	if _, err := disco.WriteAt(b, p.Inicio); err != nil {
		t.Fatal(err)
	}
}

type cenario struct {
	dir      string
	disco    *os.File
	tab      *Tabela
	win      int
	arquivos map[string][]byte
}

// montar cria um disco parecido com o de um PC real. O NTFS é usado de verdade:
// arquivos gravados e apagados para fragmentar.
func montar(t *testing.T, estilo Estilo, tam, tamWin int64) *cenario {
	return montarCom(t, estilo, tam, tamWin, (*cenario).encher)
}

func montarCom(t *testing.T, estilo Estilo, tam, tamWin int64, encher func(*cenario, *testing.T, string), mk ...string) *cenario {
	t.Helper()
	dir := t.TempDir()
	nome := filepath.Join(dir, "origem.img")
	d := arquivo(t, nome, tam)
	mb := func(v int64) string { return fmt.Sprintf("%dM", v/MiB) }
	win := 0
	if estilo == GPT {
		roda(t, "sgdisk", "-n1:1M:+100M", "-t1:EF00", "-c1:EFI", "-n2:0:+16M", "-t2:0C01",
			"-n3:0:+"+mb(tamWin), "-t3:0700", "-c3:Basic data partition",
			"-n4:0:+300M", "-t4:2700", "-A4:set:0", "-A4:set:63", nome)
		win = 2
	} else {
		cmd := exec.Command("sfdisk", nome)
		cmd.Stdin = strings.NewReader(fmt.Sprintf("label: dos\nlabel-id: 0x1234abcd\n2048,50M,7,*\n,%s,7\n,300M,27\n", mb(tamWin)))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		win = 1
	}
	tab, err := LerTabela(d, tam, 512)
	if err != nil {
		t.Fatal(err)
	}
	c := &cenario{dir: dir, disco: d, tab: tab, win: win, arquivos: map[string][]byte{}}
	for i, p := range tab.Particoes {
		pn := filepath.Join(dir, "p.img")
		arquivo(t, pn, p.Tamanho)
		ocultos := fmt.Sprint(p.Inicio / 512)
		switch {
		case p.Tipo.String() == TipoMSR:
			continue
		case p.Tipo.String() == TipoEFI:
			roda(t, "mkfs.fat", "-F32", "-h", ocultos, pn)
			boot := filepath.Join(dir, "bootmgfw.efi")
			os.WriteFile(boot, bytes.Repeat([]byte("BOOT"), 9999), 0o600)
			roda(t, "mcopy", "-i", pn, boot, "::BOOTMGFW.EFI")
		default:
			args := []string{"-F", "-Q", "-s", "512", "-p", ocultos, "-H", "255", "-S", "63"}
			if i == win {
				args = append(args, mk...)
			}
			roda(t, "mkntfs", append(args, pn)...)
			if i == win {
				encher(c, t, pn)
			}
		}
		insere(t, d, p, pn)
	}
	return c
}

func (c *cenario) encher(t *testing.T, img string) {
	mnt := filepath.Join(c.dir, "mnt")
	os.Mkdir(mnt, 0o700)
	roda(t, "ntfs-3g", img, mnt)
	defer roda(t, "umount", mnt)
	r := mrand.New(mrand.NewSource(1))
	for i := 0; i < 400; i++ {
		b := make([]byte, r.Intn(700<<10)+1)
		rand.Read(b)
		n := fmt.Sprintf("arq%03d.bin", i)
		if err := os.WriteFile(filepath.Join(mnt, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
		c.arquivos[n] = b
	}
	for i := 0; i < 400; i += 3 {
		n := fmt.Sprintf("arq%03d.bin", i)
		os.Remove(filepath.Join(mnt, n))
		delete(c.arquivos, n)
	}
	b := make([]byte, 40<<20) // ocupa os buracos: fica fragmentado
	rand.Read(b)
	if err := os.WriteFile(filepath.Join(mnt, "grande.bin"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	c.arquivos["grande.bin"] = b
}

func (c *cenario) fontes(t *testing.T) []*Fonte {
	var fs []*Fonte
	for i, p := range c.tab.Particoes {
		if p.Tipo.String() == TipoMSR {
			continue
		}
		s := io.NewSectionReader(c.disco, p.Inicio, p.Tamanho)
		f := &Fonte{Nome: fmt.Sprintf("partição %d", i+1), Indice: i, Leitor: s}
		_, ex, err := PrepararNTFS(s, nil)
		if errors.Is(err, ErrNaoNTFS) {
			ex, err = Inteira(p.Tamanho), nil
		}
		if err != nil {
			t.Fatal(err)
		}
		f.Extensoes = ex
		fs = append(fs, f)
	}
	return fs
}

func (c *cenario) conferir(t *testing.T, dst *os.File, plano *Tabela) {
	t.Helper()
	if plano.Estilo == GPT {
		if o := roda(t, "sgdisk", "-v", dst.Name()); !strings.Contains(o, "No problems found") {
			t.Fatalf("sgdisk: %s", o)
		}
	} else {
		roda(t, "sfdisk", "--verify", dst.Name())
	}
	for i, p := range plano.Particoes {
		if p.Tipo.String() == TipoMSR {
			continue
		}
		pn := filepath.Join(c.dir, "d.img")
		extrai(t, dst, p, pn)
		boot, _ := os.ReadFile(pn)
		if got := int64(boot[0x1C]) | int64(boot[0x1D])<<8 | int64(boot[0x1E])<<16 | int64(boot[0x1F])<<24; got != p.Inicio/512 {
			t.Fatalf("partição %d: setores ocultos %d, esperado %d", i+1, got, p.Inicio/512)
		}
		if p.Tipo.String() == TipoEFI {
			roda(t, "fsck.fat", "-n", pn)
			continue
		}
		n, err := LerNTFS(bytes.NewReader(boot))
		if err != nil {
			t.Fatal(err)
		}
		// Partição ampliada: quem estende o NTFS é o Windows; aqui vale o tamanho atual.
		if err := os.Truncate(pn, n.Tamanho()); err != nil {
			t.Fatal(err)
		}
		res := boot[n.TotalSetores*512:][:512]
		if !bytes.Equal(res, boot[:512]) {
			t.Fatalf("partição %d: boot reserva diferente", i+1)
		}
		roda(t, "ntfsfix", "-n", pn)
		// A checagem do ntfsresize compara o $Bitmap com todos os arquivos.
		roda(t, "ntfsresize", "-i", "-f", pn)
		if i != c.win {
			continue
		}
		mnt := filepath.Join(c.dir, "mnt")
		roda(t, "ntfs-3g", "-o", "ro", pn, mnt)
		ents, _ := os.ReadDir(mnt)
		if len(ents) != len(c.arquivos) {
			t.Errorf("%d arquivos no clone, esperado %d", len(ents), len(c.arquivos))
		}
		for nome, b := range c.arquivos {
			if g, err := os.ReadFile(filepath.Join(mnt, nome)); err != nil || !bytes.Equal(g, b) {
				t.Errorf("%s diferente no clone (%v)", nome, err)
			}
		}
		roda(t, "umount", mnt)
	}
}

// sujo cria o destino cheio de lixo, para provar que nada depende de zeros.
func sujo(t *testing.T, nome string, tam int64) *os.File {
	f := arquivo(t, nome, tam)
	b := bytes.Repeat([]byte{0xA5, 0x5A, 0xFF, 0x01}, 1<<18)
	for o := int64(0); o < tam; o += int64(len(b)) {
		n := tam - o
		if n > int64(len(b)) {
			n = int64(len(b))
		}
		f.WriteAt(b[:n], o)
	}
	return f
}

func TestClonar(t *testing.T) {
	const win = 600 * MiB
	casos := []struct {
		nome         string
		estilo       Estilo
		origem, dest int64
		ampliar      bool
	}{
		{"gpt igual", GPT, 1100 * MiB, 1100 * MiB, true},
		{"gpt maior ampliando", GPT, 1100 * MiB, 2600*MiB + 512*7, true},
		{"gpt maior sem ampliar", GPT, 1100 * MiB, 2600 * MiB, false},
		{"gpt menor", GPT, 2200 * MiB, 1050 * MiB, true},
		{"mbr igual", MBR, 1100 * MiB, 1100 * MiB, true},
		{"mbr maior ampliando", MBR, 1100 * MiB, 2600 * MiB, true},
	}
	for _, k := range casos {
		t.Run(k.nome, func(t *testing.T) {
			t.Parallel()
			c := montar(t, k.estilo, k.origem, win)
			plano, err := Planejar(c.tab, k.dest, 512, c.win, k.ampliar, false)
			if err != nil {
				t.Fatal(err)
			}
			cresceu := plano.Particoes[c.win].Tamanho > c.tab.Particoes[c.win].Tamanho
			if quer := k.ampliar && k.dest > k.origem+GiB; cresceu != quer {
				t.Fatalf("cresceu=%v, esperado %v", cresceu, quer)
			}
			for i := 0; i <= c.win; i++ {
				if plano.Particoes[i].Inicio != c.tab.Particoes[i].Inicio {
					t.Fatal("mudou o início de uma partição necessária ao boot")
				}
			}
			dst := sujo(t, filepath.Join(c.dir, "destino.img"), k.dest)
			tr := &Trabalho{Origem: c.tab, Destino: plano, DiscoOrigem: c.disco,
				Fontes: c.fontes(t), Alvo: dst, Verificar: true}
			if cresceu {
				tr.Montado = func(prov *Tabela) error {
					l, err := LerTabela(dst, k.dest, 512)
					if err != nil {
						return err
					}
					if l.IDDisco == c.tab.IDDisco && l.Assinatura == c.tab.Assinatura {
						t.Error("tabela provisória com identidade repetida")
					}
					return errors.New("simulado")
				}
			}
			res, err := tr.Executar(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if cresceu && res.ErroMontado == nil {
				t.Error("falha ao ampliar deveria aparecer no resultado")
			}
			t.Logf("copiado %s de um disco de %s", Tam(res.Copiados), Tam(k.origem))
			lida, err := LerTabela(dst, k.dest, 512)
			if err != nil {
				t.Fatal(err)
			}
			if lida.IDDisco != c.tab.IDDisco || lida.Assinatura != c.tab.Assinatura || lida.CodigoBoot != c.tab.CodigoBoot {
				t.Error("identidade do disco não foi preservada")
			}
			c.conferir(t, dst, plano)
		})
	}
}

func TestPequenoDemais(t *testing.T) {
	t.Parallel()
	c := montar(t, GPT, 1100*MiB, 600*MiB)
	_, err := Planejar(c.tab, 900*MiB, 512, c.win, true, false)
	var f *FaltaEspacoErro
	if !errors.As(err, &f) {
		t.Fatalf("esperava falta de espaço, veio %v", err)
	}
	if _, err := Planejar(c.tab, 900*MiB+f.Falta, 512, c.win, true, false); err != nil {
		t.Fatalf("com o espaço pedido deveria caber: %v", err)
	}
	if _, err := Planejar(c.tab, 4*GiB, 4096, c.win, true, false); err == nil {
		t.Fatal("aceitou setor diferente")
	}
}

var errMidia = errors.New("setor defeituoso")

// comDefeito falha ao ler as faixas marcadas.
type comDefeito struct {
	io.ReaderAt
	ini, fim int64
	erro     error
}

func (d comDefeito) ReadAt(b []byte, off int64) (int, error) {
	if off < d.fim && off+int64(len(b)) > d.ini {
		return 0, d.erro
	}
	return d.ReaderAt.ReadAt(b, off)
}

func TestFalhas(t *testing.T) {
	t.Parallel()
	c := montar(t, GPT, 1100*MiB, 600*MiB)
	plano, err := Planejar(c.tab, 1100*MiB, 512, c.win, true, false)
	if err != nil {
		t.Fatal(err)
	}
	novo := func(t *testing.T) (*Trabalho, *os.File) {
		dst := sujo(t, filepath.Join(t.TempDir(), "d.img"), 1100*MiB)
		return &Trabalho{Origem: c.tab, Destino: plano, DiscoOrigem: c.disco, Fontes: c.fontes(t), Alvo: dst,
			Verificar: true, ErroDeMidia: func(e error) bool { return errors.Is(e, errMidia) }}, dst
	}
	vazio := func(t *testing.T, dst *os.File) {
		t.Helper()
		if _, err := LerTabela(dst, 1100*MiB, 512); !errors.Is(err, ErrSemTabela) {
			t.Fatalf("destino incompleto parece válido: %v", err)
		}
	}
	defeito := func(tr *Trabalho, erro error) {
		for _, f := range tr.Fontes {
			if f.Indice == c.win {
				e := f.Extensoes[len(f.Extensoes)/2]
				ini := paraBaixo(e.Inicio, 4096)
				f.Leitor = comDefeito{f.Leitor, ini, ini + 8192, erro}
			}
		}
	}
	t.Run("setor defeituoso", func(t *testing.T) {
		tr, dst := novo(t)
		defeito(tr, errMidia)
		res, err := tr.Executar(context.Background())
		if err != nil || res.Ilegiveis != 8192 {
			t.Fatalf("ilegíveis=%d err=%v", res.Ilegiveis, err)
		}
		if _, err := LerTabela(dst, 1100*MiB, 512); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("origem sumiu", func(t *testing.T) {
		tr, dst := novo(t)
		defeito(tr, errors.New("dispositivo desconectado"))
		if _, err := tr.Executar(context.Background()); err == nil {
			t.Fatal("deveria falhar")
		}
		vazio(t, dst)
	})
	t.Run("instantâneo caiu", func(t *testing.T) {
		tr, dst := novo(t)
		tr.ConferirFontes = func() error { return errors.New("caiu") }
		if _, err := tr.Executar(context.Background()); err == nil {
			t.Fatal("deveria falhar")
		}
		vazio(t, dst)
	})
	t.Run("cancelado", func(t *testing.T) {
		tr, dst := novo(t)
		ctx, cancel := context.WithCancel(context.Background())
		tr.Progresso = func(_ string, f, tot int64) {
			if f > tot/2 {
				cancel()
			}
		}
		if _, err := tr.Executar(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
		vazio(t, dst)
	})
	t.Run("destino corrompe", func(t *testing.T) {
		tr, dst := novo(t)
		tr.Alvo = &corruptor{File: dst}
		if _, err := tr.Executar(context.Background()); err == nil || !strings.Contains(err.Error(), "verificação falhou") {
			t.Fatalf("err=%v", err)
		}
		vazio(t, dst)
	})
	t.Run("destino recusa escrita", func(t *testing.T) {
		tr, dst := novo(t)
		tr.Alvo = &corruptor{File: dst, recusa: true}
		if _, err := tr.Executar(context.Background()); err == nil {
			t.Fatal("deveria falhar")
		}
		vazio(t, dst)
	})
}

type corruptor struct {
	*os.File
	n      int
	recusa bool
}

func (c *corruptor) WriteAt(b []byte, off int64) (int, error) {
	c.n++
	if c.n == 60 {
		if c.recusa {
			return 0, errors.New("disco cheio de defeitos")
		}
		b = append([]byte(nil), b...)
		b[len(b)/2] ^= 1
	}
	return c.File.WriteAt(b, off)
}

func TestGPTReserva(t *testing.T) {
	t.Parallel()
	c := montar(t, GPT, 1100*MiB, 600*MiB)
	c.disco.WriteAt(make([]byte, 512), 512) // estraga o cabeçalho principal
	l, err := LerTabela(c.disco, 1100*MiB, 512)
	if err != nil || len(l.Particoes) != 4 {
		t.Fatalf("não usou a GPT reserva: %v", err)
	}
}

// O bitmap lido por nós tem de bater com o que o ntfsprogs enxerga, em vários
// tamanhos de cluster.
func TestBitmapClusters(t *testing.T) {
	t.Parallel()
	for _, cl := range []string{"512", "4096", "65536", "262144"} {
		t.Run(cl, func(t *testing.T) {
			pn := filepath.Join(t.TempDir(), "v.img")
			f := arquivo(t, pn, 700*MiB+512*3)
			roda(t, "mkntfs", "-F", "-Q", "-c", cl, pn)
			n, err := LerNTFS(f)
			if err != nil {
				t.Fatal(err)
			}
			bm, err := n.Bitmap(f)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := exec.Command("ntfscat", "-i", "6", pn).Output()
			if err != nil {
				t.Skip("ntfscat indisponível")
			}
			if !bytes.Equal(bm, ref[:len(bm)]) {
				t.Fatal("bitmap diferente do ntfscat")
			}
		})
	}
}

func TestExtensoes(t *testing.T) {
	t.Parallel()
	r := mrand.New(mrand.NewSource(7))
	for rep := 0; rep < 300; rep++ {
		n := &NTFS{Setor: 512, Cluster: 4096, Clusters: int64(r.Intn(3000) + 1)}
		bm := make([]byte, (n.Clusters+7)/8)
		for i := range bm {
			switch r.Intn(4) {
			case 0:
				bm[i] = 0xFF
			case 1:
				bm[i] = byte(r.Intn(256))
			}
		}
		folga := int64(r.Intn(5)) * 4096
		ex := n.Extensoes(bm, folga)
		cob := make([]bool, n.Clusters)
		ant := int64(-1)
		for _, e := range ex {
			if e.Inicio <= ant || e.Inicio+e.Tamanho > n.Clusters*4096 {
				t.Fatal("extensões fora de ordem ou do volume")
			}
			ant = e.Inicio + e.Tamanho + folga
			for c := e.Inicio / 4096; c < (e.Inicio+e.Tamanho)/4096; c++ {
				cob[c] = true
			}
		}
		for c := range cob {
			if uso := bm[c/8]>>(c%8)&1 == 1; uso && !cob[c] {
				t.Fatalf("cluster %d em uso não seria copiado", c)
			}
		}
	}
}
