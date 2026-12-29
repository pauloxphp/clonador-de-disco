//go:build windows

// Clonador de Disco: copia um disco do Windows em uso para outro disco.
//
// Criado por Paulo (pauloxphp). Copyright (c) 2026.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

const (
	versao     = "2.0"
	autor      = "Paulo (pauloxphp)"
	nomeClasse = "ClonadorDeDisco"
)

var (
	logMu  sync.Mutex
	logArq *os.File

	// A versão de demonstração troca estas duas por dados inventados.
	obterDiscos    = listarDiscos
	executarClone  = clonar
	exigeAdmin     = true
	tituloDaJanela = "Clonador de Disco"
)

func registrar(f string, a ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	if logArq != nil {
		fmt.Fprintf(logArq, "%s  %s\r\n", time.Now().Format("02/01/2006 15:04:05"), fmt.Sprintf(f, a...))
	}
}

func abrirLog() {
	nome := "clonador-" + time.Now().Format("2006-01-02-150405") + ".log"
	pastas := []string{os.TempDir()}
	if exe, err := os.Executable(); err == nil {
		pastas = []string{filepath.Dir(exe), os.TempDir()}
	}
	for _, p := range pastas {
		if f, err := os.Create(filepath.Join(p, nome)); err == nil {
			f.WriteString("\xEF\xBB\xBF") // para o Bloco de Notas acertar os acentos
			logArq = f
			debug.SetCrashOutput(f, debug.CrashOptions{}) // sem console, um defeito só aparece aqui
			return
		}
	}
}

func abrirRegistro() {
	if err := exec.Command("notepad.exe", logArq.Name()).Start(); err != nil {
		registrar("abrindo o registro: %v", err)
	}
}

func recado(s string) {
	windows.MessageBox(0, windows.StringToUTF16Ptr(s), windows.StringToUTF16Ptr(tituloDaJanela), windows.MB_ICONWARNING)
}

func main() {
	runtime.LockOSThread() // a janela pertence a esta thread
	windows.SetErrorMode(windows.SEM_FAILCRITICALERRORS)

	// Dois clones ao mesmo tempo poderiam escolher o mesmo destino.
	if _, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(`Global\ClonadorDeDisco`)); err == windows.ERROR_ALREADY_EXISTS {
		if h := u32("FindWindowW", w16(nomeClasse), 0); h != 0 {
			u32("ShowWindow", h, 9)
			u32("SetForegroundWindow", h)
		} else {
			recado("O Clonador de Disco já está aberto.")
		}
		return
	}
	if exigeAdmin && !windows.GetCurrentProcessToken().IsElevated() {
		recado("Abra como administrador: botão direito no programa > Executar como administrador.")
		return
	}
	abrirLog()
	registrar("Clonador de Disco %s, criado por %s", versao, autor)

	// O VSS fica numa thread só dele, configurada antes de a janela existir.
	tarefas := make(chan func(), 8)
	pronto := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		if err := prepararCOM(); err != nil {
			registrar("preparando o COM: %v", err)
		}
		close(pronto)
		for f := range tarefas {
			f()
		}
	}()
	<-pronto

	j := &janela{}
	a := novoAplicativo(j, tarefas)
	if err := j.abrir(tituloDaJanela); err != nil {
		registrar("abrindo a janela: %v", err)
		recado("Não foi possível abrir a janela: " + err.Error())
		return
	}
	a.carregar()
	j.rodar()
	registrar("fechado")
}
