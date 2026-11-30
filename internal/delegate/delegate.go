// Package delegate fait travailler des sous-agents isolés : routage par tiers, budgets,
// télémétrie subagent_*, annulation ciblée, sortie structurée (EXT-29 à EXT-46, MOD-38).
// dispatch_agent et run_workflow partagent cette machinerie.
package delegate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Model est un modèle routable par la délégation.
type Model struct {
	ID, Name  string
	Client    *llm.Client
	Extra     map[string]any // extra_body d'un local (sans réglage de thinking)
	Remote    bool
	Strong    bool
	MaxTokens int // plafond déclaré d'un distant ; 0 = aucun
	Context   int // fenêtre déclarée ; 0 = Runner.Context
	Vision    bool
}

// Budgets bornent un ouvrier (EXT-36, `loom/tools/agent.py:112-129`).
type Budgets struct {
	Duration                            time.Duration
	APICalls, PromptTokens              int
	ResultRepeat, ResultWindow, ToolErr int
	EventCap                            int
}

// DefaultBudgets : valeurs de Loom.
func DefaultBudgets() Budgets {
	return Budgets{Duration: 15 * time.Minute, APICalls: 100, PromptTokens: 4_000_000,
		ResultRepeat: 3, ResultWindow: 12, ToolErr: 5, EventCap: 200}
}

// Runner porte ce qui est commun aux délégations d'une session pendant un tour.
type Runner struct {
	Models     []Model
	Session    string   // id du modèle de la session (repli final)
	Chain      []string // [chat] dispatch_models
	Private    bool     // session privée : tout reste sur le modèle de la session
	SessionID  string   // clé des annulations ciblées ; vide = pas d'annulation ciblée
	System     string   // prompt sous-agent + bloc Système
	MaxTokens  int      // chat.max_tokens : plafond de sortie de l'ouvrier
	Context    int      // fenêtre de repli ([server] context)
	Permission func(name string, args map[string]any) agent.Decision
	// Tools fabrique le registre de l'ouvrier, à chaque délégation ; cancel arme le
	// run_shell de l'ouvrier, vision dit si toute la chaîne voit (read_image, EXT-30),
	// extra porte submit_result.
	Tools   func(cancel <-chan struct{}, vision bool, extra ...tools.Spec) *tools.Registry
	Budgets *Budgets // nil = DefaultBudgets
	Cancels *Cancels // nil = Default
}

// Request est une délégation.
type Request struct {
	Task   string
	Schema map[string]any // sortie structurée (EXT-45) ; nil = texte
	Model  string         // rôle (cheap, strong) ou id épinglé ; vide = chaîne
	Label  string
	Parent string // dispatch (défaut) ou workflow
}

// Result est la fin d'un ouvrier.
type Result struct {
	Text               string         // textes de l'ouvrier concaténés, bords retirés
	Value              map[string]any // premier submit_result valide ; nil sinon
	Status, StopReason string
}

// failedStops : arrêts qui valent échec (EXT-40).
var failedStops = map[string]bool{"api_error": true, "empty_response": true, "repeat_stop": true,
	"loop_degenerate": true, "max_iters": true, "context_irreducible": true, "output_overflow": true,
	"worker_timeout": true, "api_call_budget": true, "prompt_budget": true, "context_budget": true,
	"result_cycle": true, "tool_error_budget": true}

var budgetLabels = map[string]string{
	"worker_timeout":    "durée maximale de l'ouvrier atteinte",
	"api_call_budget":   "budget d'appels API de l'ouvrier atteint",
	"prompt_budget":     "budget cumulé de tokens prompt atteint",
	"context_budget":    "contexte d'un appel devenu trop volumineux",
	"result_cycle":      "cycle de résultats d'outils identiques détecté",
	"tool_error_budget": "trop d'erreurs consécutives du même outil",
}

var cycleTools = map[string]bool{"read_file": true, "search_text": true, "list_dir": true, "find_files": true}

