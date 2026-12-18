package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

func calls(cs ...fakellm.Call) fakellm.Reply { return fakellm.Reply{Calls: cs} }

func fc(id, name, args string) fakellm.Call {
	return fakellm.Call{ID: id, Name: name, Args: []string{args}}
}

// SEC-03 : `ask` suspend l'appel jusqu'à la réponse de l'utilisateur.
func TestAskPermission(t *testing.T) {
	for _, approve := range []bool{true, false} {
		fake := fakellm.Start(call("c1", "run_shell", `{"command":"echo hi"}`), text("fini"))
		a, root := newAgent(t, fake)
		runs := 0
		withTools(a, root, counter("run_shell", "hi", &runs))
		a.Permission = func(name string, _ map[string]any) Decision {
			if name == "run_shell" {
				return Decision{Action: "ask"}
			}
			return Decision{Action: "allow"}
		}
		var asked string
		a.Confirm = func(_ context.Context, id, name string, args map[string]any) bool {
			asked = id + " " + name + " " + args["command"].(string)
			return approve
		}
		var events []Event
		a.Turn(context.Background(), nil, "go", collect(&events))
		req := events[indexOf(events, func(e Event) bool { return e.Type == "tool_request" })].Fields
		res := events[indexOf(events, func(e Event) bool { return e.Type == "tool_result" })].Fields
		if req["id"] != "c1" || req["name"] != "run_shell" || req["summary"] != "echo hi" || asked != "c1 run_shell echo hi" {
			t.Fatalf("tool_request %v, confirmation %q", req, asked)
		}
		want, ok, wantRuns := "hi", true, 1
		if !approve {
			want, ok, wantRuns = "refusé par l'utilisateur", false, 0
		}
		if res["preview"] != want || res["ok"] != ok || runs != wantRuns {
			t.Fatalf("approve=%v : %v, exécutions=%d", approve, res, runs)
		}
		fake.Close()
	}
}

// SEC-04 : un refus n'atteint pas l'outil ; sans rappel de confirmation, `ask` vaut refus.
func TestDenyAndAskWithoutConfirm(t *testing.T) {
	for action, want := range map[string]string{"deny": "refusé par la politique de sécurité: mode deny_all", "ask": "refusé par l'utilisateur"} {
		fake := fakellm.Start(call("c1", "run_shell", `{"command":"echo a"}`), text("ok"))
		a, root := newAgent(t, fake)
		runs := 0
		withTools(a, root, counter("run_shell", "a", &runs))
		a.Permission = func(string, map[string]any) Decision { return Decision{Action: action, Reason: "mode deny_all"} }
		a.Turn(context.Background(), nil, "go", func(Event) {})
		if got := msgs(fake, 1)[3]["content"]; got != want || runs != 0 {
			t.Fatalf("%s : %q, exécutions=%d", action, got, runs)
		}
		fake.Close()
	}
}

