// Pacote motor contém a lógica de clonagem que não depende do Windows:
// tabelas de partição, planejamento do destino, leitura do NTFS e cópia.
//
// Criado por Paulo (pauloxphp). Copyright (c) 2026.
package motor

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sort"
	"unicode/utf16"
)

const (
	MiB = int64(1) << 20
	GiB = int64(1) << 30
)

type Estilo int

const (
	GPT Estilo = iota
	MBR
)

func (e Estilo) String() string {
	if e == MBR {
		return "MBR"
	}
	return "GPT"
}

// GUID no formato binário usado no disco.
type GUID [16]byte

func (g GUID) String() string {
	return fmt.Sprintf("%08X-%04X-%04X-%X-%X",
		binary.LittleEndian.Uint32(g[0:]), binary.LittleEndian.Uint16(g[4:]),
		binary.LittleEndian.Uint16(g[6:]), g[8:10], g[10:])
}

const (
	TipoEFI         = "C12A7328-F81F-11D2-BA4B-00A0C93EC93B"
	TipoMSR         = "E3C9E316-0B5C-4DB8-817D-F92DF00215AE"
	TipoDados       = "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"
	TipoRecuperacao = "DE94BBA4-06D1-4D40-A16A-BFD50179D6AC"
)

var tiposRecusados = map[string]string{
	"5808C8AA-7E8F-42E0-85D2-E1E90434CFB3": "disco dinâmico do Windows",
	"AF9B60A0-1431-4F62-BC68-3311714A69AD": "disco dinâmico do Windows",
	"E75CAF8F-F680-4CEE-AFA3-B001E56EFC2D": "Espaços de Armazenamento (Storage Spaces)",
}

// AtributoSemLetra impede o Windows de dar letra à partição.
const AtributoSemLetra = uint64(1) << 63

type Particao struct {
	Slot            int // posição na tabela; preservada porque o boot depende dela
	Inicio, Tamanho int64

	// GPT
	Tipo, ID  GUID
	Atributos uint64
	Nome      [72]byte

	// MBR
	TipoMBR        byte
	Status         byte
	CHSIni, CHSFim [3]byte
}

func (p Particao) Fim() int64 { return p.Inicio + p.Tamanho }

func (p Particao) NomeTexto() string {
	u := make([]uint16, 0, 36)
	for i := 0; i < 72; i += 2 {
		c := binary.LittleEndian.Uint16(p.Nome[i:])
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u))
}

type Tabela struct {
	Estilo       Estilo
	Setor        int64
	TamanhoDisco int64
	CodigoBoot   [440]byte
	Assinatura   uint32 // MBR
	IDDisco      GUID   // GPT
	NumEntradas  int
	Particoes    []Particao // em ordem de início
}

var ErrSemTabela = errors.New("disco sem tabela de partições")

func (t *Tabela) setoresEntradas() int64 {
	return (int64(t.NumEntradas)*128 + t.Setor - 1) / t.Setor
}

// Limites devolve a faixa de bytes que as partições podem ocupar.
func (t *Tabela) Limites() (ini, fim int64) {
	if t.Estilo == MBR {
		fim = t.TamanhoDisco / t.Setor * t.Setor
		if max := int64(1<<32) * t.Setor; fim > max {
			fim = max
		}
		return t.Setor, fim
	}
	ne := t.setoresEntradas()
	return (2 + ne) * t.Setor, (t.TamanhoDisco/t.Setor - 1 - ne) * t.Setor
}

func (t *Tabela) Clonar() *Tabela {
	c := *t
	c.Particoes = append([]Particao(nil), t.Particoes...)
	return &c
}

func LerTabela(r io.ReaderAt, tamanho, setor int64) (*Tabela, error) {
	s0 := BufferAlinhado(int(setor))
	if _, err := r.ReadAt(s0, 0); err != nil {
		return nil, fmt.Errorf("lendo o primeiro setor: %w", err)
	}
	if s0[510] != 0x55 || s0[511] != 0xAA {
		return nil, ErrSemTabela
	}
	for i := 0; i < 4; i++ {
		if s0[446+16*i+4] == 0xEE {
			return lerGPT(r, s0, tamanho, setor)
		}
	}
	return lerMBR(s0, tamanho, setor)
}

