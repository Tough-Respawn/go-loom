package tools

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/permissions"
)

// Shell est le shell natif qui exécute run_shell (OUT-26).
type Shell struct {
	Kind string // git-bash | pwsh | powershell | bash
	Path string // exécutable
}

// Label rend le libellé annoncé au modèle.
func (s Shell) Label() string {
	return map[string]string{"pwsh": "PowerShell 7 (pwsh)", "powershell": "PowerShell", "bash": "bash", "git-bash": "bash (Git Bash)"}[s.Kind]
}

// Family rend "powershell" ou "posix".
func (s Shell) Family() string {
	if s.Kind == "pwsh" || s.Kind == "powershell" {
		return "powershell"
	}
	return "posix"
}

// Argv rend la ligne de commande qui exécute `command` (`loom/runtime/platform_info.py:72-91`).
func (s Shell) Argv(command string) []string {
	switch s.Kind {
	case "git-bash":
		// -c et non -lc : 60 ms contre 650 ; chcp : sortie des exe natifs en UTF-8 ;
		// python3 n'existe pas sous Windows.
		return []string{s.Path, "-c", `chcp.com 65001 >/dev/null 2>&1; python3() { python "$@"; }; ` + command}
	case "pwsh", "powershell":
		return []string{s.Path, "-NoProfile", "-NonInteractive", "-Command",
			"try{[Console]::OutputEncoding=[System.Text.Encoding]::UTF8}catch{}; $OutputEncoding=[System.Text.Encoding]::UTF8; " + command}
	}
	return []string{s.Path, "-lc", command}
}

// DetectShell détecte le shell une fois par processus.
var DetectShell = sync.OnceValue(detectShell)

func detectShell() Shell {
	if runtime.GOOS != "windows" {
		if p, err := exec.LookPath("bash"); err == nil {
			return Shell{"bash", p}
		}
		return Shell{"bash", "/bin/bash"}
	}
	if !strings.EqualFold(os.Getenv("LOOM_SHELL"), "powershell") {
		if b := gitBash(); b != "" {
			return Shell{"git-bash", b}
		}
	}
	if _, err := exec.LookPath("pwsh"); err == nil {
		return Shell{"pwsh", "pwsh"}
	}
	return Shell{"powershell", "powershell"}
}

// gitBash cherche le bash.exe de Git for Windows ; jamais le `bash` du PATH, qui est
// le lanceur WSL de System32.
func gitBash() string {
	var candidates []string
	if git, err := exec.LookPath("git"); err == nil {
		if real, err := filepath.EvalSymlinks(git); err == nil {
			git = real
		}
		dir := filepath.Dir(git)
		for range 3 {
			candidates = append(candidates, filepath.Join(dir, "bin", "bash.exe"))
			dir = filepath.Dir(dir)
		}
	}
	for _, e := range [][2]string{{"ProgramFiles", "Git"}, {"ProgramW6432", "Git"}, {"LOCALAPPDATA", `Programs\Git`}} {
		if v := os.Getenv(e[0]); v != "" {
			candidates = append(candidates, filepath.Join(v, e[1], "bin", "bash.exe"))
		}
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && info.Mode().IsRegular() {
			return c
		}
	}
	return ""
}

// SystemBlock rend le bloc « Système » du prompt, dérivé de la même détection
// (OUT-26, `loom/runtime/platform_info.py:93-126`).
func SystemBlock() string { return systemBlock(DetectShell(), osLabel()) }