// AGT-08 : lectures en parallèle sur un distant seulement.
func TestParallelReadsOnRemote(t *testing.T) {
	two := calls(fc("c1", "read_file", `{"path":"a.txt"}`), fc("c2", "read_file", `{"path":"b.txt"}`))
	cases := []struct {
		name     string
		remote   bool
		reply    fakellm.Reply
		ask      bool
		parallel bool
	}{
		{"distant", true, two, false, true},
		{"local", false, two, false, false},
		{"trois lectures", true, calls(fc("c1", "read_file", `{"path":"a.txt"}`), fc("c2", "read_file", `{"path":"b.txt"}`), fc("c3", "read_file", `{"path":"a.txt"}`)), false, true},
		{"avec écriture", true, calls(fc("c1", "read_file", `{"path":"a.txt"}`), fc("c2", "read_file", `{"path":"b.txt"}`), fc("c3", "write_file", `{"path":"c.txt","content":"x"}`)), false, false},
		{"ask", true, two, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := fakellm.Start(c.reply, text("ok"))
			defer fake.Close()
			a, root := newAgent(t, fake)
			os.WriteFile(filepath.Join(root, "a.txt"), []byte("A\n"), 0o644)
			os.WriteFile(filepath.Join(root, "b.txt"), []byte("B\n"), 0o644)
			withTools(a, root, fakeTool("write_file", func(map[string]any) (string, error) { return "écrit", nil }))
			a.Remote = c.remote
			if c.ask {
				a.Permission = func(string, map[string]any) Decision { return Decision{Action: "ask"} }
				a.Confirm = func(context.Context, string, string, map[string]any) bool { return true }
			}
			var events []Event
			a.Turn(context.Background(), nil, "lis", collect(&events))
			p := indexOf(events, func(e Event) bool { return e.Type == "parallel" })
			if (p >= 0) != c.parallel {
				t.Fatalf("parallel=%v : %s", p >= 0, types(events))
			}
			if !c.parallel {
				return
			}
			n := len(c.reply.Calls)
			if ids := events[p].Fields["ids"].([]string); len(ids) != n || ids[0] != "c1" {
				t.Fatalf("ids : %v", ids)
			}
			var seq []string
			for _, e := range events[p+1:] {
				if e.Type == "tool_call" || e.Type == "tool_result" {
					seq = append(seq, e.Type+":"+e.Fields["id"].(string))
				}
			}
			want := []string{"tool_call:c1", "tool_call:c2"}
			if n == 3 {
				want = append(want, "tool_call:c3")
			}
			want = append(want, "tool_result:c1", "tool_result:c2")
			if strings.Join(seq[:len(want)], ",") != strings.Join(want, ",") {
				t.Fatalf("ordre : %v", seq)
			}
			tool := msgs(fake, 1)
			if tool[3]["tool_call_id"] != "c1" || !strings.Contains(tool[3]["content"].(string), "A") || tool[4]["tool_call_id"] != "c2" {
				t.Fatalf("résultats hors ordre : %v", tool[3:])
			}
		})
	}
}

func TestParallelRunsConcurrently(t *testing.T) {
	fake := fakellm.Start(calls(fc("c1", "dispatch_agent", `{"task":"a"}`), fc("c2", "dispatch_agent", `{"task":"b"}`)), text("ok"))
	defer fake.Close()
	a, root := newAgent(t, fake)
	withTools(a, root, fakeTool("dispatch_agent", func(map[string]any) (string, error) { time.Sleep(time.Second); return "fait", nil }))
	a.Remote = true
	start := time.Now()
	a.Turn(context.Background(), nil, "délègue", func(Event) {})
	if d := time.Since(start); d > 1800*time.Millisecond {
		t.Fatalf("lot séquentiel : %s", d)
	}
}

// Outil streamant (EXT-40) : activité relayée en tool_stream, télémétrie subagent_*
// transmise, usage du sous-agent compté hors jauge, échec jamais présenté en succès.
func TestStreamingToolRelayAndEnvelope(t *testing.T) {
	for _, status := range []string{"completed", "failed"} {
		fake := fakellm.Start(call("c1", "dispatch_agent", `{"task":"x"}`), text("ok"))
		a, root := newAgent(t, fake)
		withTools(a, root, tools.Spec{Name: "dispatch_agent", Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
			Stream: func(_ context.Context, _ map[string]any, emit tools.Emit) (string, error) {
				emit("subagent_start", map[string]any{"agent_id": "a1"})
				emit("tool_stream", map[string]any{"text": "\n→ list_dir"})
				emit("sub_usage", map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "cached_tokens": 2})
				emit("subagent_end", map[string]any{"agent_id": "a1", "status": status, "stop_reason": "repeat_stop"})
				return "partiel", nil
			}})
		var sub [3]int
		a.SubUsage = func(p, c, cached int) { sub = [3]int{p, c, cached} }
		a.Counters = &Counters{ContextTokens: 7}
		var events []Event
		a.Turn(context.Background(), nil, "délègue", collect(&events))
		stream := events[indexOf(events, func(e Event) bool { return e.Type == "tool_stream" })].Fields
		if stream["id"] != "c1" || stream["text"] != "\n→ list_dir" || indexOf(events, func(e Event) bool { return e.Type == "sub_usage" }) >= 0 ||
			indexOf(events, func(e Event) bool { return e.Type == "subagent_end" }) < 0 || sub != [3]int{10, 5, 2} {
			t.Fatalf("%s : événements %s, usage %v", status, types(events), sub)
		}
		if a.Counters.APICalls != 3 || a.Counters.TokensIn != 30 { // deux appels du parent + le sous-agent
			t.Fatalf("compteurs : %+v", a.Counters)
		}
		got := msgs(fake, 1)[3]["content"]
		want, ok := "partiel", true
		if status == "failed" {
			want, ok = "erreur: sous-agent failed (stop_reason=repeat_stop).\nSynthèse partielle non fiable :\npartiel", false
		}
		res := events[indexOf(events, func(e Event) bool { return e.Type == "tool_result" })].Fields
		if got != want || res["ok"] != ok {
			t.Fatalf("%s : %q ok=%v", status, got, res["ok"])
		}
		fake.Close()
	}
}