func lerMBR(s0 []byte, tamanho, setor int64) (*Tabela, error) {
	t := &Tabela{Estilo: MBR, Setor: setor, TamanhoDisco: tamanho,
		Assinatura: binary.LittleEndian.Uint32(s0[440:])}
	copy(t.CodigoBoot[:], s0)
	for i := 0; i < 4; i++ {
		e := s0[446+16*i:][:16]
		if e[4] == 0 {
			continue
		}
		if e[0] != 0 && e[0] != 0x80 {
			return nil, ErrSemTabela // é um setor de boot de volume, não um MBR
		}
		switch e[4] {
		case 0x05, 0x0F, 0x85:
			return nil, errors.New("disco MBR com partição estendida não é suportado")
		case 0x42:
			return nil, errors.New("disco dinâmico do Windows não é suportado")
		}
		p := Particao{Slot: i, Status: e[0], TipoMBR: e[4],
			Inicio:  int64(binary.LittleEndian.Uint32(e[8:])) * setor,
			Tamanho: int64(binary.LittleEndian.Uint32(e[12:])) * setor}
		copy(p.CHSIni[:], e[1:4])
		copy(p.CHSFim[:], e[5:8])
		t.Particoes = append(t.Particoes, p)
	}
	return t, t.finalizar()
}

func lerGPT(r io.ReaderAt, s0 []byte, tamanho, setor int64) (*Tabela, error) {
	t, err := lerCabecalhoGPT(r, 1, tamanho, setor)
	if err != nil {
		var err2 error
		if t, err2 = lerCabecalhoGPT(r, tamanho/setor-1, tamanho, setor); err2 != nil {
			return nil, fmt.Errorf("GPT danificada: %w", err)
		}
	}
	copy(t.CodigoBoot[:], s0)
	return t, t.finalizar()
}

func lerCabecalhoGPT(r io.ReaderAt, lba, tamanho, setor int64) (*Tabela, error) {
	h := BufferAlinhado(int(setor))
	if _, err := r.ReadAt(h, lba*setor); err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	if !bytes.Equal(h[:8], []byte("EFI PART")) {
		return nil, errors.New("assinatura GPT ausente")
	}
	tam := le.Uint32(h[12:])
	if tam < 92 || int64(tam) > setor {
		return nil, errors.New("cabeçalho GPT inválido")
	}
	c := append([]byte(nil), h[:tam]...)
	le.PutUint32(c[16:], 0)
	if crc32.ChecksumIEEE(c) != le.Uint32(h[16:]) {
		return nil, errors.New("CRC do cabeçalho GPT não confere")
	}
	n, te := int(le.Uint32(h[80:])), int(le.Uint32(h[84:]))
	if te != 128 || n < 1 || n > 1024 {
		return nil, fmt.Errorf("GPT com formato incomum (%d entradas de %d bytes)", n, te)
	}
	t := &Tabela{Estilo: GPT, Setor: setor, TamanhoDisco: tamanho, NumEntradas: n}
	copy(t.IDDisco[:], h[56:72])
	ent := BufferAlinhado(int(t.setoresEntradas() * setor))
	if _, err := r.ReadAt(ent, int64(le.Uint64(h[72:]))*setor); err != nil {
		return nil, err
	}
	if crc32.ChecksumIEEE(ent[:n*te]) != le.Uint32(h[88:]) {
		return nil, errors.New("CRC das entradas GPT não confere")
	}
	for i := 0; i < n; i++ {
		e := ent[i*te:][:te]
		p := Particao{Slot: i}
		copy(p.Tipo[:], e)
		if p.Tipo == (GUID{}) {
			continue
		}
		copy(p.ID[:], e[16:])
		ini, fim := le.Uint64(e[32:]), le.Uint64(e[40:])
		p.Inicio, p.Tamanho = int64(ini)*setor, int64(fim-ini+1)*setor
		p.Atributos = le.Uint64(e[48:])
		copy(p.Nome[:], e[56:])
		if m, ok := tiposRecusados[p.Tipo.String()]; ok {
			return nil, fmt.Errorf("%s não é suportado", m)
		}
		t.Particoes = append(t.Particoes, p)
	}
	return t, nil
}

