// Package permissions décide, pour chaque appel d'outil, entre exécuter, demander ou
// refuser (SEC-01 à SEC-09). Pur : aucune entrée-sortie.
package permissions

import (
	"path"
	"regexp"
	"strings"
)

// Config est la section [permissions] (SEC-01).
type Config struct {
	Mode          string // allow | ask | allowlist | deny_all ; inconnu = ask
	AllowCommands []string
	AllowPaths    []string
	DenyCommands  []string
	DenyPaths     []string
}

// Decision est le verdict d'Evaluate : Action vaut "allow", "ask" ou "deny".
type Decision struct {
	Action string
	Reason string
}

// Refusal rend le résultat d'outil d'un refus de politique (SEC-04).
func (d Decision) Refusal() string { return "refusé par la politique de sécurité: " + d.Reason }

const (
	reasonCommand   = "commande interdite par la politique de sécurité"
	reasonDenyAll   = "mode deny_all"
	reasonHardPath  = "chemin protégé par la politique de sécurité (dossier système ou secrets)"
	reasonDenyPaths = "chemin protégé par la politique de sécurité (deny_paths)"
)

// Catégories (SEC-02, `loom/permissions.py:14-62`).
var (
	readTools = set("read_file", "read_image", "calculate", "current_date", "find_files",
		"search_text", "list_dir", "code_outline", "code_diagnostics", "web_search", "fetch_url",
		"watch_video", "check_page", "manage_todos", "use_skill", "list_plugins", "write_note",
		"read_note", "recall", "remember", "submit_result", "tool_search")
	shellTools  = set("run_shell", "run_python", "serve_and_check", "monitor")
	pluginTools = set("add_marketplace", "install_plugin")
	writeTools  = set("write_file", "append_file", "edit_file", "format_code")
	delegTools  = set("dispatch_agent", "run_workflow")
)

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// denyList : commandes irréversibles refusées dans tous les modes (SEC-07), réécrites
// sans lookahead pour RE2 (deux lignes par motif à deux drapeaux).
var denyList = compileAll(
	`\brm\s+(-[a-z]*\s+)*-?(rf|fr)\b`,
	`\brm\s+(-[a-z]*r[a-z]*\s+.*-[a-z]*f|-[a-z]*f[a-z]*\s+.*-[a-z]*r)`,
	`remove-item\b.*\brecurse\b.*\bforce\b`,
	`remove-item\b.*\bforce\b.*\brecurse\b`,
	`\b(ri|rm|del|rd|rmdir|erase)\b[^|;&]*\s-r(e|ec|ecu|ecur|ecurs|ecurse)?\b[^|;&]*\s-fo(r|rc|rce)?\b`,
	`\b(ri|rm|del|rd|rmdir|erase)\b[^|;&]*\s-fo(r|rc|rce)?\b[^|;&]*\s-r(e|ec|ecu|ecur|ecurs|ecurse)?\b`,
	`\b(rd|rmdir|del|erase)\b[^|;&]*\s/s\b`,
	`\b(del|erase)\b[^|;&]*\s/f\b`,
	`(^|[;&|(]\s*)format(\.com|\.exe)?\s+[a-z]:`,
	`\bmkfs`,
	`\bdd\s+if=`,
	`:\(\)\{`,
	`git\s+reset\s+--hard\b`,
	`git\s+clean\s+-[a-z]*f[a-z]*d|git\s+clean\s+-[a-z]*d[a-z]*f`,
)

// shellDeny : `shutdown` nu ne vaut que pour une commande ; en Python c'est un nom de
// méthode courant (exécuteur, socket, serveur).
var shellDeny = compileAll(`\bshutdown\b`)

// pythonDeny : ce que denyList ne peut pas lire dans du code Python.
// ponytail: détection par motif, contournable (arguments en liste, script passé par
// `path`, code généré) ; un vrai confinement demanderait un bac à sable.
var pythonDeny = compileAll(
	`\bshutdown(\.exe)?\s+[/-][a-z]`,
	`\brmtree\s*\(`,
)

// protectedPaths : dossiers système et secrets interdits en écriture (SEC-08).
var protectedPaths = compileAll(
	`^[a-z]:/windows(/|$)`,
	`^[a-z]:/program files( \(x86\))?(/|$)`,
	`^/(bin|sbin|boot|dev|proc|sys|usr|lib|lib64|etc)(/|$)`,
	`^/system(/|$)`,
	`/\.ssh/`,
	`/\.gnupg/`,
)

func compileAll(exprs ...string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(exprs))
	for i, e := range exprs {
		out[i] = regexp.MustCompile("(?i)" + e)
	}
	return out
}

func anyMatch(rxs []*regexp.Regexp, s string) bool {
	for _, rx := range rxs {
		if rx.MatchString(s) {
			return true
		}
	}
	return false
}

func containsFold(s string, frags []string, norm func(string) string) bool {
	low := strings.ToLower(s)
	for _, f := range frags {
		if strings.Contains(low, strings.ToLower(norm(f))) {
			return true
		}
	}
	return false
}