// AGT-09 : une seule écriture intégrale par tour d'outils.
func TestSingleWritePerBatch(t *testing.T) {
	fake := fakellm.Start(calls(fc("c1", "write_file", `{"path":"a.txt","content":"A"}`), fc("c2", "write_file", `{"path":"b.txt","content":"B"}`)), text("ok"))
	defer fake.Close()
	a, root := newAgent(t, fake)
	withTools(a, root, fakeTool("write_file", func(args map[string]any) (string, error) {
		return "écrit", os.WriteFile(filepath.Join(root, args["path"].(string)), []byte(args["content"].(string)), 0o644)
	}))
	var events []Event
	a.Turn(context.Background(), nil, "écris", collect(&events))
	_, errA := os.Stat(filepath.Join(root, "a.txt"))
	_, errB := os.Stat(filepath.Join(root, "b.txt"))
	second := msgs(fake, 1)[4]["content"]
	res := events[indexOf(events, func(e Event) bool { return e.Type == "tool_result" && e.Fields["id"] == "c2" })].Fields
	if errA != nil || errB == nil || second != "différé : un seul write_file/append_file par tour. Réémets cet appel (seul) au prochain tour." ||
		res["ok"] != false || res["path"] != "b.txt" {
		t.Fatalf("a=%v b=%v résultat=%q événement=%v", errA, errB, second, res)
	}
}

// AGT-11 (OUT-20) : l'image renvoyée par un outil arrive en message user multimodal.
func TestImageFromTool(t *testing.T) {
	fake := fakellm.Start(calls(fc("c1", "read_image", `{"path":"shot.png"}`), fc("c2", "list_dir", `{}`)), text("vu"))
	defer fake.Close()
	a, root := newAgent(t, fake)
	withTools(a, root, fakeTool("read_image", func(args map[string]any) (string, error) {
		return InlineImage(args["path"].(string), "data:image/png;base64,AAAA"), nil
	}))
	var events []Event
	a.Turn(context.Background(), nil, "regarde", collect(&events))
	m := msgs(fake, 1)
	if m[3]["content"] != "[image « shot.png » chargée — fournie ci-dessous]" || m[4]["role"] != "tool" || m[5]["role"] != "user" {
		t.Fatalf("messages : %v", m[3:])
	}
	parts := m[5]["content"].([]any)
	img := parts[1].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if parts[0].(map[string]any)["text"] != "Image « shot.png » (demandée via read_image) :" || !strings.HasPrefix(img, "data:image/png;base64,") {
		t.Fatalf("parts : %v", parts)
	}
	if res := events[indexOf(events, func(e Event) bool { return e.Type == "tool_result" })].Fields; res["ok"] != true {
		t.Fatalf("tool_result : %v", res)
	}
}

// AGT-22 : méthode de debug après deux échecs consécutifs, une fois par tour.
func TestDebugMethodAfterTwoFailures(t *testing.T) {
	fail := call("c", "run_shell", `{"command":"exit 1"}`)
	fake := fakellm.Start(fail, fail, fail, text("fini"))
	defer fake.Close()
	a, root := newAgent(t, fake)
	withTools(a, root, fakeTool("run_shell", func(map[string]any) (string, error) { return "erreur: exit=1", nil }))
	var events []Event
	a.Turn(context.Background(), nil, "teste", collect(&events))
	if harness(events, "debug") != 1 {
		t.Fatalf("relances debug : %d", harness(events, "debug"))
	}
	third := msgs(fake, 2)
	if last := third[len(third)-1]["content"].(string); !strings.HasPrefix(last, "[LOOM]\nSTOP — plusieurs erreurs s'enchainent") {
		t.Fatalf("relance : %q", last)
	}
}

