// Package agent implémente la boucle tool-use d'un tour (01-boucle-agent.md) : appels
// modèle en flux, exécution des outils, gardes, compaction et télémétrie de session.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Event est un événement destiné au client : son type SSE et ses champs (WEB-11).
type Event struct {
	Type   string
	Fields map[string]any
}

// Decision est la décision de permission d'un appel (SEC-01, SEC-02) : Action vaut
// "allow", "ask" ou "deny" ; la valeur nulle vaut "allow". Reason est citée dans le
// refus renvoyé au modèle (SEC-04).
type Decision struct{ Action, Reason string }

// MonitorEvent est une ligne asynchrone d'un monitor (AGT-31).
type MonitorEvent struct {
	ID, MonitorID, Description, Text string
	ModelContent                     string // contenu vu par le modèle (déjà encadré comme donnée externe)
	Final                            bool
}

// Limits porte les plafonds des gardes de boucle, réglables par la config (règle 8 du
// README de la spec). Valeurs de Loom : DefaultLimits.
type Limits struct {
	RepeatLimit        int // AGT-15
	MaxLoopBreaks      int // AGT-16
	MaxLengthContinues int // AGT-17
	MaxEmptyRetries    int // AGT-18
	MaxActNudges       int // AGT-19 à AGT-21 (budget partagé)
	MaxOverflowRetries int // AGT-26 et CTX-06 étages 1 et 2 (compteur partagé)
	MaxSummaries       int // CTX-06 étage 3
	KeepRecentTools    int // CTX-03
	KeepRecentMessages int // CTX-08, [chat] keep_recent_messages
}

// DefaultLimits rend les plafonds de Loom (`loom/agent/client.py:1491-1506`,
// `config/defaults.toml:112`).
func DefaultLimits() *Limits {
	return &Limits{RepeatLimit: 3, MaxLoopBreaks: 2, MaxLengthContinues: 30, MaxEmptyRetries: 2, MaxActNudges: 2,
		MaxOverflowRetries: 2, MaxSummaries: 1, KeepRecentTools: 4, KeepRecentMessages: 6}
}

// Agent porte la configuration d'un tour. Chaque champ optionnel garde, à sa valeur
// nulle, le comportement de la tranche 1.
type Agent struct {
	Client    *llm.Client
	Model     string         // nom côté fournisseur
	MaxTokens int            // plafond de sortie (CTX-02) ; 0 = aucun (distant sans plafond déclaré)
	Extra     map[string]any // extra_body du modèle local (AGT-01)
	Tools     *tools.Registry
	System    string // prompt système envoyé tel quel
	MaxIters  int    // filet anti-emballement (AGT-05, CFG-19)

	// Limits active les gardes (AGT-15 à AGT-23), la compaction (CTX-03 à CTX-10) et
	// l'échelle d'erreurs (AGT-25, AGT-26, CTX-06). nil : une erreur d'appel remonte
	// telle quelle et le tour s'arrête au premier texte, comme en tranche 1.
	Limits *Limits

	Strong        bool // palier fort (AGT-14) : sans non-progrès, audits ni signal de sur-vérification
	Remote        bool // modèle distant : parallélisme (AGT-08), ni résumé ni force-fit préventif (CTX-12)
	NoThinking    bool // thinking coupé (AGT-33)
	ThinkingParam bool // distant qui accepte chat_template_kwargs (enable_thinking_param)
	Private       bool // session privée (SEC-20) : un modèle distant est refusé

	Window       int       // fenêtre de contexte : seuil de compaction (CTX-02), jauge de totals
	WindowSource string    // provider, config ou local ; vide = local, ou config pour un distant
	Counters     *Counters // compteurs de session (CTX-28) ; nil = ni metrics ni totals
	Prices       Prices    // prix au million de tokens (CTX-28)

	// RefocusHandled est l'état de session de la note de recentrage (CTX-10), mis à
	// jour en fin de tour ; nil = note permise à chaque tour.
	RefocusHandled *bool

	// Permission décide chaque appel séquentiel (SEC-02) ; nil = tout est permis.
	Permission func(name string, args map[string]any) Decision
	// Confirm attend la réponse de l'utilisateur à une décision "ask" (SEC-03,
	// WEB-18) ; nil ou false = refus.
	Confirm func(ctx context.Context, id, name string, args map[string]any) bool
	// Notes vide la file des notes en vol (AGT-27).
	Notes func() []string
	// Monitor vide les événements monitor en attente (AGT-31).
	Monitor func() []MonitorEvent
	// SubUsage reçoit l'usage d'un sous-agent (outil streamant) : il compte dans les
	// totaux et le coût de la session, jamais dans la jauge (CTX-28, EXT-40).
	SubUsage func(prompt, completion, cached int)

	// StopKind est rempli par Turn quand la raison est api_error (AGT-25).
	StopKind string
}

