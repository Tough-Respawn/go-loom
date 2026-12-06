package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
)

var (
	gitBashShell = Shell{Kind: "git-bash", Path: `C:\Git\bin\bash.exe`}
	psShell      = Shell{Kind: "powershell", Path: "powershell"}
)

func TestShellArgvAndLabels(t *testing.T) {
	got := gitBashShell.Argv("ls")
	if strings.Join(got, "|") != `C:\Git\bin\bash.exe|-c|chcp.com 65001 >/dev/null 2>&1; python3() { python "$@"; }; ls` {
		t.Fatalf("git-bash : %q", got)
	}
	got = psShell.Argv("dir")
	want := "powershell|-NoProfile|-NonInteractive|-Command|try{[Console]::OutputEncoding=[System.Text.Encoding]::UTF8}catch{}; $OutputEncoding=[System.Text.Encoding]::UTF8; dir"
	if strings.Join(got, "|") != want {
		t.Fatalf("powershell : %q", got)
	}
	if got := (Shell{Kind: "pwsh", Path: "pwsh"}).Argv("x")[0]; got != "pwsh" {
		t.Fatalf("pwsh : %q", got)
	}
	if got := (Shell{Kind: "bash", Path: "/bin/bash"}).Argv("ls"); strings.Join(got, "|") != "/bin/bash|-lc|ls" {
		t.Fatalf("bash : %q", got)
	}
	labels := map[string]string{"pwsh": "PowerShell 7 (pwsh)", "powershell": "PowerShell", "bash": "bash", "git-bash": "bash (Git Bash)"}
	for kind, want := range labels {
		if got := (Shell{Kind: kind}).Label(); got != want {
			t.Errorf("%s : %q", kind, got)
		}
	}
	d := RunShell(".", time.Second, ShellOptions{Shell: psShell}).Description
	if d != "Runs a shell command (PowerShell) in the workspace and returns the exit code, stdout and stderr. Write for THAT shell only: PowerShell syntax, never unix-isms (ls|wc, grep, dir /b). To START-CHECK-STOP a web server (Next.js/Vite/Flask), use serve_and_check. The command must TERMINATE (no GUI or server loop: killed at the timeout). Destructive commands are refused." {
		t.Fatalf("description : %q", d)
	}
	if d := RunShell(".", time.Second, ShellOptions{Shell: gitBashShell}).Description; !strings.Contains(d, "(bash (Git Bash))") || !strings.Contains(d, "unix syntax, never PowerShell cmdlets") {
		t.Fatalf("description : %q", d)
	}
}

func TestDetectShellOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows seulement")
	}
	t.Setenv("LOOM_SHELL", "")
	s := detectShell()
	if s.Kind != "git-bash" || !strings.HasSuffix(strings.ToLower(s.Path), `\bin\bash.exe`) || strings.Contains(strings.ToLower(s.Path), "system32") {
		t.Fatalf("défaut : %+v", s)
	}
	t.Setenv("LOOM_SHELL", "PowerShell")
	if s := detectShell(); s.Kind != "powershell" && s.Kind != "pwsh" {
		t.Fatalf("LOOM_SHELL=powershell : %+v", s)
	}
	if l := osLabel(); l != "Windows 10" && l != "Windows 11" {
		t.Fatalf("osLabel : %q", l)
	}
}

func TestSystemBlock(t *testing.T) {
	got := systemBlock(gitBashShell, "Windows 11")
	if !strings.HasPrefix(got, "# Système\nTu tournes sur **Windows 11**. run_shell exécute du **bash (Git Bash)** : commandes unix") ||
		!strings.HasSuffix(got, "Ne réimplémente pas en shell ce qu'un outil dédié fait déjà (chercher, lister, lire un fichier).") {
		t.Fatalf("git-bash : %q", got)
	}
	if got := systemBlock(psShell, "Windows 10"); !strings.Contains(got, "run_shell exécute du **PowerShell**. N'écris JAMAIS d'unix") {
		t.Fatalf("powershell : %q", got)
	}
	if got := systemBlock(Shell{Kind: "bash", Path: "/bin/bash"}, "Ubuntu 24.04 LTS"); !strings.Contains(got, "run_shell exécute du **bash** (Ubuntu 24.04 LTS). Utilise") {
		t.Fatalf("bash : %q", got)
	}
}

func shellRegistry(t *testing.T, root string, sh Shell, timeout time.Duration) *Registry {
	t.Helper()
	if sh.Kind == "" {
		sh = DetectShell()
	}
	if _, err := exec.LookPath(sh.Path); err != nil {
		t.Skipf("shell %s absent", sh.Path)
	}
	return NewRegistry(RunShell(root, timeout, ShellOptions{Shell: sh}))
}

