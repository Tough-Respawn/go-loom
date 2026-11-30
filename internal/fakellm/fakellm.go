// Package fakellm est le faux serveur modèle du banc de test (docs/spec/README.md) :
// un serveur OpenAI-compatible local dont les réponses sont scriptées et qui
// enregistre chaque requête reçue.
package fakellm

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// Call est un appel d'outil émis par le faux modèle ; Args est découpé en fragments.
type Call struct {
	ID, Name string
	Args     []string
}

// Usage est l'usage renvoyé en fin de flux.
type Usage struct{ Prompt, Completion, Total, Cached int }

// Reply est la réponse scriptée à une requête.
type Reply struct {
	Reasoning []string
	Text      []string
	Calls     []Call
	Finish    string // défaut : "tool_calls" s'il y a des appels, sinon "stop"
	Usage     *Usage // défaut : {10, 5, 15, 0}
	NoUsage   bool   // flux sans usage
	Status    int    // statut HTTP d'erreur (corps = Body), 0 = flux normal
	Body      string
	CutAfter  int            // coupe la connexion après ce nombre de fragments (0 = jamais)
	ErrorMsg  string         // émet un fragment {"error":{"message":...}} puis termine
	Delay     time.Duration  // attente avant d'envoyer les en-têtes
	Timings   map[string]any // extension `timings` de llama-server, sur le fragment final
}

// Request est une requête reçue.
type Request struct {
	Path   string
	Header http.Header
	Body   map[string]any
}

// Server est le faux serveur modèle.
type Server struct {
	URL  string // base OpenAI : http://127.0.0.1:<port>/v1
	Next func(n int) Reply
	// Other sert toute route autre que /v1/chat/completions (routes de slot llama.cpp,
	// /v1/models d'un fournisseur...) ; nil : /v1/models par défaut, sinon 404.
	Other http.HandlerFunc

	srv      *httptest.Server
	mu       sync.Mutex
	replies  []Reply
	requests []Request
}

// Start démarre un faux serveur qui joue les réponses dans l'ordre, puis la dernière
// en boucle (ou Next si défini).
func Start(replies ...Reply) *Server {
	s := &Server{replies: replies}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	s.URL = s.srv.URL + "/v1"
	return s
}

// Close arrête le serveur.
func (s *Server) Close() { s.srv.Close() }

// Requests rend une copie des requêtes reçues sur /v1/chat/completions, streamées ou
// non (une requête non streamée reçoit le texte de sa réponse en un bloc JSON).
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if s.Other != nil && r.URL.Path != "/v1/chat/completions" {
		s.Other(w, r)
		return
	}
	if r.URL.Path == "/v1/models" {
		fmt.Fprint(w, `{"object":"list","data":[{"id":"fake","object":"model"}]}`)
		return
	}
	if r.URL.Path != "/v1/chat/completions" {
		http.NotFound(w, r)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)

	s.mu.Lock()
	n := len(s.requests)
	s.requests = append(s.requests, Request{Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
	var rep Reply
	switch {
	case n < len(s.replies):
		rep = s.replies[n]
	case s.Next != nil:
		rep = s.Next(n)
	case len(s.replies) > 0:
		rep = s.replies[len(s.replies)-1]
	default:
		rep = Reply{Text: []string{"ok"}}
	}
	s.mu.Unlock()

	if rep.Delay > 0 {
		select {
		case <-time.After(rep.Delay):
		case <-r.Context().Done():
			return
		}
	}
	if rep.Status != 0 {
		http.Error(w, rep.Body, rep.Status)
		return
	}
	if body["stream"] != true { // requête non streamée (résumé) : texte en un bloc
		w.Header().Set("Content-Type", "application/json")
		out := map[string]any{"object": "chat.completion", "choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": strings.Join(rep.Text, "")},
		}}}
		if rep.Timings != nil {
			out["timings"] = rep.Timings
		}
		json.NewEncoder(w).Encode(out)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	sent := 0
	send := func(chunk map[string]any) bool {
		if rep.CutAfter > 0 && sent >= rep.CutAfter {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					conn.Close()
				}
			}
			return false
		}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
		sent++
		time.Sleep(time.Millisecond)
		return true
	}
	delta := func(d map[string]any) map[string]any {
		return map[string]any{"object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": d}}}
	}
	if rep.ErrorMsg != "" {
		send(map[string]any{"error": map[string]any{"message": rep.ErrorMsg}})
		fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}
	for _, t := range rep.Reasoning {
		if !send(delta(map[string]any{"reasoning_content": t})) {
			return
		}
	}
	for _, t := range rep.Text {
		if !send(delta(map[string]any{"content": t})) {
			return
		}
	}
	for i, c := range rep.Calls {
		for k, frag := range c.Args {
			tc := map[string]any{"index": i, "function": map[string]any{"arguments": frag}}
			if k == 0 {
				tc["id"], tc["type"] = c.ID, "function"
				tc["function"].(map[string]any)["name"] = c.Name
			}
			if !send(delta(map[string]any{"tool_calls": []any{tc}})) {
				return
			}
		}
	}
	finish := rep.Finish
	if finish == "" {
		finish = "stop"
		if len(rep.Calls) > 0 {
			finish = "tool_calls"
		}
	}
	final := delta(map[string]any{})
	final["choices"].([]any)[0].(map[string]any)["finish_reason"] = finish
	if rep.Timings != nil {
		final["timings"] = rep.Timings
	}
	if !send(final) {
		return
	}
	if !rep.NoUsage {
		u := Usage{10, 5, 15, 0}
		if rep.Usage != nil {
			u = *rep.Usage
		}
		send(map[string]any{"object": "chat.completion.chunk", "choices": []any{}, "usage": map[string]any{
			"prompt_tokens": u.Prompt, "completion_tokens": u.Completion, "total_tokens": u.Total,
			"prompt_tokens_details": map[string]any{"cached_tokens": u.Cached},
		}})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}
