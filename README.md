# Clonador de Disco

Copia um disco com o Windows em uso para outro disco (HD, SSD ou NVMe), sem desligar o PC e sem instalar nada.

![Tela principal](docs/tela.png)

![Durante a cópia](docs/copiando.png)

Criado por **Paulo** ([@pauloxphp](https://github.com/pauloxphp)).

## O que faz

- Congela os volumes com o VSS e copia só a parte usada do disco.
- **Destino menor:** o clone sai reduzido, desde que os dados caibam. A origem não é alterada.
- **Destino maior:** a partição do Windows é ampliada.
- Relê a cópia para comparar e, quando reduz, confere o clone com o chkdsk.
- Grava a tabela de partições por último: se cancelar ou falhar no meio, o destino fica vazio, nunca pela metade.
- A simulação testa tudo sem gravar nada.

> **Atenção:** todo o conteúdo do disco de destino é apagado. Nunca ligue a origem e o clone ao mesmo tempo.

Uso, problemas comuns e limites estão no [LEIA-ME.txt](LEIA-ME.txt).

## Requisitos

Windows 10 ou 11 de 64 bits (x64), como administrador.

## Compilar

Com Go 1.27 ou mais novo:

```bash
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui" -o ClonadorDeDisco.exe .
```

No Prompt do Windows, só o `go build` em diante. Para ver a tela com discos de mentira, acrescente `-tags demo`.

Os testes do motor rodam no Linux, como root, com `ntfs-3g`, `gdisk`, `fdisk`, `dosfstools` e `mtools`:

```bash
go test ./motor
```

## Como o código está dividido

| Arquivo | Função |
|---|---|
| `motor/` | Partições, NTFS, cópia e redução. Não depende do Windows. |
| `disco_windows.go`, `vss_windows.go` | Acesso aos discos e instantâneos (VSS). |
| `clone_windows.go` | Passo a passo do clone. |
| `janela_windows.go`, `telas_windows.go` | Janela e telas. |
| `demo_windows.go` | Discos de mentira para testar a tela. |

## Créditos

Copyright (c) 2026 Paulo (pauloxphp).

As chamadas ao VSS foram adaptadas do [restic](https://github.com/restic/restic), licença BSD de 2 cláusulas ([texto](LICENCA-restic.txt)).