func TestRunShellGuardsBeforeAnyProcess(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "ran")
	r := NewRegistry(RunShell(root, 5*time.Second, ShellOptions{Shell: Shell{Kind: "bash", Path: "/nonexistent/bash"}}))
	cases := map[string]string{
		"rm -rf build":            "erreur: commande interdite par la politique de sécurité",
		"`check_page` index.html": "erreur: « check_page » est un OUTIL Loom, PAS une commande shell : ne le lance pas via run_shell. Appelle-le DIRECTEMENT comme outil, avec ses arguments (ex. check_page avec url=<chemin .html> ; format_code avec path=<fichier>). run_shell est réservé aux VRAIES commandes système (python, git, npm, …).",
		"  ":                      "erreur: argument 'command' manquant",
		"echo x > ran":            "erreur: impossible de lancer le shell : ",
	}
	for cmd, want := range cases {
		if got := r.Run("run_shell", map[string]any{"command": cmd}); !strings.HasPrefix(got, want) {
			t.Errorf("%q : %q", cmd, got)
		}
	}
	ps := NewRegistry(RunShell(root, 5*time.Second, ShellOptions{Shell: Shell{Kind: "powershell", Path: "/nonexistent/ps"}}))
	if got := ps.Run("run_shell", map[string]any{"command": "cd x && ls"}); got != "erreur: PowerShell 5.1 ne supporte pas '&&'/'||'. Utilise ';' entre les commandes (et teste $LASTEXITCODE), ou fais des appels run_shell séparés." {
		t.Errorf("garde && : %q", got)
	}
	for _, cmd := range []string{`node -e "a || b"`, "echo 'it''s && x'", "echo a `&& b"} {
		if got := ps.Run("run_shell", map[string]any{"command": cmd}); !strings.HasPrefix(got, "erreur: impossible de lancer le shell") {
			t.Errorf("%q devrait passer la garde : %q", cmd, got)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("un processus a été lancé")
	}
}

func TestErrorHeadAndHints(t *testing.T) {
	cases := map[string]string{
		"Traceback (most recent call last):\n  File x\nValueError: boom": "ValueError: boom",
		"warning: uv\nreal failure\nmore":                                "real failure",
		"warning: only":                                                  "warning: only",
		"":                                                               "commande échouée",
		"pkg.sub.KeyError x\nmodule.CustomException: y": "module.CustomException: y",
	}
	for in, want := range cases {
		if got := errorHead(in); got != want {
			t.Errorf("%q : %q", in, got)
		}
	}
	if got := unixHint("powershell", "grep x f", "grep : Le terme «grep» n'est pas reconnu"); got != "\nAstuce PowerShell : « grep » n'existe pas ici -> Select-String -Pattern <motif> <fichiers>" {
		t.Errorf("grep : %q", got)
	}
	if got := unixHint("powershell", "curl -sSL x", "Invoke-WebRequest : Impossible de trouver un paramètre"); !strings.HasPrefix(got, "\nAstuce PowerShell : « curl » est ici un alias d'Invoke-WebRequest") {
		t.Errorf("curl : %q", got)
	}
	if unixHint("git-bash", "grep x f", "not recognized") != "" || unixHint("powershell", "foo", "not recognized") != "" {
		t.Error("astuce hors PowerShell ou commande inconnue")
	}
}

