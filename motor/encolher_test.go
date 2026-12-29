//go:build linux

package motor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	mrand "math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

// retrato descreve tudo o que dá para ver no volume: conteúdo, datas,
// permissões, atributos e fluxos alternativos.
func retrato(t *testing.T, img, mnt string) map[string]string {
	t.Helper()
	os.MkdirAll(mnt, 0o700)
	roda(t, "ntfs-3g", "-o", "ro,streams_interface=xattr", img, mnt)
	defer roda(t, "umount", mnt)
	r := map[string]string{}
	err := filepath.WalkDir(mnt, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		i, err := d.Info()
		if err != nil {
			return err
		}
		st := i.Sys().(*syscall.Stat_t)
		s := fmt.Sprint(i.Mode(), i.Size(), i.ModTime().UnixNano(), st.Nlink, st.Ino, st.Blocks)
		if i.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s += fmt.Sprintf(" %x", sha256.Sum256(b))
		}
		lista := make([]byte, 64<<10)
		n, _ := syscall.Listxattr(p, lista)
		nomes := append(strings.Split(strings.Trim(string(lista[:max(n, 0)]), "\x00"), "\x00"),
			"system.ntfs_acl", "system.ntfs_attrib", "system.ntfs_times", "system.ntfs_reparse_data")
		v := make([]byte, 1<<20)
		for _, x := range nomes {
			if n, err := syscall.Getxattr(p, x, v); err == nil {
				s += fmt.Sprintf(" %s=%x", x, sha256.Sum256(v[:n]))
			}
		}
		r[strings.TrimPrefix(p, mnt)] = s
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// bagunca enche o volume e apaga a maior parte, deixando sobras espalhadas até
// o fim, um arquivo com milhares de pedaços, comprimidos, esparsos e fluxos.
func bagunca(semente int64) func(*cenario, *testing.T, string) {
	return func(c *cenario, t *testing.T, img string) {
		mnt := filepath.Join(c.dir, "mnt")
		os.Mkdir(mnt, 0o700)
		roda(t, "ntfs-3g", "-o", "compression,streams_interface=xattr", img, mnt)
		defer roda(t, "umount", mnt)
		r := mrand.New(mrand.NewSource(semente))
		lixo := make([]byte, 4<<20)
		rand.Read(lixo)
		grava := func(nome string, b []byte) bool {
			return os.WriteFile(filepath.Join(mnt, nome), b, 0o600) == nil
		}
		for _, d := range []string{"a", "b", "comp", "muitos"} {
			os.Mkdir(filepath.Join(mnt, d), 0o700)
		}
		if err := syscall.Setxattr(filepath.Join(mnt, "comp"), "system.ntfs_attrib_be", []byte{0, 0, 8, 0}, 0); err != nil {
			t.Fatal(err)
		}
		var ap []string
		for i := 0; ; i++ { // até encher
			n := fmt.Sprintf("a/x%05d", i)
			tam := r.Intn(3<<20) + 1
			if i%3 == 0 {
				tam = r.Intn(24<<10) + 1
			}
			ini := r.Intn(len(lixo) - tam)
			if !grava(n, lixo[ini:ini+tam]) {
				os.Remove(filepath.Join(mnt, n))
				break
			}
			if r.Intn(100) < 84 {
				ap = append(ap, n)
			}
			if i%5 == 0 { // também espalha a MFT
				for j := 0; j < 12; j++ {
					grava(fmt.Sprintf("muitos/m%05d_%02d", i, j), lixo[j:j+r.Intn(2000)])
				}
			}
		}
		// Primeiro só os pequenos: o arquivo seguinte cai nos buracos miúdos.
		var grandes []string
		for _, n := range ap {
			if i, err := os.Stat(filepath.Join(mnt, n)); err == nil && i.Size() > 24<<10 {
				grandes = append(grandes, n)
			} else {
				os.Remove(filepath.Join(mnt, n))
			}
		}
		for i := 0; i < 3; i++ {
			f, _ := os.Create(filepath.Join(mnt, fmt.Sprintf("b/picado%d", i)))
			for q := 0; q < 90; q++ {
				if _, err := f.Write(lixo[:16<<10]); err != nil {
					break
				}
			}
			f.Close()
		}
		for i, n := range grandes {
			os.Remove(filepath.Join(mnt, n))
			if i%25 == 0 {
				texto := bytes.Repeat([]byte(fmt.Sprintf("linha %d do arquivo comprimido;", i)), 9000)
				copy(texto[70000:], lixo[:70000])
				grava(fmt.Sprintf("comp/c%d", i), texto)
			}
		}
		f, _ := os.Create(filepath.Join(mnt, "b/esparso"))
		for i := int64(0); i < 40; i++ {
			f.WriteAt(lixo[:5000], i*7<<20)
		}
		f.Close()
		for i := 0; i < 20; i++ {
			p := filepath.Join(mnt, fmt.Sprintf("b/fluxo%d", i))
			os.WriteFile(p, lixo[:100], 0o600)
			if err := syscall.Setxattr(p, "user.Zone.Identifier", lixo[:50+i*3000], 0); err != nil {
				t.Fatal(err)
			}
		}
		os.Link(filepath.Join(mnt, "b/esparso"), filepath.Join(mnt, "a/link"))
	}
}

func fonteEncolhida(t *testing.T, c *cenario, plano *Tabela) ([]*Fonte, *Encolhimento) {
	t.Helper()
	fs := c.fontes(t)
	for _, f := range fs {
		if f.Indice == c.win {
			e, err := Encolher(f.Leitor, plano.Particoes[c.win].Tamanho)
			if err != nil {
				t.Fatal(err)
			}
			f.Extensoes, f.Ajustar = e.Extensoes, e.Ajustar
			return fs, e
		}
	}
	t.Fatal("sem partição principal")
	return nil, nil
}

func TestEncolher(t *testing.T) {
	casos := []struct {
		nome    string
		estilo  Estilo
		cluster string
		semente int64
	}{
		{"gpt 4K", GPT, "4096", 1}, {"mbr 4K", MBR, "4096", 2}, {"gpt 512", GPT, "512", 3},
		{"gpt 64K", GPT, "65536", 4}, {"gpt 4K outra bagunça", GPT, "4096", 5}, {"gpt 2K", GPT, "2048", 6},
	}
	for _, k := range casos {
		t.Run(k.nome, func(t *testing.T) {
			t.Parallel()
			c := montarCom(t, k.estilo, 1400*MiB, 900*MiB, bagunca(k.semente), "-c", k.cluster)
			const dest = 760 * MiB
			if _, err := Planejar(c.tab, dest, 512, c.win, true, false); err == nil {
				t.Fatal("sem encolher não deveria caber")
			}
			plano, err := Planejar(c.tab, dest, 512, c.win, true, true)
			if err != nil {
				t.Fatal(err)
			}
			pw, dw := c.tab.Particoes[c.win], plano.Particoes[c.win]
			img, novo := filepath.Join(c.dir, "s.img"), filepath.Join(c.dir, "n.img")
			extrai(t, c.disco, pw, img)
			antes := retrato(t, img, filepath.Join(c.dir, "mo"))

			fontes, e := fonteEncolhida(t, c, plano)
			mftAntes, ext, _ := contarExtensoes(t, io.NewSectionReader(c.disco, pw.Inicio, pw.Tamanho))
			antesHash := resumo(t, c.disco, c.tab.TamanhoDisco)
			dst := sujo(t, filepath.Join(c.dir, "destino.img"), dest)
			tr := &Trabalho{Origem: c.tab, Destino: plano, DiscoOrigem: c.disco, Fontes: fontes, Alvo: dst, Verificar: true}
			if _, err := tr.Executar(context.Background()); err != nil {
				t.Fatal(err)
			}
			if resumo(t, c.disco, c.tab.TamanhoDisco) != antesHash {
				t.Fatal("a origem foi alterada")
			}
			t.Logf("%s -> %s, %s em uso, %d listas movidas, %d trechos, MFT em %d->%d pedaços, %d registros de extensão, sem dono %d, log limpo %v", Tam(pw.Tamanho),
				Tam(dw.Tamanho), Tam(e.Usado), e.Movidos, len(e.Extensoes), mftAntes, len(e.mft), ext, e.SemDono, e.LogLimpo)
			if e.Movidos < 20 || e.SemDono != 0 {
				t.Errorf("cenário fraco ou espaço sem dono: movidos=%d sem dono=%d", e.Movidos, e.SemDono)
			}

			extrai(t, dst, dw, novo)
			// O ntfsresize reconstrói o mapa de espaço a partir de todos os arquivos.
			o := roda(t, "ntfsresize", "-i", "-f", novo)
			if m := regexp.MustCompile(`Current volume size: (\d+)`).FindStringSubmatch(o); m == nil || m[1] != fmt.Sprint(e.Capacid+512) { // ele soma o boot reserva
				t.Errorf("tamanho do volume: %v, esperado %d", m, e.Capacid)
			}
			if strings.Contains(strings.ToLower(o), "error") || strings.Contains(o, "mismatch") {
				t.Errorf("ntfsresize: %s", o)
			}
			roda(t, "ntfsfix", "-n", novo)
			depois := retrato(t, novo, filepath.Join(c.dir, "md"))
			if len(antes) != len(depois) {
				t.Errorf("%d itens antes, %d depois", len(antes), len(depois))
			}
			for p, a := range antes {
				if depois[p] != a {
					t.Fatalf("%s mudou:\n%s\n%s", p, a, depois[p])
				}
			}
			// O clone tem de aceitar uso normal.
			mnt := filepath.Join(c.dir, "mw")
			os.Mkdir(mnt, 0o700)
			roda(t, "ntfs-3g", novo, mnt)
			for i := 0; i < 300; i++ {
				if err := os.WriteFile(filepath.Join(mnt, fmt.Sprintf("n%d", i)), make([]byte, 9000), 0o600); err != nil {
					t.Error(err)
					break
				}
			}
			roda(t, "umount", mnt)
			roda(t, "ntfsresize", "-i", "-f", novo)
			c.conferirOutras(t, dst, plano)
		})
	}
}

// conferirOutras valida a tabela e as partições que não foram encolhidas.
func (c *cenario) conferirOutras(t *testing.T, dst *os.File, plano *Tabela) {
	if plano.Estilo == GPT {
		if o := roda(t, "sgdisk", "-v", dst.Name()); !strings.Contains(o, "No problems found") {
			t.Fatalf("sgdisk: %s", o)
		}
	}
	for i, p := range plano.Particoes {
		if i == c.win || p.Tipo.String() == TipoMSR || p.Tipo.String() == TipoEFI {
			continue
		}
		pn := filepath.Join(c.dir, "o.img")
		extrai(t, dst, p, pn)
		roda(t, "ntfsfix", "-n", pn)
	}
}

func resumo(t *testing.T, f *os.File, tam int64) [32]byte {
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, tam)); err != nil {
		t.Fatal(err)
	}
	return [32]byte(h.Sum(nil))
}

