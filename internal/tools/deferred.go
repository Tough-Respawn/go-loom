package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// coreTools restent dans le préfixe même avec deferred_tools = true (OUT-08,
// `loom/tools/__init__.py:369-379`).
var coreTools = map[string]bool{
	"find_files": true, "search_text": true, "list_dir": true, "read_file": true, "write_file": true,
	"append_file": true, "edit_file": true, "run_shell": true, "run_python": true, "manage_todos": true,
}

// oneLine résume une description pour le catalogue de tool_search : première phrase,
// 180 caractères, sans point final.
func oneLine(desc string) string {
	first := strings.Join(strings.Fields(desc), " ")
	if i := strings.Index(first, ". "); i >= 0 {
		first = first[:i]
	}
	r := []rune(first)
	if len(r) > 180 {
		r = r[:180]
	}
	return strings.TrimRight(string(r), " .")
}

// toolSearch construit tool_search ; son catalogue est figé à la construction (OUT-08,
// `loom/tools/base.py:309-356`).
func (r *Registry) toolSearch() Spec {
	var names []any
	var lines []string
	for _, s := range r.specs {
		if r.deferred[s.Name] {
			names = append(names, s.Name)
			lines = append(lines, fmt.Sprintf("- %s — %s", s.Name, oneLine(s.Description)))
		}
	}
	catalogue := strings.Join(lines, "\n")
	if catalogue == "" {
		catalogue = "- aucun outil différé dans cette session"
	}
	return Spec{
		Name: "tool_search",
		Description: "Charge les schémas complets d'outils différés avant leur premier appel. " +
			"Tous les outils disponibles restent visibles ici ; appelle tool_search avec " +
			"les noms utiles, puis appelle ces outils normalement. Catalogue stable :\n" + catalogue,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"names": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string", "enum": names},
					"description": "Noms des outils dont charger le schéma complet.",
				},
			},
			"required": []any{"names"},
		},
		Run: r.runToolSearch,
	}
}

func (r *Registry) runToolSearch(args map[string]any) (string, error) {
	raw, _ := args["names"].([]any)
	seen := map[string]bool{}
	var names, unknown []string
	for _, v := range raw {
		n, ok := v.(string)
		if !ok {
			n = fmt.Sprint(v)
		}
		if n = strings.TrimSpace(n); n == "" || seen[n] {
			continue
		}
		seen[n] = true
		names = append(names, n)
		if !r.deferred[n] {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) > 0 {
		var known []string
		for _, s := range r.specs {
			if r.deferred[s.Name] {
				known = append(known, s.Name)
			}
		}
		return "", Errorf("outil(s) différé(s) inconnu(s) : %s. Choisis parmi : %s", strings.Join(unknown, ", "), strings.Join(known, ", "))
	}
	r.mu.Lock()
	for _, n := range names {
		r.loaded[n] = true
	}
	all := make([]string, 0, len(r.loaded))
	for n := range r.loaded {
		all = append(all, n)
	}
	r.mu.Unlock()
	if r.onLoaded != nil {
		sort.Strings(all)
		r.onLoaded(all)
	}
	type fn struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Parameters  any    `json:"parameters"`
	}
	payload := []fn{}
	for _, n := range names {
		s := r.byName[n]
		payload = append(payload, fn{s.Name, s.Description, stripInternal(s.Parameters)})
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		return "", err
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// Correctifs d'écriture activés par le profil d'un modèle (OUT-11,
// `loom/runtime/models_profile.py:23-79`).
var (
	writeFixes = map[string]*strings.Replacer{
		"normalize_quotes": strings.NewReplacer("’", "'", "‘", "'", "“", `"`, "”", `"`),
		"normalize_dashes": strings.NewReplacer("—", "-", "–", "-"),
	}
	fixedKeys = map[string][]string{
		"write_file": {"content"}, "append_file": {"content"}, "edit_file": {"old_string", "new_string"},
	}
	proseExt = map[string]bool{".md": true, ".markdown": true, ".txt": true, ".rst": true}
)

func applyFixes(fixes []string, tool string, args map[string]any) {
	p, _ := args["path"].(string)
	if len(fixes) == 0 || proseExt[strings.ToLower(filepath.Ext(p))] {
		return
	}
	for _, k := range fixedKeys[tool] {
		v, ok := args[k].(string)
		if !ok {
			continue
		}
		for _, f := range fixes {
			if rep := writeFixes[f]; rep != nil {
				v = rep.Replace(v)
			}
		}
		args[k] = v
	}
}
