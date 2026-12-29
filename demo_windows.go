//go:build windows && demo

// Versão de demonstração (go build -tags demo): discos inventados e clone de
// mentira, para ver e testar a janela sem tocar em disco nenhum.
package main

import (
	"context"
	"errors"
	"os"
	"strconv"
	"time"

	"clonador/motor"
)

func init() {
	exigeAdmin = false
	obterDiscos, executarClone = discosDemo, cloneDemo
}

func guid(s string) (g motor.GUID) {
	h := func(i int) byte { v, _ := strconv.ParseUint(s[i:i+2], 16, 8); return byte(v) }
	for i, p := range []int{6, 4, 2, 0, 11, 9, 16, 14, 19, 21, 24, 26, 28, 30, 32, 34} {
		g[i] = h(p)
	}
	return
}

func discosDemo() []*Disco {
	time.Sleep(200 * time.Millisecond)
	tab := func(tam int64, est motor.Estilo, tipos []string, tams ...int64) *motor.Tabela {
		t := &motor.Tabela{Estilo: est, Setor: 512, TamanhoDisco: tam, NumEntradas: 128}
		pos := motor.MiB
		for i, x := range tams {
			p := motor.Particao{Slot: i, Inicio: pos, Tamanho: x, Tipo: guid(tipos[i])}
			t.Particoes = append(t.Particoes, p)
			pos += x
		}
		return t
	}
	vol := func(l, rot string, usado, ini int64, sis bool) *Volume {
		return &Volume{Nome: l, Letras: []string{l + `:\`}, Rotulo: rot, FS: "NTFS", Usado: usado, Inicio: ini, Partes: 1, Sistema: sis}
	}
	const M, G = motor.MiB, motor.GiB
	hd := &Disco{Num: 0, Modelo: "ST2000DM006-2DM164", Serie: "Z4Z0ABCD", Tipo: "SATA", Tamanho: 2000398934016, Setor: 512, TemWindows: true, TemBootWin: true}
	hd.Tabela = tab(hd.Tamanho, motor.GPT, []string{motor.TipoEFI, motor.TipoMSR, motor.TipoDados, motor.TipoRecuperacao}, 200*M, 16*M, hd.Tamanho/M*M-1300*M, 984*M)
	hd.Volumes = []*Volume{vol("C", "", 127*G, 217*M, true)}
	s1 := &Disco{Num: 1, Modelo: "CT240BX500SSD1", Serie: "2024E2A1", Tipo: "SATA", Tamanho: 240057409536, Setor: 512}
	s1.Tabela = tab(s1.Tamanho, motor.GPT, []string{motor.TipoMSR, motor.TipoDados}, 16*M, s1.Tamanho/M*M-20*M)
	s1.Volumes = []*Volume{vol("D", "Jogos", 210*G, 17*M, false)}
	s2 := &Disco{Num: 2, Modelo: "KINGSTON SA2000M8250G", Serie: "0026_B728_0000_0000.", Tipo: "NVMe", Barramento: 17, Tamanho: 250059350016, Setor: 512}
	s2.Tabela = tab(s2.Tamanho, motor.MBR, []string{motor.TipoDados}, s2.Tamanho/M*M-2*M)
	s2.Volumes = []*Volume{vol("E", "", 101*M, M, false)}
	ds := []*Disco{hd, s1, s2}
	if n, _ := strconv.Atoi(os.Getenv("DEMO_EXTRA")); n > 0 {
		for i := 0; i < n; i++ {
			x := &Disco{Num: uint32(3 + i), Modelo: "WDC WD40EZRZ-00GXCB0", Serie: "WD-" + strconv.Itoa(i), Tipo: "USB", Barramento: busUSB, Tamanho: 4000787030016, Setor: 512, ErroTabela: motor.ErrSemTabela}
			ds = append(ds, x)
		}
	}
	return ds
}

func cloneDemo(ctx context.Context, op *operacao, ev *eventos) (*resultado, error) {
	passo := 1500 * time.Millisecond
	if s, err := time.ParseDuration(os.Getenv("DEMO_PASSO")); err == nil {
		passo = s
	}
	const total = 1296 * motor.GiB / 10
	res := &resultado{simulado: op.simular, total: total, duracao: 687 * time.Second}
	ev.etapa(etCongelar)
	time.Sleep(passo)
	ev.etapa(etAnalisar)
	time.Sleep(passo)
	if op.simular {
		return res, nil
	}
	for _, e := range []etapa{etCopiar, etVerificar} {
		if e == etVerificar && !op.verificar {
			continue
		}
		ev.etapa(e)
		for i := int64(0); i <= 100; i++ {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			ev.progresso(total*i/100, total)
			time.Sleep(passo / 15)
		}
	}
	for _, e := range []etapa{etOrganizar, etMontado, etFinalizar} {
		ev.etapa(e)
		time.Sleep(passo)
	}
	if os.Getenv("DEMO_FALHA") != "" {
		return nil, errors.New("gravando no destino (posição 183500800): dispositivo não está pronto")
	}
	res.conferencias = []string{"Estrutura conferida pelo chkdsk, sem erros"}
	if op.verificar {
		res.conferencias = append(res.conferencias, "Dados relidos do disco novo e iguais aos copiados")
	}
	if os.Getenv("DEMO_AVISO") != "" {
		ev.aviso("C: usa BitLocker: o clone sai sem criptografia. Reative depois.")
	}
	return res, nil
}