func TestRedactSecrets(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, ".env"), "# API_KEY=commentaire\nAPI_KEY=\"sk-12345678\"\nUSER=bob\nTOKEN=abc\n")
	write(t, filepath.Join(root, ".env.local"), "export DATABASE_URL=postgres://u:p@h/db\n")
	t.Setenv("MY_SECRET", "  hunter22  ")
	in := "API_KEY=sk-12345678\nsk-12345678 hunter22 bob abc\n$env:GITHUB_TOKEN = ghp_x\nurl postgres://u:p@h/db"
	want := "API_KEY=<redacted>\n<redacted> <redacted> bob abc\n$env:GITHUB_TOKEN = <redacted>\nurl <redacted>"
	if got := redact(in, root); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestRunShellRealExecution(t *testing.T) {
	root := t.TempDir()
	r := shellRegistry(t, root, Shell{}, 60*time.Second)
	if _, err := exec.LookPath("python"); err == nil {
		got := r.Run("run_shell", map[string]any{"command": "echo a && python3 --version"})
		if !strings.HasPrefix(got, "a\nPython 3.") {
			t.Errorf("python3 : %q", got)
		}
		got = r.Run("run_shell", map[string]any{"command": `python -c "raise ValueError('boom')"`})
		if first := strings.SplitN(got, "\n", 2)[0]; !strings.HasPrefix(got, "erreur: exit 1") || !strings.HasSuffix(first, "ValueError: boom") {
			t.Errorf("erreur : %q", got)
		}
		t.Setenv("VIRTUAL_ENV", filepath.Join(root, "venv"))
		got = r.Run("run_shell", map[string]any{"command": `python -c "import os;print(os.environ.get('VIRTUAL_ENV'), os.environ.get('PYTHONUTF8'))"`})
		if got != "None 1" {
			t.Errorf("env : %q", got)
		}
	}
	start := time.Now()
	if got := r.Run("run_shell", map[string]any{"command": "read x; echo fin"}); got != "fin" || time.Since(start) > 20*time.Second {
		t.Errorf("stdin nul : %q", got)
	}
	if got := r.Run("run_shell", map[string]any{"command": "echo out; echo err >&2; exit 3"}); got != "erreur: exit 3 \u2014 err\nout\n--- stderr ---\nerr" {
		t.Errorf("exit 3 : %q", got)
	}
	if got := r.Run("run_shell", map[string]any{"command": "true"}); got != "(aucune sortie)" {
		t.Errorf("vide : %q", got)
	}
	if got := r.Run("run_shell", map[string]any{"command": "printf 'x%.0s' $(seq 9000)"}); got != strings.Repeat("x", 8000)+"\n...[tronqué]" {
		t.Errorf("troncature : %d", len(got))
	}
	write(t, filepath.Join(root, ".env"), "API_KEY=sk-12345678\n")
	if got := r.Run("run_shell", map[string]any{"command": "cat .env; echo sk-12345678"}); got != "API_KEY=<redacted>\n<redacted>" {
		t.Errorf("caviardage : %q", got)
	}
}

// alive dit si un processus tourne encore.
func alive(pid int) bool {
	if runtime.GOOS == "windows" {
		out, _ := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH").Output()
		return strings.Contains(string(out), " "+strconv.Itoa(pid)+" ")
	}
	return exec.Command("kill", "-0", strconv.Itoa(pid)).Run() == nil
}

const spawnScript = `import subprocess, sys, time, os
subprocess.Popen([sys.executable, "-c", "import os,time; open('grandchild.pid','w').write(str(os.getpid())); time.sleep(60)"])
open('child.pid', 'w').write(str(os.getpid()))
time.sleep(60)
`

// TestRunShellTimeoutKillsWholeTree lance un python qui lance un python, dépasse le
// délai, et vérifie qu'aucun des deux ne survit (OUT-30), sous chaque shell.
func TestRunShellTimeoutKillsWholeTree(t *testing.T) {
	if testing.Short() {
		t.Skip("lent")
	}
	if _, err := exec.LookPath("python"); err != nil {
		t.Skip("python absent")
	}
	shells := []Shell{DetectShell()}
	if runtime.GOOS == "windows" {
		shells = append(shells, psShell)
	}
	for _, sh := range shells {
		t.Run(sh.Kind, func(t *testing.T) {
			root := t.TempDir()
			write(t, filepath.Join(root, "spawn.py"), spawnScript)
			r := shellRegistry(t, root, sh, 4*time.Second)
			start := time.Now()
			got := r.Run("run_shell", map[string]any{"command": "python spawn.py"})
			took := time.Since(start)
			if !strings.HasPrefix(got, "erreur: « python spawn.py » n'a pas rendu la main après 4s et a été ARRÊTÉE (process et descendance tués). ") || took > 15*time.Second {
				t.Fatalf("%s : %q", took, got)
			}
			time.Sleep(500 * time.Millisecond)
			for _, f := range []string{"child.pid", "grandchild.pid"} {
				b, err := os.ReadFile(filepath.Join(root, f))
				if err != nil {
					t.Fatalf("%s absent : le script n'a pas démarré à temps", f)
				}
				pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
				if alive(pid) {
					exec.Command("taskkill", "/F", "/PID", strconv.Itoa(pid)).Run()
					t.Errorf("%s (pid %d) a survécu", f, pid)
				}
			}
		})
	}
}

