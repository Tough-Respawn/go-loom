package tools

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/prompt"
)

// pythonRegistry arme run_python sur un bac à sable initialisé comme celui d'une vraie
// session. uv est forcé hors ligne : aucun de ces tests ne doit toucher le réseau.
func pythonRegistry(t *testing.T, workspace, scratch string, timeout time.Duration, o PythonOptions) *Registry {
	t.Helper()
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv absent")
	}
	t.Setenv("UV_OFFLINE", "1")
	if err := prompt.InitScratch(scratch); err != nil {
		t.Fatal(err)
	}
	return NewRegistry(RunPython(workspace, scratch, timeout, o))
}

// pyLit rend une chaîne en littéral Python.
func pyLit(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// wheel écrit une roue Python minimale (un module `name` qui expose X = 42) : un paquet
// installable sans réseau ni étape de construction.
func wheel(t *testing.T, dir, name, requiresPython string) string {
	t.Helper()
	path := filepath.Join(dir, name+"-0.1-py3-none-any.whl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	info := name + "-0.1.dist-info/"
	files := [][2]string{
		{name + "/__init__.py", "X = 42\n"},
		{info + "METADATA", "Metadata-Version: 2.1\nName: " + name + "\nVersion: 0.1\nRequires-Python: " + requiresPython + "\n"},
		{info + "WHEEL", "Wheel-Version: 1.0\nGenerator: go-loom-test\nRoot-Is-Purelib: true\nTag: py3-none-any\n"},
	}
	record := ""
	for _, file := range files {
		w, err := zw.Create(file[0])
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(file[1]))
		sum := sha256.Sum256([]byte(file[1]))
		record += fmt.Sprintf("%s,sha256=%s,%d\n", file[0], base64.RawURLEncoding.EncodeToString(sum[:]), len(file[1]))
	}
	w, err := zw.Create(info + "RECORD")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte(record + info + "RECORD,,\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunPythonGuardsBeforeAnyProcess(t *testing.T) {
	root := t.TempDir()
	scratch := filepath.Join(root, "scratch")
	if err := prompt.InitScratch(scratch); err != nil {
		t.Fatal(err)
	}
	noUV := PythonOptions{UV: filepath.Join(root, "absent", "uv")}
	r := NewRegistry(RunPython(root, scratch, 5*time.Second, noUV))
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "erreur: donne 'code' (le Python à exécuter) ou 'path' (un script .py existant)."},
		{map[string]any{"code": "  \n"}, "erreur: donne 'code' (le Python à exécuter) ou 'path' (un script .py existant)."},
		{map[string]any{"code": "print(1)", "path": "a.py"}, "erreur: donne 'code' OU 'path', pas les deux"},
		{map[string]any{"code": "print(1)", "packages": []any{"--index-url=http://x"}}, "erreur: paquet refusé « --index-url=http://x »"},
		{map[string]any{"code": "import shutil\nshutil.rmtree('x')"}, "erreur: commande interdite par la politique de sécurité"},
		{map[string]any{"code": "print(1)"}, "erreur: uv est introuvable"},
	}
	for _, c := range cases {
		if got := r.Run("run_python", c.args); !strings.HasPrefix(got, c.want) {
			t.Errorf("%v : %q", c.args, got)
		}
	}
	if scripts, _ := filepath.Glob(filepath.Join(scratch, "run_*.py")); len(scripts) != 0 {
		t.Errorf("script écrit sans uv pour l'exécuter : %v", scripts)
	}
	orphan := NewRegistry(RunPython(root, "", 5*time.Second, noUV))
	if got := orphan.Run("run_python", map[string]any{"code": "print(1)"}); !strings.HasPrefix(got, "erreur: pas de bac à sable") {
		t.Errorf("sans bac à sable : %q", got)
	}
	spec := RunPython(root, scratch, time.Second, PythonOptions{})
	props := spec.Parameters["properties"].(map[string]any)
	for _, k := range []string{"code", "path", "packages"} {
		if props[k] == nil {
			t.Errorf("paramètre %s absent du schéma", k)
		}
	}
	if !strings.Contains(spec.Description, "session") || !strings.Contains(spec.Description, "packages") {
		t.Errorf("description : %q", spec.Description)
	}
}

