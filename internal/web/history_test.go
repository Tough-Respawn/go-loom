package web

import (
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/session"
)

// sent rend les messages d'une requête reçue par le faux modèle.
func sent(r fakellm.Request) []map[string]any {
	var out []map[string]any
	for _, m := range r.Body["messages"].([]any) {
		out = append(out, m.(map[string]any))
	}
	return out
}

// callsOf rend « id nom arguments » de chaque appel porté par un message assistant.
func callsOf(m map[string]any) []string {
	var out []string
	list, _ := m["tool_calls"].([]any)
	for _, c := range list {
		cm := c.(map[string]any)
		fn := cm["function"].(map[string]any)
		out = append(out, cm["id"].(string)+" "+fn["name"].(string)+" "+fn["arguments"].(string))
	}
	return out
}

func roles(ms []map[string]any) string {
	var out []string
	for _, m := range ms {
		out = append(out, m["role"].(string))
	}
	return strings.Join(out, ",")
}

// noTrace échoue si un message porte encore la trace collée par l'ancien format.
func noTrace(t *testing.T, ms []map[string]any) {
	t.Helper()
	for i, m := range ms {
		if s, _ := m["content"].(string); strings.Contains(s, "[Actions de ce tour") {
			t.Fatalf("message %d : trace d'actions collée au texte : %q", i, s)
		}
	}
}

// WEB-17 : l'historique garde ce que le modèle a fait, pas un récit. Un tour à outils
// est stocké avec ses appels et leurs résultats, et c'est cette forme que le modèle
// relit au tour suivant (un historique de textes collés lui apprend à écrire « c'est
// fait » sans appeler d'outil).
func TestHistoryKeepsToolCallsAndResults(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Text: []string{"Lecture."}, Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"a.txt"}`}}}},
		fakellm.Reply{Text: []string{"ok"}},
		fakellm.Reply{Text: []string{"suite"}},
	)
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	evs := events(t, serve(h, chatReq(msg("lis a.txt"))))
	id := focusID(h)
	ms := messages(t, o, id)
	if roles(ms) != "user,assistant,tool,assistant" {
		t.Fatalf("rôles stockés : %s\n%v", roles(ms), ms)
	}
	noTrace(t, ms)
	// L'appel joint au tool_call sert au rangement : ni dans le flux, ni dans le journal.
	if call := find(evs, "tool_call"); call == nil || call["_call"] != nil || call["_resp"] != nil {
		t.Fatalf("champs internes diffusés : %v", call)
	}
	for _, e := range h.(*server).store.Timeline(id) {
		if e.Event == "tool_call" && (e.Data["_call"] != nil || e.Data["_resp"] != nil) {
			t.Fatalf("champs internes au journal : %v", e.Data)
		}
	}
	if ms[1]["content"] != "Lecture." || strings.Join(callsOf(ms[1]), "|") != `c1 read_file {"path":"a.txt"}` {
		t.Fatalf("message d'appel : %v", ms[1])
	}
	// Le résultat stocké est celui que le modèle a reçu pendant le tour.
	seen := sent(fake.Requests()[1])
	inTurn := seen[len(seen)-1]
	if inTurn["role"] != "tool" || ms[2]["tool_call_id"] != "c1" || ms[2]["content"] != inTurn["content"] || !strings.Contains(ms[2]["content"].(string), "x") {
		t.Fatalf("résultat stocké %v, vu en cours de tour %v", ms[2], inTurn)
	}
	if ms[3]["content"] != "ok" || ms[3]["tool_calls"] != nil {
		t.Fatalf("réponse finale : %v", ms[3])
	}

	events(t, serve(h, chatReq(url.Values{"message": {"et ensuite ?"}, "session_id": {id}})))
	reqs := fake.Requests()
	next := sent(reqs[len(reqs)-1])
	if roles(next) != "system,user,assistant,tool,assistant,user" {
		t.Fatalf("relu au tour suivant : %s", roles(next))
	}
	if strings.Join(callsOf(next[2]), "|") != `c1 read_file {"path":"a.txt"}` || next[3]["tool_call_id"] != "c1" || next[3]["content"] != ms[2]["content"] {
		t.Fatalf("appel et résultat relus : %v / %v", next[2], next[3])
	}
	noTrace(t, next)
}

// Une réponse qui lance deux outils reste un seul message assistant, suivi de ses deux
// résultats dans l'ordre : c'est la forme qu'exigent les gabarits de chat.
func TestHistoryGroupsCallsOfOneResponse(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{
			{ID: "c1", Name: "read_file", Args: []string{`{"path":"a.txt"}`}},
			{ID: "c2", Name: "list_dir", Args: []string{`{"path":"."}`}},
		}},
		fakellm.Reply{Text: []string{"ok"}},
	)
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	events(t, serve(h, chatReq(msg("regarde"))))
	ms := messages(t, o, focusID(h))
	if roles(ms) != "user,assistant,tool,tool,assistant" {
		t.Fatalf("rôles stockés : %s\n%v", roles(ms), ms)
	}
	if got := strings.Join(callsOf(ms[1]), "|"); got != `c1 read_file {"path":"a.txt"}|c2 list_dir {"path":"."}` {
		t.Fatalf("appels groupés : %s", got)
	}
	if ms[1]["content"] != nil {
		t.Fatalf("une réponse sans texte n'en invente pas : %v", ms[1]["content"])
	}
	if ms[2]["tool_call_id"] != "c1" || ms[3]["tool_call_id"] != "c2" {
		t.Fatalf("ordre des résultats : %v, %v", ms[2]["tool_call_id"], ms[3]["tool_call_id"])
	}
}

// Un gros résultat est entier pendant le tour et court dans l'historique : la forme
// suffit au tour suivant, et le modèle sait qu'il doit relancer l'outil pour le détail.
func TestHistoryShortensLongResults(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"gros.txt"}`}}}},
		fakellm.Reply{Text: []string{"ok"}},
	)
	defer fake.Close()
	o := testOptions(t, fake)
	os.WriteFile(filepath.Join(o.Workspace, "gros.txt"), []byte("début "+strings.Repeat("é", 3000)+" FIN"), 0o644)
	h := New(o)
	events(t, serve(h, chatReq(msg("lis gros.txt"))))
	seen := sent(fake.Requests()[1])
	full := seen[len(seen)-1]["content"].(string)
	if !strings.Contains(full, "FIN") || utf8.RuneCountInString(full) < 3000 {
		t.Fatalf("pendant le tour, le modèle doit recevoir le résultat entier : %d caractères", utf8.RuneCountInString(full))
	}
	stored := messages(t, o, focusID(h))[2]["content"].(string)
	if n := utf8.RuneCountInString(stored); n > storedResultRunes {
		t.Fatalf("résultat stocké : %d caractères, plafond %d", n, storedResultRunes)
	}
	head := string([]rune(full)[:200])
	if !strings.HasPrefix(stored, head) || strings.Contains(stored, "FIN") {
		t.Fatalf("le résultat stocké garde le début du vrai résultat : %q", stored)
	}
	if !strings.Contains(stored, "abrégé") || !strings.Contains(stored, "relance l'outil") {
		t.Fatalf("la coupe doit se dire : %q", stored[len(stored)-140:])
	}
}