func TestEncolherNaoCabe(t *testing.T) {
	t.Parallel()
	c := montarCom(t, GPT, 1400*MiB, 900*MiB, bagunca(9))
	p := c.tab.Particoes[c.win]
	s := io.NewSectionReader(c.disco, p.Inicio, p.Tamanho)
	_, err := Encolher(s, 40*MiB)
	var f *FaltaEspacoErro
	if !errors.As(err, &f) || f.Falta <= 0 {
		t.Fatalf("esperava falta de espaço, veio %v", err)
	}
	// Exatamente no limite ainda funciona.
	e, err := Encolher(s, 500*MiB)
	if err != nil {
		t.Fatal(err)
	}
	if e, err = Encolher(s, paraCima(e.Usado, MiB)+MiB); err != nil {
		t.Fatalf("no limite: %v", err)
	}
	t.Logf("no limite: %s usados de %s", Tam(e.Usado), Tam(e.Capacid))
}

func TestTrechosIdaEVolta(t *testing.T) {
	r := mrand.New(mrand.NewSource(3))
	for rep := 0; rep < 20000; rep++ {
		var ts []trecho
		vcn := r.Int63n(1 << 30)
		ini := vcn
		for i := r.Intn(12) + 1; i > 0; i-- {
			x := trecho{vcn, r.Int63n(1 << uint(1+r.Intn(38))), 1 + r.Int63n(1<<uint(1+r.Intn(30)))}
			if r.Intn(4) == 0 {
				x.lcn = -1
			}
			ts = append(ts, x)
			vcn += x.n
		}
		l := codificar(ts)
		b := make([]byte, 64+len(l))
		copy(b[64:], l)
		b[32] = 64
		for i := 0; i < 8; i++ {
			b[16+i], b[24+i] = byte(ini>>(8*i)), byte((vcn-1)>>(8*i))
		}
		v, err := atributo{b: b}.trechos(1 << 60)
		if err != nil || fmt.Sprint(v) != fmt.Sprint(ts) {
			t.Fatalf("%v\n%v\n%v", err, ts, v)
		}
	}
}

