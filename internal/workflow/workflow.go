// Package workflow exécute un script Starlark qui orchestre des sous-agents
// (run_workflow, EXT-47 à EXT-57). Convention go-loom validée le 2026-11-29 : le script
// commence par un littéral `meta`, puis définit `def main(args):` dont le retour est le
// résultat ; Starlark remplace l'exec() Python de Loom.
package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"

	"github.com/Tough-Respawn/go-loom/internal/delegate"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Plafonds anti-emballement (EXT-53, `loom/workflow/runtime.py:44-46`), réglables
// (règle 8 de la spec).
var (
	MaxAgents = 1000
	MaxItems  = 4096
)

const maxResultChars = 20000

// fatal arrête le run au lieu de rendre None (schéma malformé, plafond).
type fatal struct{ msg string }

func (f *fatal) Error() string { return f.msg }

var fileOptions = &syntax.FileOptions{While: true, TopLevelControl: true, GlobalReassign: true}

// Meta lit le bloc `meta` sans exécuter le script (EXT-48).
func Meta(src string) (*starlark.Dict, error) {
	f, err := fileOptions.Parse("workflow", src, 0)
	if err != nil {
		var se syntax.Error
		if errors.As(err, &se) {
			msg := fmt.Sprintf("script Python invalide ligne %d : %s.", se.Pos.Line, se.Msg)
			if lines := strings.Split(src, "\n"); int(se.Pos.Line) >= 1 && int(se.Pos.Line) <= len(lines) {
				if l := strings.TrimSpace(lines[se.Pos.Line-1]); l != "" {
					msg += "\n  " + l
				}
			}
			return nil, errors.New(msg)
		}
		return nil, err
	}
	for _, st := range f.Stmts {
		as, ok := st.(*syntax.AssignStmt)
		if !ok || as.Op != syntax.EQ {
			continue
		}
		if id, ok := as.LHS.(*syntax.Ident); !ok || id.Name != "meta" {
			continue
		}
		if !literal(as.RHS) {
			return nil, errors.New("`meta` doit être un littéral pur (pas de variable, d'appel de fonction ni de f-string) : il est lu sans exécuter le script.")
		}
		v, err := starlark.EvalExprOptions(fileOptions, &starlark.Thread{Name: "meta"}, as.RHS, nil)
		if err != nil {
			return nil, err
		}
		d, ok := v.(*starlark.Dict)
		if !ok {
			return nil, errors.New("`meta` doit être un dict.")
		}
		return d, nil
	}
	return nil, errors.New("script sans bloc `meta` : commence par `meta = {'name': ..., 'description': ...}`.")
}

// literal : expression faite seulement de littéraux, dicts, listes, tuples.
func literal(e syntax.Expr) bool {
	switch x := e.(type) {
	case *syntax.Literal:
		return true
	case *syntax.Ident:
		return x.Name == "True" || x.Name == "False" || x.Name == "None"
	case *syntax.ParenExpr:
		return literal(x.X)
	case *syntax.UnaryExpr:
		return (x.Op == syntax.MINUS || x.Op == syntax.PLUS) && literal(x.X)
	case *syntax.ListExpr:
		return all(x.List)
	case *syntax.TupleExpr:
		return all(x.List)
	case *syntax.DictExpr:
		for _, it := range x.List {
			en, ok := it.(*syntax.DictEntry)
			if !ok || !literal(en.Key) || !literal(en.Value) {
				return false
			}
		}
		return true
	}
	return false
}

func all(l []syntax.Expr) bool {
	for _, e := range l {
		if !literal(e) {
			return false
		}
	}
	return true
}

// Config règle l'outil run_workflow d'une session.
type Config struct {
	Runner    *delegate.Runner
	Workspace string
	Remote    bool // modèle de la session distant : vraie concurrence (EXT-37)
	Workers   int  // 0 = 1 en local, max(1, min(16, CPU-2)) en distant
}

func (c Config) workers() int {
	switch {
	case c.Workers > 0:
		return c.Workers
	case !c.Remote:
		return 1
	}
	return max(1, min(16, goruntime.NumCPU()-2))
}