const (
	truncatedArgs = "erreur: arguments tronqués (réponse coupée). Réémets cet appel d'outil, en plus court."
	maxItersStop  = "\n(arrêt : backstop anti-runaway atteint après %d tours d'outils — cas anormal ; relance pour reprendre là où ça s'est arrêté)."
)

// reasoningModels retient, jusqu'au redémarrage, les modèles qui exigent leurs anciens
// raisonnements (AGT-13).
var reasoningModels sync.Map

// turn est l'état d'un tour : compteurs des gardes et télémétrie.
type turn struct {
	a       *Agent
	ctx     context.Context
	emit    func(Event)
	lim     *Limits
	convo   []map[string]any
	schemas []map[string]any

	overflowRetries, summaryRetries, forceFits                   int
	prevSig                                                      string
	repeatStreak, actNudges, lengthContinues, loopBreaks         int
	emptyRetries, failCount, truncStreak, verifyStreak, retried  int
	respN                                                        int // réponses à outils gardées dans le tour (WEB-17)
	executed, debugForced, refocusDone, reasoning, sawCompaction bool
	filesWritten                                                 map[string]bool
	metrics                                                      liveMetrics
	usageMu                                                      sync.Mutex // usage des sous-agents parallèles
}

// Turn joue un tour complet : il rend l'historique mis à jour (sans le prompt
// système) et la raison d'arrêt (AGT-04).
func (a *Agent) Turn(ctx context.Context, history []map[string]any, user string, emit func(Event)) ([]map[string]any, string, error) {
	return a.TurnMessage(ctx, history, map[string]any{"role": "user", "content": user}, emit)
}

// TurnMessage joue un tour dont le message user est fourni tel quel, contenu multimodal
// compris (images en ligne, WEB-14).
func (a *Agent) TurnMessage(ctx context.Context, history []map[string]any, msg map[string]any, emit func(Event)) ([]map[string]any, string, error) {
	t := &turn{a: a, ctx: ctx, emit: emit, lim: a.Limits, filesWritten: map[string]bool{},
		convo: append(slices.Clone(history), msg)}
	a.StopKind = ""
	if err := a.egress(); err != nil {
		return t.convo, "", err
	}
	if a.Tools != nil {
		t.schemas = a.Tools.Schemas()
	}
	if t.lim != nil {
		t.preTurnSummary()
	}
	var reason string
	var err error
	if len(t.schemas) == 0 {
		reason, err = t.single()
	} else {
		reason, err = t.loop()
	}
	if err == nil {
		t.updateRefocus(reason)
	}
	return t.convo, reason, err
}

// single : session sans outil, un seul appel sans garde (AGT-12).
func (t *turn) single() (string, error) {
	res, err := t.call(nil)
	if err != nil && t.reasoningRetry(err) {
		res, err = t.call(nil)
	}
	if err != nil {
		return "api_error", err
	}
	t.convo = append(t.convo, assistantMsg(res))
	return "natural", nil
}

