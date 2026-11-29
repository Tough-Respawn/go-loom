package web

import (
	"encoding/json"
	"net/url"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// workOptions arme manage_todos, write_note et read_note comme cmd/go-loom : sur la
// mémoire de la session, en mémoire seule sans elle (amorçage).
func workOptions(t *testing.T, fake *fakellm.Server) Options {
	o := testOptions(t, fake)
	o.NewTools = func(env ToolEnv) *tools.Registry {
		edit := env.Work
		if edit == nil {
			edit = (&tools.Work{}).Edit
		}
		return tools.NewRegistry(tools.ManageTodos(edit), tools.WriteNote(edit), tools.ReadNote(edit))
	}
	o.Enabled = []string{"manage_todos", "write_note", "read_note"}
	return o
}

// workReplies : un tour qui note et pose le plan, puis des tours qui relisent les notes.
func workReplies(rereads ...string) []fakellm.Reply {
	out := []fakellm.Reply{
		{Calls: []fakellm.Call{
			{ID: "c1", Name: "write_note", Args: []string{`{"note":"port=8765"}`}},
			{ID: "c2", Name: "manage_todos", Args: []string{`{"todos":[{"content":"A","status":"completed"},{"content":"B","status":"wip"}]}`}},
		}},
		{Text: []string{"noté"}},
	}
	for _, id := range rereads {
		out = append(out, fakellm.Reply{Calls: []fakellm.Call{{ID: id, Name: "read_note", Args: []string{`{}`}}}},
			fakellm.Reply{Text: []string{"relu"}})
	}
	return out
}

// toolResult rend le résultat d'outil d'id donné, vu par le modèle.
func toolResult(fake *fakellm.Server, id string) string {
	for _, r := range fake.Requests() {
		msgs, _ := r.Body["messages"].([]any)
		for _, m := range msgs {
			if mm := m.(map[string]any); mm["role"] == "tool" && mm["tool_call_id"] == id {
				s, _ := mm["content"].(string)
				return s
			}
		}
	}
	return ""
}

// workJSON rend les clés todos et notes de session.json, sérialisées.
func workJSON(t *testing.T, o Options, id string) (string, string) {
	t.Helper()
	c := conversation(t, o, id)
	todos, _ := json.Marshal(c["todos"])
	notes, _ := json.Marshal(c["notes"])
	return string(todos), string(notes)
}

const wantTodos = `[{"content":"A","status":"done"},{"content":"B","status":"in_progress"}]`

// MEM-06, OUT-44 : une note écrite au tour 1 est relue au tour 2 et le plan est dans
// session.json.
func TestWorkSurvivesTurns(t *testing.T) {
	fake := fakellm.Start(workReplies("d1")...)
	defer fake.Close()
	o := workOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	for _, m := range []string{"note", "relis"} {
		events(t, serve(h, chatReq(url.Values{"message": {m}, "session_id": {id}})))
	}
	if got := toolResult(fake, "d1"); got != "Notes (1) :\n1. port=8765" {
		t.Fatalf("read_note au tour 2 : %q", got)
	}
	if todos, notes := workJSON(t, o, id); todos != wantTodos || notes != `["port=8765"]` {
		t.Fatalf("session.json : todos %s, notes %s", todos, notes)
	}
}

// MEM-06, OUT-43, MEM-08 : un serveur neuf sur le même dossier de sessions retrouve le
// plan et les notes ; l'export puis l'import les copient.
func TestWorkSurvivesRestart(t *testing.T) {
	fake := fakellm.Start(workReplies("d1")...)
	defer fake.Close()
	o := workOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	events(t, serve(h, chatReq(url.Values{"message": {"note"}, "session_id": {id}})))
	waitBackground(h)

	h2 := New(o)
	events(t, serve(h2, chatReq(url.Values{"message": {"relis"}, "session_id": {id}})))
	if got := toolResult(fake, "d1"); got != "Notes (1) :\n1. port=8765" {
		t.Fatalf("read_note après redémarrage : %q", got)
	}
	if todos, notes := workJSON(t, o, id); todos != wantTodos || notes != `["port=8765"]` {
		t.Fatalf("session.json après redémarrage : todos %s, notes %s", todos, notes)
	}
	st := h2.(*server).store
	z, err := st.Export(id)
	if err != nil {
		t.Fatal(err)
	}
	imp, err := st.Import(z, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if todos, notes := workJSON(t, o, imp.ID); todos != wantTodos || notes != `["port=8765"]` {
		t.Fatalf("session importée : todos %s, notes %s", todos, notes)
	}
}

// MEM-09 : /reset efface le plan et les notes.
func TestResetClearsWork(t *testing.T) {
	fake := fakellm.Start(workReplies("d1")...)
	defer fake.Close()
	o := workOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	events(t, serve(h, chatReq(url.Values{"message": {"note"}, "session_id": {id}})))
	if todos, notes := workJSON(t, o, id); todos != wantTodos || notes != `["port=8765"]` {
		t.Fatalf("avant reset : todos %s, notes %s", todos, notes)
	}
	post(h, "/reset", nil)
	if todos, notes := workJSON(t, o, id); todos != "[]" || notes != "[]" {
		t.Fatalf("après reset : todos %s, notes %s", todos, notes)
	}
	events(t, serve(h, chatReq(url.Values{"message": {"relis"}, "session_id": {id}})))
	if got := toolResult(fake, "d1"); got != "(aucune note)" {
		t.Fatalf("read_note après reset : %q", got)
	}
}