func (t *Tabela) finalizar() error {
	sort.Slice(t.Particoes, func(i, j int) bool { return t.Particoes[i].Inicio < t.Particoes[j].Inicio })
	return t.Validar()
}

// Validar confere se as partições cabem no disco e não se sobrepõem.
func (t *Tabela) Validar() error {
	ini, fim := t.Limites()
	ant := ini
	for i, p := range t.Particoes {
		if p.Tamanho <= 0 || p.Inicio%t.Setor != 0 || p.Tamanho%t.Setor != 0 {
			return fmt.Errorf("partição %d com posição ou tamanho inválido", i+1)
		}
		if p.Inicio < ant {
			return fmt.Errorf("partição %d sobrepõe a anterior ou a tabela", i+1)
		}
		if p.Fim() > fim {
			return fmt.Errorf("partição %d passa do fim do disco", i+1)
		}
		ant = p.Fim()
	}
	return nil
}

// Escrever grava a tabela. O setor 0 vai por último: sem ele o disco é
// considerado vazio, então uma gravação interrompida não parece completa.
func (t *Tabela) Escrever(w io.WriterAt) error {
	if err := t.Validar(); err != nil {
		return err
	}
	le := binary.LittleEndian
	s0 := BufferAlinhado(int(t.Setor))
	copy(s0, t.CodigoBoot[:])
	s0[510], s0[511] = 0x55, 0xAA

	if t.Estilo == MBR {
		le.PutUint32(s0[440:], t.Assinatura)
		for _, p := range t.Particoes {
			e := s0[446+16*p.Slot:][:16]
			e[0], e[4] = p.Status, p.TipoMBR
			copy(e[1:4], p.CHSIni[:])
			copy(e[5:8], p.CHSFim[:])
			le.PutUint32(e[8:], uint32(p.Inicio/t.Setor))
			le.PutUint32(e[12:], uint32(p.Tamanho/t.Setor))
		}
		_, err := w.WriteAt(s0, 0)
		return err
	}

	ne := t.setoresEntradas()
	total := t.TamanhoDisco / t.Setor
	ent := BufferAlinhado(int(ne * t.Setor))
	for _, p := range t.Particoes {
		e := ent[p.Slot*128:][:128]
		copy(e, p.Tipo[:])
		copy(e[16:], p.ID[:])
		le.PutUint64(e[32:], uint64(p.Inicio/t.Setor))
		le.PutUint64(e[40:], uint64(p.Fim()/t.Setor-1))
		le.PutUint64(e[48:], p.Atributos)
		copy(e[56:], p.Nome[:])
	}
	crcEnt := crc32.ChecksumIEEE(ent[:t.NumEntradas*128])
	cab := func(este, outro, entradas int64) []byte {
		h := BufferAlinhado(int(t.Setor))
		copy(h, "EFI PART")
		le.PutUint32(h[8:], 0x00010000)
		le.PutUint32(h[12:], 92)
		le.PutUint64(h[24:], uint64(este))
		le.PutUint64(h[32:], uint64(outro))
		le.PutUint64(h[40:], uint64(2+ne))
		le.PutUint64(h[48:], uint64(total-2-ne))
		copy(h[56:], t.IDDisco[:])
		le.PutUint64(h[72:], uint64(entradas))
		le.PutUint32(h[80:], uint32(t.NumEntradas))
		le.PutUint32(h[84:], 128)
		le.PutUint32(h[88:], crcEnt)
		le.PutUint32(h[16:], crc32.ChecksumIEEE(h[:92]))
		return h
	}
	e := s0[446:462]
	copy(e, []byte{0, 0, 2, 0, 0xEE, 0xFF, 0xFF, 0xFF, 1, 0, 0, 0})
	n := total - 1
	if n > 0xFFFFFFFF {
		n = 0xFFFFFFFF
	}
	le.PutUint32(e[12:], uint32(n))

	for _, g := range []struct {
		b   []byte
		lba int64
	}{
		{ent, total - 1 - ne}, {cab(total-1, 1, total-1-ne), total - 1},
		{ent, 2}, {cab(1, total-1, 2), 1}, {s0, 0},
	} {
		if _, err := w.WriteAt(g.b, g.lba*t.Setor); err != nil {
			return fmt.Errorf("gravando a tabela GPT: %w", err)
		}
	}
	return nil
}