// Un texte recadré par le harnais reste suivi de son recadrage : le modèle relit
// « j'annonce, on me reprend, j'agis », pas deux réponses collées.
func TestHistoryKeepsHarnessNudge(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Text: []string{"Je vais lire le fichier."}},
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"a.txt"}`}}}},
		fakellm.Reply{Text: []string{"ok"}},
	)
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	events(t, serve(h, chatReq(msg("lis a.txt"))))
	ms := messages(t, o, focusID(h))
	if roles(ms) != "user,assistant,user,assistant,tool,assistant" {
		t.Fatalf("rôles stockés : %s\n%v", roles(ms), ms)
	}
	seen := sent(fake.Requests()[1]) // ce que le modèle a reçu après le recadrage
	nudge := seen[len(seen)-1]["content"].(string)
	if ms[1]["content"] != "Je vais lire le fichier." || !strings.HasPrefix(nudge, "[LOOM]\n") || ms[2]["content"] != nudge {
		t.Fatalf("annonce %q puis recadrage %q, vu en cours de tour %q", ms[1]["content"], ms[2]["content"], nudge)
	}
	if len(callsOf(ms[3])) != 1 || ms[5]["content"] != "ok" {
		t.Fatalf("suite du tour : %v", ms[3:])
	}
}

// storeResult ne laisse jamais un résultat sans son appel : un gabarit de chat refuse
// un message tool orphelin (400 de llama.cpp), et tout l'historique avec.
func TestStoreResultNeverOrphans(t *testing.T) {
	call := func(id string) map[string]any {
		return map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "read_file", "arguments": "{}"}}
	}
	pairs := func(t *testing.T, ms []map[string]any) {
		t.Helper()
		for i, m := range ms {
			if m["role"] != "tool" {
				continue
			}
			j := i - 1
			for j >= 0 && ms[j]["role"] == "tool" {
				j--
			}
			ok := false
			if j >= 0 {
				for _, c := range callsOf(ms[j]) {
					ok = ok || strings.HasPrefix(c, m["tool_call_id"].(string)+" ")
				}
			}
			if !ok {
				t.Fatalf("message tool %d (%v) sans son appel : %v", i, m["tool_call_id"], ms)
			}
		}
	}
	// Réponse avec texte : le message déjà écrit reçoit l'appel.
	ms := []map[string]any{{"role": "user", "content": "q"}, {"role": "assistant", "content": "je lis"}}
	ms, g := storeResult(ms, 1, call("c1"), "r1")
	ms, g = storeResult(ms, g, call("c2"), "r2")
	if roles(ms) != "user,assistant,tool,tool" || len(callsOf(ms[1])) != 2 || ms[1]["content"] != "je lis" {
		t.Fatalf("groupe : %v", ms)
	}
	pairs(t, ms)
	// L'historique a été coupé entre-temps (retour arrière, remise à zéro) : le message
	// du groupe a disparu, le résultat ouvre le sien.
	cut := []map[string]any{{"role": "user", "content": "autre"}}
	cut, g = storeResult(cut, g, call("c3"), "r3")
	if roles(cut) != "user,assistant,tool" || g != 1 {
		t.Fatalf("après coupe : %v (groupe %d)", cut, g)
	}
	pairs(t, cut)
	// Un message assistant qui n'est pas celui du groupe n'est pas réutilisé.
	other := []map[string]any{{"role": "user", "content": "q"}, {"role": "assistant", "content": "ancienne réponse"}}
	other, _ = storeResult(other, -1, call("c4"), "r4")
	if roles(other) != "user,assistant,assistant,tool" || other[1]["tool_calls"] != nil {
		t.Fatalf("réponse sans texte : %v", other)
	}
	pairs(t, other)
}

// « Repartir d'ici » compte les messages de l'utilisateur, pas les recadrages du
// harnais rangés avec le rôle user (WEB-33).
func TestForkSkipsHarnessMessages(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Text: []string{"Je vais lire le fichier."}},
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"a.txt"}`}}}},
		fakellm.Reply{Text: []string{"un"}},
		fakellm.Reply{Text: []string{"deux"}},
		fakellm.Reply{Text: []string{"trois"}},
		fakellm.Reply{Text: []string{"quatre"}},
	)
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	events(t, serve(h, chatReq(msg("a"))))
	id := focusID(h)
	events(t, serve(h, chatReq(url.Values{"message": {"b"}, "session_id": {id}})))
	events(t, serve(h, chatReq(url.Values{"message": {"b"}, "session_id": {id}})))
	// La page affiche trois messages utilisateur : « a », « b », « b ». Le deuxième.
	events(t, post(h, "/fork", url.Values{"user_index": {"1"}, "message": {"b"}, "session_id": {id}}))
	ms := messages(t, o, id)
	users := 0
	for _, m := range ms {
		if s, _ := m["content"].(string); m["role"] == "user" && !strings.HasPrefix(s, "[LOOM]\n") {
			users++
		}
	}
	if users != 2 || ms[len(ms)-2]["content"] != "b" || ms[len(ms)-1]["content"] != "quatre" {
		t.Fatalf("coupe attendue après le premier « b » (2 messages utilisateur), obtenu %d : %s", users, roles(ms))
	}
}

