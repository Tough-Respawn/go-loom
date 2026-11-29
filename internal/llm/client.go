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
)

// Request est une requête chat completions. Messages commence par le prompt système.
type Request struct {
	Model     string
	Messages  []map[string]any
	Tools     []map[string]any
	MaxTokens int            // 0 = aucun plafond envoyé
	Extra     map[string]any // champs ajoutés au premier niveau du corps (extra_body)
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
}

// StatusError est une réponse HTTP d'erreur du serveur modèle.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d : %s", e.Status, e.Body) }

// Client est un client chat completions.
type Client struct {
	BaseURL, APIKey string
	MaxRetries      int           // nouvelles tentatives sur erreur transitoire avant le flux
	ConnectTimeout  time.Duration // défaut 120 s
	ReadTimeout     time.Duration // silence maximal entre deux octets reçus, défaut 600 s

	initOnce sync.Once
	hc       *http.Client // transport partagé : connexions réutilisées d'un appel à l'autre
}

// errReadTimeout : aucune donnée reçue pendant ReadTimeout.
var errReadTimeout = errors.New("délai de lecture dépassé")

func (c *Client) httpClient() *http.Client {
	c.initOnce.Do(func() {
		connect := c.ConnectTimeout
		if connect == 0 {
			connect = 120 * time.Second
		}
		c.hc = &http.Client{Transport: &http.Transport{
			Proxy:       http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{Timeout: connect}).DialContext,
		}}
	})
	return c.hc
}

// Stream envoie la requête en flux et appelle onEvent pour chaque fragment.
func (c *Client) Stream(ctx context.Context, req Request, onEvent func(Event)) (Result, error) {
	if onEvent == nil {
		onEvent = func(Event) {}
	}
	body, err := json.Marshal(c.body(req))
	if err != nil {
		return Result{}, err
	}
	for attempt := 0; ; attempt++ {
		res, err := c.once(ctx, body, req.Messages, onEvent)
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

func (c *Client) once(parent context.Context, body []byte, messages []map[string]any, onEvent func(Event)) (Result, error) {
	read := c.ReadTimeout
	if read == 0 {
		read = 600 * time.Second
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	idle := time.AfterFunc(read, func() { cancel(errReadTimeout) })
	defer idle.Stop()
	timedOut := func() error {
		if errors.Is(context.Cause(ctx), errReadTimeout) {
			return fmt.Errorf("%w (%s sans donnée)", errReadTimeout, read)
		}
		return nil
	}

	url := strings.TrimRight(c.BaseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		if te := timedOut(); te != nil {
			return Result{}, te // rien reçu : on peut rejouer
		}
		return Result{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return Result{}, &StatusError{Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}

	var res Result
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
		if ch.Error != nil {
			return res, errStarted{fmt.Errorf("erreur du fournisseur : %s", ch.Error.Message)}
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
			onEvent(Event{Kind: "reasoning", Text: t})
		}
		if t := choice.Delta.Content; t != "" {
			res.Text += t
			onEvent(Event{Kind: "text", Text: t})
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
		res.Usage = estimate(messages, res)
	}
	return res, nil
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
	Usage *rawUsage `json:"usage"`
	Error *struct {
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
		in += messageChars(m)
	}
	out := utf8.RuneCountInString(res.Text) + utf8.RuneCountInString(res.Reasoning)
	for _, tc := range res.ToolCalls {
		out += utf8.RuneCountInString(tc.Arguments)
	}
	p, c := in/3, out/3
	return Usage{Prompt: p, Completion: c, Total: p + c, Estimated: true}
}

func messageChars(m map[string]any) int {
	n := 0
	switch content := m["content"].(type) {
	case string:
		n += utf8.RuneCountInString(content)
	case []any:
		for _, part := range content {
			if p, ok := part.(map[string]any); ok {
				if t, ok := p["text"].(string); ok {
					n += utf8.RuneCountInString(t)
				}
			}
		}
	}
	if calls, ok := m["tool_calls"].([]any); ok {
		for _, c := range calls {
			if fn, ok := c.(map[string]any)["function"].(map[string]any); ok {
				if a, ok := fn["arguments"].(string); ok {
					n += utf8.RuneCountInString(a)
				}
			}
		}
	}
	return n
}
