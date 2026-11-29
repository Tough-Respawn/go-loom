// Package pluginguard porte la garde d'installation des plugins (SEC-18) : aucune
// option git injectée par un marketplace.json tiers, aucune évasion de dossier.
package pluginguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ResolveWithin résout rel sous base et refuse toute échappée ; what nomme le champ
// (`source`, `path`) dans le message (`loom/extend/plugins.py:239-248`).
func ResolveWithin(base, rel, what string) (string, error) {
	b, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	target := filepath.Clean(rel)
	if !filepath.IsAbs(target) {
		target = filepath.Join(b, strings.ReplaceAll(rel, `\`, string(filepath.Separator)))
	}
	// Liens résolus des deux côtés : un lien dans la marketplace ne sort pas non plus.
	if real, err := filepath.EvalSymlinks(b); err == nil {
		b = real
	}
	if real, err := filepath.EvalSymlinks(target); err == nil {
		target = real
	}
	if target != b && !strings.HasPrefix(target, b+string(filepath.Separator)) {
		return "", fmt.Errorf("%s sort du dossier autorisé : '%s'", what, rel)
	}
	return target, nil
}

func safeArg(value, what string) error {
	if strings.HasPrefix(value, "-") {
		r := []rune(value)
		return fmt.Errorf("%s invalide (commence par '-') : %s", what, string(r[:min(len(r), 60)]))
	}
	return nil
}

// GitTimeout borne chaque commande git.
var GitTimeout = 300 * time.Second

func git(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), GitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return "", errors.New("git introuvable (installe git)")
	case ctx.Err() != nil:
		return "", errors.New("git clone : délai dépassé")
	case err != nil:
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if r := []rune(msg); len(r) > 200 {
			msg = string(r[len(r)-200:])
		}
		return "", fmt.Errorf("git a échoué : %s", msg)
	}
	return strings.TrimSpace(out.String()), nil
}

// GitClone clone url en profondeur 1 dans dest (`--` avant l'URL), puis se place sur
// ref s'il est donné ; rend le SHA de HEAD (`loom/extend/plugins.py:128-170`).
func GitClone(url, dest, ref string) (string, error) {
	if err := safeArg(url, "url"); err != nil {
		return "", err
	}
	if ref != "" {
		if err := safeArg(ref, "ref"); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", err
	}
	if _, err := git("", "clone", "--depth", "1", "--", url, dest); err != nil {
		return "", err
	}
	if ref != "" {
		if _, err := git(dest, "fetch", "--depth", "1", "origin", ref); err != nil {
			return "", err
		}
		if _, err := git(dest, "checkout", ref, "--"); err != nil {
			return "", err
		}
	}
	return git(dest, "rev-parse", "HEAD")
}
