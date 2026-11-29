package tools

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// formatArgs rend une map triée par clé : « k=v k2=v2 ».
func formatArgs(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%v", k, m[k])
	}
	return strings.Join(parts, " ")
}

// echo renvoie les arguments reçus, pour observer la coercition.
func echoSpec(name string, props map[string]any, required ...string) Spec {
	req := make([]any, len(required))
	for i, r := range required {
		req[i] = r
	}
	return Spec{
		Name:        name,
		Description: "test",
		Parameters:  map[string]any{"type": "object", "properties": props, "required": req},
		Run: func(args map[string]any) (string, error) {
			return formatArgs(args), nil
		},
	}
}

func TestUnknownToolListsToolsAndSuggests(t *testing.T) {
	r := NewRegistry(echoSpec("read_file", nil), echoSpec("list_dir", nil))
	got := r.Run("read", map[string]any{})
	want := "erreur: outil inconnu 'read'. Tu voulais dire 'read_file' ? Outils disponibles : read_file, list_dir."
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestUnknownToolWithoutCloseMatch(t *testing.T) {
	r := NewRegistry(echoSpec("read_file", nil), echoSpec("list_dir", nil))
	got := r.Run("bash", map[string]any{"command": "ls"})
	want := "erreur: outil inconnu 'bash'. Outils disponibles : read_file, list_dir."
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestMissingRequiredSuggestsRename(t *testing.T) {
	props := map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}
	r := NewRegistry(echoSpec("write_file", props, "path", "content"))
	got := r.Run("write_file", map[string]any{"path": "a.txt", "contents": "x"})
	want := "erreur: arguments de 'write_file' invalides : 'content' manquant (tu as envoyé 'contents' ? renomme-le). Réémets l'appel corrigé (ne répète pas l'appel à l'identique)."
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestMissingRequiredWithTypeAndLeftovers(t *testing.T) {
	props := map[string]any{"path": map[string]any{"type": "string"}}
	r := NewRegistry(echoSpec("read_file", props, "path"))
	got := r.Run("read_file", map[string]any{"zzz": 1, "path": nil})
	want := "erreur: arguments de 'read_file' invalides : 'path' manquant (string attendu). Champs non reconnus fournis : zzz. Réémets l'appel corrigé (ne répète pas l'appel à l'identique)."
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestArgumentsNotAnObject(t *testing.T) {
	r := NewRegistry(echoSpec("list_dir", nil))
	got := r.Run("list_dir", []any{"x"})
	want := "erreur: arguments de 'list_dir' invalides (objet JSON attendu). Réémets l'appel."
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestCoercion(t *testing.T) {
	props := map[string]any{
		"n":    map[string]any{"type": "integer"},
		"m":    map[string]any{"type": "integer"},
		"f":    map[string]any{"type": "number"},
		"b":    map[string]any{"type": "boolean"},
		"s":    map[string]any{"type": "string"},
		"a":    map[string]any{"type": "array"},
		"one":  map[string]any{"type": "array"},
		"o":    map[string]any{"type": "object"},
		"mode": map[string]any{"type": "string", "enum": []any{"read_only", "full"}},
	}
	r := NewRegistry(echoSpec("t", props))
	got := r.Run("t", map[string]any{
		"n": "3", "m": 2.0, "f": "1.5", "b": " Oui ", "s": []any{"git", "status"},
		"a": "[1,2]", "one": "x", "o": `{"k":1}`, "mode": "Read-Only", "extra": "kept",
	})
	want := "a=[1 2] b=true extra=kept f=1.5 m=2 mode=read_only n=3 o=map[k:1] one=[x] s=git status"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestToolErrorAndPanicNeverEscape(t *testing.T) {
	r := NewRegistry(
		Spec{Name: "metier", Run: func(map[string]any) (string, error) { return "", Errorf("fichier introuvable : %s", "nope.txt") }},
		Spec{Name: "panne", Run: func(map[string]any) (string, error) { panic("boom") }},
	)
	if got := r.Run("metier", map[string]any{}); got != "erreur: fichier introuvable : nope.txt" {
		t.Fatalf("metier: %q", got)
	}
	if got := r.Run("panne", map[string]any{}); got != "erreur inattendue: boom" {
		t.Fatalf("panne: %q", got)
	}
}

func TestOK(t *testing.T) {
	cases := map[string]bool{
		"erreur: x": false, "erreur inattendue: y": false, "refusé par l'utilisateur": false,
		"différé : un seul write_file": false, "src/a.py": true,
	}
	for in, want := range cases {
		if OK(in) != want {
			t.Errorf("OK(%q) = %v", in, !want)
		}
	}
}

func TestSchemasStripInternalKeys(t *testing.T) {
	props := map[string]any{"mode": map[string]any{"type": "string", "enum": []any{"a"}, "x_aliases": map[string]any{"b": "a"}}}
	r := NewRegistry(echoSpec("t", props))
	s := r.Schemas()
	if len(s) != 1 || s[0]["type"] != "function" {
		t.Fatalf("schemas: %v", s)
	}
	fn := s[0]["function"].(map[string]any)
	if strings.Contains(formatArgs(fn), "x_aliases") {
		t.Fatalf("x_ key leaked: %v", fn)
	}
}
