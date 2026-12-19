package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/permissions"
)

// scratchProject est le projet uv d'un bac à sable neuf, celui qu'écrit l'ouverture
// d'une session (prompt.InitScratch) ; defaultRequires en est la ligne d'origine.
const (
	defaultRequires = `requires-python = ">=3.11"`
	scratchProject  = "[project]\nname = \"loom-scratch\"\nversion = \"0\"\n" + defaultRequires + "\ndependencies = []\n"
)

// PythonOptions règle run_python.
type PythonOptions struct {
	Offline bool            // session privée : uv hors ligne et proxy mort (SEC-23)
	Cancel  <-chan struct{} // sous-agent : annulation ciblée de l'ouvrier (OUT-30)
	UV      string          // exécutable uv ; vide = celui du PATH
}

// RunPython rend run_python : du Python exécuté dans l'environnement uv du bac à sable
// de la session. Chaque session a le sien : ses dépendances ne touchent ni la machine
// ni les autres sessions, et disparaissent avec elle.
func RunPython(workspace, scratch string, timeout time.Duration, o PythonOptions) Spec {
	return Spec{
		Name: "run_python",
		Description: "Runs Python in THIS session's own Python environment (a uv project in the session " +
			"scratchpad) and returns stdout and stderr. Give the source in `code`, or `path` to run an " +
			"existing .py file. List in `packages` every third-party package the code imports: they are " +
			"installed into the session environment (never system-wide) and stay for the whole session. " +
			"The working directory is the scratchpad: relative paths you write land there; give absolute " +
			"paths for workspace files. Use it rather than `python -c` or pip in run_shell. The code must " +
			"TERMINATE (no window, no server loop: killed at the timeout); save a figure to a file " +
			"instead of showing it.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{"type": "string", "description": "Python source to run (a whole script)."},
				"path": map[string]any{"type": "string", "description": "Instead of code: an existing .py file to run " +
					"(a relative path is looked up in the scratchpad, then in the workspace)."},
				"packages": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "string"},
					"description": "Packages to add to the session environment first, PyPI names " +
						"(e.g. [\"pandas\", \"openpyxl\"]); a local project directory is added in editable mode.",
				},
			},
		},
		Run: func(args map[string]any) (string, error) {
			return runPython(workspace, scratch, timeout, o, args)
		},
	}
}