func systemBlock(s Shell, label string) string {
	var conv string
	switch {
	case s.Family() == "powershell":
		conv = "run_shell exécute du **" + s.Label() + "**. N'écris JAMAIS d'unix " +
			"(`grep`, `ls`, `cat`, `find`, `wc`, `2>/dev/null`, `rm -rf`…) : ils " +
			"n'existent pas ici \u2014 utilise les cmdlets (`Get-ChildItem`, `Select-String`, " +
			"`Get-Content`, `Measure-Object`, `Remove-Item`). Variables `$env:VAR`. " +
			"Pas de `&&` ni `||` (PowerShell 5.1) : `;` entre les commandes, ou un appel " +
			"run_shell par commande. `python3` n'existe pas : `python`. `/tmp` n'existe " +
			"pas non plus, y compris DANS tes scripts (`open('/tmp/x')`, `save('/tmp/x')`) " +
			": écris tes sorties dans le bac à sable de la session."
	case s.Kind == "git-bash":
		conv = "run_shell exécute du **bash (Git Bash)** : commandes unix (`ls`, `grep`, " +
			"`cat`, `head`, `find`, `&&`, `||`, `2>/dev/null`…) et programmes Windows " +
			"(`python`, `uv`, `git`, `node`). PAS de cmdlets PowerShell. Chemins : écris " +
			"`C:/Users/...` (lecteur et barres obliques), compris par le shell, les autres " +
			"outils et tes scripts ; `/c/Users/...` ne marche que dans le shell. `cmd /c` " +
			"s'écrit `cmd //c`. Python est celui de Windows : dans tes scripts, `/tmp` " +
			"devient `C:\\tmp` ; écris tes sorties dans le bac à sable de la session."
	default:
		conv = "run_shell exécute du **bash** (" + label + "). Utilise les commandes unix " +
			"standard (`ls`, `grep`, `cat`, `find`, `sed`, `awk`, `rm`, `2>/dev/null`…), " +
			"chemins en `/`, variables `$VAR`. PAS de cmdlets PowerShell."
	}
	return "# Système\nTu tournes sur **" + label + "**. " + conv + " Ne réimplémente pas en " +
		"shell ce qu'un outil dédié fait déjà (chercher, lister, lire un fichier)."
}

// loomTools : noms d'outils Loom refusés comme premier mot d'une commande (OUT-28,
// `loom/tools/base.py:197-229`).
var loomTools = set("find_files", "search_text", "list_dir", "read_file", "read_image", "code_outline",
	"code_diagnostics", "calculate", "current_date", "web_search", "fetch_url", "watch_video", "check_page",
	"serve_and_check", "dispatch_agent", "run_workflow", "manage_todos", "write_note", "read_note", "recall",
	"remember", "use_skill", "list_plugins", "add_marketplace", "install_plugin", "write_file", "append_file",
	"edit_file", "format_code", "run_shell", "run_python", "monitor")

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// psChain détecte `&&` ou `||` hors chaînes PowerShell : le backtick échappe le
// caractère suivant, `”` est une apostrophe dans une chaîne simple.
func psChain(cmd string) bool {
	var quote byte
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case c == '`':
			i++
		case quote == '\'':
			if c == '\'' {
				if i+1 < len(cmd) && cmd[i+1] == '\'' {
					i++
				} else {
					quote = 0
				}
			}
		case quote == '"':
			if c == '"' {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case strings.HasPrefix(cmd[i:], "&&") || strings.HasPrefix(cmd[i:], "||"):
			return true
		}
	}
	return false
}

var unixEquiv = map[string]string{
	"grep":   "Select-String -Pattern <motif> <fichiers>",
	"sed":    "(Get-Content f) -replace 'a','b' | Set-Content f",
	"awk":    "Get-Content f | ForEach-Object { ($_ -split ' ')[0] }",
	"head":   "Get-Content f -TotalCount N   (ou | Select-Object -First N)",
	"tail":   "Get-Content f -Tail N",
	"wc":     "(Get-Content f | Measure-Object -Line).Lines",
	"touch":  "New-Item -ItemType File f   (ou : if (!(Test-Path f)) { New-Item f })",
	"which":  "(Get-Command nom).Source",
	"export": "$env:NOM = 'valeur'",
	"man":    "Get-Help <cmdlet>",
	"df":     "Get-PSDrive",
	"sudo":   "(pas de sudo : lance un terminal en administrateur)",
}

func firstWord(cmd string) string {
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return ""
	}
	return strings.ToLower(strings.Trim(f[0], "'\"`"))
}

