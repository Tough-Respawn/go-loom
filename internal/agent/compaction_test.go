package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// toolHistory : une demande, un assistant à len(sizes) appels, puis leurs résultats.
func toolHistory(sizes ...int) []map[string]any {
	var tcs []any
	for i := range sizes {
		tcs = append(tcs, map[string]any{"id": fmt.Sprint("t", i), "type": "function",
			"function": map[string]any{"name": "read_file", "arguments": "{}"}})
	}
	out := []map[string]any{{"role": "user", "content": "lis"}, {"role": "assistant", "content": nil, "tool_calls": tcs}}
	for i, n := range sizes {
		out = append(out, map[string]any{"role": "tool", "tool_call_id": fmt.Sprint("t", i), "content": strings.Repeat("r", n)})
	}
	return out
}

func chars(system string, history []map[string]any) int {
	n := len(system)
	for _, m := range history {
		n += llm.MessageChars(m)
	}
	return n
}

func syntheticNames(events []Event) string {
	var out []string
	for _, e := range events {
		if e.Type == "tool_result" && e.Fields["id"] == nil {
			out = append(out, e.Fields["name"].(string))
		}
	}
	return strings.Join(out, ",")
}

// CTX-02 et CTX-03 : seuil 23552 (fenêtre 32768, plafond 8192), microcompaction dès
// 70 659 caractères, gros résultats anciens seulement.
func TestMicrocompactionThreshold(t *testing.T) {
	for _, c := range []struct {
		total   int
		cleared bool
	}{{70658, false}, {70659, true}} {
		fake := fakellm.Start(text("ok"))
		a, _ := newAgent(t, fake)
		a.Window, a.MaxTokens = 32768, 8192
		h := toolHistory(2000, 2000, 100, 2000, 2000, 2000, 2000)
		a.Turn(context.Background(), h, strings.Repeat("u", c.total-chars("SYSTEM", h)), func(Event) {})
		for i, m := range msgs(fake, 0)[3:10] {
			if got, want := m["content"] == clearedTool, c.cleared && i < 2; got != want {
				t.Fatalf("total %d, résultat %d : vidé=%v", c.total, i, got)
			}
		}
		fake.Close()
	}
}