// TestKillTreeAfterShellExit : le shell meurt avant sa descendance (Ctrl+C reçu par
// bash, lanceur qui rend la main) ; killTree doit encore tuer le reste de l'arbre.
// Vécu le 2026-11-30 : serveur de serve_and_check (python qui ignore Ctrl+C) survivant
// à l'arrêt de go-loom, son job libéré dès la mort du bash.
func TestKillTreeAfterShellExit(t *testing.T) {
	if _, err := exec.LookPath("python"); err != nil {
		t.Skip("python absent")
	}
	root := t.TempDir()
	write(t, filepath.Join(root, "launcher.py"), `import subprocess, sys
subprocess.Popen([sys.executable, "-c", "import os,time; open('grandchild.pid','w').write(str(os.getpid())); time.sleep(60)"])
`)
	argv := DetectShell().Argv("python launcher.py")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = root
	if err := startTree(cmd); err != nil {
		t.Fatal(err)
	}
	waitTree(cmd) // le shell et le lanceur sont finis, le petit-enfant tourne
	var pid int
	for deadline := time.Now().Add(10 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		b, _ := os.ReadFile(filepath.Join(root, "grandchild.pid"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	if pid == 0 || !alive(pid) {
		t.Fatalf("petit-enfant pas démarré (pid %d)", pid)
	}
	killTree(cmd)
	time.Sleep(500 * time.Millisecond)
	if alive(pid) {
		exec.Command("taskkill", "/F", "/PID", strconv.Itoa(pid)).Run()
		t.Errorf("petit-enfant (pid %d) a survécu à killTree après la fin du shell", pid)
	}
}

func TestRunShellPowerShellHintAndCancel(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows seulement")
	}
	root := t.TempDir()
	// PATH réduit à Windows : sans le grep de Git, comme sur un poste sans Git for Windows.
	sys := os.Getenv("SystemRoot")
	t.Setenv("PATH", filepath.Join(sys, "System32")+";"+filepath.Join(sys, "System32", "WindowsPowerShell", "v1.0"))
	r := shellRegistry(t, root, psShell, 60*time.Second)
	got := r.Run("run_shell", map[string]any{"command": "grep foo x.txt"})
	if !strings.HasPrefix(got, "erreur: exit 1 \u2014 ") || !strings.Contains(got, "\nAstuce PowerShell : « grep » n'existe pas ici -> Select-String") {
		t.Errorf("astuce : %q", got)
	}
	if got := r.Run("run_shell", map[string]any{"command": `Write-Output "a || b"`}); got != "a || b" {
		t.Errorf("|| cité : %q", got)
	}

	cancel := make(chan struct{})
	sub := NewRegistry(RunShell(root, 60*time.Second, ShellOptions{Shell: psShell, Cancel: cancel}))
	time.AfterFunc(time.Second, func() { close(cancel) })
	start := time.Now()
	got = sub.Run("run_shell", map[string]any{"command": "Start-Sleep 30"})
	if got != "erreur: commande interrompue \u2014 annulation de l'ouvrier demandée par l'utilisateur (processus et descendance tués)." || time.Since(start) > 15*time.Second {
		t.Errorf("annulation : %q", got)
	}
}

func TestChildEnvOffline(t *testing.T) {
	env := strings.Join(childEnv(true), "\n")
	for _, kv := range []string{"HTTP_PROXY=http://127.0.0.1:9", "HTTPS_PROXY=http://127.0.0.1:9", "ALL_PROXY=http://127.0.0.1:9",
		"NO_PROXY=localhost,127.0.0.1,::1", "NODE_USE_ENV_PROXY=1", "UV_OFFLINE=1", "PYTHONUTF8=1", "PYTHONIOENCODING=utf-8"} {
		if !strings.Contains("\n"+env+"\n", "\n"+kv+"\n") {
			t.Errorf("%s absent", kv)
		}
	}
	if strings.Contains(strings.Join(childEnv(false), "\n"), "UV_OFFLINE=1") && os.Getenv("UV_OFFLINE") == "" {
		t.Error("proxy mort hors session privée")
	}
}

// Une commande du modèle ne reçoit ni les secrets au nom sensible ni la clé d'un
// distant (OUT-27) : le caviardage ne l'empêcherait pas de les envoyer ailleurs.
func TestRunShellWithoutSecrets(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "models", "remote", "x")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	toml := "base_url = \"http://127.0.0.1:1/v1\"\nmodel = \"m\"\napi_key_env = \"LOOM_TEST_CLE\"\n"
	if err := os.WriteFile(filepath.Join(remote, "model.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TEST_CLE", "cle-du-distant")
	t.Setenv("LOOM_TEST_API_KEY", "jeton-sensible")
	t.Setenv("LOOM_TEST_NEUTRE", "garde")
	if c, err := config.Load(root); err != nil || len(c.Remotes) != 1 || c.Remotes[0].APIKey != "cle-du-distant" {
		t.Fatalf("distant non lu : %v", err)
	}
	got := shellRegistry(t, root, Shell{}, 30*time.Second).Run("run_shell",
		map[string]any{"command": `echo "[$LOOM_TEST_CLE][$LOOM_TEST_API_KEY][$LOOM_TEST_NEUTRE]"`})
	if !strings.Contains(got, "[][][garde]") {
		t.Errorf("secrets transmis à la commande : %q", got)
	}
}