func (r *Runner) model(id string) (Model, bool) {
	for _, m := range r.Models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

func (r *Runner) remote(id string) bool {
	m, ok := r.model(id)
	return ok && m.Remote
}

// chain : ids distants de dispatch_models, sans le modèle de la session (MOD-38).
func (r *Runner) chain() []string {
	if r.Private {
		return nil
	}
	var out []string
	for _, id := range r.Chain {
		if id != r.Session && r.remote(id) {
			out = append(out, id)
		}
	}
	return out
}

// Tiers rend les modèles essayés dans l'ordre : chaîne filtrée puis modèle de la
// session ; session privée : la session seule (MOD-38, EXT-32, EXT-34).
func (r *Runner) Tiers() []string { return append(r.chain(), r.Session) }

// Roles résout cheap et strong : premier modèle de la liste (chaîne filtrée, puis la
// session si elle est distante) au drapeau strong faux, puis vrai (EXT-33).
func (r *Runner) Roles() map[string]string {
	list := r.chain()
	if r.remote(r.Session) {
		list = append(list, r.Session)
	}
	roles := map[string]string{}
	for _, id := range list {
		m, _ := r.model(id)
		role := "cheap"
		if m.Strong {
			role = "strong"
		}
		if roles[role] == "" {
			roles[role] = id
		}
	}
	return roles
}

func (r *Runner) tiersFor(pinned string) []string {
	if pinned == "" || r.Private {
		return r.Tiers()
	}
	if id := r.Roles()[pinned]; id != "" {
		pinned = id
	}
	if !r.remote(pinned) {
		return r.Tiers() // épinglage inconnu ou local : chaîne normale
	}
	if pinned != r.Session && r.Session != "" {
		return []string{pinned, r.Session}
	}
	return []string{pinned}
}

func (r *Runner) budgets() Budgets {
	if r.Budgets != nil {
		return *r.Budgets
	}
	return DefaultBudgets()
}

func (r *Runner) cancels() *Cancels {
	if r.Cancels != nil {
		return r.Cancels
	}
	return Default
}

// threshold : seuil de compaction du tier (EXT-35) ; réserve = plafond déclaré d'un
// distant (8192 à défaut), chat.max_tokens en local.
func (r *Runner) threshold(m Model) int {
	window := m.Context
	if window == 0 {
		window = r.Context
	}
	reserve := r.MaxTokens
	if m.Remote {
		reserve = m.MaxTokens
		if reserve == 0 {
			reserve = 8192
		}
	}
	return max(1024, window-reserve-1024)
}

const submitInstruction = "\n\nWhen you are done, you MUST report your result by calling the " +
	"`submit_result` tool. Its schema defines exactly what to provide. Do not " +
	"write the result as plain text: only the `submit_result` call is recorded."

// Run lance un ouvrier et bloque jusqu'à sa fin. emit reçoit, dans l'ordre, les
// événements subagent_*, les textes de l'ouvrier (« text » {text}), ses lignes
// d'activité (« activity » {text}) et son usage (« sub_usage ») ; exactement un
// subagent_end est émis, y compris en cas d'erreur.
func (r *Runner) Run(ctx context.Context, req Request, emit tools.Emit) (Result, error) {
	task := strings.TrimSpace(req.Task)
	if task == "" {
		return Result{}, tools.Errorf("argument 'task' manquant (décris la tâche à déléguer)")
	}
	tiers := r.tiersFor(req.Model)
	b := r.budgets()
	aid := newID()
	var cancel chan struct{}
	if r.SessionID != "" {
		cancel = r.cancels().register(r.SessionID, aid)
		defer r.cancels().unregister(r.SessionID, aid)
	} else {
		cancel = make(chan struct{})
	}
	sink := &submitSink{}
	var extra []tools.Spec
	if req.Schema != nil {
		extra = append(extra, SubmitResult(req.Schema, sink))
		task += submitInstruction
	}
	vision := len(tiers) > 0 // read_image si toute la chaîne voit (EXT-30)
	for _, id := range tiers {
		m, _ := r.model(id)
		vision = vision && m.Vision
	}
	reg := r.Tools(cancel, vision, extra...)

	label := strings.TrimSpace(req.Label)
	if label == "" {
		first, _, _ := strings.Cut(task, "\n")
		label = strings.TrimSpace(string([]rune(first)[:min(60, len([]rune(first)))]))
	}
	parent := req.Parent
	if parent == "" {
		parent = "dispatch"
	}
	meta := func(m map[string]any) map[string]any {
		m["agent_id"], m["parent"], m["label"] = aid, parent, label
		return m
	}
	requested := req.Model
	if requested == "" {
		requested = tiers[0]
	}
	emit("subagent_start", meta(map[string]any{"model_requested": requested, "model_resolved": tiers[0]}))

	w := &worker{r: r, b: b, emit: emit, meta: meta, cancel: cancel, start: time.Now(), errStreak: map[string]int{}}
	var stop, cur string
	var runErr error
	for i, tier := range tiers {
		cur = tier
		w.model = tier
		m, _ := r.model(tier)
		thr := r.threshold(m)
		w.contextLimit = thr + r.MaxTokens
		iters := 30
		if m.Remote {
			iters = 500
		}
		subCtx, cancelSub := context.WithCancel(ctx)
		w.halt = cancelSub
		a := &agent.Agent{Client: m.Client, Model: m.Name, MaxTokens: r.MaxTokens, Extra: m.Extra, Tools: reg,
			System: r.System, MaxIters: iters, Limits: agent.DefaultLimits(), Remote: m.Remote, NoThinking: true,
			Private: r.Private, Permission: r.Permission,
			// Fenêtre réglée pour que le seuil de l'agent vaille celui du tier (EXT-35).
			Window: thr + r.MaxTokens + 1024}
		// ponytail: pas de sauvegarde ni restauration du slot KV autour d'un ouvrier local
		// (EXT-38) tant que le runtime n'expose pas save/restore.
		_, reason, err := a.Turn(subCtx, nil, task, w.on)
		cancelSub()
		switch {
		case w.cancelled || w.forced != "":
		case err != nil && ctx.Err() != nil: // STOP du parent : l'ouvrier est annulé (EXT-43)
			w.markCancelled()
		case err != nil:
			runErr = err
		case reason == "api_error" && i+1 < len(tiers): // relève (EXT-32)
			w.text(fmt.Sprintf("\n[relève : %s indisponible -> %s]\n", tier, tiers[i+1]))
			continue
		default:
			stop = reason
		}
		break
	}
	status := "completed"
	switch {
	case w.cancelled:
		status, stop = "cancelled", "cancelled"
	case w.forced != "":
		stop = w.forced
		status = "failed"
	case runErr != nil:
		status = "failed"
		if stop == "" {
			stop = "exception"
		}
	case failedStops[stop]:
		status = "failed"
	}
	emit("subagent_end", meta(map[string]any{"status": status, "stop_reason": stop,
		"duration_s": math.Round(time.Since(w.start).Seconds()*10) / 10, "model": cur,
		"events_dropped": w.dropped, "api_calls": w.apiCalls, "prompt_tokens": w.tokIn, "completion_tokens": w.tokOut}))
	if runErr != nil {
		return Result{}, runErr
	}
	return Result{Text: strings.TrimSpace(strings.Join(w.parts, "")), Value: sink.get(), Status: status, StopReason: stop}, nil
}

// worker traduit les événements de la sous-boucle et applique budgets et annulation,
// observés avant chaque événement (EXT-36, EXT-42).
type worker struct {
	r                        *Runner
	b                        Budgets
	emit                     tools.Emit
	meta                     func(map[string]any) map[string]any
	cancel                   <-chan struct{}
	halt                     func()
	start                    time.Time
	model                    string
	contextLimit             int
	parts                    []string
	chron, dropped, apiCalls int
	tokIn, tokOut            int
	recent                   [][2]string
	errStreak                map[string]int
	cancelled, halted        bool
	forced                   string
}

func (w *worker) text(s string) {
	w.parts = append(w.parts, s)
	w.emit("text", map[string]any{"text": s})
}

func (w *worker) markCancelled() {
	if !w.cancelled {
		w.cancelled = true
		w.text("\n[annulé : ouvrier arrêté par l'utilisateur avant la fin]\n")
	}
}

func (w *worker) stopWith(reason string) {
	w.forced, w.halted = reason, true
	w.text("\n[arrêt ouvrier : " + budgetLabels[reason] + "]\n")
	w.halt()
}

// on traite un événement de la sous-boucle, puis observe annulation et durée avant le
// suivant : l'événement produit pendant la demande (résultat d'un run_shell interrompu)
// est relayé, comme dans Loom qui vérifie avant chaque `next()`.
func (w *worker) on(e agent.Event) {
	if w.halted {
		return
	}
	w.process(e)
	if w.halted {
		return
	}
	select {
	case <-w.cancel:
		w.halted = true
		w.markCancelled()
		w.halt()
		return
	default:
	}
	if time.Since(w.start) >= w.b.Duration {
		w.stopWith("worker_timeout")
	}
}

func (w *worker) process(e agent.Event) {
	forced := ""
	switch e.Type {
	case "text":
		w.text(str(e.Fields["text"]))
	case "tool_call":
		name := str(e.Fields["name"])
		w.chronicle("subagent_tool_call", map[string]any{"name": name, "model": w.model})
		if name == "" {
			name = "outil"
		}
		w.emit("activity", map[string]any{"text": "\n→ " + name})
	case "tool_result":
		name, ok := str(e.Fields["name"]), e.Fields["ok"] == true
		result := str(e.Fields["out_full"])
		if result == "" {
			result = str(e.Fields["detail"])
		}
		if result == "" {
			result = str(e.Fields["preview"])
		}
		if result = strings.TrimSpace(result); cycleTools[name] && result != "" {
			fp := [2]string{name, result}
			w.recent = append(w.recent, fp)
			if len(w.recent) > w.b.ResultWindow {
				w.recent = w.recent[1:]
			}
			n := 0
			for _, x := range w.recent {
				if x == fp {
					n++
				}
			}
			if n >= w.b.ResultRepeat {
				forced = "result_cycle"
			}
		}
		if ok {
			w.errStreak[name] = 0
		} else if w.errStreak[name]++; w.errStreak[name] >= w.b.ToolErr {
			forced = "tool_error_budget"
		}
		preview := str(e.Fields["preview"])
		w.chronicle("subagent_tool_result", map[string]any{"name": name, "ok": ok,
			"preview": string([]rune(preview)[:min(160, len([]rune(preview)))]), "model": w.model})
		mark := "✕"
		if ok {
			mark = "✓"
		}
		loc := ""
		if p := str(e.Fields["path"]); p != "" {
			loc = " " + p
		}
		head, _, _ := strings.Cut(preview, "\n")
		w.emit("activity", map[string]any{"text": "  " + mark + loc + " " + string([]rune(head)[:min(80, len([]rune(head)))]) + "\n"})
	case "usage":
		p, c := num(e.Fields["prompt_tokens"]), num(e.Fields["completion_tokens"])
		w.apiCalls++
		w.tokIn += p
		w.tokOut += c
		switch {
		case w.contextLimit > 0 && p > w.contextLimit:
			forced = "context_budget"
		case w.tokIn > w.b.PromptTokens:
			forced = "prompt_budget"
		case w.apiCalls >= w.b.APICalls:
			forced = "api_call_budget"
		}
		w.emit("subagent_usage", w.meta(map[string]any{"prompt_tokens": w.tokIn, "completion_tokens": w.tokOut, "model": w.model}))
		w.emit("sub_usage", map[string]any{"prompt_tokens": p, "completion_tokens": c, "cached_tokens": num(e.Fields["cached_tokens"])})
	}
	if forced != "" {
		w.stopWith(forced)
	}
}

// chronicle émet une ligne de chronologie dans la limite du plafond, sinon la compte.
func (w *worker) chronicle(typ string, f map[string]any) {
	if w.chron >= w.b.EventCap {
		w.dropped++
		return
	}
	w.chron++
	w.emit(typ, w.meta(f))
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func num(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

func newID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Messages de session privée (EXT-34, `loom/tools/__init__.py:41-67`).
const (
	privateToolMsg = "session privée : cet outil enverrait des données hors de la machine, il est coupé. " +
		"Travaille avec ce qui est déjà sur la machine, ou dis à l'utilisateur ce qui manque."
	privateInprocMsg = "session privée : run_workflow exécute son script dans le processus de Loom, hors " +
		"de toute protection réseau ; il est coupé. Pour paralléliser, utilise dispatch_agent."
)

var networkTools = map[string]bool{"web_search": true, "fetch_url": true, "watch_video": true, "add_marketplace": true, "install_plugin": true}

// PrivateUnavailable rend, parmi des outils actifs, ceux qu'une session privée coupe
// (réseau, MCP, run_workflow) et leur message, à passer à Registry.MarkUnavailable.
// ponytail: run_workflow reste coupé comme dans Loom, même sous Starlark (« À trancher »).
func PrivateUnavailable(active []string) map[string]string {
	out := map[string]string{}
	for _, name := range active {
		switch {
		case name == "run_workflow":
			out[name] = privateInprocMsg
		case networkTools[name] || strings.HasPrefix(name, "mcp_"):
			out[name] = privateToolMsg
		}
	}
	return out
}

// Dispatch construit l'outil dispatch_agent (EXT-29, `loom/tools/agent.py:729-811`).
func Dispatch(r *Runner) tools.Spec {
	return tools.Spec{
		Name: "dispatch_agent",
		Description: "Delegates a self-contained TASK to a sub-agent with an isolated context (it has the same tools as you: " +
			"read, write, shell). Use it when the task requires exploring/reading/modifying a lot and you only want a " +
			"SYNTHESIS back, not all the detail in your context. Give a precise, self-contained instruction (objective + " +
			"done criterion); the sub-agent acts then returns what it did. It CANNOT delegate in turn. Broad/multi-file " +
			"tasks use the strong worker by default; request cheap only for a short, bounded lookup.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task": map[string]any{"type": "string", "description": "Precise, self-contained question or research task to delegate."},
				"model": map[string]any{"type": "string", "enum": []any{"cheap", "strong"},
					"description": "Worker role. Omit for strong when configured; use cheap only for a short and tightly bounded lookup."},
			},
			"required": []any{"task"},
		},
		Run: func(map[string]any) (string, error) { return "", errors.New("dispatch_agent est un outil streamant") },
		Stream: func(ctx context.Context, args map[string]any, emit tools.Emit) (string, error) {
			role := str(args["model"])
			if !slices.Contains([]string{"cheap", "strong"}, role) {
				role = ""
				if r.Roles()["strong"] != "" { // un dispatch libre part sur le fort quand il existe
					role = "strong"
				}
			}
			// Pastille du parent : activité de l'ouvrier puis ses textes (EXT-40).
			relay := func(typ string, f map[string]any) {
				if typ == "text" || typ == "activity" {
					typ = "tool_stream"
				}
				emit(typ, f)
			}
			res, err := r.Run(ctx, Request{Task: str(args["task"]), Model: role}, relay)
			if err != nil {
				return "", err
			}
			if res.Text == "" {
				return "(le sous-agent n'a rien renvoyé)", nil
			}
			return res.Text, nil
		},
	}
}
