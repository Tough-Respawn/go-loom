package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// counter rend un outil qui compte ses exécutions et renvoie out.
func counter(name, out string, n *int) tools.Spec {
	return fakeTool(name, func(map[string]any) (string, error) { *n++; return out, nil })
}

// AGT-15 : la 2e réponse identique est relancée sans exécution, la 3e arrête.
func TestNoProgressNudgesThenStops(t *testing.T) {
	fake := fakellm.Start(call("c1", "read_file", `{"path":"C:/a.txt"}`), call("c2", "read_file", `{"path":"C:/a.txt"}`),
		call("c3", "read_file", `{"path":"C:/a.txt"}`), text("fini"))
	defer fake.Close()
	a, root := newAgent(t, fake)
	reads := 0
	a.Tools = tools.NewRegistry(tools.ListDir(root), counter("read_file", "contenu", &reads))
	var events []Event
	_, reason, err := a.Turn(context.Background(), nil, "lis", collect(&events))
	if err != nil || reason != "repeat_stop" || reads != 1 || len(fake.Requests()) != 3 {
		t.Fatalf("reason=%q err=%v lectures=%d requêtes=%d", reason, err, reads, len(fake.Requests()))
	}
	if harness(events, "répétition") != 1 || lastText(events) != "\n(arrêt : le modèle réémet les mêmes appels sans progresser)." {
		t.Fatalf("événements : %s / %q", types(events), lastText(events))
	}
	third := msgs(fake, 2)
	nudge := third[len(third)-1]["content"].(string)
	if !strings.HasPrefix(nudge, "[LOOM]\nTu réémets exactement le même appel qu'au tour précédent (read_file {\"path\":\"C:/a.txt\"}).") {
		t.Fatalf("relance : %q", nudge)
	}
}

func TestNoProgressIgnoresProofTools(t *testing.T) {
	fake := fakellm.Start(call("c1", "run_shell", `{"command":"echo ok"}`), call("c2", "run_shell", `{"command":"echo ok"}`),
		call("c3", "run_shell", `{"command":"echo ok"}`), text("fini"))
	defer fake.Close()
	a, root := newAgent(t, fake)
	runs := 0
	withTools(a, root, counter("run_shell", "ok", &runs))
	_, reason, _ := a.Turn(context.Background(), nil, "teste", func(Event) {})
	if reason != "natural" || runs != 3 {
		t.Fatalf("reason=%q exécutions=%d", reason, runs)
	}
}

// AGT-16 : ligne répétée, deux relances `boucle`, puis loop_degenerate.
func TestRepeatedLineRelaunchesThenStops(t *testing.T) {
	frags := make([]string, 12)
	for i := range frags {
		frags[i] = "Je vais maintenant analyser le fichier source.\n"
	}
	fake := fakellm.Start(fakellm.Reply{Text: frags})
	defer fake.Close()
	a, _ := newAgent(t, fake)
	var events []Event
	_, reason, _ := a.Turn(context.Background(), nil, "analyse", collect(&events))
	want := "\n[génération interrompue : le modèle tournait en boucle (même phrase répétée) sans agir. Reformule ou découpe la demande.]"
	if reason != "loop_degenerate" || len(fake.Requests()) != 3 || harness(events, "boucle") != 2 || lastText(events) != want {
		t.Fatalf("reason=%q requêtes=%d événements=%s", reason, len(fake.Requests()), types(events))
	}
	nudge := events[indexOf(events, func(e Event) bool { return e.Type == "harness" })].Fields["text"].(string)
	if !strings.Contains(nudge, "Émets MAINTENANT un seul appel d'outil \u2014 manage_todos") {
		t.Fatalf("relance : %q", nudge)
	}
}

