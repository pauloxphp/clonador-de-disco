//go:build windows

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"clonador/motor"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	ioctlGeometria   = 0x000700A0 // IOCTL_DISK_GET_DRIVE_GEOMETRY_EX
	ioctlPropriedade = 0x002D1400 // IOCTL_STORAGE_QUERY_PROPERTY
	ioctlExtensoes   = 0x00560000 // IOCTL_VOLUME_GET_VOLUME_DISK_EXTENTS
	ioctlAtualizar   = 0x00070140 // IOCTL_DISK_UPDATE_PROPERTIES
	ioctlSetAtrib    = 0x0007C0F4 // IOCTL_DISK_SET_DISK_ATTRIBUTES
	fsctlTravar      = 0x00090018 // FSCTL_LOCK_VOLUME
	fsctlDesmontar   = 0x00090020 // FSCTL_DISMOUNT_VOLUME
	fsctlBitmap      = 0x0009006F // FSCTL_GET_VOLUME_BITMAP
	fsctlEstender    = 0x000900F0 // FSCTL_EXTEND_VOLUME

	atribOffline     = 1
	atribSomenteLeit = 2
	busUSB, busNVMe  = 7, 17
)

var barramentos = map[uint32]string{1: "SCSI", 3: "ATA", 7: "USB", 8: "RAID", 10: "SAS", 11: "SATA",
	12: "SD", 13: "MMC", 14: "Virtual", 15: "VHD", 16: "Storage Spaces", 17: "NVMe"}

// acesso é um disco ou volume aberto sem passar pelo cache de arquivos.
type acesso struct{ h windows.Handle }

func abrir(caminho string, gravar bool) (*acesso, error) {
	p, err := windows.UTF16PtrFromString(caminho)
	if err != nil {
		return nil, err
	}
	modo := uint32(windows.GENERIC_READ)
	if gravar {
		modo |= windows.GENERIC_WRITE
	}
	h, err := windows.CreateFile(p, modo, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("abrindo %s: %w", caminho, err)
	}
	return &acesso{h}, nil
}

func (a *acesso) Close() error { return windows.CloseHandle(a.h) }

func posicao(off int64) *windows.Overlapped {
	return &windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
}

func (a *acesso) ReadAt(b []byte, off int64) (int, error) {
	var n uint32
	if err := windows.ReadFile(a.h, b, &n, posicao(off)); err != nil {
		return int(n), err
	}
	if int(n) < len(b) {
		return int(n), io.ErrUnexpectedEOF
	}
	return int(n), nil
}

func (a *acesso) WriteAt(b []byte, off int64) (int, error) {
	var n uint32
	if err := windows.WriteFile(a.h, b, &n, posicao(off)); err != nil {
		return int(n), err
	}
	if int(n) < len(b) {
		return int(n), io.ErrShortWrite
	}
	return int(n), nil
}

func (a *acesso) Sync() error {
	err := windows.FlushFileBuffers(a.h)
	if errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
		return nil // alguns adaptadores USB não têm esse comando
	}
	return err
}

func (a *acesso) controle(cod uint32, ent, sai []byte) (int, error) {
	var n uint32
	var pe, ps *byte
	if len(ent) > 0 {
		pe = &ent[0]
	}
	if len(sai) > 0 {
		ps = &sai[0]
	}
	err := windows.DeviceIoControl(a.h, cod, pe, uint32(len(ent)), ps, uint32(len(sai)), &n, nil)
	return int(n), err
}

// atributos liga ou desliga "offline"/"somente leitura" até o próximo reinício.
func (a *acesso) atributos(valor, mascara uint64) error {
	var err error
	for _, versao := range []uint32{40, 16} { // a documentação e os exemplos divergem
		b := make([]byte, 40)
		binary.LittleEndian.PutUint32(b, versao)
		binary.LittleEndian.PutUint64(b[8:], valor)
		binary.LittleEndian.PutUint64(b[16:], mascara)
		if _, err = a.controle(ioctlSetAtrib, b, nil); !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			break
		}
	}
	return err
}

