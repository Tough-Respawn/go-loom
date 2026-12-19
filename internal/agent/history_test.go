package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// Chaque tool_call porte l'appel tel que la boucle le garde dans son historique,
// arguments exacts compris, et le rang de sa réponse : c'est ce que la session
// enregistre (WEB-17). Ce sont des champs internes, comme `_pair` : aucun type
// d'événement hors WEB-11.
func TestToolCallCarriesStoredCall(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Text: []string{"je regarde"}, Calls: []fakellm.Call{
			{ID: "c1", Name: "read_file", Args: []string{`{"path":`, `"a.txt"}`}},
			{ID: "c2", Name: "list_dir", Args: []string{`{"path":"."}`}},
		}},
		call("c3", "list_dir", `{"path":"sous"}`),
		text("ok"),
	)
	defer fake.Close()
	a, _ := newAgent(t, fake)
	var events []Event
	convo, reason, err := a.Turn(context.Background(), nil, "regarde", collect(&events))
	if err != nil || reason != "natural" {
		t.Fatalf("reason=%q err=%v", reason, err)
	}
	var got []string
	var resp []any
	for _, e := range events {
		if !webTypes[e.Type] {
			t.Fatalf("type hors WEB-11 : %s", e.Type)
		}
		if e.Type != "tool_call" {
			continue
		}
		cm, _ := e.Fields["_call"].(map[string]any)
		if cm == nil {
			t.Fatalf("tool_call sans son appel : %v", e.Fields)
		}
		fn := cm["function"].(map[string]any)
		got = append(got, fmt.Sprint(cm["id"], " ", cm["type"], " ", fn["name"], " ", fn["arguments"]))
		resp = append(resp, e.Fields["_resp"])
	}
	want := `c1 function read_file {"path":"a.txt"}|c2 function list_dir {"path":"."}|c3 function list_dir {"path":"sous"}`
	if strings.Join(got, "|") != want {
		t.Fatalf("appels annoncés : %s", strings.Join(got, "|"))
	}
	// Les deux appels de la première réponse partagent son rang, pas le troisième.
	if resp[0] == nil || resp[0] != resp[1] || resp[2] == resp[1] {
		t.Fatalf("rang de réponse : %v", resp)
	}
	// Mêmes appels que ceux de l'historique de la boucle.
	kept := convo[1]["tool_calls"].([]any)
	if len(kept) != 2 || kept[0].(map[string]any)["id"] != "c1" || kept[1].(map[string]any)["id"] != "c2" {
		t.Fatalf("historique de la boucle : %v", convo[1])
	}
}

// CTX-08 : le résumé pré-tour ne sépare jamais un résultat d'outil de son appel. Un
// message tool orphelin en tête de ce qui reste fait refuser tout le prompt (400).
func TestPreTurnSummaryKeepsToolPairsWhole(t *testing.T) {
	fake := fakellm.Start(text("RESUME"), text("ok"))
	defer fake.Close()
	a, _ := newAgent(t, fake)
	a.Window, a.MaxTokens = 6024, 1000 // seuil 4000
	pad := strings.Repeat("m", 998)
	var h []map[string]any
	for i := range 8 {
		h = append(h, map[string]any{"role": "user", "content": fmt.Sprint("u", i, pad)},
			map[string]any{"role": "assistant", "content": fmt.Sprint("a", i, pad)})
	}
	// Dernier tour : un appel et ses trois résultats... la coupe « 6 derniers messages »
	// tombe au milieu.
	id := func(i int) string { return fmt.Sprint("c", i) }
	var calls []any
	for i := range 3 {
		calls = append(calls, map[string]any{"id": id(i), "type": "function",
			"function": map[string]any{"name": "read_file", "arguments": `{"path":"a.txt"}`}})
	}
	h = append(h, map[string]any{"role": "user", "content": "lis"},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": calls})
	for i := range 3 {
		h = append(h, map[string]any{"role": "tool", "tool_call_id": id(i), "content": fmt.Sprint("r", i, pad)})
	}
	h = append(h, map[string]any{"role": "assistant", "content": "lu"},
		map[string]any{"role": "user", "content": "encore"},
		map[string]any{"role": "assistant", "content": "oui"})
	var events []Event
	_, reason, err := a.Turn(context.Background(), h, "suite", collect(&events))
	if err != nil || reason != "natural" {
		t.Fatalf("reason=%q err=%v", reason, err)
	}
	turn := msgs(fake, 1)
	if !strings.HasPrefix(fmt.Sprint(turn[1]["content"]), "[Conversation summary so far: RESUME]") {
		t.Fatalf("résumé attendu en tête : %v", turn[1]["content"])
	}
	for i, m := range turn {
		if m["role"] != "tool" {
			continue
		}
		j := i - 1
		for j >= 0 && turn[j]["role"] == "tool" {
			j--
		}
		list, _ := turn[j]["tool_calls"].([]any)
		found := false
		for _, c := range list {
			found = found || c.(map[string]any)["id"] == m["tool_call_id"]
		}
		if !found {
			var rs []string
			for _, x := range turn {
				rs = append(rs, fmt.Sprint(x["role"]))
			}
			t.Fatalf("message tool %d (%v) sans son appel après résumé : %s", i, m["tool_call_id"], strings.Join(rs, ","))
		}
	}
}
