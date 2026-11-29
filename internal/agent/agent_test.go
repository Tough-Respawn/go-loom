package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

func newAgent(t *testing.T, fake *fakellm.Server) (*Agent, string) {
	t.Helper()
	root := t.TempDir()
	return &Agent{
		Client:   &llm.Client{BaseURL: fake.URL},
		Model:    "fake",
		System:   "SYSTEM",
		Tools:    tools.NewRegistry(tools.ListDir(root), tools.ReadFile(root, 40000)),
		MaxIters: 500,
		Limits:   DefaultLimits(),
	}, root
}

// fakeTool est un outil de test sans schéma contraignant.
func fakeTool(name string, run func(args map[string]any) (string, error)) tools.Spec {
	return tools.Spec{Name: name, Description: name, Parameters: map[string]any{"type": "object", "properties": map[string]any{}}, Run: run}
}

// withTools remplace les outils de l'agent (list_dir et read_file réels en tête).
func withTools(a *Agent, root string, specs ...tools.Spec) {
	a.Tools = tools.NewRegistry(append([]tools.Spec{tools.ListDir(root), tools.ReadFile(root, 40000)}, specs...)...)
}

func call(id, name, args string) fakellm.Reply {
	return fakellm.Reply{Calls: []fakellm.Call{{ID: id, Name: name, Args: []string{args}}}}
}

func text(s ...string) fakellm.Reply { return fakellm.Reply{Text: s} }

// harness compte les événements harness d'un kind donné.
func harness(events []Event, kind string) int {
	n := 0
	for _, e := range events {
		if e.Type == "harness" && e.Fields["kind"] == kind {
			n++
		}
	}
	return n
}

func lastText(events []Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == "text" {
			return events[i].Fields["text"].(string)
		}
	}
	return ""
}

// msgs rend les messages de la requête i (prompt système compris).
func msgs(fake *fakellm.Server, i int) []map[string]any {
	var out []map[string]any
	for _, m := range fake.Requests()[i].Body["messages"].([]any) {
		out = append(out, m.(map[string]any))
	}
	return out
}

// indexOf rend la position du premier événement qui satisfait f, -1 sinon.
func indexOf(events []Event, f func(Event) bool) int {
	for i, e := range events {
		if f(e) {
			return i
		}
	}
	return -1
}

func synthetic(name string) func(Event) bool {
	return func(e Event) bool {
		return e.Type == "tool_result" && e.Fields["name"] == name && e.Fields["id"] == nil
	}
}

func collect(events *[]Event) func(Event) {
	return func(e Event) { *events = append(*events, e) }
}

func types(events []Event) string {
	var b []string
	for _, e := range events {
		b = append(b, e.Type)
	}
	return strings.Join(b, ",")
}

func TestNaturalStopAfterToolReinjectsResults(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "list_dir", Args: []string{`{"path":"."}`}}}},
		fakellm.Reply{Text: []string{"fini"}},
	)
	defer fake.Close()
	a, root := newAgent(t, fake)
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("x"), 0o644)

	var events []Event
	history, reason, err := a.Turn(context.Background(), nil, "liste", collect(&events))
	if err != nil || reason != "natural" {
		t.Fatalf("reason=%q err=%v", reason, err)
	}
	if got := types(events); got != "tool_begin,tool_args,usage,tool_call,tool_result,text,usage" {
		t.Fatalf("événements : %s", got)
	}
	res := events[4].Fields
	if res["id"] != "c1" || res["name"] != "list_dir" || res["ok"] != true || res["preview"] != "a.txt" {
		t.Fatalf("tool_result : %v", res)
	}
	reqs := fake.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requêtes", len(reqs))
	}
	msgs := reqs[1].Body["messages"].([]any)
	roles := []string{}
	for _, m := range msgs {
		roles = append(roles, m.(map[string]any)["role"].(string))
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool" {
		t.Fatalf("historique : %v", roles)
	}
	asst := msgs[2].(map[string]any)
	call := asst["tool_calls"].([]any)[0].(map[string]any)
	if asst["content"] != nil || call["id"] != "c1" || call["type"] != "function" {
		t.Fatalf("assistant : %v", asst)
	}
	tool := msgs[3].(map[string]any)
	if tool["tool_call_id"] != "c1" || tool["content"] != "a.txt" {
		t.Fatalf("tool : %v", tool)
	}
	if len(history) != 4 || history[3]["content"] != "fini" {
		t.Fatalf("historique final : %v", history)
	}
}