func runPython(workspace, scratch string, timeout time.Duration, o PythonOptions, args map[string]any) (string, error) {
	code, _ := args["code"].(string)
	path := strArg(args, "path")
	switch hasCode := strings.TrimSpace(code) != ""; {
	case !hasCode && path == "":
		return "", Errorf("donne 'code' (le Python à exécuter) ou 'path' (un script .py existant).")
	case hasCode && path != "":
		return "", Errorf("donne 'code' OU 'path', pas les deux : 'path' exécute un script existant tel quel.")
	}
	if permissions.PythonDenied(code, nil) {
		return "", Errorf("commande interdite par la politique de sécurité")
	}
	pkgs, err := packageList(args["packages"])
	if err != nil {
		return "", err
	}
	if scratch == "" {
		return "", Errorf("pas de bac à sable pour cette session : run_python n'a pas d'environnement où tourner.")
	}
	uv := o.UV
	if uv == "" {
		uv = "uv"
	}
	if uv, err = exec.LookPath(uv); err != nil {
		return "", Errorf("uv est introuvable : run_python en a besoin pour l'environnement Python de la session. " +
			"Dis à l'utilisateur d'installer uv (https://docs.astral.sh/uv/) ; en attendant, passe par run_shell " +
			"avec le Python de la machine.")
	}
	if err := ensureScratchProject(scratch); err != nil {
		return "", Errorf("bac à sable inutilisable (%s) : %v", scratch, err)
	}
	script := ""
	if path != "" {
		if script, err = findScript(scratch, workspace, path); err != nil {
			return "", err
		}
	} else {
		// Le script reste dans le bac à sable : le traceback pointe un vrai fichier, que
		// le modèle peut corriger (edit_file) et relancer par 'path'.
		sum := sha256.Sum256([]byte(code))
		script = filepath.Join(scratch, "run_"+hex.EncodeToString(sum[:4])+".py")
		if err := os.WriteFile(script, []byte(code), 0o644); err != nil {
			return "", Errorf("script non écrit dans le bac à sable : %v", err)
		}
	}
	env := append(childEnv(o.Offline), "MPLBACKEND=Agg") // sans écran : plt.show() ne bloque pas
	run := func(args ...string) (stdout, stderr string, code, end int, err error) {
		cmd := exec.Command(uv, append([]string{"--quiet", "--directory", scratch}, args...)...)
		cmd.Dir, cmd.Env = scratch, env
		if stdout, stderr, end, err = runTree(cmd, timeout, o.Cancel); err == nil && end == treeExited {
			code = cmd.ProcessState.ExitCode()
		}
		return redact(stdout, workspace), redact(stderr, workspace), code, end, err
	}
	stopped := func(end int, what string) string {
		if end == treeCancelled {
			return "erreur: exécution interrompue \u2014 annulation de l'ouvrier demandée par l'utilisateur " +
				"(processus et descendance tués)."
		}
		return what
	}

	for _, add := range addCommands(workspace, pkgs) {
		label := "uv " + strings.Join(add, " ")
		stdout, stderr, exit, end, err := run(add...)
		if err == nil && end == treeExited && exit != 0 && strings.Contains(stderr, "requires-python") && raisePythonFloor(scratch, run) {
			stdout, stderr, exit, end, err = run(add...)
		}
		switch {
		case err != nil:
			return "", Errorf("impossible de lancer uv : %v", err)
		case end != treeExited:
			return stopped(end, fmt.Sprintf("erreur: l'installation (%s) n'a pas fini après %ss et a été ARRÊTÉE. "+
				"Un gros paquet peut demander plus : relance le même appel (ce qui est déjà téléchargé reste en cache), "+
				"ou installe-le à part avec run_shell.", label, seconds(timeout))), nil
		case exit != 0:
			return fmt.Sprintf("erreur: installation impossible (%s) \u2014 le code n'a pas été exécuté.\n%s",
				label, outputBody(stdout, stderr)), nil
		}
	}

	stdout, stderr, exit, end, err := run("run", "python", script)
	switch {
	case err != nil:
		return "", Errorf("impossible de lancer uv : %v", err)
	case end != treeExited:
		return stopped(end, fmt.Sprintf("erreur: le script n'a pas rendu la main après %ss et a été ARRÊTÉ (processus et "+
			"descendance tués). Un script qui ne se termine jamais est presque toujours une FENÊTRE (Tkinter, PyQt, jeu) ou "+
			"un SERVEUR qui tourne en boucle : run_python ne peut NI afficher NI piloter une fenêtre. NE RELANCE PAS ce code "+
			"à l'identique. Teste la logique sans la boucle d'événements, enregistre une figure dans un fichier au lieu de "+
			"l'afficher, et pour un serveur web utilise serve_and_check.", seconds(timeout))), nil
	}
	body := outputBody(stdout, stderr)
	if exit != 0 {
		head := stderr
		if head == "" {
			head = stdout
		}
		return fmt.Sprintf("erreur: exit %d \u2014 %s%s\n%s", exit, errorHead(head), moduleHint(stderr), body), nil
	}
	return body, nil
}