// CTX-01 : les arguments d'outils comptent ; un write_file de 30 000 caractères
// déclenche la compaction préventive (seuil 5000).
func TestPreventiveCompactionCountsToolArguments(t *testing.T) {
	fake := fakellm.Start(text("ok"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Window, a.MaxTokens = 7024, 1000
	args := `{"path":"big.txt","content":"` + strings.Repeat("x", 30000) + `"}`
	h := []map[string]any{{"role": "user", "content": "écris"},
		{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "w1", "type": "function",
			"function": map[string]any{"name": "write_file", "arguments": args}}}},
		{"role": "tool", "tool_call_id": "w1", "content": "écrit"}}
	var events []Event
	a.Turn(context.Background(), h, "continue", collect(&events))
	pre := indexOf(events, synthetic("(compaction préventive)"))
	if pre < 0 || pre > indexOf(events, func(e Event) bool { return e.Type == "usage" }) {
		t.Fatalf("compaction préventive absente : %s", types(events))
	}
	sent := msgs(fake, 0)[2]["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	var parsed map[string]any
	if json.Unmarshal([]byte(sent), &parsed) != nil || parsed["path"] != "big.txt" || !strings.Contains(sent, "car. retirés pour tenir dans le contexte") {
		t.Fatalf("arguments envoyés : %.200s", sent)
	}
}

// CTX-04 et CTX-09 : un résultat récent géant est réduit avant l'appel, la tâche reste.
func TestPreventiveForceFitKeepsTask(t *testing.T) {
	task := strings.Repeat("t", 100)
	huge := "DEBUT" + strings.Repeat("x", 199990) + "FIN"
	fake := fakellm.Start(call("c1", "read_file", `{"path":"big.txt"}`), text("ok"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Window, a.MaxTokens = 10024, 1000 // seuil 8000
	a.Tools = tools.NewRegistry(fakeTool("read_file", func(map[string]any) (string, error) { return huge, nil }))
	var events []Event
	a.Turn(context.Background(), nil, task, collect(&events))
	second := msgs(fake, 1)
	total := 0
	for _, m := range second {
		if s, _ := m["content"].(string); !strings.HasPrefix(s, "[LOOM]\n") {
			total += llm.MessageChars(m)
		}
	}
	res := second[3]["content"].(string)
	if total > max(24000, len("SYSTEM")+4000) || second[1]["content"] != task || !strings.HasPrefix(res, "DEBUT") || !strings.HasSuffix(res, "FIN") ||
		!strings.Contains(res, " …[milieu tronqué pour tenir dans le contexte]… ") {
		t.Fatalf("total=%d tâche=%v résultat=%.80s", total, second[1]["content"], res)
	}
	if indexOf(events, synthetic("(compaction préventive)")) < 0 || harness(events, "refocus") != 1 {
		t.Fatalf("événements : %s", types(events))
	}
}

// CTX-05 et CTX-12 : deux troncatures d'affilée compactent, en local seulement.
func TestTruncationCompaction(t *testing.T) {
	for _, remote := range []bool{false, true} {
		fake := fakellm.Start(call("c1", "write_file", `{"path":"C:/x`), call("c2", "write_file", `{"path":"C:/y`), text("ok"))
		a, _ := newAgent(t, fake)
		a.Remote = remote
		var events []Event
		a.Turn(context.Background(), nil, "écris", collect(&events))
		got := indexOf(events, synthetic("(compaction sur troncature)"))
		second := indexOf(events, func(e Event) bool { return e.Type == "tool_result" && e.Fields["id"] == "c2" })
		if remote && got >= 0 || !remote && (got < second || got > indexOf(events, func(e Event) bool { return e.Type == "text" })) {
			t.Fatalf("distant=%v : %s", remote, types(events))
		}
		fake.Close()
	}
}

var overflow = fakellm.Reply{Status: 400, Body: "request (9000 tokens) exceeds the available context size"}

func tenMessages() []map[string]any {
	var h []map[string]any
	for i := range 10 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		h = append(h, map[string]any{"role": role, "content": fmt.Sprint("message ", i)})
	}
	return h
}

// CTX-06 et CTX-07 : échelle locale, deux microcompactions puis le résumé.
func TestContextOverflowLadderLocal(t *testing.T) {
	fake := fakellm.Start(overflow, overflow, overflow, text("<think>x</think>RESUME"), text("réponse"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	var events []Event
	_, reason, _ := a.Turn(context.Background(), tenMessages(), "suite", collect(&events))
	if reason != "natural" || len(fake.Requests()) != 5 || syntheticNames(events) != "(compaction),(compaction),(résumé de session)" {
		t.Fatalf("reason=%q requêtes=%d synthétiques=%s", reason, len(fake.Requests()), syntheticNames(events))
	}
	sum := fake.Requests()[3].Body
	sm := msgs(fake, 3)
	if sum["stream"] != nil || sum["max_tokens"] != 700.0 || sum["temperature"] != 0.2 || sm[0]["content"] != summarySystem ||
		!strings.HasPrefix(sm[1]["content"].(string), "[user] message 0") {
		t.Fatalf("requête de résumé : %v", sum)
	}
	first := msgs(fake, 4)[1]["content"].(string)
	if !strings.HasPrefix(first, "[SESSION SUMMARY") || !strings.HasSuffix(first, "RESUME") || len(msgs(fake, 4)) != 8 {
		t.Fatalf("remplacement : %q (%d messages)", first, len(msgs(fake, 4)))
	}
	if indexOf(events, func(e Event) bool {
		return e.Type == "status" && e.Fields["label"] == "compaction du contexte (résumé)…"
	}) < 0 {
		t.Fatalf("statut absent : %s", types(events))
	}
}

// CTX-07 : un résumé en erreur ne change rien, l'échelle passe à l'étage 4.
func TestSummaryFailureFallsToForceFit(t *testing.T) {
	fake := fakellm.Start(overflow, overflow, overflow, fakellm.Reply{Status: 500, Body: "boom"}, text("réponse"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	var events []Event
	_, reason, _ := a.Turn(context.Background(), tenMessages(), "suite", collect(&events))
	if reason != "natural" || syntheticNames(events) != "(compaction),(compaction),(compaction forcée)" {
		t.Fatalf("reason=%q synthétiques=%s", reason, syntheticNames(events))
	}
	if first := msgs(fake, 4)[1]["content"]; first != "message 0" {
		t.Fatalf("historique modifié : %v", first)
	}
}

// CTX-12 : un distant n'est jamais résumé.
func TestRemoteOverflowWithoutSummary(t *testing.T) {
	fake := fakellm.Start(overflow, overflow, overflow, text("réponse"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Remote = true
	var events []Event
	a.Turn(context.Background(), tenMessages(), "suite", collect(&events))
	for _, r := range fake.Requests() {
		if r.Body["stream"] != true {
			t.Fatal("requête de résumé envoyée à un distant")
		}
	}
	if syntheticNames(events) != "(compaction),(compaction),(compaction forcée)" {
		t.Fatalf("synthétiques : %s", syntheticNames(events))
	}
}

func TestContextIrreducible(t *testing.T) {
	fake := fakellm.Start(overflow)
	defer fake.Close()
	a, _ := newAgent(t, fake)
	var events []Event
	_, reason, _ := a.Turn(context.Background(), nil, "x", collect(&events))
	if reason != "context_irreducible" || strings.Count(syntheticNames(events), "(compaction forcée)") != 8 ||
		!strings.Contains(lastText(events), "contexte irréductible même après compaction forcée \u2014 cas anormal") {
		t.Fatalf("reason=%q synthétiques=%s texte=%q", reason, syntheticNames(events), lastText(events))
	}
}

// CTX-06 : une fenêtre plus petite que les consignes et les outils arrête le tour tout de
// suite, sans compaction ; une conversation longue garde l'échelle.
func TestWindowSmallerThanPrompt(t *testing.T) {
	refused := fakellm.Reply{Status: 400, Body: "request (9502 tokens) exceeds the available context size (8192 tokens), try increasing it"}
	fake := fakellm.Start(refused)
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.System, a.Window, a.MaxTokens = strings.Repeat("x", 6000), 8192, 8192
	var events []Event
	_, reason, _ := a.Turn(context.Background(), nil, "hello !", collect(&events))
	if reason != "context_irreducible" || len(fake.Requests()) != 1 || syntheticNames(events) != "" ||
		!strings.Contains(lastText(events), "trop petit : 8192 tokens") {
		t.Fatalf("reason=%q requêtes=%d synthétiques=%s texte=%q", reason, len(fake.Requests()), syntheticNames(events), lastText(events))
	}

	long := fakellm.Start(refused, text("réponse"))
	defer long.Close()
	a, _ = newAgent(t, long)
	events = nil
	_, reason, _ = a.Turn(context.Background(), []map[string]any{{"role": "user", "content": strings.Repeat("y", 5000)}, {"role": "assistant", "content": "ok"}}, "suite", collect(&events))
	if reason != "natural" || syntheticNames(events) != "(compaction)" {
		t.Fatalf("conversation longue : reason=%q synthétiques=%s", reason, syntheticNames(events))
	}
}

// CTX-08 : résumé pré-tour en local, 6 derniers messages gardés.
func TestPreTurnSummary(t *testing.T) {
	fake := fakellm.Start(text("RESUME"), text("ok"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Window, a.MaxTokens = 6024, 1000 // seuil 4000
	var h []map[string]any
	for i := range 19 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		h = append(h, map[string]any{"role": role, "content": fmt.Sprint(i, strings.Repeat("m", 998))})
	}
	user := strings.Repeat("n", 1000)
	var events []Event
	_, reason, _ := a.Turn(context.Background(), h, user, collect(&events))
	turn := msgs(fake, 1)
	if reason != "natural" || fake.Requests()[0].Body["stream"] != nil || len(turn) != 8 ||
		turn[1]["content"] != "[Conversation summary so far: RESUME]" || turn[7]["content"] != user {
		t.Fatalf("reason=%q messages=%d premier=%v", reason, len(turn), turn[1]["content"])
	}
	if syntheticNames(events) != "(compaction)" || events[0].Fields["label"] != "compaction du contexte…" {
		t.Fatalf("événements : %s", types(events))
	}
}

// CTX-10 : la note de recentrage ne revient pas tant que l'épisode est géré.
func TestRefocusOncePerEpisode(t *testing.T) {
	huge := strings.Repeat("x", 200000)
	fake := fakellm.Start(call("c1", "read_file", `{"path":"a"}`), text("ok"), call("c2", "read_file", `{"path":"b"}`), text("ok"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Window, a.MaxTokens = 10024, 1000
	a.Tools = tools.NewRegistry(fakeTool("read_file", func(map[string]any) (string, error) { return huge, nil }))
	handled := false
	a.RefocusHandled = &handled
	var first, second []Event
	h, reason, _ := a.Turn(context.Background(), nil, "lis a", collect(&first))
	if reason != "natural" || harness(first, "refocus") != 1 || !handled {
		t.Fatalf("1er tour : reason=%q refocus=%d géré=%v", reason, harness(first, "refocus"), handled)
	}
	a.Turn(context.Background(), h, "lis b", collect(&second))
	if indexOf(second, synthetic("(compaction préventive)")) < 0 || harness(second, "refocus") != 0 {
		t.Fatalf("2e tour : %s", types(second))
	}
}

// CTX-11 : compaction manuelle instantanée, sur une copie.
func TestManualCompaction(t *testing.T) {
	var h []map[string]any
	for range 25 {
		h = append(h, map[string]any{"role": "user", "content": strings.Repeat("q", 2000)},
			map[string]any{"role": "assistant", "content": strings.Repeat("r", 2000)})
	}
	start := time.Now()
	out, collapsed := CompactManual(h, "SYSTEM")
	if collapsed <= 0 || time.Since(start) > time.Second || chars("SYSTEM", out) > 6+4000 || h[0]["content"] != strings.Repeat("q", 2000) {
		t.Fatalf("collapsed=%d durée=%s taille=%d", collapsed, time.Since(start), chars("SYSTEM", out))
	}
	if _, n := CompactManual(h[:2], strings.Repeat("s", 10)); n != 0 {
		t.Fatalf("rien à compacter : %d", n)
	}
}

// CTX-09 : un résultat d'outil privé de son appel est retiré.
func TestForceFitDropsOrphanTools(t *testing.T) {
	convo := []map[string]any{
		{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "t1", "function": map[string]any{"name": "list_dir", "arguments": "{}"}}}},
		{"role": "tool", "tool_call_id": "t1", "content": "court"},
		{"role": "user", "content": "la tâche"},
	}
	convo = forceFit(convo, "S", 5)
	if len(convo) != 1 || convo[0]["content"] != "la tâche" {
		t.Fatalf("fil : %v", convo)
	}
}
