package e2e

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

func call(id, name, args string) fakellm.Call {
	return fakellm.Call{ID: id, Name: name, Args: []string{args}}
}

// toolMessages rend le contenu des messages `tool` de la dernière requête reçue.
func toolMessages(fake *fakellm.Server) map[string]string {
	reqs := fake.Requests()
	out := map[string]string{}
	for _, m := range reqs[len(reqs)-1].Body["messages"].([]any) {
		msg := m.(map[string]any)
		if msg["role"] == "tool" {
			out[msg["tool_call_id"].(string)], _ = msg["content"].(string)
		}
	}
	return out
}

func chat(t *testing.T, base, message string) string {
	t.Helper()
	resp, err := http.PostForm(base+"chat", url.Values{"message": {message}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return string(raw)
}

// Outils web, calcul, date, notes et mémoire sur le binaire réel, faux modèle, aucun
// réseau : fetch_url vers la boucle locale est refusé par la garde SSRF.
func TestBinaryRunsCalcDateNotesMemoryAndSSRFGuard(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{
			call("c1", "calculate", `{"expression":"(55000-600)*0.2"}`),
			call("c2", "current_date", `{"until":"2999-01-01"}`),
			call("c3", "write_note", `{"note":"port=8765"}`),
			call("c4", "manage_todos", `{"todos":[{"content":"A","status":"completed"},{"content":"B","status":"wip"}]}`),
			call("c5", "fetch_url", `{"url":"http://127.0.0.1:1/"}`),
			call("c6", "remember", `{"text":"le build exige uv"}`),
		}},
		fakellm.Reply{Calls: []fakellm.Call{
			call("d1", "read_note", `{}`),
			call("d2", "recall", `{"query":"build uv"}`),
			call("d3", "remember", `{"text":"préfère les réponses courtes","kind":"user"}`),
		}},
		fakellm.Reply{Text: []string{"fini"}},
	)
	defer fake.Close()
	root := t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\n[memory]\nrecall_summarize = false\n", port, filepath.ToSlash(root)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))

	base := start(t, buildBinary(t), root)
	if sse := chat(t, base, "vas-y"); !strings.Contains(sse, `"type":"done"`) {
		t.Fatalf("flux : %s", sse)
	}
	reqs := fake.Requests()
	var names []string
	for _, tl := range reqs[0].Body["tools"].([]any) {
		names = append(names, tl.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "list_dir,read_file,calculate,current_date,web_search,fetch_url,watch_video,manage_todos,write_note,read_note,recall,remember" {
		t.Fatalf("outils armés : %v", names)
	}
	first := map[string]string{}
	for _, m := range reqs[1].Body["messages"].([]any) {
		if msg := m.(map[string]any); msg["role"] == "tool" {
			first[msg["tool_call_id"].(string)] = msg["content"].(string)
		}
	}
	checks := map[string]func(string) bool{
		"c1": func(s string) bool { return s == "(55000-600)*0.2 = 10880" },
		"c2": func(s string) bool {
			return strings.HasPrefix(s, "Now: ") && strings.Contains(s, "\nFrom today until Tuesday 2999-01-01 = ")
		},
		"c3": func(s string) bool { return s == "Notes (1) :\n1. port=8765" },
		"c4": func(s string) bool { return s == "Plan (1/2 fait) :\n[x] A\n[~] B" },
		"c5": func(s string) bool { return s == "erreur: hôte interdit (adresse interne/privée : 127.0.0.1)" },
		"c6": func(s string) bool { return s == "mémorisé (épisode cherchable via recall)." },
	}
	for id, ok := range checks {
		if !ok(first[id]) {
			t.Errorf("%s : %q", id, first[id])
		}
	}
	second := toolMessages(fake)
	if second["d1"] != "Notes (1) :\n1. port=8765" || second["d2"] != "Souvenirs pertinents :\n- le build exige uv  [remember]" ||
		second["d3"] != "consigné dans profile (mémoire durable always-on)." {
		t.Fatalf("second lot : %q", second)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "var", "identity", "USER.md")); string(b) != "préfère les réponses courtes\n" {
		t.Fatalf("USER.md : %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "var", "memory", "memory.db")); err != nil {
		t.Fatalf("base épisodique : %v", err)
	}
}

func TestBinarySearxngUsage(t *testing.T) {
	cmd := exec.Command(buildBinary(t), "searxng", "nope")
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 2 || string(out) != "usage : go-loom searxng [install|update|status|stop]\n" {
		t.Fatalf("err %v, sortie %q", err, out)
	}
}