// run est l'état d'un run : compteur d'agents, phase courante, borne de concurrence.
type run struct {
	ctx      context.Context
	cfg      Config
	emit     tools.Emit
	emitMu   sync.Mutex
	slots    chan struct{}
	mu       sync.Mutex
	count    int
	phase    string
	sawAgent bool
	threads  sync.Map // *starlark.Thread -> struct{} : annulés au STOP
}

func (r *run) send(typ string, f map[string]any) {
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	r.emit(typ, f)
}

func (r *run) line(text string) { r.send("tool_stream", map[string]any{"text": text}) }

func (r *run) thread(name string) *starlark.Thread {
	th := &starlark.Thread{Name: name, Print: func(_ *starlark.Thread, msg string) { r.line("  ✓ " + msg + "\n") }}
	r.threads.Store(th, struct{}{})
	if r.ctx.Err() != nil {
		th.Cancel("workflow annulé")
	}
	return th
}

// Tool construit run_workflow (EXT-47, `loom/tools/workflow.py`).
func Tool(cfg Config) tools.Spec {
	return tools.Spec{
		Name:        "run_workflow",
		Description: description,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Path to the Python workflow script to run."},
				"args": map[string]any{"description": "Optional value exposed to the script as the global `args`."},
			},
			"required": []any{"path"},
		},
		Run: func(map[string]any) (string, error) { return "", errors.New("run_workflow est un outil streamant") },
		Stream: func(ctx context.Context, args map[string]any, emit tools.Emit) (string, error) {
			return Execute(ctx, cfg, args, emit)
		},
	}
}

// Execute lit, valide et exécute le script, puis rend son retour pour le modèle.
func Execute(ctx context.Context, cfg Config, args map[string]any, emit tools.Emit) (string, error) {
	rel, _ := args["path"].(string)
	if rel = strings.TrimSpace(rel); rel == "" {
		return "", tools.Errorf("argument 'path' manquant (chemin du script du workflow)")
	}
	p := rel
	if !filepath.IsAbs(p) {
		p = filepath.Join(cfg.Workspace, p)
	}
	p = filepath.Clean(p)
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", tools.Errorf("script introuvable : %s. Écris-le d'abord avec write_file.", p)
	} else if err != nil {
		return "", tools.Errorf("lecture impossible de %s : %v", p, err)
	}
	src := string(b)
	meta, err := Meta(src) // avant tout effet de bord
	if err != nil {
		return "", tools.Errorf("%s", err.Error())
	}
	name := filepath.Base(p)
	if v, found, _ := meta.Get(starlark.String("name")); found {
		if s, ok := starlark.AsString(v); ok && s != "" {
			name = s
		}
	}
	r := &run{ctx: ctx, cfg: cfg, emit: emit, slots: make(chan struct{}, cfg.workers())}
	stop := context.AfterFunc(ctx, func() { // STOP : chaque fil Starlark s'arrête au prochain pas
		r.threads.Range(func(k, _ any) bool { k.(*starlark.Thread).Cancel("workflow annulé"); return true })
	})
	defer stop()
	r.line("\n→ workflow: " + name)
	value, err := r.exec(src, p, meta, decodeArgs(args["args"]))
	if err != nil {
		return "", tools.Errorf("workflow '%s' — %s", name, message(err))
	}
	text := render(value)
	if r.sawAgent { // EXT-54 : les synthèses peuvent embarquer du contenu externe
		text = tools.Untrusted(text, "sous-agents du workflow '"+name+"'")
	}
	return text, nil
}

// message rend une erreur de script lisible : le message d'une erreur fatale, sinon
// celui de Starlark sans sa pile.
func message(err error) string {
	var f *fatal
	if errors.As(err, &f) {
		return f.msg
	}
	var ee *starlark.EvalError
	if errors.As(err, &ee) {
		return ee.Msg
	}
	return err.Error()
}

// decodeArgs décode `args` reçu en chaîne JSON d'objet ou de liste (EXT-56).
func decodeArgs(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		var out any
		dec := json.NewDecoder(strings.NewReader(t))
		dec.UseNumber()
		if dec.Decode(&out) == nil {
			return out
		}
	}
	return v
}

