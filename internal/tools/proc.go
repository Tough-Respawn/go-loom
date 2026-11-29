package tools

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// trunc coupe s à n caractères.
func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// textOut décode une sortie de processus comme le mode texte de Python : UTF-8, octet
// invalide remplacé par U+FFFD, fins de ligne universelles (`\r\n` et `\r` -> `\n`).
func textOut(b []byte) string {
	s := string([]rune(string(b)))
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

var errTimeout = errors.New("délai dépassé")

// capture lance argv (sans shell) et rend stdout, stderr et le code de sortie ;
// errTimeout au-delà du délai, autre erreur si le lancement échoue.
func capture(dir string, timeout time.Duration, argv ...string) (stdout, stderr string, code int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second // un petit-enfant qui garde la sortie ne bloque pas
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	if ctx.Err() != nil {
		return "", "", -1, errTimeout
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return textOut(out.Bytes()), textOut(errb.Bytes()), exit.ExitCode(), nil
	}
	if err != nil {
		return "", "", -1, err
	}
	return textOut(out.Bytes()), textOut(errb.Bytes()), 0, nil
}