func TestMaxItersStopsWithBackstopText(t *testing.T) {
	fake := fakellm.Start()
	fake.Next = func(n int) fakellm.Reply {
		return fakellm.Reply{Calls: []fakellm.Call{{ID: fmt.Sprint("c", n), Name: "read_file", Args: []string{fmt.Sprintf(`{"path":"f%d.txt"}`, n)}}}}
	}
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.MaxIters = 3
	var events []Event
	_, reason, err := a.Turn(context.Background(), nil, "go", collect(&events))
	if err != nil || reason != "max_iters" || len(fake.Requests()) != 3 {
		t.Fatalf("reason=%q err=%v requêtes=%d", reason, err, len(fake.Requests()))
	}
	last := events[len(events)-1]
	want := "\n(arrêt : backstop anti-runaway atteint après 3 tours d'outils \u2014 cas anormal ; relance pour reprendre là où ça s'est arrêté)."
	if last.Type != "text" || last.Fields["text"] != want {
		t.Fatalf("dernier événement : %+v", last)
	}
}

func TestTruncatedArgumentsAreNotExecuted(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"C:/x`}}}, Finish: "length"},
		fakellm.Reply{Text: []string{"ok"}},
	)
	defer fake.Close()
	a, _ := newAgent(t, fake)
	if _, _, err := a.Turn(context.Background(), nil, "lis", func(Event) {}); err != nil {
		t.Fatal(err)
	}
	msgs := fake.Requests()[1].Body["messages"].([]any)
	call := msgs[2].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if call["function"].(map[string]any)["arguments"] != "{}" {
		t.Fatalf("arguments dans l'historique : %v", call)
	}
	want := "erreur: arguments tronqués (réponse coupée). Réémets cet appel d'outil, en plus court."
	if got := msgs[3].(map[string]any)["content"]; got != want {
		t.Fatalf("message tool : %q", got)
	}
}

func TestReasoningKeptInHistory(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Reasoning: []string{"je réfléchis"}, Calls: []fakellm.Call{{ID: "c1", Name: "list_dir", Args: []string{`{}`}}}},
		fakellm.Reply{Text: []string{"ok"}},
	)
	defer fake.Close()
	a, _ := newAgent(t, fake)
	if _, _, err := a.Turn(context.Background(), nil, "x", func(Event) {}); err != nil {
		t.Fatal(err)
	}
	asst := fake.Requests()[1].Body["messages"].([]any)[2].(map[string]any)
	if asst["reasoning_content"] != "je réfléchis" {
		t.Fatalf("raisonnement perdu : %v", asst)
	}
}

func TestSalvagedToolCallsFromText(t *testing.T) {
	cases := map[string]string{
		"json":     `<tool_call>{"name":"read_file","arguments":{"path":"f.txt"}}</tool_call>`,
		"xml":      "<TOOL_CALL><function=read_file><parameter=path> f.txt </parameter></function></TOOL_CALL>",
		"function": "<function=read_file>\n<parameter=path>f.txt</parameter>\n</function>",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			fake := fakellm.Start(fakellm.Reply{Text: []string{text}}, fakellm.Reply{Text: []string{"fini"}})
			defer fake.Close()
			a, root := newAgent(t, fake)
			os.WriteFile(filepath.Join(root, "f.txt"), []byte("contenu\n"), 0o644)
			var events []Event
			_, reason, err := a.Turn(context.Background(), nil, "lis", collect(&events))
			if err != nil || reason != "natural" || len(fake.Requests()) != 2 {
				t.Fatalf("reason=%q err=%v requêtes=%d", reason, err, len(fake.Requests()))
			}
			msgs := fake.Requests()[1].Body["messages"].([]any)
			call := msgs[2].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
			tool := msgs[3].(map[string]any)
			if call["id"] != "salvage-0" || tool["tool_call_id"] != "salvage-0" || !strings.HasPrefix(tool["content"].(string), " 1→contenu") {
				t.Fatalf("appel=%v tool=%v", call, tool)
			}
		})
	}
}

func TestToolArgumentsCoercedFromRealJSON(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"f.txt","start_line":"3","line_count":2.0}`}}}},
		fakellm.Reply{Text: []string{"ok"}},
	)
	defer fake.Close()
	a, root := newAgent(t, fake)
	os.WriteFile(filepath.Join(root, "f.txt"), []byte("l1\nl2\nl3\nl4\nl5\n"), 0o644)
	if _, _, err := a.Turn(context.Background(), nil, "lis", func(Event) {}); err != nil {
		t.Fatal(err)
	}
	got := fake.Requests()[1].Body["messages"].([]any)[3].(map[string]any)["content"].(string)
	if !strings.HasPrefix(got, " 3→l3\n 4→l4\n[affiché lignes 3") {
		t.Fatalf("contenu : %q", got)
	}
}

// WEB-14 : le message user part tel quel, contenu multimodal compris.
func TestTurnMessageKeepsMultimodalContent(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"vu"}})
	defer fake.Close()
	a, _ := newAgent(t, fake)
	msg := map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "regarde"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
	}}
	if _, _, err := a.TurnMessage(context.Background(), nil, msg, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	msgs := fake.Requests()[0].Body["messages"].([]any)
	parts, ok := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
	if !ok || len(parts) != 2 || parts[1].(map[string]any)["type"] != "image_url" {
		t.Fatalf("dernier message : %v", msgs[len(msgs)-1])
	}
}
