package tools

import (
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestServeAndCheckValidationAndFailures(t *testing.T) {
	ws := t.TempDir()
	srv := NewServers()
	t.Cleanup(srv.StopAll)
	r := NewRegistry(ServeAndCheck(ws, srv, BrowserOptions{}))
	cases := map[string]map[string]any{
		"erreur: argument 'command' manquant (commande qui démarre le serveur, ex. 'npm run dev -- --port 3000'). Pour ARRETER un serveur, action='stop' (+ id).": {},
		"erreur: argument 'url' manquant (URL du serveur a vérifier, ex. 'http://127.0.0.1:3000')":                                                                {"command": "x"},
		"erreur: 'url' doit etre une URL http(s):// du serveur local":                                                                                             {"command": "x", "url": "index.html"},
		"erreur: commande interdite par la politique de securite":                                                                                                 {"command": "rm -rf /", "url": "http://127.0.0.1:1"},
		"erreur: url refusee : hote interdit (adresse speciale : 169.254.169.254)":                                                                                {"command": "x", "url": "http://169.254.169.254/"},
		"erreur: dossier de travail introuvable : " + filepath.Join(ws, "nope"):                                                                                   {"command": "x", "url": "http://127.0.0.1:1", "cwd": "nope"},
		"aucun serveur actif à arrêter.":                                                                                                                          {"action": "stop"},
		"aucun serveur suivi « srv9 ». Serveurs actifs : (aucun)":                                                                                                 {"action": "stop", "id": "srv9"},
	}
	for want, args := range cases {
		if got := r.Run("serve_and_check", args); got != want {
			t.Errorf("%v : %q", args, got)
		}
	}
	private := NewRegistry(ServeAndCheck(ws, srv, BrowserOptions{Offline: true}))
	if got := private.Run("serve_and_check", map[string]any{"command": "x", "url": "http://192.168.1.10:3000"}); got != "erreur: "+privateURLMsg {
		t.Errorf("session privée : %q", got)
	}

	busy, _ := net.Listen("tcp", "127.0.0.1:0")
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port
	got := r.Run("serve_and_check", map[string]any{"command": "sleep 1", "url": fmt.Sprintf("http://localhost:%d", port)})
	if got != fmt.Sprintf("erreur: le port %d est déjà occupé par un autre processus (ancien serveur encore vivant ?) : arrête-le, ou lance sur un autre port et passe l'url correspondante.", port) {
		t.Errorf("port occupé : %q", got)
	}

	write(t, filepath.Join(ws, ".env"), "API_KEY=sk-12345678\n")
	port = freeTCPPort(t)
	u := fmt.Sprintf("http://127.0.0.1:%d", port)
	got = r.Run("serve_and_check", map[string]any{"command": "echo cle sk-12345678; exit 3", "url": u})
	want := fmt.Sprintf("serve_and_check : le serveur s'est ARRETE tout seul (exit 3) avant d'ecouter sur 127.0.0.1:%d - démarrage en echec.\n--- sortie serveur ---\ncle <redacted>", port)
	if got != Untrusted(want, "page "+u) {
		t.Errorf("serveur mort :\n%s", got)
	}
	start := time.Now()
	got = r.Run("serve_and_check", map[string]any{"command": "sleep 30", "url": u, "ready_timeout": 1})
	if !strings.HasPrefix(got, fmt.Sprintf("serve_and_check : le port 127.0.0.1:%d n'a pas repondu en 5s. Verifie que la commande", port)) ||
		!strings.Contains(got, "\n--- sortie serveur ---\n(aucune sortie)") || time.Since(start) > 20*time.Second {
		t.Errorf("délai :\n%s", got)
	}
}

func TestServeAndCheckRealServer(t *testing.T) {
	needBrowser(t)
	py, err := exec.LookPath("python")
	if err != nil {
		t.Skip("python absent")
	}
	_ = py
	ws := t.TempDir()
	write(t, filepath.Join(ws, "index.html"), "<html><head><title>Accueil</title></head><body><h1>Bonjour</h1></body></html>")
	srv := NewServers()
	t.Cleanup(srv.StopAll)
	r := NewRegistry(ServeAndCheck(ws, srv, BrowserOptions{}), CheckPage(ws, BrowserOptions{}))
	port := freeTCPPort(t)
	u := fmt.Sprintf("http://127.0.0.1:%d", port)
	got := r.Run("serve_and_check", map[string]any{"command": fmt.Sprintf("python -m http.server %d --bind 127.0.0.1", port),
		"url": fmt.Sprintf("http://localhost:%d", port), "count_selectors": "h1"})
	if !strings.HasPrefix(got, fmt.Sprintf("serveur démarre, port %d prêt - verification de %s :\npage : 'Accueil' (%s)\nconsole : 0 erreur(s), 0 warning(s)\néléments : h1 x1\n", port, u, u)) ||
		!strings.Contains(got, "\n\n[serveur TOUJOURS ACTIF - id=srv1] Il reste lance : ") ||
		!strings.Contains(got, "serve_and_check(action='stop', id='srv1')") {
		t.Fatalf("start :\n%s", got)
	}
	if got := r.Run("check_page", map[string]any{"url": u}); !strings.HasPrefix(got, "page : 'Accueil' ("+u+")") {
		t.Fatalf("check_page sur le serveur vivant :\n%s", got)
	}
	if got := r.Run("serve_and_check", map[string]any{"command": "ignoré", "url": u}); !strings.HasPrefix(got, "serveur deja actif (id=srv1) sur "+u+" - verification :\npage : 'Accueil'") {
		t.Fatalf("réutilisation :\n%s", got)
	}
	if got := r.Run("serve_and_check", map[string]any{"action": "stop", "id": "srv1"}); got != "serveur srv1 ("+u+") arrêté." {
		t.Fatalf("stop : %q", got)
	}
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second); err == nil {
		c.Close()
		t.Fatal("port encore ouvert après stop")
	}

	srv.TTL = time.Millisecond
	r.Run("serve_and_check", map[string]any{"command": fmt.Sprintf("python -m http.server %d --bind 127.0.0.1", port), "url": u})
	if got := r.Run("serve_and_check", map[string]any{"action": "stop"}); got != "aucun serveur actif à arrêter." {
		t.Fatalf("expiration : %q", got)
	}
}
