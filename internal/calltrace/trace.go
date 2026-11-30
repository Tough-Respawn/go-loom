package calltrace

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Log reçoit une ligne de trace : niveau, événement, paires clé-valeur.
type Log func(level, event string, kv ...any)

type logKey struct{}

// WithLog porte le journal de la session : chaque appel modèle fait sous ce contexte y
// laisse `call.request`, `prefix.diff` et `call.end` (CTX-30, `loom/agent/calltrace.py`).
func WithLog(ctx context.Context, log Log) context.Context {
	return context.WithValue(ctx, logKey{}, log)
}

// WithDefault pose le rôle p si le contexte n'en porte aucun : le rôle posé par
// l'appelant (keepwarm qui ré-amorce) prime sur le défaut du point d'appel (prime).
func WithDefault(ctx context.Context, p string) context.Context {
	if s, _ := ctx.Value(purposeKey{}).(string); s != "" {
		return ctx
	}
	return WithPurpose(ctx, p)
}

type element struct{ label, print string }

var (
	mu sync.Mutex
	// Dernière liste d'éléments par (serveur, modèle, slot) : le cache llama-server est
	// propre à un slot, c'est donc par slot qu'une divergence de préfixe coûte.
	last = map[string][]element{}
)

func md5x(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])[:8]
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// elements rend le prompt dans l'ordre de rendu du gabarit : schémas d'outils, sections
// `# ` du prompt système, puis chaque message (longueur:md5-8).
func elements(tools, messages []map[string]any) []element {
	tp := "T:0:-"
	if len(tools) > 0 {
		blob := jsonText(tools)
		tp = fmt.Sprintf("T:%d:%d:%s", len(tools), utf8.RuneCountInString(blob), md5x(blob))
	}
	out := []element{{"outils", tp}}
	for i, m := range messages {
		content, ok := m["content"].(string)
		if !ok {
			content = jsonText(m["content"])
		}
		if tc, ok := m["tool_calls"]; ok && tc != nil {
			content += jsonText(tc)
		}
		if i == 0 && m["role"] == "system" {
			out = append(out, sections(content)...)
			continue
		}
		role, _ := m["role"].(string)
		if role == "" {
			role = "?"
		}
		out = append(out, element{fmt.Sprintf("message %d (%s)", i, role), fmt.Sprintf("%d:%s", utf8.RuneCountInString(content), md5x(content))})
	}
	return out
}

// sections découpe le prompt système sur ses titres `# ` ; le texte d'avant est « (début) ».
func sections(text string) []element {
	type sec struct{ title, body string }
	secs := []sec{{title: "(début)"}}
	for _, line := range strings.SplitAfter(text, "\n") {
		if strings.HasPrefix(line, "# ") {
			title := []rune(strings.TrimSpace(line[2:]))
			secs = append(secs, sec{string(title[:min(len(title), 60)]), line})
		} else {
			secs[len(secs)-1].body += line
		}
	}
	var out []element
	for _, s := range secs {
		if s.body != "" || s.title != "(début)" {
			out = append(out, element{"system « " + s.title + " »", fmt.Sprintf("%d:%s", utf8.RuneCountInString(s.body), md5x(s.body))})
		}
	}
	return out
}

// diff compare deux listes : premier, identique, ajout (cur prolonge prev), sinon
// diverge et l'index du premier élément différent (-1 hors divergence).
func diff(prev, cur []element) (string, int) {
	if prev == nil {
		return "premier", -1
	}
	for i := range min(len(prev), len(cur)) {
		if prev[i] != cur[i] {
			return "diverge", i
		}
	}
	switch {
	case len(cur) == len(prev):
		return "identique", -1
	case len(cur) > len(prev):
		return "ajout", -1
	}
	return "diverge", len(cur)
}

// Call est un appel modèle tracé ; nil (sans journal) ne trace rien.
type Call struct {
	log            Log
	purpose, model string
	slot           any
	t0             time.Time
	firstByte      time.Duration // -1 : rien reçu
	timings        map[string]any
	once           sync.Once
}

