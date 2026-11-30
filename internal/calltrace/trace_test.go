package calltrace

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// recorder capte les lignes de trace au format `NIVEAU événement k=v ...`.
type recorder struct{ lines []string }

func (r *recorder) log(level, event string, kv ...any) {
	b := level + " " + event
	for i := 0; i+1 < len(kv); i += 2 {
		b += fmt.Sprintf(" %v=%v", kv[i], kv[i+1])
	}
	r.lines = append(r.lines, b)
}

func (r *recorder) take() string {
	s := strings.Join(r.lines, "\n")
	r.lines = nil
	return s
}

func contains(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Fatalf("%q absent de :\n%s", w, got)
		}
	}
}

// CTX-30 : ligne de début par appel, avec la divergence de préfixe par rapport au
// précédent appel du même (modèle, slot).
func TestCallRequestPrefix(t *testing.T) {
	rec := &recorder{}
	ctx := WithLog(context.Background(), rec.log)
	tools := []map[string]any{{"type": "function", "function": map[string]any{"name": "read_file"}}}
	sys := func(b string) map[string]any {
		return map[string]any{"role": "system", "content": "intro\n# A\ntexte a\n# B\n" + b + "\n"}
	}
	user := map[string]any{"role": "user", "content": "bonjour"}
	asst := map[string]any{"role": "assistant", "content": "salut"}
	base := "http://prefix.test/v1"
	begin := func(ctx context.Context, msgs ...map[string]any) {
		Begin(ctx, base, "m", 0, tools, msgs)
	}

	begin(ctx, sys("b"), user)
	contains(t, rec.take(), "DEBUG call.request purpose=turn model=m slot=0 msgs=2 prefixe=premier")
	begin(ctx, sys("b"), user, asst, user)
	contains(t, rec.take(), "prefixe=ajout")
	begin(ctx, sys("b"), user, asst, user)
	contains(t, rec.take(), "prefixe=identique")
	begin(ctx, sys("B2"), user)
	got := rec.take()
	contains(t, got, "msgs=2 prefixe=diverge diverge_a=system « B »",
		"INFO prefix.diff purpose=turn model=m slot=0 element=system « B » index=3 avant=6:", " apres=7:", "elements_communs=3")
	begin(ctx, sys("B2"))
	contains(t, rec.take(), "prefixe=diverge diverge_a=message 1 (user)", "index=4 avant=7:", "apres=(absent)")

	// Autre slot : son propre historique.
	Begin(ctx, base, "m", 1, tools, []map[string]any{sys("b"), user})
	contains(t, rec.take(), "slot=1 msgs=2 prefixe=premier")

	// Sans slot (distant) : un titre n'évince pas la conversation (même famille turn,
	// prime, keepwarm).
	Begin(ctx, base, "d", nil, tools, []map[string]any{sys("b"), user})
	contains(t, rec.take(), "slot=auto msgs=2 prefixe=premier")
	Begin(WithPurpose(ctx, "title"), base, "d", nil, nil, []map[string]any{user})
	contains(t, rec.take(), "purpose=title model=d slot=auto msgs=1 prefixe=premier")
	Begin(WithPurpose(ctx, "keepwarm"), base, "d", nil, tools, []map[string]any{sys("b"), user, asst, user})
	contains(t, rec.take(), "purpose=keepwarm model=d slot=auto msgs=4 prefixe=ajout")

	// Sans journal : aucune trace, appels sans effet.
	c := Begin(context.Background(), base, "m", 0, tools, nil)
	c.Chunk([]byte(`{"prompt_n":1}`))
	c.End(context.Background(), nil, 1, 1)
	if c != nil || rec.take() != "" {
		t.Fatal("trace sans journal")
	}
}

// CTX-30 : ligne de fin avec l'issue, le premier octet et les timings llama-server.
func TestCallEnd(t *testing.T) {
	rec := &recorder{}
	ctx := WithLog(WithPurpose(context.Background(), "prime"), rec.log)
	base := "http://end.test/v1"
	c := Begin(ctx, base, "m", 0, nil, nil)
	c.Chunk(nil)
	c.Chunk([]byte(`{"cache_n":100,"prompt_n":50,"prompt_ms":500,"predicted_n":10,"predicted_ms":200}`))
	c.Chunk(nil) // un fragment sans timings ne les efface pas
	c.End(ctx, nil, 7, 3)
	got := rec.take()
	contains(t, got, "DEBUG call.end purpose=prime model=m slot=0 issue=ok duree_s=", " premier_octet_s=",
		" cache_tok=100 prefill_s=0.5 prefill_tok=50 prefill_tps=100 generation_s=0.2 generation_tok=10 generation_tps=50 total_s=0.7 chargement_s=0")
	if strings.Contains(got, "prompt_tok") {
		t.Fatalf("usage alors que les timings sont là : %s", got)
	}

	// Distant sans timings : usage ; erreur : WARN ; contexte annulé : annule.
	c = Begin(ctx, base, "d", nil, nil, nil)
	c.End(ctx, nil, 7, 3)
	contains(t, rec.take(), "issue=ok duree_s=", "prompt_tok=7 completion_tok=3")
	Begin(ctx, base, "d", nil, nil, nil).End(ctx, errors.New("HTTP 500 : "+strings.Repeat("x", 300)), 0, 0)
	got = rec.take()
	contains(t, got, "WARN call.end purpose=prime model=d slot=auto issue=erreur", "erreur=HTTP 500 : xxx")
	if strings.Contains(got, strings.Repeat("x", 200)) || strings.Contains(got, "premier_octet_s") {
		t.Fatalf("erreur non tronquée ou premier octet inventé : %s", got)
	}
	cctx, cancel := context.WithCancel(ctx)
	c = Begin(cctx, base, "d", nil, nil, nil)
	cancel()
	c.End(cctx, context.Canceled, 0, 0)
	contains(t, rec.take(), "DEBUG call.end purpose=prime model=d slot=auto issue=annule")
	c = Begin(ctx, base, "d", nil, nil, nil)
	c.End(ctx, nil, 1, 1)
	c.End(ctx, errors.New("deux fois"), 0, 0)
	if got := rec.take(); strings.Count(got, "call.end") != 1 {
		t.Fatalf("call.end dupliqué : %s", got)
	}
}

// Le rôle posé par l'appelant prime sur le défaut du point d'appel.
func TestWithDefault(t *testing.T) {
	if Purpose(WithDefault(context.Background(), "prime")) != "prime" {
		t.Fatal("défaut ignoré")
	}
	if Purpose(WithDefault(WithPurpose(context.Background(), "keepwarm"), "prime")) != "keepwarm" {
		t.Fatal("rôle de l'appelant écrasé")
	}
}
