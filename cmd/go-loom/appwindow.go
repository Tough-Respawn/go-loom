package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/runtime"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Fenêtre d'application liée (WEB-02) : go-loom ouvre lui-même l'UI dans un profil
// navigateur dédié, donc un processus à lui, au lieu d'un onglet du navigateur déjà
// ouvert. Fermer la fenêtre arrête go-loom ; go-loom mort (console fermée, plantage),
// la fenêtre meurt avec lui comme le serveur modèle (runtime.Spawn : Job Object,
// Pdeathsig).

// Attente de l'UI avant d'ouvrir la fenêtre ; variables pour les tests.
var (
	readyPoll    = 400 * time.Millisecond
	readyTimeout = 90 * time.Second
)

var winVar = regexp.MustCompile(`%([^%]+)%`)

// browserPath : [chat] browser s'il désigne un fichier existant (variables %VAR% et
// $VAR développées), sinon la détection partagée avec check_page.
func browserPath(pref string) string {
	p := os.ExpandEnv(winVar.ReplaceAllStringFunc(pref, func(m string) string {
		if v, ok := os.LookupEnv(m[1 : len(m)-1]); ok {
			return v
		}
		return m
	}))
	if info, err := os.Stat(p); pref != "" && err == nil && !info.IsDir() {
		return p
	}
	return tools.FindBrowser()
}

// openAppWindow attend que url réponde 200 puis l'ouvre dans exe, profil dédié ;
// onClose s'exécute à la sortie du navigateur. Sans navigateur ou sans lancement
// possible : un message, go-loom continue sans fenêtre.
func openAppWindow(exe, url, profile string, out io.Writer, onClose func()) {
	const tag = "[loom] fenêtre d'application : "
	if exe == "" {
		fmt.Fprintf(out, "%saucun navigateur trouvé (Chrome, Chromium, Edge ; [chat] browser pour un autre), ouvre %s\n", tag, url)
		return
	}
	cl := http.Client{Timeout: 2 * time.Second}
	ready := false
	for deadline := time.Now().Add(readyTimeout); !ready && time.Now().Before(deadline); {
		if resp, err := cl.Get(url); err == nil {
			resp.Body.Close()
			ready = resp.StatusCode == http.StatusOK
		}
		if !ready {
			time.Sleep(readyPoll)
		}
	}
	if !ready {
		fmt.Fprintf(out, "%sl'UI n'a pas répondu en %d s, fenêtre non ouverte\n", tag, int(readyTimeout.Seconds()))
		return
	}
	os.MkdirAll(profile, 0o755)
	cmd := exec.Command(exe, "--app="+url, "--user-data-dir="+profile, "--no-first-run", "--no-default-browser-check",
		"--disable-background-mode", "--disable-session-crashed-bubble")
	child, err := runtime.Spawn(cmd, onClose)
	if err != nil {
		fmt.Fprintf(out, "%slancement impossible (%v), ouvre %s\n", tag, err, url)
		return
	}
	if child.AttachErr != nil {
		fmt.Fprintf(out, "%snon rattachée au Job Object, fermer la console ne la fermera pas (%v)\n", tag, child.AttachErr)
	}
	fmt.Fprintf(out, "[loom] fenêtre d'application ouverte (%s, pid %d) : la fermer arrête go-loom\n", filepath.Base(exe), cmd.Process.Pid)
}
