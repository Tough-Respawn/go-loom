package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/memory"
)

func newMemory(t *testing.T) (*memory.Store, IdentityPaths) {
	t.Helper()
	root := t.TempDir()
	s, err := memory.Open("local", filepath.Join(root, "var", "memory", "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	id := filepath.Join(root, "var", "identity")
	return s, IdentityPaths{Memory: filepath.Join(id, "MEMORY.md"), User: filepath.Join(id, "USER.md"), Soul: filepath.Join(id, "SOUL.md")}
}

func TestRememberThenRecallAcrossSessions(t *testing.T) {
	s, paths := newMemory(t)
	session1 := NewRegistry(Remember(s, paths), Recall(s, nil, 5))
	if got := session1.Run("remember", map[string]any{"text": "le build exige uv"}); got != "mémorisé (épisode cherchable via recall)." {
		t.Fatalf("remember : %q", got)
	}
	session2 := NewRegistry(Remember(s, paths), Recall(s, nil, 5))
	if got := session2.Run("recall", map[string]any{"query": "build uv"}); got != "Souvenirs pertinents :\n- le build exige uv  [remember]" {
		t.Fatalf("recall : %q", got)
	}
	cases := map[string]map[string]any{
		"mémorisé (épisode cherchable via recall).":                                   {"text": "x", "kind": "Lesson"},
		"consigné dans memory (mémoire durable always-on).":                           {"text": "règle", "kind": "fact"},
		"consigné dans profile (mémoire durable always-on).":                          {"text": "aime le café", "kind": "user"},
		"consigné dans soul (mémoire durable always-on).":                             {"text": "direct", "kind": "soul"},
		"erreur: kind invalide : attendu 'episodic' | 'memory' | 'profile' | 'soul'.": {"text": "x", "kind": "autre"},
		"erreur: argument 'text' : un contenu non vide est attendu":                   {"text": " "},
		"(aucun souvenir pertinent)":                                                  nil,
	}
	for want, args := range cases {
		tool := "remember"
		if args == nil {
			tool, args = "recall", map[string]any{"query": "introuvable"}
		}
		if got := session2.Run(tool, args); got != want {
			t.Errorf("%v:\n got %q\nwant %q", args, got, want)
		}
	}
	session2.Run("remember", map[string]any{"text": "règle", "kind": "memory"})
	if b, _ := os.ReadFile(paths.Memory); string(b) != "règle\n" {
		t.Fatalf("MEMORY.md dédoublonné : %q", b)
	}
	if b, _ := os.ReadFile(paths.User); string(b) != "aime le café\n" {
		t.Fatalf("USER.md : %q", b)
	}
	// remember est déclaré avec ses alias internes, retirés du schéma envoyé (OUT-01).
	schema := fmt.Sprint(NewRegistry(Remember(s, paths)).Schemas())
	if strings.Contains(schema, "x_aliases") {
		t.Fatal("x_aliases envoyé au modèle")
	}
}

func TestRecallSummarizerCallsModel(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"  le port est 8443  "}}, fakellm.Reply{Text: []string{" "}})
	defer fake.Close()
	sum := RecallSummarizer(&llm.Client{BaseURL: fake.URL}, "m", nil)
	got, err := sum("port", []memory.Hit{{Text: "port 8443"}})
	if err != nil || got != "Synthèse mémoire :\nle port est 8443" {
		t.Fatalf("got %q, %v", got, err)
	}
	body := fake.Requests()[0].Body
	msgs := body["messages"].([]any)
	if body["max_tokens"] != 300.0 || msgs[0].(map[string]any)["content"] != "Tu condenses des souvenirs en une note dense." ||
		!strings.Contains(msgs[1].(map[string]any)["content"].(string), "Souvenirs bruts :\n- port 8443") {
		t.Fatalf("requête : %v", body)
	}
	if got, _ := sum("port", nil); got != "" {
		t.Fatalf("réponse vide : %q", got)
	}
}

func TestRecallSummaryAndBounds(t *testing.T) {
	s, _ := newMemory(t)
	for i := 0; i < 6; i++ {
		s.Remember(fmt.Sprintf("souvenir %d sur le deploiement %s", i, strings.Repeat("x", 300)), "episodic", "")
	}
	raw := NewRegistry(Recall(s, nil, 5)).Run("recall", map[string]any{"query": "deploiement", "k": 10})
	lines := strings.Split(raw, "\n")
	if lines[0] != "Souvenirs pertinents :" || len(lines) != 5 || strings.Contains(raw, "  [") {
		t.Fatalf("borne de 1500 caractères : %d lignes\n%s", len(lines), raw)
	}
	summarize := func(q string, hits []memory.Hit) (string, error) {
		return fmt.Sprintf("Synthèse mémoire :\n%d souvenirs sur %s", len(hits), q), nil
	}
	if got := NewRegistry(Recall(s, summarize, 5)).Run("recall", map[string]any{"query": "deploiement", "k": 0}); got != "Synthèse mémoire :\n5 souvenirs sur deploiement" {
		t.Fatalf("résumé : %q", got)
	}
	// Résumeur vide ou en erreur : rendu brut, l'information n'est pas perdue.
	for _, bad := range []func(string, []memory.Hit) (string, error){
		func(string, []memory.Hit) (string, error) { return "  ", nil },
		func(string, []memory.Hit) (string, error) { return "", errors.New("distant injoignable") },
	} {
		if got := NewRegistry(Recall(s, bad, 5)).Run("recall", map[string]any{"query": "deploiement"}); !strings.HasPrefix(got, "Souvenirs pertinents :\n- souvenir") {
			t.Fatalf("repli brut : %q", got)
		}
	}
	if got := NewRegistry(Recall(s, summarize, 5)).Run("recall", map[string]any{"query": "deploiement", "k": 2}); !strings.HasPrefix(got, "Souvenirs pertinents :") {
		t.Fatalf("sous le seuil, pas de résumé : %q", got)
	}
}
