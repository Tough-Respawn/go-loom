package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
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
	// appMinLife : un lanceur sorti plus tôt a délégué (instance déjà ouverte, navigateur
	// non Chromium) : la fenêtre vit ailleurs, go-loom continue.
	appMinLife = 2 * time.Second
)

var winVar = regexp.MustCompile(`%([^%]+)%`)

// appBrowsers : ordre de Loom pour la fenêtre (WEB-02) : Brave, Edge, Chrome.
func appBrowsers() []string {
	if goruntime.GOOS != "windows" {
		return []string{"/usr/bin/brave-browser", "/usr/bin/microsoft-edge", "/usr/bin/google-chrome", "/usr/bin/chromium"}
	}
	pf, local, pf86 := os.Getenv("ProgramFiles"), os.Getenv("LOCALAPPDATA"), os.Getenv("ProgramFiles(x86)")
	brave, edge, chrome := `BraveSoftware\Brave-Browser\Application\brave.exe`, `Microsoft\Edge\Application\msedge.exe`, `Google\Chrome\Application\chrome.exe`
	var out []string
	for _, c := range [][2]string{{pf, brave}, {local, brave}, {pf86, edge}, {pf, edge}, {pf, chrome}, {local, chrome}} {
		if c[0] != "" {
			out = append(out, filepath.Join(c[0], c[1]))
		}
	}
	return out
}

// browserPath : [chat] browser s'il désigne un fichier existant (variables %VAR% et
// $VAR développées), sinon Brave, Edge, Chrome, sinon la détection de check_page (PATH,
// macOS).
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
	for _, c := range appBrowsers() {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return tools.FindBrowser()
}

// openAppWindow attend que url réponde 200 puis l'ouvre dans exe, profil dédié ;
// onClose s'exécute à la sortie du navigateur. Sans navigateur ou sans lancement
// possible : un message, go-loom continue sans fenêtre.
func openAppWindow(exe, url, profile string, out io.Writer, onClose func()) {
	const tag = "[loom] fenêtre d'application : "
	if exe == "" {
		fmt.Fprintf(out, "%saucun navigateur trouvé (Brave, Edge, Chrome ; [chat] browser pour un autre), ouvre %s\n", tag, url)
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
	started := time.Now()
	child, err := runtime.Spawn(cmd, func() {
		if time.Since(started) < appMinLife {
			fmt.Fprintf(out, "%sle navigateur a rendu la main aussitôt (instance déjà ouverte ?) : go-loom continue, ouvre %s\n", tag, url)
			return
		}
		onClose()
	})
	if err != nil {
		fmt.Fprintf(out, "%slancement impossible (%v), ouvre %s\n", tag, err, url)
		return
	}
	if child.AttachErr != nil {
		fmt.Fprintf(out, "%snon rattachée au Job Object, fermer la console ne la fermera pas (%v)\n", tag, child.AttachErr)
	}
	fmt.Fprintf(out, "[loom] fenêtre d'application ouverte (%s, pid %d) : la fermer arrête go-loom\n", filepath.Base(exe), cmd.Process.Pid)
}