// ensureScratchProject garantit le projet uv du bac à sable : sans pyproject.toml, uv
// exécuterait le script avec un Python de la machine, hors de l'environnement de session.
func ensureScratchProject(scratch string) error {
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(scratch, "pyproject.toml"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString(scratchProject)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// findScript résout 'path' : absolu tel quel, relatif dans le bac à sable (où vivent les
// scripts de la session) puis dans le dossier de travail.
func findScript(scratch, workspace, path string) (string, error) {
	for _, root := range []string{scratch, workspace} {
		p, err := resolvePath(root, path)
		if err != nil {
			return "", err
		}
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", Errorf("script introuvable : %s (cherché dans le bac à sable, puis dans le dossier de travail). "+
		"Donne son chemin complet, ou passe le source dans 'code'.", path)
}

// packageList lit 'packages' : une liste, ou une chaîne qu'un modèle a écrite à la
// place (liste JSON, noms séparés par des virgules ou des espaces). Un drapeau est
// refusé : la liste part telle quelle dans la ligne de commande de uv.
func packageList(v any) ([]string, error) {
	var raw []any
	switch t := v.(type) {
	case []any:
		raw = t
	case string:
		if json.Unmarshal([]byte(t), &raw) != nil {
			sep := func(r rune) bool { return r == ',' }
			if !strings.Contains(t, ",") {
				sep = func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' }
			}
			for _, p := range strings.FieldsFunc(t, sep) {
				raw = append(raw, p)
			}
		}
	}
	var out []string
	for _, x := range raw {
		s, _ := x.(string)
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		if strings.HasPrefix(s, "-") {
			return nil, Errorf("paquet refusé « %s » : 'packages' ne prend que des noms de paquets (ou un dossier de "+
				"projet local), pas d'option de uv.", s)
		}
		out = append(out, s)
	}
	return out, nil
}

// addCommands rend les `uv add` à lancer : les paquets du registre d'un côté, les
// dossiers de projets locaux de l'autre, en mode éditable (le code modifié est vu sans
// réinstaller ; uv refuse --editable sur un paquet du registre). Seul ce qui s'écrit
// comme un chemin est cherché sur le disque, relatif au dossier de travail.
func addCommands(workspace string, pkgs []string) [][]string {
	plain, local := []string{"add"}, []string{"add", "--editable"}
	for _, p := range pkgs {
		if filepath.IsAbs(p) || strings.HasPrefix(p, ".") || strings.HasPrefix(p, "~") || strings.ContainsAny(p, `/\`) {
			if abs, err := resolvePath(workspace, p); err == nil {
				if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
					local = append(local, abs)
					continue
				}
			}
		}
		plain = append(plain, p)
	}
	var out [][]string
	if len(plain) > 1 {
		out = append(out, plain)
	}
	if len(local) > 2 {
		out = append(out, local)
	}
	return out
}

// raisePythonFloor relève le requires-python d'origine du bac à sable à la version de
// l'interpréteur de son environnement, comme `uv init` l'aurait écrit. Le projet neuf
// se déclare compatible >=3.11 : uv résout alors pour 3.11 aussi et refuse toute
// dépendance qui exige plus récent, même quand l'interpréteur de la session convient.
// Une valeur déjà modifiée (par le modèle ou l'utilisateur) n'est jamais réécrite.
func raisePythonFloor(scratch string, run func(args ...string) (string, string, int, int, error)) bool {
	file := filepath.Join(scratch, "pyproject.toml")
	b, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(b), defaultRequires) {
		return false
	}
	out, _, exit, end, err := run("run", "python", "-c", "import sys; print('%d.%d' % sys.version_info[:2])")
	if err != nil || end != treeExited || exit != 0 {
		return false
	}
	version := strings.TrimSpace(out)
	major, minor, _ := strings.Cut(version, ".")
	if n, err := strconv.Atoi(minor); major != "3" || err != nil || n <= 11 {
		return false
	}
	raised := strings.Replace(string(b), defaultRequires, `requires-python = ">=`+version+`"`, 1)
	return os.WriteFile(file, []byte(raised), 0o644) == nil
}

var missingModule = regexp.MustCompile(`ModuleNotFoundError: No module named '([\w]+)`)

// moduleHint : après un import raté, la marche à suivre en un appel.
func moduleHint(stderr string) string {
	m := missingModule.FindStringSubmatch(stderr)
	if m == nil {
		return ""
	}
	return "\nAstuce : ce module manque à l'environnement de la session. Relance le même appel avec packages=[\"" + m[1] +
		"\"] (nom PyPI, parfois différent du module : PIL -> pillow, yaml -> pyyaml, cv2 -> opencv-python, " +
		"sklearn -> scikit-learn, bs4 -> beautifulsoup4)."
}