func erroDeMidia(err error) bool {
	for _, e := range []windows.Errno{windows.ERROR_CRC, windows.ERROR_SECTOR_NOT_FOUND,
		windows.ERROR_READ_FAULT, windows.ERROR_IO_DEVICE} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

type Volume struct {
	Nome    string // \\?\Volume{guid}\
	Letras  []string
	Rotulo  string
	FS      string
	Usado   int64
	Disco   uint32
	Inicio  int64
	Partes  int // mais de 1 = volume espalhado em vários trechos ou discos
	Sistema bool
	Boot    bool
}

func (v *Volume) semBarra() string { return strings.TrimSuffix(v.Nome, `\`) }

func (v *Volume) apelido() string {
	if len(v.Letras) > 0 {
		return strings.TrimSuffix(v.Letras[0], `\`)
	}
	return "volume sem letra"
}

type Disco struct {
	Num                    uint32
	Modelo, Serie, Tipo    string
	Barramento             uint32
	Tamanho, Setor         int64
	Tabela                 *motor.Tabela
	ErroTabela             error
	Volumes                []*Volume
	TemWindows, TemBootWin bool
}

func (d *Disco) caminho() string { return fmt.Sprintf(`\\.\PhysicalDrive%d`, d.Num) }

func (d *Disco) mesmo(o *Disco) bool {
	return d.Num == o.Num && d.Modelo == o.Modelo && d.Serie == o.Serie && d.Tamanho == o.Tamanho
}

func (d *Disco) volumeEm(inicio int64) *Volume {
	for _, v := range d.Volumes {
		if v.Inicio == inicio {
			return v
		}
	}
	return nil
}

func listarVolumes() []*Volume {
	var sistema string
	if d, err := windows.GetSystemWindowsDirectory(); err == nil && len(d) >= 3 {
		sistema = nomeDoVolume(d[:3])
	}
	var boot string
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\Setup`, registry.QUERY_VALUE); err == nil {
		boot, _, _ = k.GetStringValue("SystemPartition")
		k.Close()
	}

	var vs []*Volume
	buf := make([]uint16, 260)
	h, err := windows.FindFirstVolume(&buf[0], uint32(len(buf)))
	if err != nil {
		return nil
	}
	defer windows.FindVolumeClose(h)
	for {
		if v := lerVolume(windows.UTF16ToString(buf)); v != nil {
			v.Sistema = strings.EqualFold(v.Nome, sistema)
			v.Boot = boot != "" && strings.EqualFold(boot, dispositivoNT(v.Nome))
			vs = append(vs, v)
		}
		if windows.FindNextVolume(h, &buf[0], uint32(len(buf))) != nil {
			return vs
		}
	}
}

func nomeDoVolume(raiz string) string {
	b := make([]uint16, 64)
	if windows.GetVolumeNameForVolumeMountPoint(windows.StringToUTF16Ptr(raiz), &b[0], uint32(len(b))) != nil {
		return ""
	}
	return windows.UTF16ToString(b)
}

func dispositivoNT(nome string) string {
	b := make([]uint16, 512)
	n := strings.TrimSuffix(strings.TrimPrefix(nome, `\\?\`), `\`)
	if _, err := windows.QueryDosDevice(windows.StringToUTF16Ptr(n), &b[0], uint32(len(b))); err != nil {
		return ""
	}
	return windows.UTF16ToString(b)
}

func lerVolume(nome string) *Volume {
	v := &Volume{Nome: nome}
	p, err := windows.UTF16PtrFromString(v.semBarra())
	if err != nil {
		return nil
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil
	}
	a := &acesso{h}
	defer a.Close()
	b := make([]byte, 8+24*32)
	if _, err := a.controle(ioctlExtensoes, nil, b); err != nil {
		return nil // CD, disquete etc.
	}
	le := binary.LittleEndian
	v.Partes = int(le.Uint32(b))
	v.Disco, v.Inicio = le.Uint32(b[8:]), int64(le.Uint64(b[16:]))

	raiz := windows.StringToUTF16Ptr(nome)
	rot, fs := make([]uint16, 261), make([]uint16, 261)
	if windows.GetVolumeInformation(raiz, &rot[0], 261, nil, nil, nil, &fs[0], 261) == nil {
		v.Rotulo, v.FS = windows.UTF16ToString(rot), windows.UTF16ToString(fs)
		var total, livre uint64
		if windows.GetDiskFreeSpaceEx(raiz, nil, &total, &livre) == nil {
			v.Usado = int64(total - livre)
		}
	}
	cam := make([]uint16, 4096)
	var n uint32
	if windows.GetVolumePathNamesForVolumeName(raiz, &cam[0], uint32(len(cam)), &n) == nil {
		for resto := cam[:min(int(n), len(cam))]; len(resto) > 0 && resto[0] != 0; { // lista separada por zeros
			s := windows.UTF16ToString(resto)
			v.Letras = append(v.Letras, s)
			resto = resto[min(len(windows.StringToUTF16(s)), len(resto)):]
		}
	}
	return v
}

func listarDiscos() []*Disco {
	vols := listarVolumes()
	var ds []*Disco
	for n := uint32(0); n < 64; n++ {
		d := &Disco{Num: n}
		a, err := abrir(d.caminho(), false)
		if err != nil {
			continue
		}
		if d.identificar(a) == nil {
			d.Tabela, d.ErroTabela = motor.LerTabela(a, d.Tamanho, d.Setor)
			for _, v := range vols {
				if v.Disco == n {
					d.Volumes = append(d.Volumes, v)
					d.TemWindows = d.TemWindows || v.Sistema
					d.TemBootWin = d.TemBootWin || v.Boot
				}
			}
			ds = append(ds, d)
		}
		a.Close()
	}
	return ds
}

func (d *Disco) identificar(a *acesso) error {
	le := binary.LittleEndian
	g := make([]byte, 256)
	if _, err := a.controle(ioctlGeometria, nil, g); err != nil {
		return err
	}
	d.Setor, d.Tamanho = int64(le.Uint32(g[20:])), int64(le.Uint64(g[24:]))
	if d.Tamanho < 64*motor.MiB || (d.Setor != 512 && d.Setor != 4096) {
		return errors.New("sem mídia")
	}
	d.Modelo = "Disco sem nome"
	s := make([]byte, 2048)
	n, err := a.controle(ioctlPropriedade, make([]byte, 12), s)
	if err != nil || n < 36 {
		return nil
	}
	texto := func(off uint32) string {
		if off == 0 || int(off) >= n {
			return ""
		}
		t, _, _ := strings.Cut(string(s[off:n]), "\x00")
		return strings.TrimSpace(t)
	}
	if m := strings.TrimSpace(texto(le.Uint32(s[12:])) + " " + texto(le.Uint32(s[16:]))); m != "" {
		d.Modelo = m
	}
	d.Serie, d.Barramento = texto(le.Uint32(s[24:])), le.Uint32(s[28:])
	d.Tipo = barramentos[d.Barramento]
	return nil
}

// travar impede outros programas de usar o volume.
func (a *acesso) travar(tentativas int) (err error) {
	for i := 0; i < tentativas; i++ {
		if _, err = a.controle(fsctlTravar, nil, nil); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return err
}

// prepararDestino desmonta os volumes do destino, apaga a tabela de partições e
// deixa o disco offline, para o Windows não mexer nele durante a cópia.
func prepararDestino(d *Disco) (*acesso, error) {
	var travados []*acesso
	defer func() {
		for _, v := range travados {
			v.Close()
		}
	}()
	for _, v := range d.Volumes {
		a, err := abrir(v.semBarra(), true)
		if err != nil {
			return nil, err
		}
		travados = append(travados, a)
		if err := a.travar(10); err != nil {
			return nil, fmt.Errorf("%s do disco de destino está em uso; feche as janelas e programas que o usam e tente de novo (%w)", v.apelido(), err)
		}
	}
	// Só desmonta depois de travar todos: até aqui nada foi alterado.
	for i, a := range travados {
		if _, err := a.controle(fsctlDesmontar, nil, nil); err != nil {
			return nil, fmt.Errorf("desmontando %s: %w", d.Volumes[i].apelido(), err)
		}
	}
	disco, err := abrir(d.caminho(), true)
	if err != nil {
		return nil, err
	}
	if err := disco.atributos(0, atribSomenteLeit); err != nil {
		registrar("não foi possível conferir o modo somente leitura: %v", err)
	}
	if err := motor.ApagarTabela(disco, d.Tamanho, d.Setor); err != nil {
		disco.Close()
		return nil, err
	}
	if _, err := disco.controle(ioctlAtualizar, nil, nil); err != nil {
		registrar("atualizando propriedades do destino: %v", err)
	}
	if err := disco.atributos(atribOffline, atribOffline); err != nil {
		// Normal em alguns USB. Sem tabela de partições não há o que montar.
		registrar("destino não aceitou ficar offline: %v", err)
	}
	return disco, nil
}

// comCloneMontado liga o destino por um instante, com identificadores
// provisórios, para o próprio Windows trabalhar no volume da partição p.
func comCloneMontado(disco *acesso, num uint32, p motor.Particao, usar func(*Volume) error) error {
	if err := disco.atributos(0, atribOffline); err != nil {
		registrar("destino online: %v", err)
	}
	defer func() {
		if err := disco.atributos(atribOffline, atribOffline); err != nil {
			registrar("destino offline: %v", err)
		}
	}()
	if _, err := disco.controle(ioctlAtualizar, nil, nil); err != nil {
		return err
	}
	var vol *Volume
	for i := 0; i < 60 && vol == nil; i++ {
		time.Sleep(500 * time.Millisecond)
		for _, v := range listarVolumes() {
			if v.Disco == num && v.Inicio == p.Inicio {
				vol = v
			}
		}
	}
	if vol == nil {
		return errors.New("o Windows não montou o clone")
	}
	registrar("clone montado em %s", vol.Nome)
	erro := usar(vol)
	a, err := abrir(vol.semBarra(), true)
	if err != nil {
		return errors.Join(erro, err)
	}
	defer a.Close()
	if e := windows.FlushFileBuffers(a.h); e != nil {
		registrar("gravando pendências do clone: %v", e)
	}
	if e := a.travar(20); e != nil {
		registrar("travando o clone: %v", e)
	}
	if _, e := a.controle(fsctlDesmontar, nil, nil); e != nil {
		erro = errors.Join(erro, fmt.Errorf("desmontando o clone: %w", e))
	}
	return erro
}

// ampliarNTFS pede ao Windows que estenda o NTFS até o fim da partição.
func ampliarNTFS(v *Volume, tamanho, setor int64) error {
	a, err := abrir(v.semBarra(), true)
	if err != nil {
		return err
	}
	defer a.Close()
	b := make([]byte, 8)
	for _, menos := range []int64{0, 1} { // com e sem o setor de boot reserva
		binary.LittleEndian.PutUint64(b, uint64(tamanho/setor-menos))
		if _, err = a.controle(fsctlEstender, b, nil); err == nil {
			return nil
		}
	}
	return fmt.Errorf("estendendo o NTFS: %w", err)
}

// rodarChkdsk confere o clone com a ferramenta da Microsoft. O código devolvido
// é o dela: 0 = sem erros, 1 = corrigiu erros, 2 = limpeza, 3 = não conseguiu.
func rodarChkdsk(v *Volume) (int, error) {
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return 0, err
	}
	ctx, fim := context.WithTimeout(context.Background(), time.Hour)
	defer fim()
	cod := 3
	for _, nome := range []string{v.semBarra(), v.Nome} {
		c := exec.CommandContext(ctx, filepath.Join(sys, "chkdsk.exe"), nome, "/f", "/x")
		// Grupo próprio: Ctrl+C na janela não pode interromper uma correção.
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
		saida, err := c.CombinedOutput()
		registrar("chkdsk %s:\r\n%s", nome, textoOEM(saida))
		var sai *exec.ExitError
		if err != nil && !errors.As(err, &sai) {
			return 0, err
		}
		if cod = c.ProcessState.ExitCode(); cod >= 0 && cod < 3 {
			return cod, nil
		}
	}
	return cod, fmt.Errorf("o chkdsk não conseguiu conferir (código %d)", cod)
}

// textoOEM converte a saída dos comandos antigos do Windows, sem o andamento.
func textoOEM(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	u := make([]uint16, len(b))
	n, err := windows.MultiByteToWideChar(1, 0, &b[0], int32(len(b)), &u[0], int32(len(u))) // 1 = CP_OEMCP
	if err != nil {
		return string(b)
	}
	var linhas []string
	for _, l := range strings.Split(strings.ReplaceAll(string(utf16.Decode(u[:n])), "\r\n", "\n"), "\n") {
		if i := strings.LastIndex(strings.TrimRight(l, "\r"), "\r"); i >= 0 {
			l = l[i+1:]
		}
		if l = strings.TrimSpace(l); l != "" {
			linhas = append(linhas, "    "+l)
		}
	}
	return strings.Join(linhas, "\r\n")
}

// bitmapDoWindows pergunta ao Windows quais clusters estão em uso.
func bitmapDoWindows(a *acesso, clusters int64) []byte {
	b := make([]byte, 16+(clusters+7)/8+8)
	n, err := a.controle(fsctlBitmap, make([]byte, 8), b)
	if err != nil || n < 16 {
		registrar("FSCTL_GET_VOLUME_BITMAP: %v (usando só o $Bitmap)", err)
		return nil
	}
	if ini := binary.LittleEndian.Uint64(b); ini != 0 {
		return nil
	}
	return b[16:n]
}

func manterAcordado(sim bool) {
	const continuo, sistema = 0x80000000, 0x1
	v := uintptr(continuo)
	if sim {
		v |= sistema
	}
	windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState").Call(v)
}
