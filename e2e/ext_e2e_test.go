package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// toolResults rend les messages tool de toutes les requêtes reçues : titre et réflexion
// tournent en fond après done et peuvent arriver en dernier.
func toolResults(fake *fakellm.Server) map[string]string {
	out := map[string]string{}
	for _, r := range fake.Requests() {
		msgs, _ := r.Body["messages"].([]any)
		for _, m := range msgs {
			if mm := m.(map[string]any); mm["role"] == "tool" {
				out[mm["tool_call_id"].(string)], _ = mm["content"].(string)
			}
		}
	}
	return out
}

// EXT-29, EXT-30, EXT-39, EXT-41 sur le binaire : ouvrier isolé, synthèse seule dans le
// contexte du parent, télémétrie diffusée et rejouée par la chronologie.
func TestBinaryDispatchAgent(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{call("p1", "dispatch_agent", `{"task":"liste les .py"}`)}}, // parent
		fakellm.Reply{Calls: []fakellm.Call{call("s1", "list_dir", `{}`)}},                             // ouvrier
		fakellm.Reply{Text: []string{"a.py"}},                                                          // ouvrier
		fakellm.Reply{Text: []string{"fini"}},                                                          // parent
	)
	defer fake.Close()
	root := t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\n", port, filepath.ToSlash(root)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\nstrong = false\n", fake.URL))
	writeFile(t, filepath.Join(root, "a.py"), "x")

	base := start(t, buildBinary(t), root)
	sse := chat(t, base, "délègue")
	for _, want := range []string{`"type":"subagent_start"`, `"type":"subagent_end"`, `"status":"completed"`, `"type":"tool_stream"`, `"type":"done"`} {
		if !strings.Contains(sse, want) {
			t.Fatalf("%s absent du flux : %s", want, sse)
		}
	}
	reqs := fake.Requests()
	sub := reqs[1].Body["messages"].([]any)
	if len(sub) != 2 || sub[1].(map[string]any)["content"] != "liste les .py" ||
		!strings.HasPrefix(sub[0].(map[string]any)["content"].(string), "You are a Loom sub-agent.") {
		t.Fatalf("contexte de l'ouvrier : %v", sub)
	}
	var names []string
	for _, tl := range reqs[1].Body["tools"].([]any) {
		names = append(names, tl.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	got := "," + strings.Join(names, ",") + ","
	for _, absent := range []string{"dispatch_agent", "run_workflow", "manage_todos", "use_skill", "write_note"} {
		if strings.Contains(got, ","+absent+",") {
			t.Fatalf("%s chez l'ouvrier : %s", absent, got)
		}
	}
	if !strings.Contains(got, ",run_shell,") || !strings.Contains(got, ",write_file,") {
		t.Fatalf("outils de l'ouvrier : %s", got)
	}
	if tool := toolResults(fake); tool["p1"] != "a.py" {
		t.Fatalf("résultat parent : %q", tool["p1"])
	}
	sid := sessionIDFromSSE(t, base)
	tl, err := http.Get(base + "session/" + sid + "/timeline")
	if err != nil {
		t.Fatal(err)
	}
	defer tl.Body.Close()
	raw, _ := io.ReadAll(tl.Body)
	if !strings.Contains(string(raw), "subagent_end") {
		t.Fatalf("chronologie sans subagent_end : %s", raw)
	}
}

// EXT-47, EXT-49, EXT-54 sur le binaire : script Starlark, agent() dont la synthèse
// reste dans le script, retour encadré.
func TestBinaryRunWorkflow(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{call("p1", "run_workflow", `{"path":"wf.py","args":"{\"n\": 41}"}`)}}, // parent
		fakellm.Reply{Text: []string{"bonjour"}}, // ouvrier
		fakellm.Reply{Text: []string{"fini"}},    // parent
	)
	defer fake.Close()
	root := t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\n", port, filepath.ToSlash(root)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\nstrong = false\n", fake.URL))
	writeFile(t, filepath.Join(root, "wf.py"), "meta = {\"name\": \"t\", \"description\": \"d\"}\n"+
		"def main(args):\n    r = agent(\"dis bonjour\")\n    return {\"n\": args[\"n\"] + 1, \"r\": r}\n")

	base := start(t, buildBinary(t), root)
	sse := chat(t, base, "lance le workflow")
	if !strings.Contains(sse, "workflow: t") || !strings.Contains(sse, `"type":"subagent_end"`) || !strings.Contains(sse, `"type":"done"`) {
		t.Fatalf("flux : %s", sse)
	}
	got := toolResults(fake)["p1"]
	if !strings.HasPrefix(got, "{\n  \"n\": 42,\n  \"r\": \"bonjour\"\n}") || !strings.Contains(got, "sous-agents du workflow 't'") {
		t.Fatalf("résultat : %q", got)
	}
}

// sessionIDFromSSE rend l'id de la session focus.
func sessionIDFromSSE(t *testing.T, base string) string {
	t.Helper()
	resp, err := http.Get(base + "sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Active string `json:"active"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.Active == "" {
		t.Fatal("aucune session active")
	}
	return out.Active
}

// EXT-01, EXT-03, EXT-04, EXT-11 sur le binaire : skills livrés écrits sur une
// installation neuve, skill utilisateur sans `name`, catalogue au prompt, use_skill.
func TestBinarySkills(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{call("c1", "use_skill", `{"name":"DEBUGGING"}`), call("c2", "use_skill", `{"name":"run_shell"}`)}},
		fakellm.Reply{Text: []string{"fini"}},
	)
	defer fake.Close()
	root := t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\nenabled = [\"list_dir\", \"use_skill\"]\n", port, filepath.ToSlash(root)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\nstrong = false\n", fake.URL))
	writeFile(t, filepath.Join(root, "var", "skills_user", "demo", "SKILL.md"), "---\ndescription: démo\n---\ncorps")

	base := start(t, buildBinary(t), root)
	if sse := chat(t, base, "bug"); !strings.Contains(sse, `"type":"done"`) {
		t.Fatalf("flux : %s", sse)
	}
	system := fake.Requests()[0].Body["messages"].([]any)[0].(map[string]any)["content"].(string)
	for _, line := range []string{"# Skills disponibles\n", "\n- code-review : ", "\n- debugging : ", "\n- trust-boundary : ", "\n- demo : démo"} {
		if !strings.Contains(system, line) {
			t.Fatalf("%q absent du prompt système", line)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "loom", "skills", "debugging", "SKILL.md")); err != nil {
		t.Fatalf("skill livré non écrit : %v", err)
	}
	tool := toolResults(fake)
	if !strings.HasPrefix(tool["c1"], "Base directory for this skill: ") || !strings.Contains(tool["c2"], "est un OUTIL, pas un skill") {
		t.Fatalf("use_skill : %q / %q", tool["c1"], tool["c2"])
	}
}