func (t *turn) loop() (string, error) {
	for range t.a.MaxIters {
		if t.lim != nil {
			t.preventive()
		}
		t.injectMonitor()
		t.injectNotes()
		res, err := t.call(t.schemas)
		if err != nil {
			if t.ctx.Err() != nil {
				return "", t.ctx.Err()
			}
			if t.reasoningRetry(err) {
				continue
			}
			if t.lim == nil {
				return "api_error", err
			}
			if reason, stop := t.apiError(err); stop {
				return reason, nil
			}
			continue
		}
		calls := res.ToolCalls
		if len(calls) == 0 {
			calls = salvage(res.Text, res.Reasoning) // AGT-03
		}
		if len(calls) == 0 {
			if reason, stop := t.noToolCalls(res); stop {
				return reason, nil
			}
			continue
		}
		if t.lim != nil {
			if stop, nudged := t.noProgress(calls); stop {
				return t.stop(repeatStop, "repeat_stop"), nil
			} else if nudged {
				continue
			}
		}
		asst := map[string]any{"role": "assistant", "content": res.Text}
		if res.Text == "" {
			asst["content"] = nil
		}
		list := make([]any, len(calls))
		for i, tc := range calls {
			list[i] = callMsg(tc)
		}
		asst["tool_calls"] = list
		if res.Reasoning != "" {
			asst["reasoning_content"] = res.Reasoning
		}
		t.convo = append(t.convo, asst)
		t.respN++
		if t.parallel(calls) {
			t.runParallel(calls)
		} else {
			t.runSequential(calls)
		}
		if t.lim != nil && t.failCount >= 2 && !t.debugForced { // AGT-22
			t.debugForced = true
			t.nudge("debug", debugForce)
		}
	}
	return t.stop(fmt.Sprintf(maxItersStop, t.a.MaxIters), "max_iters"), nil
}

// call fait un appel modèle en flux et relaie fragments, usage et télémétrie.
func (t *turn) call(schemas []map[string]any) (llm.Result, error) {
	_, learned := reasoningModels.Load(t.a.Model)
	withReasoning := t.reasoning || learned
	messages := make([]map[string]any, 0, len(t.convo)+1)
	messages = append(messages, map[string]any{"role": "system", "content": t.a.System})
	for _, m := range t.convo {
		if _, has := m["reasoning_content"]; has && m["role"] == "assistant" {
			withReasoning = true
		}
	}
	for _, m := range t.convo {
		if withReasoning && m["role"] == "assistant" { // copie : l'historique reste intact (AGT-13)
			r, _ := m["reasoning_content"].(string)
			m = maps.Clone(m)
			m["reasoning_content"] = r
		}
		messages = append(messages, m)
	}
	res, err := t.a.Client.Stream(t.ctx, llm.Request{
		Model: t.a.Model, Messages: messages, Tools: schemas, MaxTokens: t.a.MaxTokens,
		Extra: t.a.extra(), LoopGuard: t.lim != nil && len(schemas) > 0,
	}, t.fragment)
	if err != nil {
		return res, err
	}
	t.usage(res.Usage)
	if res.Reasoning != "" {
		t.reasoning = true
		reasoningModels.Store(t.a.Model, true)
	}
	return res, nil
}