func (r *run) exec(src, path string, meta *starlark.Dict, args any) (starlark.Value, error) {
	predeclared := starlark.StringDict{
		"agent":    starlark.NewBuiltin("agent", r.agent),
		"parallel": starlark.NewBuiltin("parallel", r.parallel),
		"pipeline": starlark.NewBuiltin("pipeline", r.pipeline),
		"phase":    starlark.NewBuiltin("phase", r.phaseFn),
		"log":      starlark.NewBuiltin("log", r.log),
		"meta":     meta,
		"__file__": starlark.String(path),
	}
	th := r.thread("main")
	globals, err := starlark.ExecFileOptions(fileOptions, th, path, src, predeclared)
	if err != nil {
		return nil, err
	}
	main, ok := globals["main"].(starlark.Callable)
	if !ok {
		return nil, &fatal{"script sans `def main(args):` : le résultat du workflow est la valeur que `main` renvoie."}
	}
	a, err := toStarlark(args)
	if err != nil {
		return nil, err
	}
	return starlark.Call(th, main, starlark.Tuple{a}, nil)
}

// agent(prompt, *, schema=None, label=None, phase=None, model=None) (EXT-49).
func (r *run) agent(th *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(args) > 1 {
		return nil, fmt.Errorf("agent() : seul `prompt` est positionnel (schema, label, phase, model sont nommés)")
	}
	var prompt, label, phase, model string
	var schema starlark.Value = starlark.None
	if err := starlark.UnpackArgs("agent", args, kwargs, "prompt", &prompt, "schema?", &schema,
		"label?", &label, "phase?", &phase, "model?", &model); err != nil {
		return nil, err
	}
	var sch map[string]any
	if schema != starlark.None {
		raw, err := fromStarlark(schema)
		if err != nil {
			return nil, err
		}
		if err := delegate.CheckSchema(raw); err != nil {
			return nil, &fatal{err.Error()}
		}
		sch = raw.(map[string]any)
	}
	r.mu.Lock()
	r.count++
	n := r.count
	r.sawAgent = true
	if phase == "" {
		phase = r.phase
	}
	r.mu.Unlock()
	if n > MaxAgents {
		return nil, &fatal{fmt.Sprintf("plafond de %d agents dépassé sur ce run (boucle probablement infinie dans le script).", MaxAgents)}
	}
	if label == "" {
		first, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
		label = string([]rune(first)[:min(60, len([]rune(first)))])
	}
	var where any = phase
	if phase == "" {
		where = nil
	}
	r.line(fmt.Sprintf("\n→ agent %d — %s", n, label))
	_ = where // ponytail: `agent_start.phase` n'existe que dans la pastille ; pas d'événement dédié
	r.slots <- struct{}{}
	res, err := r.cfg.Runner.Run(r.ctx, delegate.Request{Task: prompt, Schema: sch, Model: model, Label: label, Parent: "workflow"},
		func(typ string, f map[string]any) {
			switch typ {
			case "text": // les synthèses restent dans le script
			case "activity":
				r.send("tool_stream", f)
			default:
				r.send(typ, f)
			}
		})
	<-r.slots
	if err != nil {
		r.line("  ✕ " + err.Error() + "\n")
		return starlark.None, nil
	}
	var out any
	switch {
	case res.Status == "cancelled":
	case sch != nil:
		if res.Value != nil {
			out = res.Value
		}
	case res.Text != "":
		out = res.Text
	}
	r.line(map[bool]string{true: "  ✓ terminé\n", false: "  ✕ terminé\n"}[out != nil])
	return toStarlark(out)
}

// call appelle une fonction du script dans un fil Starlark à lui.
func (r *run) call(fn starlark.Value, args ...starlark.Value) (starlark.Value, error) {
	c, ok := fn.(starlark.Callable)
	if !ok {
		return nil, fmt.Errorf("%s n'est pas appelable", fn.Type())
	}
	th := r.thread("item")
	defer r.threads.Delete(th)
	return starlark.Call(th, c, args, nil)
}

