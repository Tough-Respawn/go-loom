// Package llm parle à un serveur OpenAI-compatible en flux (AGT-01, AGT-02).
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/calltrace"
)

// Request est une requête chat completions. Messages commence par le prompt système.
type Request struct {
	Model     string
	Messages  []map[string]any
	Tools     []map[string]any
	MaxTokens int            // 0 = aucun plafond envoyé
	Extra     map[string]any // champs ajoutés au premier niveau du corps (extra_body)
	LoopGuard bool           // coupe le flux sur une ligne répétée (AGT-16)
}

// ToolCall est un appel d'outil reconstitué.
type ToolCall struct{ ID, Name, Arguments string }

// Usage est l'usage réel ou estimé d'un appel.
type Usage struct {
	Prompt, Completion, Total, Cached int
	Estimated                         bool
}

// Event est un fragment du flux : reasoning, text, tool_begin, tool_args.
type Event struct {
	Kind     string
	Text     string
	ID, Name string
	N        int // tool_args : longueur du fragment d'arguments
}

// Result est la réponse complète d'un appel.
type Result struct {
	Text, Reasoning string
	ToolCalls       []ToolCall
	FinishReason    string
	Usage           Usage
	Looped          string // ligne répétée qui a coupé le flux (80 car.), "" sinon
}

// StatusError est une réponse HTTP d'erreur du serveur modèle.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d : %s", e.Status, e.Body) }

// ProviderError est un fragment `{"error": ...}` reçu en plein flux (sans statut HTTP).
type ProviderError struct{ Message string }

func (e *ProviderError) Error() string { return "erreur du fournisseur : " + e.Message }

// Client est un client chat completions.
type Client struct {
	BaseURL, APIKey string
	MaxRetries      int           // nouvelles tentatives sur erreur transitoire avant le flux
	ConnectTimeout  time.Duration // défaut 120 s
	ReadTimeout     time.Duration // silence maximal entre deux octets reçus, défaut 600 s

	initOnce sync.Once
	hc       *http.Client // transport partagé : connexions réutilisées d'un appel à l'autre
}

// ErrReadTimeout : aucune donnée reçue pendant ReadTimeout.
var ErrReadTimeout = errors.New("délai de lecture dépassé")

func (c *Client) httpClient() *http.Client {
	c.initOnce.Do(func() {
		connect := c.ConnectTimeout
		if connect == 0 {
			connect = 120 * time.Second
		}
		c.hc = &http.Client{CheckRedirect: KeepHost, Transport: calltrace.FromEnv(&http.Transport{ // copie LOOM_DUMP_REQUESTS (CTX-31)
			Proxy:       http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{Timeout: connect}).DialContext,
		})}
	})
	return c.hc
}

// Stream envoie la requête en flux et appelle onEvent pour chaque fragment. Un journal
// porté par ctx reçoit la trace de l'appel, nouvelles tentatives comprises (CTX-30).
func (c *Client) Stream(ctx context.Context, req Request, onEvent func(Event)) (res Result, err error) {
	call := calltrace.Begin(ctx, c.BaseURL, req.Model, req.Extra["id_slot"], req.Tools, req.Messages)
	defer func() { call.End(ctx, err, res.Usage.Prompt, res.Usage.Completion) }()
	if onEvent == nil {
		onEvent = func(Event) {}
	}
	body, err := json.Marshal(c.body(req))
	if err != nil {
		return Result{}, err
	}
	for attempt := 0; ; attempt++ {
		res, err := c.once(ctx, body, req, onEvent, call)
		if err == nil || attempt >= c.MaxRetries || !retryable(err) || ctx.Err() != nil {
			return res, err
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(backoff(attempt)):
		}
	}
}

func (c *Client) body(req Request) map[string]any {
	b := map[string]any{}
	for k, v := range req.Extra {
		b[k] = v
	}
	b["model"] = req.Model
	b["messages"] = req.Messages
	b["stream"] = true
	b["stream_options"] = map[string]any{"include_usage": true}
	if req.MaxTokens > 0 {
		b["max_tokens"] = req.MaxTokens
	}
	if len(req.Tools) > 0 {
		b["tools"] = req.Tools
	}
	return b
}

// errStarted marque une erreur survenue après le début du flux : on ne rejoue pas.
type errStarted struct{ error }

func (e errStarted) Unwrap() error { return e.error }