func TestPackageList(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{nil, ""},
		{[]any{"pandas", " openpyxl>=3.1 ", ""}, "pandas|openpyxl>=3.1"},
		{"pandas openpyxl", "pandas|openpyxl"},
		{"pandas, matplotlib==3.9", "pandas|matplotlib==3.9"},
		{`["pandas", "requests"]`, "pandas|requests"},
		{[]any{"pandas", 3}, "pandas"},
	}
	for _, c := range cases {
		got, err := packageList(c.in)
		if err != nil || strings.Join(got, "|") != c.want {
			t.Errorf("%v : %q %v", c.in, got, err)
		}
	}
	if _, err := packageList([]any{"-e", "x"}); err == nil {
		t.Error("un drapeau doit être refusé")
	}
}

// Un dossier de projet local s'ajoute en mode éditable (le code modifié est vu sans
// réinstaller) ; un nom nu reste un paquet du registre, même si un dossier porte ce nom.
func TestAddCommands(t *testing.T) {
	ws := t.TempDir()
	for _, d := range []string{"lib", "pandas"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lib := filepath.Join(ws, "lib")
	if real, err := filepath.EvalSymlinks(lib); err == nil {
		lib = real
	}
	got := addCommands(ws, []string{"pandas", "./lib", "openpyxl>=3.1", filepath.Join(ws, "lib")})
	want := [][]string{{"add", "pandas", "openpyxl>=3.1"}, {"add", "--editable", lib, lib}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if got := addCommands(ws, []string{"./absent", "six"}); fmt.Sprint(got) != fmt.Sprint([][]string{{"add", "./absent", "six"}}) {
		t.Fatalf("chemin absent : %q", got)
	}
}

// Le bac à sable écrit par l'outil quand il manque est celui d'une session neuve : le
// relèvement de requires-python repose sur cette ligne d'origine.
func TestScratchProjectMatchesSessionInit(t *testing.T) {
	dir := t.TempDir()
	if err := prompt.InitScratch(dir); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
	if string(b) != scratchProject || !strings.Contains(scratchProject, defaultRequires) {
		t.Fatalf("pyproject de session %q, celui de l'outil %q", b, scratchProject)
	}
}

func TestRunPythonRunsCodeInSessionEnv(t *testing.T) {
	root := t.TempDir()
	ws, scratch := filepath.Join(root, "ws"), filepath.Join(root, "session", "scratch")
	write(t, filepath.Join(ws, ".env"), "API_KEY=sk-12345678\n")
	t.Setenv("LOOM_TEST_API_KEY", "jeton-sensible")
	r := pythonRegistry(t, ws, scratch, 60*time.Second, PythonOptions{})

	// Environnement et dossier courant de la session ; rien de uv dans la sortie.
	code := "import os, sys\n" +
		"print(os.path.samefile(os.getcwd(), " + pyLit(scratch) + "))\n" +
		"print(os.path.samefile(sys.prefix, " + pyLit(filepath.Join(scratch, ".venv")) + "))\n"
	if got := r.Run("run_python", map[string]any{"code": code}); got != "True\nTrue" {
		t.Fatalf("environnement : %q", got)
	}
	scripts, _ := filepath.Glob(filepath.Join(scratch, "run_*.py"))
	if len(scripts) != 1 {
		t.Fatalf("script gardé dans le bac à sable : %v", scripts)
	}
	if b, _ := os.ReadFile(scripts[0]); string(b) != code {
		t.Errorf("contenu du script : %q", b)
	}
	// Le même code ne crée pas un second fichier.
	r.Run("run_python", map[string]any{"code": code})
	if again, _ := filepath.Glob(filepath.Join(scratch, "run_*.py")); len(again) != 1 {
		t.Errorf("doublon de script : %v", again)
	}

	got := r.Run("run_python", map[string]any{"code": "print('avant')\nraise ValueError('boom')\n"})
	first, rest, _ := strings.Cut(got, "\n")
	if first != "erreur: exit 1 \u2014 ValueError: boom" || !strings.HasPrefix(rest, "avant\n--- stderr ---\nTraceback") ||
		!strings.Contains(rest, `run_`) || !strings.Contains(rest, `.py", line 2`) {
		t.Errorf("échec : %q", got)
	}
	if got := r.Run("run_python", map[string]any{"code": "x = 1\n"}); got != "(aucune sortie)" {
		t.Errorf("vide : %q", got)
	}
	env := "import os\nprint(os.environ.get('LOOM_TEST_API_KEY'), os.environ.get('PYTHONUTF8'), os.environ.get('MPLBACKEND'))\nprint('é sk-12345678')\n"
	if got := r.Run("run_python", map[string]any{"code": env}); got != "None 1 Agg\né <redacted>" {
		t.Errorf("env : %q", got)
	}
	got = r.Run("run_python", map[string]any{"code": "import paquet_absent_xyz.sous\n"})
	if !strings.HasPrefix(got, "erreur: exit 1 \u2014 ModuleNotFoundError: No module named 'paquet_absent_xyz'") ||
		!strings.Contains(strings.SplitN(got, "\n", 3)[1], `packages=["paquet_absent_xyz"]`) {
		t.Errorf("astuce module manquant : %q", got)
	}
}

func TestRunPythonRunsExistingScript(t *testing.T) {
	root := t.TempDir()
	ws, scratch := filepath.Join(root, "ws"), filepath.Join(root, "scratch")
	write(t, filepath.Join(ws, "outil.py"), "import os\nprint('ws', os.path.samefile(os.getcwd(), "+pyLit(scratch)+"))\n")
	r := pythonRegistry(t, ws, scratch, 60*time.Second, PythonOptions{})
	write(t, filepath.Join(scratch, "job.py"), "print('job')\n")

	if got := r.Run("run_python", map[string]any{"path": "job.py"}); got != "job" {
		t.Errorf("script du bac à sable : %q", got)
	}
	if got := r.Run("run_python", map[string]any{"path": filepath.Join(scratch, "job.py")}); got != "job" {
		t.Errorf("chemin absolu : %q", got)
	}
	if got := r.Run("run_python", map[string]any{"path": "outil.py"}); got != "ws True" {
		t.Errorf("script du dossier de travail : %q", got)
	}
	for _, p := range []string{"absent.py", "."} {
		if got := r.Run("run_python", map[string]any{"path": p}); !strings.HasPrefix(got, "erreur: script introuvable") {
			t.Errorf("%s : %q", p, got)
		}
	}
	if scripts, _ := filepath.Glob(filepath.Join(scratch, "run_*.py")); len(scripts) != 0 {
		t.Errorf("'path' ne copie pas le script : %v", scripts)
	}
}

// Les paquets demandés restent dans l'environnement de LA session, et seulement là.
func TestRunPythonPackagesBelongToTheSession(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "a", "scratch"), filepath.Join(root, "b", "scratch")
	whl := wheel(t, root, "loomdemo", ">=3.8")
	ra := pythonRegistry(t, root, a, 120*time.Second, PythonOptions{})
	rb := pythonRegistry(t, root, b, 120*time.Second, PythonOptions{})
	const use = "import loomdemo\nprint(loomdemo.X)\n"

	if got := ra.Run("run_python", map[string]any{"code": use, "packages": []any{whl}}); got != "42" {
		t.Fatalf("installation puis exécution : %q", got)
	}
	if got := ra.Run("run_python", map[string]any{"code": use}); got != "42" {
		t.Errorf("le paquet doit rester pour la session : %q", got)
	}
	if got := ra.Run("run_python", map[string]any{"code": use, "packages": []any{whl}}); got != "42" {
		t.Errorf("redemander un paquet présent : %q", got)
	}
	if got := rb.Run("run_python", map[string]any{"code": use}); !strings.HasPrefix(got, "erreur: exit 1 \u2014 ModuleNotFoundError") {
		t.Errorf("une autre session ne doit pas voir le paquet : %q", got)
	}
	pa, _ := os.ReadFile(filepath.Join(a, "pyproject.toml"))
	pb, _ := os.ReadFile(filepath.Join(b, "pyproject.toml"))
	if !strings.Contains(string(pa), "loomdemo") || strings.Contains(string(pb), "loomdemo") {
		t.Errorf("dépendances : a=%q b=%q", pa, pb)
	}

	got := ra.Run("run_python", map[string]any{"code": use, "packages": []any{"paquet-inexistant-loom-xyz"}})
	if !strings.HasPrefix(got, "erreur: installation impossible (uv add paquet-inexistant-loom-xyz)") {
		t.Errorf("paquet introuvable : %q", got)
	}
	if after, _ := os.ReadFile(filepath.Join(a, "pyproject.toml")); string(after) != string(pa) {
		t.Errorf("un ajout raté ne doit pas changer le projet : %q", after)
	}
}

// Vécu le 2026-12-18 : le bac à sable se déclare compatible Python >=3.11, donc uv
// refusait une bibliothèque qui exige 3.13 alors que l'interpréteur de la session est
// un 3.13 ; trois appels perdus avant que le modèle ne corrige le fichier à la main.
func TestRunPythonRaisesScratchPythonFloor(t *testing.T) {
	root := t.TempDir()
	probe := pythonRegistry(t, root, filepath.Join(root, "probe"), 120*time.Second, PythonOptions{})
	cur := probe.Run("run_python", map[string]any{"code": "import sys\nprint('%d.%d' % sys.version_info[:2])\n"})
	major, minor, _ := strings.Cut(cur, ".")
	if n, err := strconv.Atoi(minor); major != "3" || err != nil || n <= 11 {
		t.Skipf("interpréteur %q : pas plus récent que le plancher d'origine", cur)
	}
	whl := wheel(t, root, "loomrecent", ">="+cur)
	const use = "import loomrecent\nprint(loomrecent.X)\n"

	fresh := filepath.Join(root, "fresh")
	r := pythonRegistry(t, root, fresh, 120*time.Second, PythonOptions{})
	if got := r.Run("run_python", map[string]any{"code": use, "packages": []any{whl}}); got != "42" {
		t.Fatalf("bibliothèque qui exige Python %s : %q", cur, got)
	}
	if b, _ := os.ReadFile(filepath.Join(fresh, "pyproject.toml")); !strings.Contains(string(b), `requires-python = ">=`+cur+`"`) {
		t.Errorf("plancher non relevé : %q", b)
	}

	// Une valeur posée par quelqu'un d'autre n'est jamais réécrite.
	edited := filepath.Join(root, "edited")
	re := pythonRegistry(t, root, edited, 120*time.Second, PythonOptions{})
	custom := strings.Replace(scratchProject, defaultRequires, `requires-python = ">=3.11,<4"`, 1)
	write(t, filepath.Join(edited, "pyproject.toml"), custom)
	got := re.Run("run_python", map[string]any{"code": use, "packages": []any{whl}})
	if !strings.HasPrefix(got, "erreur: installation impossible") || !strings.Contains(got, "requires-python") {
		t.Errorf("projet modifié à la main : %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(edited, "pyproject.toml")); string(b) != custom {
		t.Errorf("projet réécrit : %q", b)
	}
}

func TestRunPythonOfflineAndCancel(t *testing.T) {
	root := t.TempDir()
	r := pythonRegistry(t, root, filepath.Join(root, "s1"), 60*time.Second, PythonOptions{Offline: true})
	code := "import os\nprint(os.environ.get('UV_OFFLINE'), os.environ.get('HTTPS_PROXY'))\n"
	if got := r.Run("run_python", map[string]any{"code": code}); got != "1 "+deadProxy {
		t.Errorf("session privée : %q", got)
	}

	cancel := make(chan struct{})
	sub := pythonRegistry(t, root, filepath.Join(root, "s2"), 60*time.Second, PythonOptions{Cancel: cancel})
	time.AfterFunc(3*time.Second, func() { close(cancel) })
	start := time.Now()
	got := sub.Run("run_python", map[string]any{"code": "import time\ntime.sleep(30)\n"})
	if got != "erreur: exécution interrompue \u2014 annulation de l'ouvrier demandée par l'utilisateur (processus et descendance tués)." || time.Since(start) > 20*time.Second {
		t.Errorf("annulation : %q", got)
	}
}

// Sous uv, python est un petit-enfant de go-loom : le délai doit tuer toute la chaîne.
func TestRunPythonTimeoutKillsWholeTree(t *testing.T) {
	if testing.Short() {
		t.Skip("lent")
	}
	root := t.TempDir()
	scratch := filepath.Join(root, "scratch")
	r := pythonRegistry(t, root, scratch, 6*time.Second, PythonOptions{})
	start := time.Now()
	got := r.Run("run_python", map[string]any{"code": spawnScript})
	took := time.Since(start)
	if !strings.HasPrefix(got, "erreur: le script n'a pas rendu la main après 6s et a été ARRÊTÉ (processus et descendance tués). ") || took > 20*time.Second {
		t.Fatalf("%s : %q", took, got)
	}
	time.Sleep(500 * time.Millisecond)
	for _, f := range []string{"child.pid", "grandchild.pid"} {
		b, err := os.ReadFile(filepath.Join(scratch, f))
		if err != nil {
			t.Fatalf("%s absent : le script n'a pas démarré à temps", f)
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if alive(pid) {
			exec.Command("taskkill", "/F", "/PID", strconv.Itoa(pid)).Run()
			t.Errorf("%s (pid %d) a survécu", f, pid)
		}
	}
}