// items rend les éléments d'un itérable, au plus MaxItems.
func items(what string, v starlark.Value) ([]starlark.Value, error) {
	it, ok := v.(starlark.Iterable)
	if !ok {
		return nil, fmt.Errorf("%s() : liste attendue, reçu %s", what, v.Type())
	}
	var out []starlark.Value
	iter := it.Iterate()
	defer iter.Done()
	var x starlark.Value
	for iter.Next(&x) {
		out = append(out, x)
	}
	if len(out) > MaxItems {
		return nil, &fatal{fmt.Sprintf("%s() : %d items > plafond %d.", what, len(out), MaxItems)}
	}
	return out, nil
}

// fanOut exécute f sur chaque index en parallèle ; une erreur fatale arrête le run.
func fanOut(n int, f func(i int) (starlark.Value, error)) (starlark.Value, error) {
	out := make([]starlark.Value, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { out[i], errs[i] = f(i) })
	}
	wg.Wait()
	for i, err := range errs {
		var ft *fatal
		if errors.As(err, &ft) {
			return nil, ft
		}
		if err != nil || out[i] == nil {
			out[i] = starlark.None
		}
	}
	return starlark.NewList(out), nil
}

// parallel(thunks) : tous concurremment, barrière, un thunk qui lève donne None (EXT-50).
func (r *run) parallel(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var thunks starlark.Value
	if err := starlark.UnpackPositionalArgs("parallel", args, kwargs, 1, &thunks); err != nil {
		return nil, err
	}
	list, err := items("parallel", thunks)
	if err != nil {
		return nil, err
	}
	return fanOut(len(list), func(i int) (starlark.Value, error) { return r.call(list[i]) })
}

// pipeline(items, stage1, ...) : chaque item traverse toutes les étapes, sans barrière ;
// étape appelée avec (précédent, item, index) selon son arité (EXT-51).
func (r *run) pipeline(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if len(kwargs) > 0 || len(args) == 0 {
		return nil, fmt.Errorf("pipeline(items, étape1, étape2, …) attendu")
	}
	list, err := items("pipeline", args[0])
	if err != nil {
		return nil, err
	}
	stages := args[1:]
	if len(stages) == 0 {
		return starlark.NewList(list), nil
	}
	return fanOut(len(list), func(i int) (starlark.Value, error) {
		value := list[i]
		for _, st := range stages {
			in := []starlark.Value{value, list[i], starlark.MakeInt(i)}
			v, err := r.call(st, in[:arity(st)]...)
			if err != nil {
				return nil, err
			}
			value = v
		}
		return value, nil
	})
}

// arity : paramètres positionnels obligatoires (variadique = 3), 1 à défaut.
func arity(fn starlark.Value) int {
	f, ok := fn.(*starlark.Function)
	if !ok {
		return 1
	}
	if f.HasVarargs() {
		return 3
	}
	n := 0
	for i := range f.NumParams() - f.NumKwonlyParams() {
		if f.ParamDefault(i) == nil {
			n++
		}
	}
	return max(1, min(3, n))
}

func (r *run) phaseFn(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var title string
	if err := starlark.UnpackPositionalArgs("phase", args, kwargs, 1, &title); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.phase = title
	r.mu.Unlock()
	r.line("\n→ phase — " + title)
	return starlark.None, nil
}

func (r *run) log(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var msg starlark.Value
	if err := starlark.UnpackPositionalArgs("log", args, kwargs, 1, &msg); err != nil {
		return nil, err
	}
	s, ok := starlark.AsString(msg)
	if !ok {
		s = msg.String()
	}
	r.line("  ✓ " + s + "\n")
	return starlark.None, nil
}

// render rend le retour du script pour le modèle (EXT-54).
func render(v starlark.Value) string {
	if v == nil || v == starlark.None {
		return "(le workflow n'a rien renvoyé — le script s'est-il terminé sans `return` ?)"
	}
	text, ok := starlark.AsString(v)
	if !ok {
		var b strings.Builder
		writeJSON(&b, v, "")
		text = b.String()
	}
	if r := []rune(text); len(r) > maxResultChars {
		text = string(r[:maxResultChars]) + fmt.Sprintf("\n… (tronqué à %d caractères ; fais renvoyer moins au script)", maxResultChars)
	}
	return text
}

