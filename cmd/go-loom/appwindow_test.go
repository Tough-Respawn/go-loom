package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"
)

// WEB-02 : [chat] browser s'il désigne un fichier existant, variables développées
// (%VAR% et $VAR) ; sinon la détection partagée avec check_page.
func TestBrowserPath(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "nav.exe")
	os.WriteFile(exe, []byte("x"), 0o755)
	t.Setenv("GOLOOM_NAV_DIR", dir)
	for _, pref := range []string{exe, "%GOLOOM_NAV_DIR%/nav.exe", "$GOLOOM_NAV_DIR/nav.exe"} {
		if got := browserPath(pref); filepath.Clean(got) != exe {
			t.Fatalf("browserPath(%q) = %q", pref, got)
		}
	}
	for _, pref := range []string{filepath.Join(dir, "absent.exe"), dir} {
		if got := browserPath(pref); got != browserPath("") {
			t.Fatalf("browserPath(%q) = %q, détection attendue", pref, got)
		}
	}
}

// WEB-02 : ordre de détection de la fenêtre, comme Loom : Brave, Edge, puis Chrome (un
// utilisateur de Brave retrouve son navigateur), avant la détection de check_page.
func TestAppBrowserOrder(t *testing.T) {
	if goruntime.GOOS != "windows" {
		t.Skip("emplacements Windows")
	}
	pf, local, pf86 := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("ProgramFiles", pf)
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("ProgramFiles(x86)", pf86)
	put := func(root, rel string) string {
		p := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("x"), 0o755)
		return p
	}
	chrome := put(pf, `Google\Chrome\Application\chrome.exe`)
	edge := put(pf86, `Microsoft\Edge\Application\msedge.exe`)
	if got := browserPath(""); got != edge {
		t.Fatalf("Edge avant Chrome attendu : %q", got)
	}
	brave := put(local, `BraveSoftware\Brave-Browser\Application\brave.exe`)
	if got := browserPath(""); got != brave {
		t.Fatalf("Brave d'abord attendu : %q", got)
	}
	os.Remove(brave)
	os.Remove(edge)
	if got := browserPath(""); got != chrome {
		t.Fatalf("Chrome en dernier attendu : %q", got)
	}
}

// Aucun navigateur : message avec l'URL, go-loom continue (pas d'arrêt).
func TestAppWindowWithoutBrowser(t *testing.T) {
	var out bytes.Buffer
	openAppWindow("", "http://127.0.0.1:1/", t.TempDir(), &out, func() { t.Error("arrêt demandé") })
	if !strings.Contains(out.String(), "aucun navigateur") || !strings.Contains(out.String(), "http://127.0.0.1:1/") {
		t.Fatalf("message : %q", out.String())
	}
}

// UI muette : abandon après le délai, sans lancer le navigateur.
func TestAppWindowWaitsForUI(t *testing.T) {
	old := readyTimeout
	readyTimeout = 300 * time.Millisecond
	defer func() { readyTimeout = old }()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	url := "http://" + ln.Addr().String() + "/"
	ln.Close() // port fermé : connexion refusée
	notExe := filepath.Join(t.TempDir(), "nav.txt")
	os.WriteFile(notExe, []byte("x"), 0o644)
	var out bytes.Buffer
	start := time.Now()
	openAppWindow(notExe, url, t.TempDir(), &out, func() { t.Error("arrêt demandé") })
	if !strings.Contains(out.String(), "l'UI n'a pas répondu") || strings.Contains(out.String(), "lancement") || time.Since(start) > 5*time.Second {
		t.Fatalf("message : %q (%v)", out.String(), time.Since(start))
	}
}

// UI prête (après des 503) mais navigateur impossible à lancer : message avec l'URL.
func TestAppWindowLaunchFailure(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits++; hits < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	notExe := filepath.Join(t.TempDir(), "nav.txt")
	os.WriteFile(notExe, []byte("x"), 0o644)
	var out bytes.Buffer
	profile := filepath.Join(t.TempDir(), "var", "browser-profile")
	openAppWindow(notExe, srv.URL+"/", profile, &out, func() { t.Error("arrêt demandé") })
	if hits < 3 || !strings.Contains(out.String(), "lancement impossible") || !strings.Contains(out.String(), srv.URL+"/") {
		t.Fatalf("%d requêtes, message : %q", hits, out.String())
	}
	if info, err := os.Stat(profile); err != nil || !info.IsDir() {
		t.Fatalf("profil dédié non créé : %v", err)
	}
}
