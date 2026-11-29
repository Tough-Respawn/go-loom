// Package agent implémente la boucle tool-use d'un tour (AGT-01 à AGT-06).
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Event est un événement destiné au client : son type SSE et ses champs (WEB-11).
type Event struct {
	Type   string
	Fields map[string]any
}

// Agent porte la configuration d'une session.
type Agent struct {
	Client    *llm.Client
	Model     string
	MaxTokens int            // 0 = aucun plafond (distant sans plafond déclaré)
	Extra     map[string]any // extra_body du modèle local (AGT-01)
	Tools     *tools.Registry
	System    string
	MaxIters  int // filet anti-emballement (AGT-05, CFG-19)
}

const truncatedArgs = "erreur: arguments tronqués (réponse coupée). Réémets cet appel d'outil, en plus court."

// Turn joue un tour complet : il rend l'historique mis à jour (sans le prompt
// système) et la raison d'arrêt (AGT-04).
func (a *Agent) Turn(ctx context.Context, history []map[string]any, user string, emit func(Event)) ([]map[string]any, string, error) {
	history = append(history, map[string]any{"role": "user", "content": user})
	var schemas []map[string]any
	if a.Tools != nil {
		schemas = a.Tools.Schemas()
	}
	onEvent := func(e llm.Event) {
		switch e.Kind {
		case "reasoning", "text":
			emit(Event{e.Kind, map[string]any{"text": e.Text}})
		case "tool_begin":
			emit(Event{"tool_begin", map[string]any{"id": e.ID, "name": e.Name}})
		case "tool_args":
			emit(Event{"tool_args", map[string]any{"id": e.ID, "n": e.N}})
		}
	}

	for iter := 0; iter < a.MaxIters; iter++ {
		messages := append([]map[string]any{{"role": "system", "content": a.System}}, history...)
		res, err := a.Client.Stream(ctx, llm.Request{
			Model: a.Model, Messages: messages, Tools: schemas, MaxTokens: a.MaxTokens, Extra: a.Extra,
		}, onEvent)
		if err != nil {
			return history, "api_error", err
		}
		emit(Event{"usage", map[string]any{
			"prompt_tokens": res.Usage.Prompt, "completion_tokens": res.Usage.Completion,
			"total_tokens": res.Usage.Total, "cached_tokens": res.Usage.Cached,
		}})

		asst := map[string]any{"role": "assistant", "content": res.Text}
		if res.Reasoning != "" {
			asst["reasoning_content"] = res.Reasoning
		}
		if len(res.ToolCalls) == 0 {
			res.ToolCalls = salvage(res.Text, res.Reasoning) // AGT-03
		}
		if len(res.ToolCalls) == 0 {
			return append(history, asst), "natural", nil
		}
		if res.Text == "" {
			asst["content"] = nil
		}
		calls := make([]any, len(res.ToolCalls))
		for i, tc := range res.ToolCalls {
			calls[i] = map[string]any{"id": tc.ID, "type": "function",
				"function": map[string]any{"name": tc.Name, "arguments": safeArgs(tc.Arguments)}}
		}
		asst["tool_calls"] = calls
		history = append(history, asst)

		for _, tc := range res.ToolCalls {
			emit(Event{"tool_call", map[string]any{"id": tc.ID, "name": tc.Name}})
			args, ok := parseArgs(tc.Arguments)
			var out string
			if !ok {
				out = truncatedArgs
			} else {
				out = a.Tools.Run(tc.Name, args)
			}
			argMap, _ := args.(map[string]any)
			emit(Event{"tool_result", resultPayload(tc.ID, tc.Name, tools.OK(out), out, argMap)})
			history = append(history, map[string]any{"role": "tool", "tool_call_id": tc.ID, "content": out})
		}
	}
	stop := fmt.Sprintf("\n(arrêt : backstop anti-runaway atteint après %d tours d'outils — "+
		"cas anormal ; relance pour reprendre là où ça s'est arrêté).", a.MaxIters)
	emit(Event{"text", map[string]any{"text": stop}})
	return append(history, map[string]any{"role": "assistant", "content": stop}), "max_iters", nil
}

// parseArgs décode les arguments JSON (nombres gardés exacts) ; ok=false s'ils sont
// tronqués (AGT-10).
func parseArgs(raw string) (any, bool) {
	if raw == "" {
		raw = "{}"
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || dec.More() {
		return map[string]any{}, false
	}
	return v, true
}

// safeArgs garde dans l'historique des arguments JSON valides : `{}` à la place d'un
// JSON tronqué, sinon chaque requête suivante échoue (AGT-06).
func safeArgs(raw string) string {
	if _, ok := parseArgs(raw); ok && raw != "" {
		return raw
	}
	return "{}"
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// resultPayload construit l'événement tool_result (AGT-06, `loom/agent/toolrun.py:106`).
// ponytail: cas génériques seulement ; detail et in_full spécialisés de write_file,
// edit_file, append_file et run_shell arrivent avec ces outils.
func resultPayload(id, name string, ok bool, out string, args map[string]any) map[string]any {
	in := str(args["path"])
	if in == "" {
		b, _ := json.Marshal(args)
		in = string(b)
	}
	p := map[string]any{
		"id": id, "name": name, "ok": ok,
		"preview":  trunc(out, 300),
		"path":     args["path"],
		"cmd":      args["command"],
		"detail":   nil,
		"in_full":  trunc(in, 8000),
		"out_full": trunc(out, 8000),
	}
	if out != "" {
		p["detail"] = trunc(out, 4000)
	}
	return p
}

var (
	toolCallBlock = regexp.MustCompile(`(?is)<tool_call>\s*(.*?)\s*</tool_call>`)
	funcXML       = regexp.MustCompile(`(?is)<function=([\w.\-]+)\s*>(.*?)</function>`)
	paramXML      = regexp.MustCompile(`(?is)<parameter=([\w.\-]+)\s*>(.*?)</parameter>`)
	funcStart     = regexp.MustCompile(`<function=([\w.\-]+)`)
)

// salvage reconstruit les appels d'outils écrits dans le texte ou le raisonnement
// quand le canal structuré est vide (AGT-03, `loom/agent/streaming.py:256`).
func salvage(text, reasoning string) []llm.ToolCall {
	blob := text + "\n" + reasoning
	var calls []llm.ToolCall
	add := func(name string, args any) {
		if name = strings.TrimSpace(name); name == "" {
			return
		}
		arguments, isStr := args.(string)
		if !isStr {
			b, _ := json.Marshal(args)
			arguments = string(b)
		}
		calls = append(calls, llm.ToolCall{ID: fmt.Sprintf("salvage-%d", len(calls)), Name: name, Arguments: arguments})
	}
	params := func(body string) map[string]any {
		p := map[string]any{}
		for _, m := range paramXML.FindAllStringSubmatch(body, -1) {
			p[m[1]] = strings.TrimSpace(m[2])
		}
		return p
	}
	for _, m := range toolCallBlock.FindAllStringSubmatch(blob, -1) {
		inner := strings.TrimSpace(m[1])
		var obj map[string]any
		if json.Unmarshal([]byte(inner), &obj) == nil {
			if name, _ := obj["name"].(string); name != "" {
				args, ok := obj["arguments"]
				if !ok {
					args = map[string]any{}
				}
				add(name, args)
				continue
			}
		}
		if f := funcStart.FindStringSubmatch(inner); f != nil {
			add(f[1], params(inner))
		}
	}
	if len(calls) == 0 {
		for _, m := range funcXML.FindAllStringSubmatch(blob, -1) {
			add(m[1], params(m[2]))
		}
	}
	return calls
}