// AGT-17 : une réponse coupée par `length` est continuée.
func TestLengthContinuation(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"Partie 1"}, Finish: "length"}, text("Partie 2"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	var events []Event
	_, reason, _ := a.Turn(context.Background(), nil, "écris", collect(&events))
	second := msgs(fake, 1)
	if reason != "natural" || len(second) != 4 || second[2]["role"] != "assistant" || second[2]["content"] != "Partie 1" ||
		!strings.HasPrefix(second[3]["content"].(string), "[LOOM]\nTa réponse a été coupée par la limite de tokens. CONTINUE") {
		t.Fatalf("reason=%q requête=%v", reason, second)
	}
	shown := ""
	for _, e := range events {
		if e.Type == "text" {
			shown += e.Fields["text"].(string)
		}
	}
	if shown != "Partie 1Partie 2" || harness(events, "continuation") != 1 {
		t.Fatalf("texte affiché %q", shown)
	}
}

// AGT-18 et AGT-24 : réponse vide relancée deux fois, y compris pour un fort.
func TestEmptyResponseRetriesThenStops(t *testing.T) {
	for _, strong := range []bool{false, true} {
		fake := fakellm.Start(fakellm.Reply{})
		a, _ := newAgent(t, fake)
		a.Strong = strong
		var events []Event
		_, reason, _ := a.Turn(context.Background(), nil, "x", collect(&events))
		want := "\n[génération interrompue : le modèle a rendu une réponse vide malgré les relances.]"
		second := msgs(fake, 1)
		if reason != "empty_response" || len(fake.Requests()) != 3 || harness(events, "réponse vide") != 2 || lastText(events) != want ||
			!strings.HasPrefix(second[len(second)-1]["content"].(string), "[LOOM]\n") || second[len(second)-1]["role"] != "user" {
			t.Fatalf("fort=%v reason=%q requêtes=%d événements=%s", strong, reason, len(fake.Requests()), types(events))
		}
		fake.Close()
	}
}

// AGT-19 : artefact revendiqué absent.
func TestClaimAuditArtifact(t *testing.T) {
	absent := filepath.ToSlash(t.TempDir()) + "/absent-xyz.txt"
	present := filepath.Join(t.TempDir(), "present.txt")
	os.WriteFile(present, []byte("x"), 0o644)
	cases := map[string]struct {
		reply string
		audit bool
	}{
		"revendication": {"J'ai créé " + absent, true},
		"exemple":       {"Par exemple tu pourrais créer " + absent, false},
		"bloc de code":  {"J'ai créé :\n```\n" + absent + "\n```", false},
		"présent":       {"J'ai créé " + filepath.ToSlash(present), false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fake := fakellm.Start(text(c.reply), text("ok"))
			defer fake.Close()
			a, _ := newAgent(t, fake)
			var events []Event
			_, reason, _ := a.Turn(context.Background(), nil, "fais", collect(&events))
			if got := harness(events, "CLAIM_AUDIT(artefact)") == 1; got != c.audit || reason != "natural" {
				t.Fatalf("audit=%v reason=%q événements=%s", got, reason, types(events))
			}
			if c.audit {
				nudge := msgs(fake, 1)[3]["content"].(string)
				if !strings.Contains(nudge, "Tu affirmes avoir produit « "+absent+" » mais ce fichier n'existe pas") {
					t.Fatalf("relance : %q", nudge)
				}
			}
		})
	}
}

// AGT-20 : exécution revendiquée sans commande ; un refus ne compte pas (SEC-04).
func TestClaimAuditExecution(t *testing.T) {
	claim := "Résultat : 42, le test passe"
	run := func(t *testing.T, replies []fakellm.Reply, deny bool) []Event {
		fake := fakellm.Start(replies...)
		defer fake.Close()
		a, root := newAgent(t, fake)
		runs := 0
		withTools(a, root, counter("run_shell", "42", &runs))
		if deny {
			a.Permission = func(string, map[string]any) Decision { return Decision{Action: "deny", Reason: "mode deny_all"} }
		}
		var events []Event
		a.Turn(context.Background(), nil, "teste", collect(&events))
		return events
	}
	if n := harness(run(t, []fakellm.Reply{text(claim), text("ok")}, false), "CLAIM_AUDIT(exécution)"); n != 1 {
		t.Fatalf("sans outil : %d relance(s)", n)
	}
	if n := harness(run(t, []fakellm.Reply{call("c1", "run_shell", `{"command":"x"}`), text(claim)}, false), "CLAIM_AUDIT(exécution)"); n != 0 {
		t.Fatalf("après run_shell : %d relance(s)", n)
	}
	if n := harness(run(t, []fakellm.Reply{call("c1", "run_shell", `{"command":"x"}`), text(claim), text("ok")}, true), "CLAIM_AUDIT(exécution)"); n != 1 {
		t.Fatalf("après refus : %d relance(s)", n)
	}
}