// writeJSON imite json.dumps(indent=2, ensure_ascii=False, default=str) en gardant
// l'ordre des clés du dict Starlark.
func writeJSON(b *strings.Builder, v starlark.Value, indent string) {
	in := indent + "  "
	switch x := v.(type) {
	case starlark.NoneType:
		b.WriteString("null")
	case starlark.Bool:
		b.WriteString(strconv.FormatBool(bool(x)))
	case starlark.Int:
		b.WriteString(x.String())
	case starlark.Float:
		f := float64(x)
		switch {
		case math.IsInf(f, 1):
			b.WriteString("Infinity")
		case math.IsInf(f, -1):
			b.WriteString("-Infinity")
		case math.IsNaN(f):
			b.WriteString("NaN")
		default:
			b.WriteString(x.String())
		}
	case starlark.String:
		b.WriteString(jsonString(string(x)))
	case *starlark.Dict:
		if x.Len() == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{")
		for i, kv := range x.Items() {
			if i > 0 {
				b.WriteString(",")
			}
			k, ok := starlark.AsString(kv[0])
			if !ok {
				k = kv[0].String()
			}
			b.WriteString("\n" + in + jsonString(k) + ": ")
			writeJSON(b, kv[1], in)
		}
		b.WriteString("\n" + indent + "}")
	case starlark.Indexable: // liste, tuple
		if x.Len() == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteString("[")
		for i := range x.Len() {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString("\n" + in)
			writeJSON(b, x.Index(i), in)
		}
		b.WriteString("\n" + indent + "]")
	default:
		b.WriteString(jsonString(v.String()))
	}
}

func jsonString(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

// toStarlark convertit une valeur Go (JSON décodé) en valeur Starlark.
func toStarlark(v any) (starlark.Value, error) {
	switch x := v.(type) {
	case nil:
		return starlark.None, nil
	case starlark.Value:
		return x, nil
	case bool:
		return starlark.Bool(x), nil
	case string:
		return starlark.String(x), nil
	case int:
		return starlark.MakeInt(x), nil
	case int64:
		return starlark.MakeInt64(x), nil
	case float64:
		return starlark.Float(x), nil
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return starlark.MakeInt64(i), nil
		}
		f, err := x.Float64()
		return starlark.Float(f), err
	case []any:
		out := make([]starlark.Value, len(x))
		for i, e := range x {
			sv, err := toStarlark(e)
			if err != nil {
				return nil, err
			}
			out[i] = sv
		}
		return starlark.NewList(out), nil
	case map[string]any:
		d := starlark.NewDict(len(x))
		for k, e := range x {
			sv, err := toStarlark(e)
			if err != nil {
				return nil, err
			}
			d.SetKey(starlark.String(k), sv)
		}
		return d, nil
	}
	return nil, fmt.Errorf("valeur non convertible : %T", v)
}

// fromStarlark convertit une valeur Starlark en valeur Go (schémas, résultats).
func fromStarlark(v starlark.Value) (any, error) {
	switch x := v.(type) {
	case starlark.NoneType:
		return nil, nil
	case starlark.Bool:
		return bool(x), nil
	case starlark.String:
		return string(x), nil
	case starlark.Int:
		if i, ok := x.Int64(); ok {
			return i, nil
		}
		return nil, fmt.Errorf("entier trop grand : %s", x)
	case starlark.Float:
		return float64(x), nil
	case *starlark.Dict:
		out := map[string]any{}
		for _, kv := range x.Items() {
			k, ok := starlark.AsString(kv[0])
			if !ok {
				return nil, fmt.Errorf("clé de dict non textuelle : %s", kv[0])
			}
			e, err := fromStarlark(kv[1])
			if err != nil {
				return nil, err
			}
			out[k] = e
		}
		return out, nil
	case starlark.Indexable:
		out := make([]any, x.Len())
		for i := range x.Len() {
			e, err := fromStarlark(x.Index(i))
			if err != nil {
				return nil, err
			}
			out[i] = e
		}
		return out, nil
	}
	return nil, fmt.Errorf("valeur non convertible : %s", v.Type())
}