// Begin écrit `call.request` (et `prefix.diff` sur divergence) pour un appel vers base ;
// slot nil = aucun (distant, `auto`).
func Begin(ctx context.Context, base, model string, slot any, tools, messages []map[string]any) *Call {
	log, _ := ctx.Value(logKey{}).(Log)
	if log == nil {
		return nil
	}
	c := &Call{log: log, purpose: Purpose(ctx), model: model, slot: slot, t0: time.Now(), firstByte: -1}
	if slot == nil {
		c.slot = "auto"
	}
	cur := elements(tools, messages)
	key := fmt.Sprintf("%s\x00%s\x00%v", base, model, slot)
	if slot == nil {
		// Distant : le cache du fournisseur est par préfixe, un titre ou un résumé n'évince
		// pas la conversation ; comparer à la même famille (fausse alerte « outils » sur
		// GLM après un titre, `calltrace.py:162-164`).
		family := c.purpose
		if family == "turn" || family == "prime" || family == "keepwarm" {
			family = "conv"
		}
		key = base + "\x00" + model + "\x00" + family
	}
	mu.Lock()
	prev := last[key]
	last[key] = cur
	mu.Unlock()
	verdict, idx := diff(prev, cur)
	kv := []any{"purpose", c.purpose, "model", model, "slot", c.slot, "msgs", len(messages), "prefixe", verdict}
	if idx < 0 {
		log("DEBUG", "call.request", kv...)
		return c
	}
	at := func(l []element) element {
		if idx < len(l) {
			return l[idx]
		}
		return element{print: "(absent)"}
	}
	label := at(cur).label
	if label == "" {
		label = prev[idx].label
	}
	log("DEBUG", "call.request", append(kv, "diverge_a", label)...)
	log("INFO", "prefix.diff", "purpose", c.purpose, "model", model, "slot", c.slot, "element", label, "index", idx,
		"avant", at(prev).print, "apres", at(cur).print, "elements_communs", idx)
	return c
}

// Chunk note un fragment reçu (premier octet) et les timings llama-server qu'il porte.
func (c *Call) Chunk(timings json.RawMessage) {
	if c == nil {
		return
	}
	if c.firstByte < 0 {
		c.firstByte = time.Since(c.t0)
	}
	var t map[string]any
	if len(timings) > 0 && json.Unmarshal(timings, &t) == nil && len(t) > 0 {
		c.timings = t
	}
}

func round1(x float64) float64 { return math.Round(x*10) / 10 }

func num(t map[string]any, k string) float64 {
	f, _ := t[k].(float64)
	return f
}

// End écrit `call.end` une seule fois : issue (ok, annule, erreur), durées, timings du
// serveur, à défaut l'usage (prompt, completion).
func (c *Call) End(ctx context.Context, err error, prompt, completion int) {
	if c == nil {
		return
	}
	c.once.Do(func() {
		issue, level := "ok", "DEBUG"
		switch {
		case err == nil:
		case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
			issue = "annule"
		default:
			issue, level = "erreur", "WARN"
		}
		kv := []any{"purpose", c.purpose, "model", c.model, "slot", c.slot, "issue", issue, "duree_s", round1(time.Since(c.t0).Seconds())}
		if c.firstByte >= 0 {
			kv = append(kv, "premier_octet_s", round1(c.firstByte.Seconds()))
		}
		switch t := c.timings; {
		case t != nil:
			ppMS, ppN, tgMS, tgN := num(t, "prompt_ms"), num(t, "prompt_n"), num(t, "predicted_ms"), num(t, "predicted_n")
			ppTPS, tgTPS := 0.0, 0.0
			if ppMS > 0 {
				ppTPS = round1(ppN / (ppMS / 1000))
			}
			if tgMS >= 1 { // sous 1 ms (un token d'amorçage), le débit n'a pas de sens
				tgTPS = round1(tgN / (tgMS / 1000))
			}
			kv = append(kv, "cache_tok", int(num(t, "cache_n")), "prefill_s", round1(ppMS/1000), "prefill_tok", int(ppN),
				"prefill_tps", ppTPS, "generation_s", round1(tgMS/1000), "generation_tok", int(tgN), "generation_tps", tgTPS,
				"total_s", round1((ppMS+tgMS)/1000))
			if c.firstByte >= 0 { // attente avant le premier octet moins le prefill : chargement, file
				kv = append(kv, "chargement_s", round1(max(0, float64(c.firstByte.Microseconds())/1000-ppMS)/1000))
			}
		case err == nil:
			kv = append(kv, "prompt_tok", prompt, "completion_tok", completion)
		}
		if err != nil {
			msg := []rune(err.Error())
			kv = append(kv, "erreur", string(msg[:min(len(msg), 200)]))
		}
		c.log(level, "call.end", kv...)
	})
}