// AGT-21 : annonce d'action sans appel.
func TestActNudge(t *testing.T) {
	fake := fakellm.Start(text("Je vais lire le fichier."), call("c1", "list_dir", `{}`), text("ok"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	var events []Event
	_, reason, _ := a.Turn(context.Background(), nil, "lis", collect(&events))
	nudge := indexOf(events, func(e Event) bool { return e.Type == "harness" && e.Fields["kind"] == "ACT_NUDGE" })
	if reason != "natural" || nudge < 0 || nudge > indexOf(events, func(e Event) bool { return e.Type == "tool_call" }) {
		t.Fatalf("reason=%q événements=%s", reason, types(events))
	}
	talk := fakellm.Start(text("Je vais résumer ce document."))
	defer talk.Close()
	a, _ = newAgent(t, talk)
	if _, reason, _ := a.Turn(context.Background(), nil, "résume", func(Event) {}); reason != "natural" || len(talk.Requests()) != 1 {
		t.Fatalf("verbe de parole relancé : %q %d", reason, len(talk.Requests()))
	}
}

// AGT-14 : un modèle fort n'est pas audité.
func TestStrongSkipsClaimAudit(t *testing.T) {
	absent := filepath.ToSlash(t.TempDir()) + "/absent.txt"
	for _, strong := range []bool{true, false} {
		fake := fakellm.Start(text("J'ai créé "+absent), text("ok"))
		a, _ := newAgent(t, fake)
		a.Strong = strong
		var events []Event
		a.Turn(context.Background(), nil, "fais", collect(&events))
		if audited := harness(events, "CLAIM_AUDIT(artefact)") == 1; audited == strong {
			t.Fatalf("fort=%v audité=%v", strong, audited)
		}
		fake.Close()
	}
}

// AGT-13 : le provider exige les anciens raisonnements.
func TestReasoningHistoryRetry(t *testing.T) {
	history := []map[string]any{{"role": "user", "content": "avant"}, {"role": "assistant", "content": "réponse"}}
	fake := fakellm.Start(fakellm.Reply{Status: 400, Body: "reasoning_content must be passed back"}, text("ok"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Model, a.Remote = "deepseek-retry", true
	_, reason, err := a.Turn(context.Background(), history, "suite", func(Event) {})
	if err != nil || reason != "natural" || len(fake.Requests()) != 2 {
		t.Fatalf("reason=%q err=%v requêtes=%d", reason, err, len(fake.Requests()))
	}
	for _, m := range msgs(fake, 1) {
		if _, ok := m["reasoning_content"]; m["role"] == "assistant" && !ok {
			t.Fatalf("assistant sans reasoning_content : %v", m)
		}
	}
	if _, ok := history[1]["reasoning_content"]; ok {
		t.Fatal("historique modifié")
	}

	always := fakellm.Start(fakellm.Reply{Status: 400, Body: "reasoning_content must be passed back"})
	defer always.Close()
	a, _ = newAgent(t, always)
	a.Model, a.Remote = "deepseek-toujours", true
	_, reason, _ = a.Turn(context.Background(), history, "suite", func(Event) {})
	if reason != "api_error" || a.StopKind != "other" || len(always.Requests()) != 2 {
		t.Fatalf("reason=%q kind=%q requêtes=%d", reason, a.StopKind, len(always.Requests()))
	}
}

// AGT-25 : erreurs du serveur modèle classées, message lisible.
func TestModelServerErrors(t *testing.T) {
	notFound := fakellm.Start(fakellm.Reply{Status: 404, Body: "model not found"})
	defer notFound.Close()
	a, _ := newAgent(t, notFound)
	var events []Event
	_, reason, err := a.Turn(context.Background(), nil, "x", collect(&events))
	if err != nil || reason != "api_error" || a.StopKind != "model_not_found" || len(notFound.Requests()) != 1 ||
		!strings.Contains(lastText(events), "introuvable ou non chargé") {
		t.Fatalf("404 : reason=%q kind=%q err=%v texte=%q", reason, a.StopKind, err, lastText(events))
	}
	for remote, want := range map[bool]string{false: "serveur de modèle local injoignable \u2014 lance la stack", true: "API distante injoignable"} {
		cut := fakellm.Start(fakellm.Reply{Text: []string{"Bonjour", " le monde"}, CutAfter: 1})
		a, _ := newAgent(t, cut)
		a.Remote = remote
		var events []Event
		_, reason, _ := a.Turn(context.Background(), nil, "x", collect(&events))
		if reason != "api_error" || a.StopKind != "connection" || !strings.Contains(lastText(events), want) {
			t.Fatalf("coupure (distant=%v) : reason=%q kind=%q texte=%q", remote, reason, a.StopKind, lastText(events))
		}
		cut.Close()
	}
}

// AGT-26 : 5xx relancé deux fois avec la consigne d'écrire plus petit.
func TestOutputOverflow(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Status: 500, Body: "boom"})
	defer fake.Close()
	a, _ := newAgent(t, fake)
	var events []Event
	_, reason, _ := a.Turn(context.Background(), nil, "écris", collect(&events))
	last := lastText(events)
	if reason != "output_overflow" || harness(events, "troncature") != 2 || len(fake.Requests()) != 3 ||
		!strings.HasPrefix(last, "\n[génération interrompue : HTTP 500") || !strings.HasSuffix(last, ". Fichiers déjà écrits conservés.]") {
		t.Fatalf("reason=%q requêtes=%d texte=%q", reason, len(fake.Requests()), last)
	}
}

// AGT-27 : note injectée avant l'appel suivant, puis au stop naturel.
func TestNotesInjectedAtStopPoints(t *testing.T) {
	const notePrefix = "[User note received mid-turn — take it into account and continue the task] "
	fake := fakellm.Start(call("c1", "run_shell", `{"command":"sleep 3"}`), text("fini"))
	defer fake.Close()
	a, root := newAgent(t, fake)
	ran := 0
	withTools(a, root, counter("run_shell", "ok", &ran))
	sent := false
	a.Notes = func() []string {
		if ran == 1 && !sent {
			sent = true
			return []string{"utilise plutôt C:/b"}
		}
		return nil
	}
	var events []Event
	a.Turn(context.Background(), nil, "go", collect(&events))
	second := msgs(fake, 1)
	if last := second[len(second)-1]; last["role"] != "user" || last["content"] != notePrefix+"utilise plutôt C:/b" {
		t.Fatalf("note absente : %v", last)
	}
	res, user, note, final := indexOf(events, func(e Event) bool { return e.Type == "tool_result" }),
		indexOf(events, func(e Event) bool { return e.Type == "user" }),
		indexOf(events, func(e Event) bool { return e.Type == "note" }),
		indexOf(events, func(e Event) bool { return e.Type == "text" })
	if !(res < user && user < note && note < final) || events[user].Fields["content"] != notePrefix+"utilise plutôt C:/b" {
		t.Fatalf("ordre : %s", types(events))
	}

	atStop := fakellm.Start(text("fini"), text("vu"))
	defer atStop.Close()
	a, _ = newAgent(t, atStop)
	drains := 0
	a.Notes = func() []string {
		if drains++; drains == 2 {
			return []string{"et ajoute un test"}
		}
		return nil
	}
	if _, reason, _ := a.Turn(context.Background(), nil, "go", func(Event) {}); reason != "natural" || len(atStop.Requests()) != 2 {
		t.Fatalf("note au stop : reason=%q requêtes=%d", reason, len(atStop.Requests()))
	}
}

// AGT-31 : un événement monitor relance le tour au stop naturel.
func TestMonitorEventRelaunchesTurn(t *testing.T) {
	fake := fakellm.Start(text("fini"), text("vu"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	drains := 0
	a.Monitor = func() []MonitorEvent {
		if drains++; drains == 2 {
			return []MonitorEvent{{ID: "e1", MonitorID: "m1", Description: "script", Text: "ligne", ModelContent: "[stdout] ligne"}}
		}
		return nil
	}
	var events []Event
	history, reason, _ := a.Turn(context.Background(), nil, "surveille", collect(&events))
	second := msgs(fake, 1)
	pair := second[len(second)-2:]
	calls := pair[0]["tool_calls"].([]any)[0].(map[string]any)
	fn := calls["function"].(map[string]any)
	if reason != "natural" || pair[0]["content"] != nil || calls["id"] != "monitor_event_e1" || fn["name"] != "monitor" ||
		fn["arguments"] != `{"action": "event", "monitor_id": "m1"}` || pair[1]["tool_call_id"] != "monitor_event_e1" || pair[1]["content"] != "[stdout] ligne" {
		t.Fatalf("paire : %v", pair)
	}
	ev := events[indexOf(events, func(e Event) bool { return e.Type == "monitor_event" })].Fields
	if ev["monitor_id"] != "m1" || ev["description"] != "script" || ev["text"] != "ligne" || ev["final"] != false {
		t.Fatalf("événement : %v", ev)
	}
	// Comme Loom : le texte du stop relancé n'entre pas dans le fil (deux assistants
	// consécutifs), seulement user, paire monitor, assistant « vu ».
	if len(history) != 4 || history[3]["content"] != "vu" {
		t.Fatalf("historique : %v", history)
	}
}

// AGT-33 : thinking coupé.
func TestThinkingOff(t *testing.T) {
	for _, c := range []struct {
		remote, param, want bool
	}{{false, false, true}, {true, false, false}, {true, true, true}} {
		fake := fakellm.Start(text("ok"))
		a, _ := newAgent(t, fake)
		a.NoThinking, a.Remote, a.ThinkingParam = true, c.remote, c.param
		a.Extra = map[string]any{"repeat_penalty": 1.1}
		a.Turn(context.Background(), nil, "x", func(Event) {})
		body := fake.Requests()[0].Body
		kw, _ := body["chat_template_kwargs"].(map[string]any)
		if got := kw != nil && kw["enable_thinking"] == false; got != c.want || body["repeat_penalty"] != 1.1 {
			t.Fatalf("%+v : corps %v", c, body)
		}
		if _, touched := a.Extra["chat_template_kwargs"]; touched {
			t.Fatal("Extra modifié")
		}
		fake.Close()
	}
}

// AGT-34 (SEC-20) : session privée, aucun appel distant.
func TestPrivateSessionRefusesRemote(t *testing.T) {
	fake := fakellm.Start(text("ok"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Private, a.Remote, a.Model = true, true, "glm"
	_, _, err := a.Turn(context.Background(), nil, "x", func(Event) {})
	var pe *PrivateEgressError
	want := "session privée : le modèle « glm » est distant, rien ne doit sortir de la machine. Choisis un modèle local."
	if !errors.As(err, &pe) || err.Error() != want || len(fake.Requests()) != 0 {
		t.Fatalf("err=%v requêtes=%d", err, len(fake.Requests()))
	}
	a.Remote = false
	if _, reason, err := a.Turn(context.Background(), nil, "x", func(Event) {}); err != nil || reason != "natural" {
		t.Fatalf("local privé : %q %v", reason, err)
	}
}

// AGT-12 : session sans outil, un seul appel sans garde.
func TestNoToolSessionSingleCall(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{})
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Tools = tools.NewRegistry()
	var events []Event
	_, reason, err := a.Turn(context.Background(), nil, "x", collect(&events))
	if _, ok := fake.Requests()[0].Body["tools"]; err != nil || reason != "natural" || len(fake.Requests()) != 1 || ok || harness(events, "réponse vide") != 0 {
		t.Fatalf("reason=%q err=%v requêtes=%d événements=%s", reason, err, len(fake.Requests()), types(events))
	}
}

var webTypes = map[string]bool{"workspace": true, "session_title": true, "notice": true, "status": true, "reasoning": true,
	"text": true, "tool_begin": true, "tool_args": true, "parallel": true, "tool_call": true, "tool_stream": true,
	"tool_request": true, "tool_result": true, "artifact": true, "harness": true, "monitor_event": true, "user": true,
	"note": true, "usage": true, "metrics": true, "totals": true, "done": true, "error": true}

// WEB-11 : metrics et totals émis par la boucle.
func TestMetricsAndTotals(t *testing.T) {
	fake := fakellm.Start(call("c1", "list_dir", `{}`), text("ok"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Counters, a.Window = &Counters{}, 32768
	var events []Event
	a.Turn(context.Background(), nil, "liste", collect(&events))
	order := []string{"tool_call", "tool_result", "text", "usage", "metrics", "totals"}
	pos := 0
	for _, e := range events {
		if !webTypes[e.Type] {
			t.Fatalf("type hors WEB-11 : %s", e.Type)
		}
		if pos < len(order) && e.Type == order[pos] {
			pos++
		}
	}
	tot := events[len(events)-1].Fields
	if pos != len(order) || tot["api_calls"] != 2 || tot["tokens_in"] != 20 || tot["context_window"] != 32768 || tot["context_source"] != "local" {
		t.Fatalf("ordre %s, totals %v", types(events), tot)
	}
	m := events[indexOf(events, func(e Event) bool { return e.Type == "metrics" })].Fields
	if _, ok := m["tok_s"].(float64); !ok || m["sent"] != 0 || m["recv"] != 1 {
		t.Fatalf("metrics : %v", m)
	}
	rate := 0.0 // 2e fragment de la même rafale (moins de 1 s après le 1er) : débit mesuré
	for _, e := range events {
		if e.Type == "metrics" {
			rate = max(rate, e.Fields["tok_s"].(float64))
		}
	}
	if rate <= 0 {
		t.Fatal("tok_s jamais mesuré")
	}
}

// cache_pct suit round() de Python (arrondi au pair).
func TestCachePctRoundsHalfToEven(t *testing.T) {
	for cached, want := range map[int]int{1: 12, 3: 38} { // 12,5 % et 37,5 %
		c := &Counters{}
		c.Add(8, 0, cached, Prices{}, true)
		if got := c.Totals(0, "local")["cache_pct"]; got != want {
			t.Fatalf("%d/8 : %v, attendu %d", cached, got, want)
		}
	}
}

// CTX-28 : coût et part de cache.
func TestCostAndCachePct(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}, Usage: &fakellm.Usage{Prompt: 1000000, Completion: 100000, Total: 1100000, Cached: 500000}})
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Remote, a.Counters, a.Prices, a.Window, a.WindowSource = true, &Counters{}, Prices{In: 1, Out: 2, Cached: 0.2}, 131072, "provider"
	var events []Event
	a.Turn(context.Background(), nil, "x", collect(&events))
	tot := events[len(events)-1].Fields
	if tot["cost_usd"] != 0.8 || tot["cache_pct"] != 50 || tot["context_tokens"] != 1000000 || tot["context_source"] != "provider" {
		t.Fatalf("totals : %v", tot)
	}
}