// La réflexion de fin de tour juge la demande de l'utilisateur, pas le dernier
// recadrage du harnais.
func TestReflectReadsTheUserRequest(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Text: []string{"Je vais lire le fichier."}},
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"a.txt"}`}}}},
		fakellm.Reply{Text: []string{"ok"}},
		fakellm.Reply{Text: []string{"{}"}},
	)
	defer fake.Close()
	o := testOptions(t, fake)
	o.Reflect, o.ReflectMinActions, o.ReflectPrompt = true, 1, "REFLECT"
	h := New(o)
	events(t, serve(h, chatReq(msg("lis a.txt stp"))))
	waitBackground(h)
	for _, r := range fake.Requests() {
		if system(r) != "REFLECT" {
			continue
		}
		body := lastUser(r).(string)
		if !strings.Contains(body, "DEMANDE :\nlis a.txt stp\n") || strings.Contains(body, "[LOOM]") {
			t.Fatalf("la réflexion doit porter sur la demande : %q", body)
		}
		return
	}
	t.Fatal("aucun appel de réflexion")
}

// Un tour qui repart (STOP puis note en file, note tardive) relance la boucle : le rang
// des réponses recommence. Le texte d'une réponse reste quand même avant ses appels.
func TestHistoryRerunKeepsTextBeforeItsCalls(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	h := New(testOptions(t, fake))
	s := h.(*server)
	l := s.focused(true)
	tn := &turn{s: s, l: l, write: func(agent.Event) {}, group: -1, started: time.Now(), seen: map[string]bool{}, scratch: s.scratch(l.id)}
	run := func(text, id, final string) {
		tn.on(agent.Event{Type: "text", Fields: map[string]any{"text": text}})
		tn.on(agent.Event{Type: "tool_call", Fields: map[string]any{"id": id, "name": "read_file", "_resp": 1,
			"_call": map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "read_file", "arguments": "{}"}}}})
		tn.on(agent.Event{Type: "tool_result", Fields: map[string]any{"id": id, "name": "read_file", "ok": true, "out_full": "x"}})
		tn.on(agent.Event{Type: "text", Fields: map[string]any{"text": final}})
		tn.persist()
	}
	run("A", "c1", "fin1")
	tn.replay([]session.Note{{Text: "et aussi"}})
	run("B", "c2", "fin2")
	l.mu.Lock()
	ms := slices.Clone(l.s.Conv.Messages)
	l.mu.Unlock()
	if roles(ms) != "assistant,tool,assistant,user,assistant,tool,assistant" {
		t.Fatalf("rôles : %s", roles(ms))
	}
	if ms[4]["content"] != "B" || strings.Join(callsOf(ms[4]), "|") != "c2 read_file {}" || ms[6]["content"] != "fin2" {
		t.Fatalf("après la reprise : %v / %v", ms[4], ms[6])
	}
}