func slashes(s string) string { return strings.ReplaceAll(s, `\`, "/") }

// HardDenied dit si une commande tombe sous la deny-list dure ou un fragment de
// `extra` (deny_commands), sous-chaîne insensible à la casse (SEC-07).
func HardDenied(command string, extra []string) bool {
	return anyMatch(shellDeny, command) || denied(command, extra)
}

// PythonDenied applique la même barrière au code de `run_python`, qui n'a pas
// d'argument `command` (SEC-07).
func PythonDenied(code string, extra []string) bool {
	return anyMatch(pythonDeny, code) || denied(code, extra)
}

func denied(s string, extra []string) bool {
	return anyMatch(denyList, s) || containsFold(s, extra, func(s string) string { return s })
}

// ProtectedPath dit si l'écriture vers `p` est interdite : motif dur (SEC-08) ou
// fragment de `extra` (deny_paths), séparateurs ramenés à `/`.
func ProtectedPath(p string, extra []string) bool {
	hard, custom := protection(p, extra)
	return hard || custom
}

func protection(p string, extra []string) (hard, custom bool) {
	norm := slashes(p)
	return anyMatch(protectedPaths, norm), containsFold(norm, extra, slashes)
}

// chained : métacaractères qui enchaînent une autre commande ou redirigent. Une
// entrée d'allow_commands ne couvre que la commande qu'elle nomme (corrige le préfixe
// de Loom, où `git status; <n'importe quoi>` passait, SEC-09).
// chained : enchaînement, redirection ou sous-expression (bash `$(`, PowerShell `(`,
// `@(`, `{`) ; une commande listée ne passe sans demande qu'avec des arguments
// littéraux (SEC-09).
var chained = regexp.MustCompile("[;&|<>\r\n`(){}]")

func commandAllowlisted(command string, allow []string) bool {
	low := strings.ToLower(strings.TrimSpace(command))
	if chained.MatchString(low) {
		return false
	}
	for _, a := range allow {
		a = strings.ToLower(strings.TrimSpace(a))
		// L'entrée vaut pour la commande entière : `git status` n'autorise pas `git statusx`.
		if a != "" && (low == a || strings.HasPrefix(low, a+" ") || strings.HasPrefix(low, a+"\t")) {
			return true
		}
	}
	return false
}

func pathAllowlisted(rel string, allow []string) bool {
	norm := strings.Trim(path.Clean(slashes(rel)), "/")
	if norm == ".." || strings.HasPrefix(norm, "../") {
		return false
	}
	for _, a := range allow {
		a = strings.Trim(slashes(a), "/")
		if norm == a || strings.HasPrefix(norm, a+"/") {
			return true
		}
	}
	return false
}

// text lit un argument texte ; une liste est jointe par des espaces, comme la
// coercition des outils (OUT-02), pour juger la même commande que celle qui tournera.
func text(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case []any:
		parts := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.TrimSpace(strings.Join(parts, " "))
	}
	return ""
}

// byMode applique le mode à un outil à effet de bord ; `listed` sert au mode allowlist.
func byMode(cfg Config, listed func() (bool, string)) Decision {
	switch cfg.Mode {
	case "deny_all":
		return Decision{"deny", reasonDenyAll}
	case "allow":
		return Decision{Action: "allow"}
	case "allowlist":
		if listed == nil {
			return Decision{Action: "ask"}
		}
		if ok, why := listed(); !ok {
			return Decision{"ask", why}
		}
		return Decision{Action: "allow"}
	}
	return Decision{Action: "ask"}
}

// Evaluate décide allow, ask ou deny pour un appel d'outil (SEC-02). Les barrières
// dures (deny-list, chemins protégés) passent avant le mode. Un outil non classé (MCP
// compris) demande, sauf en deny_all ; lever l'ask d'un serveur MCP fiable revient à
// l'appelant (SEC-06).
func Evaluate(cfg Config, tool string, args map[string]any) Decision {
	switch {
	case readTools[tool]:
		return Decision{Action: "allow"}
	case shellTools[tool]:
		if action := text(args["action"]); tool == "monitor" && (action == "list" || action == "stop") {
			return Decision{Action: "allow"}
		}
		cmd := text(args["command"])
		hard := HardDenied(cmd, cfg.DenyCommands)
		if tool == "run_python" {
			hard = PythonDenied(text(args["code"]), cfg.DenyCommands)
		}
		if hard {
			return Decision{"deny", reasonCommand}
		}
		return byMode(cfg, func() (bool, string) {
			return commandAllowlisted(cmd, cfg.AllowCommands), "commande non listée"
		})
	case pluginTools[tool], delegTools[tool]:
		if cfg.Mode == "allowlist" {
			return Decision{Action: "ask"}
		}
		return byMode(cfg, nil)
	case writeTools[tool]:
		p := text(args["path"])
		if hard, custom := protection(p, cfg.DenyPaths); hard {
			return Decision{"deny", reasonHardPath}
		} else if custom {
			return Decision{"deny", reasonDenyPaths}
		}
		return byMode(cfg, func() (bool, string) { return pathAllowlisted(p, cfg.AllowPaths), "chemin non listé" })
	}
	if cfg.Mode == "deny_all" {
		return Decision{"deny", reasonDenyAll}
	}
	return Decision{Action: "ask"}
}