// extra ajoute la coupure du thinking à l'extra_body quand le modèle la comprend
// (AGT-33) ; Extra n'est jamais modifié.
func (a *Agent) extra() map[string]any {
	if !a.NoThinking || (a.Remote && !a.ThinkingParam) {
		return a.Extra
	}
	e := maps.Clone(a.Extra)
	if e == nil {
		e = map[string]any{}
	}
	e["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	return e
}

// reasoningRetry : un seul nouvel essai par tour quand le provider réclame ses anciens
// raisonnements (AGT-13, `loom/agent/client.py:53-58`).
func (t *turn) reasoningRetry(err error) bool {
	msg := strings.ToLower(err.Error())
	if t.a.NoThinking || t.retried >= 1 || !strings.Contains(msg, "reasoning_content") ||
		!(strings.Contains(msg, "passed back") || strings.Contains(msg, "thinking mode") || strings.Contains(msg, "must be")) {
		return false
	}
	t.retried++
	t.reasoning = true
	reasoningModels.Store(t.a.Model, true)
	return true
}

func (t *turn) fragment(e llm.Event) {
	switch e.Kind {
	case "reasoning", "text":
		t.emit(Event{e.Kind, map[string]any{"text": e.Text}})
	case "tool_begin":
		t.emit(Event{"tool_begin", map[string]any{"id": e.ID, "name": e.Name}})
		return
	case "tool_args":
		t.emit(Event{"tool_args", map[string]any{"id": e.ID, "n": e.N}})
	}
	t.tick()
}

// HarnessPrefix ouvre un message user écrit par le harnais, pas par l'utilisateur (AGT-24).
const HarnessPrefix = "[LOOM]\n"

// nudge injecte une intervention du harnais : message user préfixé [LOOM] et événement
// harness (AGT-24).
func (t *turn) nudge(kind, text string) {
	t.convo = append(t.convo, map[string]any{"role": "user", "content": HarnessPrefix + text})
	t.emit(Event{"harness", map[string]any{"kind": kind, "text": text}})
}

// stop émet un texte d'arrêt, le garde dans l'historique et rend la raison.
func (t *turn) stop(text, reason string) string {
	t.emit(Event{"text", map[string]any{"text": text}})
	t.convo = append(t.convo, map[string]any{"role": "assistant", "content": text})
	return reason
}

// callMsg rend un appel d'outil sous la forme gardée dans l'historique.
func callMsg(tc llm.ToolCall) map[string]any {
	return map[string]any{"id": tc.ID, "type": "function",
		"function": map[string]any{"name": tc.Name, "arguments": safeArgs(tc.Arguments)}}
}

// callEvent annonce un appel d'outil. `_call` (l'appel tel que gardé dans l'historique)
// et `_resp` (le rang de sa réponse dans le tour) : champs internes pour la persistance
// (session.json), retirés avant diffusion (WEB-17).
func (t *turn) callEvent(tc llm.ToolCall) Event {
	return Event{"tool_call", map[string]any{"id": tc.ID, "name": tc.Name, "_call": callMsg(tc), "_resp": t.respN}}
}

func assistantMsg(res llm.Result) map[string]any {
	m := map[string]any{"role": "assistant", "content": res.Text}
	if res.Reasoning != "" {
		m["reasoning_content"] = res.Reasoning
	}
	return m
}

// injectNotes injecte les notes en vol au point d'arrêt (AGT-27).
func (t *turn) injectNotes() int {
	if t.a.Notes == nil {
		return 0
	}
	notes := t.a.Notes()
	for _, n := range notes {
		w := notePrefix + n
		t.convo = append(t.convo, map[string]any{"role": "user", "content": w})
		t.emit(Event{"user", map[string]any{"content": w}})
		t.emit(Event{"note", map[string]any{"text": w, "provenance": nil, "handoff_id": ""}})
	}
	return len(notes)
}

// injectMonitor injecte chaque événement monitor comme un faux appel d'outil suivi
// de son résultat (AGT-31, `loom/agent/client.py:61-104`).
func (t *turn) injectMonitor() int {
	if t.a.Monitor == nil {
		return 0
	}
	events := t.a.Monitor()
	for _, ev := range events {
		id := "monitor_event_" + ev.ID
		args := `{"action": "event", "monitor_id": ` + pyJSON(ev.MonitorID) + `}`
		pair := []map[string]any{
			{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
				"id": id, "type": "function", "function": map[string]any{"name": "monitor", "arguments": args}}}},
			{"role": "tool", "tool_call_id": id, "content": ev.ModelContent},
		}
		t.convo = append(t.convo, pair...)
		// `_pair` : champ interne pour la persistance (session.json), retiré avant diffusion.
		t.emit(Event{"monitor_event", map[string]any{"monitor_id": ev.MonitorID, "description": ev.Description,
			"text": ev.Text, "final": ev.Final, "_pair": pair}})
	}
	return len(events)
}

// pyJSON sérialise comme json.dumps(ensure_ascii=False) : non-ASCII en clair.
func pyJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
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