// AGT-23 : note anti-sur-vérification au 3e check vert d'affilée.
func TestOverVerificationNote(t *testing.T) {
	check := call("c", "check_page", `{"url":"http://127.0.0.1:1/"}`)
	write := call("w", "write_file", `{"path":"a.txt","content":"x"}`)
	note := "\n[harnais : 3 vérifications vertes d'affilée sans changement d'état entre-temps — la preuve est faite. Conclus MAINTENANT ; ne re-vérifie que si tu modifies quelque chose.]"
	for name, c := range map[string]struct {
		replies []fakellm.Reply
		strong  bool
		want    bool
	}{
		"trois checks":       {[]fakellm.Reply{check, check, check, text("fini")}, false, true},
		"écriture au milieu": {[]fakellm.Reply{check, check, write, check, text("fini")}, false, false},
		"fort":               {[]fakellm.Reply{check, check, check, text("fini")}, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			fake := fakellm.Start(c.replies...)
			defer fake.Close()
			a, root := newAgent(t, fake)
			a.Strong = c.strong
			withTools(a, root,
				fakeTool("check_page", func(map[string]any) (string, error) { return "page verte", nil }),
				fakeTool("write_file", func(map[string]any) (string, error) { return "écrit", nil }))
			a.Turn(context.Background(), nil, "vérifie", func(Event) {})
			last := msgs(fake, len(fake.Requests())-1)
			got := last[len(last)-1]["content"].(string)
			if strings.HasSuffix(got, note) != c.want || (c.want && got != "page verte"+note) {
				t.Fatalf("dernier check : %q", got)
			}
		})
	}
}

// run_python est une exécution au même titre que run_shell : un résultat annoncé après
// lui n'est pas une invention (AGT-20), le relancer à l'identique est une preuve et non
// une boucle (AGT-15), deux échecs appellent la méthode de debug (AGT-22), et la
// demande de confirmation montre le code (SEC-03).
func TestRunPythonIsARealExecution(t *testing.T) {
	const args = `{"code":"print(6*7)","packages":["pandas","openpyxl"]}`
	turn := func(t *testing.T, tool tools.Spec, ask bool, replies ...fakellm.Reply) []Event {
		fake := fakellm.Start(replies...)
		defer fake.Close()
		a, root := newAgent(t, fake)
		withTools(a, root, tool)
		if ask {
			a.Permission = func(string, map[string]any) Decision { return Decision{Action: "ask"} }
			a.Confirm = func(context.Context, string, string, map[string]any) bool { return true }
		}
		var events []Event
		a.Turn(context.Background(), nil, "calcule", collect(&events))
		return events
	}
	first := func(events []Event, typ string) map[string]any {
		return events[indexOf(events, func(e Event) bool { return e.Type == typ })].Fields
	}

	runs := 0
	events := turn(t, counter("run_python", "42", &runs), false, call("c1", "run_python", args), call("c2", "run_python", args),
		call("c3", "run_python", args), text("Résultat : 42, le test passe"))
	if runs != 3 || harness(events, "CLAIM_AUDIT(exécution)") != 0 {
		t.Fatalf("exécutions=%d, résultat pris pour une invention=%d", runs, harness(events, "CLAIM_AUDIT(exécution)"))
	}
	if in := first(events, "tool_result")["in_full"]; in != "# packages : pandas, openpyxl\nprint(6*7)" {
		t.Fatalf("entrée affichée : %q", in)
	}

	events = turn(t, counter("run_python", "42", &runs), true, call("c1", "run_python", args), text("fini"))
	if s := first(events, "tool_request")["summary"]; s != "print(6*7)" {
		t.Fatalf("résumé de la demande de confirmation : %q", s)
	}

	failing := fakeTool("run_python", func(map[string]any) (string, error) { return "erreur: exit 1", nil })
	fail := call("c", "run_python", args)
	if events = turn(t, failing, false, fail, fail, fail, text("fini")); harness(events, "debug") != 1 {
		t.Fatalf("relances debug : %d", harness(events, "debug"))
	}
}
