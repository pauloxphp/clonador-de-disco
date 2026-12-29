package motor

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"strings"
)

func paraCima(v, m int64) int64  { return (v + m - 1) / m * m }
func paraBaixo(v, m int64) int64 { return v / m * m }

// chsMax avisa que vale o endereço LBA, não o CHS.
var chsMax = [3]byte{0xFE, 0xFF, 0xFF}

// FaltaEspacoErro indica quanto a partição principal precisa encolher.
type FaltaEspacoErro struct{ Falta int64 }

func (e *FaltaEspacoErro) Error() string {
	return fmt.Sprintf("o destino é pequeno demais: faltam %s", Tam(e.Falta))
}

// Planejar monta a tabela do destino.
//
// As partições até a principal (a do Windows) mantêm a posição original, porque
// o boot depende dela. As seguintes só mudam de lugar quando é preciso: para o
// fim do disco se a principal for ampliada, ou para mais perto se faltar espaço.
// Com encolher, a principal diminui para caber num disco menor (ver Encolher).
// Os identificadores são os mesmos da origem, então o clone liga sem ajuste.
func Planejar(src *Tabela, tamanhoDestino, setorDestino int64, principal int, ampliar, encolher bool) (*Tabela, error) {
	if setorDestino != src.Setor {
		return nil, fmt.Errorf("setores de tamanhos diferentes (origem %d, destino %d bytes): clonagem direta impossível", src.Setor, setorDestino)
	}
	if len(src.Particoes) == 0 {
		return nil, fmt.Errorf("a origem não tem partições")
	}
	if principal < 0 || principal >= len(src.Particoes) {
		return nil, fmt.Errorf("partição principal inválida")
	}
	d := src.Clonar()
	d.TamanhoDisco = tamanhoDestino
	_, fim := d.Limites()

	cauda := d.Particoes[principal+1:]
	var soma int64
	for _, p := range cauda {
		soma += paraCima(p.Tamanho, MiB)
	}
	pp := &d.Particoes[principal]
	livre := fim - pp.Inicio
	if len(cauda) > 0 {
		livre = paraBaixo(fim, MiB) - soma - pp.Inicio
	}
	cabeIgual := d.Particoes[len(d.Particoes)-1].Fim() <= fim

	switch {
	case ampliar && livre >= pp.Tamanho+GiB:
		pp.Tamanho = paraBaixo(pp.Inicio+livre, MiB) - pp.Inicio
		if d.Estilo == MBR {
			pp.CHSFim = chsMax
		}
	case cabeIgual:
		return d, d.Validar()
	case livre < pp.Tamanho && encolher && livre >= 32*MiB:
		pp.Tamanho = paraBaixo(pp.Inicio+livre, MiB) - pp.Inicio
		if d.Estilo == MBR {
			pp.CHSFim = chsMax
		}
	case livre < pp.Tamanho:
		return nil, &FaltaEspacoErro{pp.Tamanho - livre}
	}
	pos := paraBaixo(fim, MiB) - soma
	for i := range cauda {
		cauda[i].Inicio = pos
		if d.Estilo == MBR {
			cauda[i].CHSIni, cauda[i].CHSFim = chsMax, chsMax
		}
		pos += paraCima(cauda[i].Tamanho, MiB)
	}
	return d, d.Validar()
}

// ComIDsTemporarios troca os identificadores por aleatórios, para o Windows
// aceitar montar o clone enquanto o original está ligado.
func (t *Tabela) ComIDsTemporarios() *Tabela {
	c := t.Clonar()
	novo := func() (g GUID) {
		rand.Read(g[:])
		g[7] = g[7]&0x0F | 0x40
		g[8] = g[8]&0x3F | 0x80
		return
	}
	c.IDDisco = novo()
	id := novo()
	c.Assinatura = binary.LittleEndian.Uint32(id[:]) | 1
	for i := range c.Particoes {
		c.Particoes[i].ID = novo()
		c.Particoes[i].Atributos |= AtributoSemLetra
	}
	return c
}

// Tam formata bytes para leitura, no padrão brasileiro.
func Tam(b int64) string {
	s := fmt.Sprintf("%.0f MB", float64(b)/float64(MiB))
	switch {
	case b >= 1024*GiB:
		s = fmt.Sprintf("%.2f TB", float64(b)/float64(1024*GiB))
	case b >= GiB:
		s = fmt.Sprintf("%.1f GB", float64(b)/float64(GiB))
	}
	return strings.Replace(s, ".", ",", 1)
}
