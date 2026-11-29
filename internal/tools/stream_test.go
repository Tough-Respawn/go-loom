package tools

import (
	"context"
	"testing"
)

// Outil streamant (sous-agent, workflow) : même validation que Run, activité relayée.
func TestRunStream(t *testing.T) {
	var got []string
	spec := Spec{Name: "deleg", Parameters: map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}}},
		Run: func(map[string]any) (string, error) { return "", Errorf("pas streamé") },
		Stream: func(ctx context.Context, args map[string]any, emit Emit) (string, error) {
			emit("tool_stream", map[string]any{"text": "ligne"})
			if args["n"] != int64(3) {
				return "", Errorf("n=%v", args["n"])
			}
			return "synthèse", nil
		}}
	r := NewRegistry(spec, ListDir(t.TempDir()))
	if !r.Streaming("deleg") || r.Streaming("list_dir") || r.Streaming("absent") {
		t.Fatal("Streaming")
	}
	out := r.RunStream(context.Background(), "deleg", map[string]any{"n": "3"}, func(typ string, f map[string]any) { got = append(got, typ+":"+f["text"].(string)) })
	if out != "synthèse" || len(got) != 1 || got[0] != "tool_stream:ligne" {
		t.Fatalf("out=%q événements=%v", out, got)
	}
	if out := r.RunStream(context.Background(), "inconnu", map[string]any{}, nil); out[:22] != "erreur: outil inconnu " {
		t.Fatalf("inconnu : %q", out)
	}
	panicky := NewRegistry(Spec{Name: "p", Stream: func(context.Context, map[string]any, Emit) (string, error) { panic("boom") }})
	if out := panicky.RunStream(context.Background(), "p", map[string]any{}, func(string, map[string]any) {}); out != "erreur inattendue: boom" {
		t.Fatalf("panique : %q", out)
	}
}
