package agent

import (
	"math"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/llm"
)

// Prices : prix d'un modèle distant en USD par million de tokens (CTX-28).
type Prices struct{ In, Out, Cached float64 }

// Counters : compteurs de session (CTX-28), tenus et persistés par la session ;
// remis à zéro par reset.
type Counters struct {
	TokensIn, TokensOut, TokensCached, APICalls int
	ContextTokens                               int // prompt du dernier appel du fil principal
	CostUSD                                     float64
}

// Add cumule un appel ; setContext=false pour l'usage d'un sous-agent, qui compte dans
// les totaux et le coût mais jamais dans la jauge (`loom/agent/conversation.py:47-80`).
func (c *Counters) Add(prompt, completion, cached int, p Prices, setContext bool) {
	cached = min(cached, prompt)
	c.TokensIn += prompt
	c.TokensOut += completion
	c.TokensCached += cached
	c.APICalls++
	if setContext {
		c.ContextTokens = prompt
	}
	pc := p.Cached
	if pc <= 0 {
		pc = p.In
	}
	c.CostUSD += float64(prompt-cached)/1e6*p.In + float64(cached)/1e6*pc + float64(completion)/1e6*p.Out
}

// Totals rend les champs de l'événement totals (WEB-11).
func (c *Counters) Totals(window int, source string) map[string]any {
	pct := 0
	if c.TokensIn > 0 {
		pct = int(math.RoundToEven(float64(c.TokensCached) / float64(c.TokensIn) * 100)) // round() de Python
	}
	return map[string]any{
		"tokens_in": c.TokensIn, "tokens_out": c.TokensOut, "tokens_cached": c.TokensCached,
		"cache_pct": pct, "cost_usd": math.Round(c.CostUSD*1e4) / 1e4, "api_calls": c.APICalls,
		"context_tokens": c.ContextTokens, "context_window": window, "context_source": source,
	}
}

// liveMetrics : compteurs du tour pour l'événement metrics (`loom/web/routes/chat.py:848-1116`).
type liveMetrics struct {
	sent, recv, live, burst int // recv = complétions confirmées ; live = fragments depuis le dernier usage
	burstStart, lastTok     time.Time
	rate                    float64
}

// tick compte un fragment : débit sur la rafale courante, close après 1 s sans fragment.
func (t *turn) tick() {
	if t.a.Counters == nil {
		return
	}
	m, now := &t.metrics, time.Now()
	if m.lastTok.IsZero() || now.Sub(m.lastTok) > time.Second {
		m.burstStart, m.burst = now, 0
	}
	m.burst++
	m.live++
	m.lastTok = now
	m.rate = 0
	if span := now.Sub(m.burstStart).Seconds(); span > 0 {
		m.rate = math.Round(float64(m.burst)/span*10) / 10
	}
	t.emit(Event{"metrics", map[string]any{"sent": m.sent, "recv": m.recv + m.live, "tok_s": m.rate}})
}

// usage relaie l'usage d'un appel, puis metrics et totals.
func (t *turn) usage(u llm.Usage) {
	t.emit(Event{"usage", map[string]any{"prompt_tokens": u.Prompt, "completion_tokens": u.Completion,
		"total_tokens": u.Total, "cached_tokens": u.Cached}})
	if t.a.Counters == nil {
		return
	}
	t.a.Counters.Add(u.Prompt, u.Completion, u.Cached, t.a.Prices, true)
	m := &t.metrics
	m.sent += u.Prompt
	m.recv += u.Completion
	m.live = 0
	t.emit(Event{"metrics", map[string]any{"sent": m.sent, "recv": m.recv, "tok_s": m.rate}})
	t.totals()
}

func (t *turn) totals() {
	t.emit(Event{"totals", t.a.Counters.Totals(t.a.Window, t.windowSource())})
}

func (t *turn) windowSource() string {
	switch {
	case t.a.WindowSource != "":
		return t.a.WindowSource
	case t.a.Remote:
		return "config"
	}
	return "local"
}
