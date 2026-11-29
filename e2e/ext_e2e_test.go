package e2e

import (
	"fmt"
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
