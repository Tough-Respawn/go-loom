package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

func schemaNames(r *Registry) string {
	var names []string
	for _, s := range r.Schemas() {
		names = append(names, s["function"].(map[string]any)["name"].(string))
	}
	return strings.Join(names, ",")
}

func TestDeferredToolNeedsToolSearchAndPrefixStaysFixed(t *testing.T) {
	outline := echoSpec("code_outline", map[string]any{"path": map[string]any{"type": "string"}}, "path")
	outline.Description = "Structural view of a PYTHON file: classes. Much cheaper."
	outline.Deferred = true
	var saved []string
	r := NewRegistryWith(Options{Loaded: nil, OnLoaded: func(n []string) { saved = n }},
		echoSpec("read_file", nil), outline)

	if got := schemaNames(r); got != "read_file,tool_search" {
		t.Fatalf("préfixe : %s", got)
	}
	ts := r.Schemas()[1]["function"].(map[string]any)
	wantDesc := "Charge les schémas complets d'outils différés avant leur premier appel. Tous les outils disponibles restent visibles ici ; " +
		"appelle tool_search avec les noms utiles, puis appelle ces outils normalement. Catalogue stable :\n" +
		"- code_outline — Structural view of a PYTHON file: classes"
	if ts["description"] != wantDesc {
		t.Fatalf("description tool_search :\n%q", ts["description"])
	}
	if !r.RequiresSchema("code_outline") || r.RequiresSchema("read_file") {
		t.Fatal("RequiresSchema")
	}
	want := "erreur: outil différé 'code_outline' — charge d'abord son schéma : tool_search(names=[\"code_outline\"])."
	if got := r.Run("code_outline", map[string]any{"path": "a.py"}); got != want {
		t.Fatalf("appel différé : %q", got)
	}

	got := r.Run("tool_search", map[string]any{"names": []any{"code_outline", " code_outline", ""}})
	var payload []map[string]any
	if err := json.Unmarshal([]byte(got), &payload); err != nil || len(payload) != 1 || payload[0]["name"] != "code_outline" ||
		payload[0]["description"] != outline.Description || !strings.HasPrefix(got, "[\n  {\n    \"name\"") {
		t.Fatalf("tool_search : %v\n%s", err, got)
	}
	if strings.Join(saved, ",") != "code_outline" {
		t.Fatalf("deferred_loaded persisté : %v", saved)
	}
	if got := r.Run("code_outline", map[string]any{"path": "a.py"}); got != "path=a.py" {
		t.Fatalf("après chargement : %q", got)
	}
	if got := schemaNames(r); got != "read_file,tool_search" {
		t.Fatalf("préfixe modifié après chargement : %s", got)
	}
	unknown := r.Run("tool_search", map[string]any{"names": "nope"})
	if unknown != "erreur: outil(s) différé(s) inconnu(s) : nope. Choisis parmi : code_outline" {
		t.Fatalf("nom inconnu : %q", unknown)
	}
}

func TestDeferredLoadedRestoredAndDeferAll(t *testing.T) {
	outline := echoSpec("code_outline", nil)
	outline.Deferred = true
	r := NewRegistryWith(Options{Loaded: []string{"code_outline"}}, outline)
	if r.RequiresSchema("code_outline") {
		t.Fatal("deferred_loaded de la session ignoré")
	}

	all := NewRegistryWith(Options{DeferAll: true}, echoSpec("read_file", nil), echoSpec("format_code", nil), echoSpec("run_shell", nil))
	if got := schemaNames(all); got != "read_file,run_shell,tool_search" {
		t.Fatalf("deferred_tools=true : %s", got)
	}
	if !strings.Contains(all.Run("format_code", map[string]any{}), "outil différé 'format_code'") {
		t.Fatal("format_code devrait être différé")
	}

	none := NewRegistryWith(Options{DeferAll: true}, echoSpec("read_file", nil))
	if !strings.HasSuffix(none.Schemas()[1]["function"].(map[string]any)["description"].(string), "\n- aucun outil différé dans cette session") {
		t.Fatal("catalogue vide")
	}
	if got := schemaNames(NewRegistry(echoSpec("read_file", nil))); got != "read_file" {
		t.Fatalf("sans outil différé, pas de tool_search : %s", got)
	}
}

func TestUnavailableToolExplains(t *testing.T) {
	r := NewRegistry(echoSpec("read_file", nil))
	r.MarkUnavailable("read_image", VisionUnavailable)
	if got := r.Run("read_image", map[string]any{"path": "a.png"}); got != "erreur: "+VisionUnavailable {
		t.Fatalf("%q", got)
	}
	if !strings.HasPrefix(VisionUnavailable, "ce modèle N'A PAS la vision : ") {
		t.Fatal(VisionUnavailable)
	}
}

func TestWriteFixesFromModelProfile(t *testing.T) {
	props := map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"},
		"old_string": map[string]any{"type": "string"}, "new_string": map[string]any{"type": "string"}}
	r := NewRegistryWith(Options{Fixes: []string{"normalize_quotes", "normalize_dashes", "inconnu"}},
		echoSpec("write_file", props), echoSpec("edit_file", props), echoSpec("read_file", props))
	if got := r.Run("write_file", map[string]any{"path": "a.py", "content": "x = ’a’ “b” — –"}); got != `content=x = 'a' "b" - - path=a.py` {
		t.Fatalf("a.py : %q", got)
	}
	if got := r.Run("write_file", map[string]any{"path": "a.MD", "content": "’"}); got != "content=’ path=a.MD" {
		t.Fatalf("prose intacte : %q", got)
	}
	if got := r.Run("edit_file", map[string]any{"path": "a.js", "old_string": "‘", "new_string": "”"}); got != `new_string=" old_string=' path=a.js` {
		t.Fatalf("edit : %q", got)
	}
	if got := r.Run("read_file", map[string]any{"path": "a.py", "content": "’"}); got != "content=’ path=a.py" {
		t.Fatalf("read_file non concerné : %q", got)
	}
}