// contarExtensoes mostra se o cenário tem mesmo arquivos com lista de atributos.
func contarExtensoes(t *testing.T, r io.ReaderAt) (mft, ext, extMFT int) {
	t.Helper()
	n, err := LerNTFS(r)
	if err != nil {
		t.Fatal(err)
	}
	ts, total, err := n.localizarMFT(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.varrer(r, ts, total, func(_ int64, reg []byte, _ []atributo) error {
		if !bytes.Equal(reg[32:40], make([]byte, 8)) {
			ext++
			if bytes.Equal(reg[32:38], make([]byte, 6)) {
				extMFT++
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return len(ts), ext, extMFT
}

// peneira enche o volume de arquivos pequenos e abre milhares de buracos só na
// metade de cima; a MFT e os arquivos seguintes são obrigados a se espalhar lá.
func peneira(t *testing.T, img, mnt string) {
	os.MkdirAll(mnt, 0o700)
	roda(t, "ntfs-3g", img, mnt)
	defer roda(t, "umount", mnt)
	b := make([]byte, 8<<10)
	rand.Read(b)
	n := 0
	for ; ; n++ {
		if n%1000 == 0 {
			os.Mkdir(filepath.Join(mnt, fmt.Sprint("d", n/1000)), 0o700)
		}
		if os.WriteFile(filepath.Join(mnt, fmt.Sprintf("d%d/f%d", n/1000, n)), b, 0o600) != nil {
			break
		}
	}
	// A metade de cima vira peneira; quase todo o resto some, para caber depois.
	for i := n / 2; i < n; i += 2 {
		os.Remove(filepath.Join(mnt, fmt.Sprintf("d%d/f%d", i/1000, i)))
	}
	f, err := os.Create(filepath.Join(mnt, "picotado"))
	if err != nil {
		t.Fatal(err)
	}
	grande := make([]byte, 24<<20)
	rand.Read(grande)
	f.Write(grande)
	f.Close()
	for i := 0; i < 16000; i++ { // cabem na própria MFT, então só ela cresce
		os.WriteFile(filepath.Join(mnt, fmt.Sprintf("d0/r%d", i)), b[i%4096:][:300], 0o600)
	}
	for i := 0; i < n; i++ {
		if i < n/2 || i%16 != 1 {
			os.Remove(filepath.Join(mnt, fmt.Sprintf("d%d/f%d", i/1000, i)))
		}
	}
}

func TestEncolherMFTEspalhada(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	img, novo := filepath.Join(dir, "s.img"), filepath.Join(dir, "n.img")
	s := arquivo(t, img, 260*MiB)
	roda(t, "mkntfs", "-F", "-Q", "-s", "512", "-p", "0", "-H", "255", "-S", "63", img)
	peneira(t, img, filepath.Join(dir, "m"))
	antes := retrato(t, img, filepath.Join(dir, "mo"))
	mftAntes, ext, extMFT := contarExtensoes(t, s)

	e, err := Encolher(s, 120*MiB)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s em uso de %s, %d listas movidas, MFT em %d->%d pedaços, %d registros de extensão (%d da MFT)",
		Tam(e.Usado), Tam(e.Capacid), e.Movidos, mftAntes, len(e.mft), ext, extMFT)
	if len(e.mft) >= mftAntes || ext-extMFT < 3 || extMFT < 1 {
		t.Error("o cenário não moveu a MFT ou não gerou listas de atributos")
	}
	d := sujo(t, novo, 120*MiB)
	for _, x := range e.Extensoes {
		b := make([]byte, x.Tamanho)
		if _, err := s.ReadAt(b, x.Inicio); err != nil {
			t.Fatal(err)
		}
		if _, err := d.WriteAt(b, x.Destino); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Ajustar(d); err != nil {
		t.Fatal(err)
	}
	if err := CorrigirBoot(d, Particao{Tamanho: 120 * MiB}, 512); err != nil {
		t.Fatal(err)
	}
	roda(t, "ntfsresize", "-i", "-f", novo)
	roda(t, "ntfsfix", "-n", novo)
	depois := retrato(t, novo, filepath.Join(dir, "md"))
	if len(antes) != len(depois) || len(antes) < 9000 {
		t.Errorf("%d itens antes, %d depois", len(antes), len(depois))
	}
	for p, a := range antes {
		if depois[p] != a {
			t.Fatalf("%s mudou:\n%s\n%s", p, a, depois[p])
		}
	}

	// A conferência interna tem de pegar um destino estragado.
	ruim := make([]byte, 4096)
	if _, err := d.ReadAt(ruim, e.bitmapEm[0].lcn*e.n.Cluster); err != nil {
		t.Fatal(err)
	}
	ruim[100] ^= 4
	d.WriteAt(ruim, e.bitmapEm[0].lcn*e.n.Cluster)
	if e.conferir(d) == nil {
		t.Error("a conferência não percebeu o mapa de espaço errado")
	}
}
