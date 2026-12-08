package tools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// TestMain : relancé avec GOLOOM_FAKE_BROWSER=silent, le binaire de test sert de faux
// navigateur qui démarre et ne répond jamais, comme un Chrome qu'une stratégie
// d'entreprise (RemoteDebuggingAllowed = 0) interdit de piloter.
//
// Avec GOLOOM_FAKE_PARENT, il joue un go-loom qui lance un enfant (tied : comme monitor
// et serve_and_check ; tree : comme run_shell ; browser : le Chrome de check_page),
// écrit son PID puis attend d'être tué.
func TestMain(m *testing.M) {
	if os.Getenv("GOLOOM_FAKE_BROWSER") == "silent" {
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}
	if mode := os.Getenv("GOLOOM_FAKE_PARENT"); mode != "" {
		fakeParent(mode)
	}
	os.Exit(m.Run())
}

func fakeParent(mode string) {
	var pid int
	switch mode {
	case "tied", "tree":
		self, _ := os.Executable()
		cmd := exec.Command(self)
		cmd.Env = append(os.Environ(), "GOLOOM_FAKE_PARENT=", "GOLOOM_FAKE_BROWSER=silent")
		start := startTree
		if mode == "tied" {
			start = startTied
		}
		if err := start(cmd); err != nil {
			fmt.Println("erreur :", err)
			os.Exit(1)
		}
		pid = cmd.Process.Pid
	case "browser":
		b, err := openBrowser(BrowserOptions{})
		if err != nil {
			fmt.Println("erreur :", err)
			os.Exit(1)
		}
		if c := chromedp.FromContext(b.ctx); c != nil && c.Browser != nil && c.Browser.Process() != nil {
			pid = c.Browser.Process().Pid // processus principal du navigateur
		}
	}
	fmt.Println(pid)
	time.Sleep(2 * time.Minute)
	os.Exit(0)
}

// Un navigateur muet est abandonné après le délai de lancement, avec un diagnostic,
// au lieu de bloquer l'outil (et le tour) pour toujours.
func TestOpenBrowserGivesUpOnSilentBrowser(t *testing.T) {
	t.Setenv("GOLOOM_FAKE_BROWSER", "silent")
	old := launchTimeout
	launchTimeout = time.Second
	t.Cleanup(func() { launchTimeout = old })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	b, err := openBrowser(BrowserOptions{ExecPath: exe})
	if b != nil {
		b.cancel()
	}
	if !errors.Is(err, errLaunch) || !strings.Contains(err.Error(), "n'a pas répondu en 1s") || !strings.Contains(err.Error(), "RemoteDebuggingAllowed") {
		t.Fatalf("erreur : %v", err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("abandon en %s", d)
	}
}

// Windows : check_page écarte les navigateurs dont une stratégie interdit le débogage à
// distance et essaie Brave en dernier ; FindBrowser (fenêtre --app) ne change pas.
func TestDrivableBrowserSkipsBlockedPolicy(t *testing.T) {
	if goruntime.GOOS != "windows" {
		t.Skip("emplacements Windows")
	}
	pf, local, pf86 := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", t.TempDir())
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
	brave := put(local, `BraveSoftware\Brave-Browser\Application\brave.exe`)
	blocked := map[string]bool{chrome: true, edge: true}
	old := debuggingBlocked
	debuggingBlocked = func(exe string) bool { return blocked[exe] }
	t.Cleanup(func() { debuggingBlocked = old })

	if got := FindBrowser(); got != chrome {
		t.Fatalf("FindBrowser : %q, Chrome attendu", got)
	}
	if got := DrivableBrowser(); got != brave {
		t.Fatalf("Chrome et Edge bloqués : %q, Brave attendu", got)
	}
	delete(blocked, edge)
	if got := DrivableBrowser(); got != edge {
		t.Fatalf("Edge permis : %q, Edge avant Brave attendu", got)
	}
	blocked[edge], blocked[brave] = true, true
	if got := DrivableBrowser(); got != "" {
		t.Fatalf("tous bloqués : %q", got)
	}
	// Des navigateurs présents mais tous bloqués : le dire, pas « navigateur introuvable ».
	_, err := openBrowser(BrowserOptions{})
	var te *Error
	if !errors.As(err, &te) || !strings.HasPrefix(te.Msg, "navigateur non pilotable : ") || !strings.Contains(te.Msg, "RemoteDebuggingAllowed") {
		t.Fatalf("tous bloqués : %v", err)
	}
}

// Clé de stratégie lue pour chaque navigateur (HKLM puis HKCU\SOFTWARE\Policies\<clé>).
func TestBrowserPolicyKey(t *testing.T) {
	for exe, want := range map[string]string{
		`C:\x\chrome.exe`:   `Google\Chrome`,
		`C:\x\MSEDGE.EXE`:   `Microsoft\Edge`,
		`C:\x\brave.exe`:    `BraveSoftware\Brave`,
		`C:\x\chromium.exe`: `Chromium`,
		`C:\x\autre.exe`:    "",
	} {
		if got := policyKey(exe); got != want {
			t.Errorf("%s : %q, attendu %q", exe, got, want)
		}
	}
}