// unixHint : équivalent PowerShell d'un unix-isme, après un vrai échec seulement (OUT-29).
func unixHint(kind, command, stderr string) string {
	if kind != "powershell" {
		return ""
	}
	low, first := strings.ToLower(stderr), firstWord(command)
	if (first == "curl" || first == "wget") && (strings.Contains(low, "paramètre") || strings.Contains(low, "parameter") || strings.Contains(low, "invoke-webrequest")) {
		return "\nAstuce PowerShell : « " + first + " » est ici un alias d'Invoke-WebRequest " +
			"(flags unix incompatibles) -> utilise curl.exe (le vrai curl) ou " +
			"Invoke-RestMethod -Uri <url>"
	}
	if !strings.Contains(low, "not recognized") && !strings.Contains(low, "commandnotfoundexception") && !strings.Contains(low, "pas reconnu") {
		return ""
	}
	if eq := unixEquiv[first]; eq != "" {
		return "\nAstuce PowerShell : « " + first + " » n'existe pas ici -> " + eq
	}
	return ""
}

var errorLine = regexp.MustCompile(`^[\w.]*(Error|Exception)\b`)

// errorHead : la dernière ligne `XxxError` (fin d'un traceback), sinon la première qui
// n'est pas un avertissement, 200 caractères.
func errorHead(text string) string {
	var lines []string
	for _, l := range splitLines(text) {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	hit := ""
	for i := len(lines) - 1; i >= 0 && hit == ""; i-- {
		if errorLine.MatchString(lines[i]) {
			hit = lines[i]
		}
	}
	for _, l := range lines {
		if hit != "" {
			break
		}
		if !strings.HasPrefix(strings.ToLower(l), "warning") {
			hit = l
		}
	}
	if hit == "" {
		hit = "commande échouée"
		if len(lines) > 0 {
			hit = lines[0]
		}
	}
	return trunc(hit, 200)
}

// Caviardage des secrets (SEC-10, `loom/tools/shell.py:47-55`, `shell.py:185-225`).
const sensitive = `(?:PASSWORD|PASSWD|SECRET|TOKEN|API_KEY|PRIVATE_KEY|CLIENT_SECRET|BASIC_AUTH|DATABASE_URL)`

var (
	sensitiveName       = regexp.MustCompile(`(?i)` + sensitive)
	sensitiveAssignment = regexp.MustCompile(`(?im)^(\s*(?:export\s+|\$env:)?[A-Z0-9_.-]*` + sensitive + `[A-Z0-9_.-]*\s*[:=]\s*)(.*)$`)
)

// secretValues : valeurs des variables d'environnement au nom sensible et des clés
// sensibles des `.env*` à la racine du dossier de travail ; jamais journalisées.
func secretValues(root string) []string {
	seen := map[string]bool{}
	add := func(v string) {
		if len([]rune(v)) >= 4 {
			seen[v] = true
		}
	}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" && sensitiveName.MatchString(k) {
			add(strings.TrimSpace(v))
		}
	}
	files, _ := filepath.Glob(filepath.Join(root, ".env*"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range splitLines(string([]rune(string(data)))) {
			line = strings.TrimSpace(line)
			k, v, ok := strings.Cut(line, "=")
			if line == "" || strings.HasPrefix(line, "#") || !ok || !sensitiveName.MatchString(k) {
				continue
			}
			add(strings.Trim(strings.TrimSpace(v), `"'`))
		}
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// redact remplace les secrets connus puis les valeurs d'affectations sensibles.
func redact(text, root string) string {
	if text == "" {
		return text
	}
	for _, v := range secretValues(root) {
		text = strings.ReplaceAll(text, v, "<redacted>")
	}
	return sensitiveAssignment.ReplaceAllString(text, "${1}<redacted>")
}

const deadProxy = "http://127.0.0.1:9"

// childEnv : environnement des commandes du modèle, sans le venv de go-loom ni les
// secrets (nom sensible de SEC-10, api_key_env des distants : le caviardage de la sortie
// n'empêche pas une commande de les envoyer ailleurs), UTF-8 forcé ; `offline` (session
// privée) ajoute le proxy mort (OUT-27, SEC-23).
func childEnv(offline bool) []string {
	windows := runtime.GOOS == "windows"
	same := func(a, b string) bool {
		if windows {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	var env []string
	var venv string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case same(k, "VIRTUAL_ENV"):
			venv = v
		case same(k, "VIRTUAL_ENV_PROMPT"), sensitiveName.MatchString(k), config.IsKeyEnv(k):
		default:
			env = append(env, kv)
		}
	}
	set := func(k, v string) {
		for i, kv := range env {
			if ek, _, _ := strings.Cut(kv, "="); same(ek, k) {
				env[i] = k + "=" + v
				return
			}
		}
		env = append(env, k+"="+v)
	}
	if venv != "" {
		norm := func(p string) string {
			if windows {
				return strings.ToLower(strings.ReplaceAll(p, "/", `\`))
			}
			return p
		}
		own := map[string]bool{norm(filepath.Join(venv, "Scripts")): true, norm(filepath.Join(venv, "bin")): true}
		for i, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			if !same(k, "PATH") {
				continue
			}
			var keep []string
			for _, p := range filepath.SplitList(v) {
				if !own[norm(strings.TrimRight(p, `\/`))] {
					keep = append(keep, p)
				}
			}
			env[i] = k + "=" + strings.Join(keep, string(os.PathListSeparator))
		}
	}
	set("PYTHONUTF8", "1")
	set("PYTHONIOENCODING", "utf-8")
	if offline {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			set(k, deadProxy)
			if !windows {
				set(strings.ToLower(k), deadProxy)
			}
		}
		set("NO_PROXY", "localhost,127.0.0.1,::1")
		set("NODE_USE_ENV_PROXY", "1")
		set("UV_OFFLINE", "1")
	}
	return env
}

// StartTree et KillTree exposent le démarrage d'un processus dans son propre arbre (Job
// Object sous Windows) et l'arrêt de tout l'arbre, comme run_shell (serveurs MCP, EXT-22).
func StartTree(cmd *exec.Cmd) error { return startTree(cmd) }

// KillTree tue un processus et sa descendance.
func KillTree(cmd *exec.Cmd) { killTree(cmd) }

// ShellOptions règle run_shell.
type ShellOptions struct {
	Shell   Shell           // zéro = DetectShell()
	Offline bool            // session privée : proxy mort (SEC-23)
	Cancel  <-chan struct{} // sous-agent : annulation ciblée de l'ouvrier (OUT-30)
}

// RunShell rend run_shell (OUT-26 à OUT-30).
func RunShell(workspace string, timeout time.Duration, o ShellOptions) Spec {
	sh := o.Shell
	if sh.Kind == "" {
		sh = DetectShell()
	}
	syntax := "unix syntax, never PowerShell cmdlets"
	if sh.Family() == "powershell" {
		syntax = "PowerShell syntax, never unix-isms (ls|wc, grep, dir /b)"
	}
	return Spec{
		Name: "run_shell",
		Description: "Runs a shell command (" + sh.Label() + ") in the workspace and " +
			"returns the exit code, stdout and stderr. Write for THAT shell only: " +
			syntax + ". To START-CHECK-STOP a web server (Next.js/Vite/Flask), use " +
			"serve_and_check. The command must TERMINATE (no GUI or server loop: " +
			"killed at the timeout). Destructive commands are refused.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "Shell command to run in the workspace."},
			},
			"required": []any{"command"},
		},
		Run: func(args map[string]any) (string, error) {
			return runShell(workspace, timeout, sh, o, strArg(args, "command"))
		},
	}
}

func runShell(workspace string, timeout time.Duration, sh Shell, o ShellOptions, command string) (string, error) {
	if command == "" {
		return "", Errorf("argument 'command' manquant")
	}
	if permissions.HardDenied(command, nil) {
		return "", Errorf("commande interdite par la politique de sécurité")
	}
	if first := firstWord(command); loomTools[first] {
		return "", Errorf("« %s » est un OUTIL Loom, PAS une commande shell : ne le lance pas "+
			"via run_shell. Appelle-le DIRECTEMENT comme outil, avec ses arguments "+
			"(ex. check_page avec url=<chemin .html> ; format_code avec path=<fichier>). "+
			"run_shell est réservé aux VRAIES commandes système (python, git, npm, …).", first)
	}
	if sh.Kind == "powershell" && psChain(command) {
		return "", Errorf("PowerShell 5.1 ne supporte pas '&&'/'||'. Utilise ';' entre les " +
			"commandes (et teste $LASTEXITCODE), ou fais des appels run_shell séparés.")
	}
	argv := sh.Argv(command)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = workspace
	cmd.Env = childEnv(o.Offline)
	stdout, stderr, end, err := runTree(cmd, timeout, o.Cancel)
	if err != nil {
		return "", Errorf("impossible de lancer le shell : %v", err)
	}
	switch end {
	case treeTimedOut:
		return fmt.Sprintf("erreur: « %s » n'a pas rendu la main après %ss et a été "+
			"ARRÊTÉE (process et descendance tués). Une commande qui ne se termine jamais "+
			"est presque toujours une appli à FENÊTRE (Tkinter/PyQt/jeu/GUI) ou un SERVEUR "+
			"qui tourne en boucle. run_shell ne peut NI afficher NI piloter une fenêtre : "+
			"NE RELANCE PAS cette commande à l'identique. Pour vérifier un programme à "+
			"interface, teste-le SANS lancer sa boucle d'événements (ex. "+
			"`python -c \"import minesweeper\"` pour confirmer qu'il se construit sans "+
			"erreur, ou un test des fonctions de logique), ou laisse l'utilisateur "+
			"l'ouvrir lui-même. Pour une page web servie par un SERVEUR (Next.js/Vite/Flask), utilise serve_and_check "+
			"(il demarre le serveur, verifie, puis l'arrete). Pour une page .html statique, utilise check_page.",
			trunc(command, 80), seconds(timeout)), nil
	case treeCancelled:
		return "erreur: commande interrompue \u2014 annulation de l'ouvrier demandée par l'utilisateur " +
			"(processus et descendance tués).", nil
	}
	out, errs := redact(stdout, workspace), redact(stderr, workspace)
	body := outputBody(out, errs)
	if code := cmd.ProcessState.ExitCode(); code != 0 {
		head := errs
		if head == "" {
			head = out
		}
		return fmt.Sprintf("erreur: exit %d \u2014 %s%s\n%s", code, errorHead(head), unixHint(sh.Kind, command, errs), body), nil
	}
	return body, nil
}

// Fin d'un processus lancé par runTree.
const (
	treeExited    = iota // sorti de lui-même : son code de sortie fait foi
	treeTimedOut         // délai dépassé, arbre tué
	treeCancelled        // annulation demandée, arbre tué
)

// runTree lance cmd dans son propre arbre de processus et attend sa fin, le délai ou
// l'annulation ; hors fin normale, toute la descendance est tuée (OUT-30). Rend les
// sorties décodées, sans leurs sauts de ligne de bord.
func runTree(cmd *exec.Cmd, timeout time.Duration, cancel <-chan struct{}) (stdout, stderr string, end int, err error) {
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := startTree(cmd); err != nil {
		return "", "", treeExited, err
	}
	done := make(chan struct{})
	go func() { waitTree(cmd); close(done) }()
	stop := func() {
		killTree(cmd)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		stop()
		return "", "", treeTimedOut, nil
	case <-cancel:
		stop()
		return "", "", treeCancelled, nil
	}
	return strings.Trim(textOut(out.Bytes()), "\r\n"), strings.Trim(textOut(errb.Bytes()), "\r\n"), treeExited, nil
}

// outputBody réunit stdout et stderr en un résultat d'outil, borné à 8000 caractères.
func outputBody(out, errs string) string {
	body := out
	switch {
	case out != "" && errs != "":
		body = out + "\n--- stderr ---\n" + errs
	case errs != "":
		body = errs
	case out == "":
		body = "(aucune sortie)"
	}
	if len([]rune(body)) > 8000 {
		body = trunc(body, 8000) + "\n...[tronqué]"
	}
	return body
}

// seconds écrit un délai en secondes, sans zéro inutile.
func seconds(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) }