func retryable(err error) bool {
	var started errStarted
	if errors.As(err, &started) || errors.Is(err, context.Canceled) {
		return false
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.Status == 408 || se.Status == 409 || se.Status == 429 || se.Status >= 500
	}
	return true // erreur de connexion
}

func backoff(attempt int) time.Duration {
	d := 500 * time.Millisecond << attempt
	return min(d, 8*time.Second)
}

func (c *Client) readTimeout() time.Duration {
	if c.ReadTimeout == 0 {
		return 600 * time.Second
	}
	return c.ReadTimeout
}

// post envoie le corps JSON ; une réponse hors 2xx devient une *StatusError.
func (c *Client) post(ctx context.Context, body []byte) (*http.Response, error) {
	url := strings.TrimRight(c.BaseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, &StatusError{Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	return resp, nil
}

// Complete envoie une requête non streamée et rend le texte de la réponse (résumé,
// CTX-07). ponytail: une seule tentative, l'appelant est tolérant à l'échec.
func (c *Client) Complete(ctx context.Context, req Request, temperature float64) (_ string, err error) {
	call := calltrace.Begin(ctx, c.BaseURL, req.Model, req.Extra["id_slot"], req.Tools, req.Messages)
	var usage Usage
	defer func() { call.End(ctx, err, usage.Prompt, usage.Completion) }()
	b := map[string]any{}
	for k, v := range req.Extra {
		b[k] = v
	}
	b["model"], b["messages"], b["temperature"] = req.Model, req.Messages, temperature
	if req.MaxTokens > 0 {
		b["max_tokens"] = req.MaxTokens
	}
	body, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, c.readTimeout())
	defer cancel()
	resp, err := c.post(ctx, body)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage   *rawUsage       `json:"usage"`
		Timings json.RawMessage `json:"timings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	call.Chunk(out.Timings)
	if out.Usage != nil {
		usage = out.Usage.normalize()
	}
	if len(out.Choices) == 0 {
		return "", errors.New("réponse sans choix")
	}
	return out.Choices[0].Message.Content, nil
}

func (c *Client) once(parent context.Context, body []byte, req Request, onEvent func(Event), call *calltrace.Call) (Result, error) {
	read := c.readTimeout()
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	idle := time.AfterFunc(read, func() { cancel(ErrReadTimeout) })
	defer idle.Stop()
	timedOut := func() error {
		if errors.Is(context.Cause(ctx), ErrReadTimeout) {
			return fmt.Errorf("%w (%s sans donnée)", ErrReadTimeout, read)
		}
		return nil
	}

	resp, err := c.post(ctx, body)
	if err != nil {
		if te := timedOut(); te != nil {
			return Result{}, te // rien reçu : on peut rejouer
		}
		return Result{}, err
	}
	defer resp.Body.Close()

	var res Result
	repBuf, repCounts := "", map[string]int{}
	type slot struct {
		id, name, args string
		announced      bool
	}
	slots := map[int]*slot{}
	gotUsage := false
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		idle.Reset(read)
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var ch chunk
		if json.Unmarshal([]byte(data), &ch) != nil {
			continue
		}
		call.Chunk(ch.Timings)
		if ch.Error != nil {
			return res, errStarted{&ProviderError{Message: ch.Error.Message}}
		}
		if ch.Usage != nil {
			gotUsage = true
			res.Usage = ch.Usage.normalize()
		}
		if len(ch.Choices) == 0 {
			continue
		}
		choice := ch.Choices[0]
		if t := choice.Delta.ReasoningContent; t != "" {
			res.Reasoning += t
			repBuf += t
			onEvent(Event{Kind: "reasoning", Text: t})
		}
		if t := choice.Delta.Content; t != "" {
			res.Text += t
			repBuf += t
			onEvent(Event{Kind: "text", Text: t})
		}
		if req.LoopGuard {
			var looped string
			if repBuf, looped = scanRepeat(repBuf, repCounts); looped != "" {
				res.Looped = string([]rune(looped)[:min(80, utf8.RuneCountInString(looped))])
				break
			}
		}
		for _, tc := range choice.Delta.ToolCalls {
			s := slots[tc.Index]
			if s == nil {
				s = &slot{}
				slots[tc.Index] = s
			}
			if tc.ID != "" {
				s.id = tc.ID
			}
			if tc.Function.Name != "" {
				s.name = tc.Function.Name
			}
			if !s.announced && s.id != "" && s.name != "" {
				s.announced = true
				onEvent(Event{Kind: "tool_begin", ID: s.id, Name: s.name})
			}
			if a := tc.Function.Arguments; a != "" {
				s.args += a
				if s.id != "" {
					onEvent(Event{Kind: "tool_args", ID: s.id, N: utf8.RuneCountInString(a)})
				}
			}
		}
		if choice.FinishReason != "" {
			res.FinishReason = choice.FinishReason
		}
	}
	if te := timedOut(); te != nil {
		return res, errStarted{te}
	}
	if err := sc.Err(); err != nil {
		return res, errStarted{err}
	}
	idx := make([]int, 0, len(slots))
	for i := range slots {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		s := slots[i]
		res.ToolCalls = append(res.ToolCalls, ToolCall{ID: s.id, Name: s.name, Arguments: s.args})
	}
	if !gotUsage {
		res.Usage = estimate(req.Messages, res)
	}
	return res, nil
}

// Seules les longues lignes comptent, pour ignorer les motifs courts du code (AGT-16,
// `loom/agent/streaming.py:133-151`).
const (
	loopThreshold = 10
	loopMinLen    = 24
)

// scanRepeat compte les lignes closes de buf et rend le reste incomplet, plus la ligne
// qui atteint loopThreshold occurrences.
func scanRepeat(buf string, counts map[string]int) (string, string) {
	i := strings.LastIndexByte(buf, '\n')
	if i < 0 {
		return buf, ""
	}
	for _, ln := range strings.Split(buf[:i], "\n") {
		norm := strings.TrimSpace(ln)
		if utf8.RuneCountInString(norm) < loopMinLen {
			continue
		}
		if counts[norm]++; counts[norm] >= loopThreshold {
			return buf[i+1:], norm
		}
	}
	return buf[i+1:], ""
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage   *rawUsage       `json:"usage"`
	Timings json.RawMessage `json:"timings"` // llama-server, fragment final (CTX-30)
	Error   *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type rawUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	CachedTokens        int `json:"cached_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *rawUsage) normalize() Usage {
	cached := 0
	if u.PromptTokensDetails != nil {
		cached = u.PromptTokensDetails.CachedTokens
	}
	if cached == 0 {
		cached = u.CachedTokens
	}
	return Usage{Prompt: u.PromptTokens, Completion: u.CompletionTokens, Total: u.TotalTokens, Cached: cached}
}

// estimate : 3 caractères par token quand le flux ne porte pas d'usage (AGT-01).
func estimate(messages []map[string]any, res Result) Usage {
	in := 0
	for _, m := range messages {
		in += MessageChars(m)
	}
	out := utf8.RuneCountInString(res.Text) + utf8.RuneCountInString(res.Reasoning)
	for _, tc := range res.ToolCalls {
		out += utf8.RuneCountInString(tc.Arguments)
	}
	p, c := in/3, out/3
	return Usage{Prompt: p, Completion: c, Total: p + c, Estimated: true}
}

// ContentChars est la taille d'un contenu : texte, ou parts texte d'un contenu
// multimodal (CTX-01).
func ContentChars(content any) int {
	n := 0
	switch c := content.(type) {
	case string:
		n = utf8.RuneCountInString(c)
	case []any:
		for _, part := range c {
			if p, ok := part.(map[string]any); ok {
				if t, ok := p["text"].(string); ok {
					n += utf8.RuneCountInString(t)
				}
			}
		}
	}
	return n
}

// ToolArgsChars est la taille des appels d'outils d'un message : noms et arguments.
func ToolArgsChars(m map[string]any) int {
	n := 0
	calls, _ := m["tool_calls"].([]any)
	for _, c := range calls {
		cm, _ := c.(map[string]any)
		if fn, ok := cm["function"].(map[string]any); ok {
			name, _ := fn["name"].(string)
			args, _ := fn["arguments"].(string)
			n += utf8.RuneCountInString(name) + utf8.RuneCountInString(args)
		}
	}
	return n
}

// MessageChars est la taille d'un message, appels d'outils compris (CTX-01,
// `loom/agent/compaction.py:20-42`).
func MessageChars(m map[string]any) int { return ContentChars(m["content"]) + ToolArgsChars(m) }
