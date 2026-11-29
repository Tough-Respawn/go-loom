// Package tools contient le socle d'exécution des outils (OUT-01 à OUT-05) et les
// outils eux-mêmes.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Spec décrit un outil exposé au modèle. Description et Parameters sont portés
// octet pour octet depuis Loom (OUT-01).
type Spec struct {
	Name        string
	Description string
	Parameters  map[string]any
	Run         func(args map[string]any) (string, error)
	Deferred    bool // toujours différé : schéma chargé par tool_search (OUT-08)
	// Stream exécute un outil streamant (sous-agent, workflow) : emit relaie son activité
	// (événements subagent_*, lignes "tool_stream" {text}, "sub_usage"). Nil = Run.
	Stream func(ctx context.Context, args map[string]any, emit Emit) (string, error)
}

// Emit relaie un événement d'un outil streamant.
type Emit func(typ string, fields map[string]any)

// Error est une erreur métier : le modèle reçoit « erreur: <message> ».
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

// Errorf construit une erreur métier.
func Errorf(format string, a ...any) error { return &Error{Msg: fmt.Sprintf(format, a...)} }

// Registry exécute les outils d'une session, dans l'ordre d'annonce.
type Registry struct {
	specs       []Spec
	byName      map[string]*Spec
	deferred    map[string]bool
	unavailable map[string]string
	fixes       []string

	mu       sync.Mutex // loaded : tool_search peut tourner pendant un autre appel
	loaded   map[string]bool
	onLoaded func([]string)
}

// Options règle un registre de session.
type Options struct {
	DeferAll bool           // [chat] deferred_tools : tout outil hors du cœur est différé (OUT-08)
	Loaded   []string       // deferred_loaded de la session (schémas déjà chargés)
	OnLoaded func([]string) // reçoit les noms chargés, triés, après chaque tool_search
	Fixes    []string       // correctifs d'écriture du profil du modèle (OUT-11)
}

// NewRegistry crée un registre, dans l'ordre donné.
func NewRegistry(specs ...Spec) *Registry { return NewRegistryWith(Options{}, specs...) }

// NewRegistryWith crée un registre ; `tool_search` est ajouté en dernier dès qu'un
// outil est différé ou que DeferAll est vrai (OUT-08).
func NewRegistryWith(o Options, specs ...Spec) *Registry {
	r := &Registry{
		deferred: map[string]bool{}, unavailable: map[string]string{}, fixes: o.Fixes,
		loaded: map[string]bool{}, onLoaded: o.OnLoaded,
	}
	enabled := o.DeferAll
	for _, s := range specs {
		if s.Deferred || (o.DeferAll && !coreTools[s.Name]) {
			r.deferred[s.Name] = true
		}
		enabled = enabled || s.Deferred
	}
	for _, n := range o.Loaded {
		r.loaded[n] = true
	}
	r.specs = append([]Spec(nil), specs...)
	if enabled {
		r.specs = append(r.specs, r.toolSearch())
	}
	r.byName = make(map[string]*Spec, len(r.specs))
	for i := range r.specs {
		r.byName[r.specs[i].Name] = &r.specs[i]
	}
	return r
}

// MarkUnavailable déclare un outil connu mais retiré : son appel renvoie
// `erreur: <reason>` (OUT-05 ; read_image sans vision, session privée, MCP injoignable).
func (r *Registry) MarkUnavailable(name, reason string) { r.unavailable[name] = reason }

// RequiresSchema dit si un appel doit d'abord passer par tool_search. La boucle le
// consulte avant la permission : aucune confirmation pour un appel qui ne partira pas.
func (r *Registry) RequiresSchema(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deferred[name] && !r.loaded[name]
}

// Names rend les noms des outils, dans l'ordre d'annonce.
func (r *Registry) Names() []string {
	names := make([]string, len(r.specs))
	for i, s := range r.specs {
		names[i] = s.Name
	}
	return names
}

// Schemas rend les outils non différés au format OpenAI, clés internes `x_` retirées
// (OUT-01). La liste reste identique toute la session, schémas chargés compris.
func (r *Registry) Schemas() []map[string]any {
	var out []map[string]any
	for _, s := range r.specs {
		if !r.deferred[s.Name] {
			out = append(out, map[string]any{"type": "function", "function": function(s)})
		}
	}
	return out
}

func function(s Spec) map[string]any {
	return map[string]any{"name": s.Name, "description": s.Description, "parameters": stripInternal(s.Parameters)}
}

func stripInternal(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, val := range t {
			if !strings.HasPrefix(k, "x_") {
				m[k] = stripInternal(val)
			}
		}
		return m
	case []any:
		l := make([]any, len(t))
		for i, val := range t {
			l[i] = stripInternal(val)
		}
		return l
	}
	return v
}

// Run exécute un outil et rend toujours un texte : jamais d'erreur ni de panique qui
// remonte à la boucle (OUT-04).
func (r *Registry) Run(name string, args any) string {
	return r.run(name, args, func(s *Spec, a map[string]any) (string, error) { return s.Run(a) })
}

// Streaming dit si l'outil relaie son activité pendant son exécution.
func (r *Registry) Streaming(name string) bool {
	s, ok := r.byName[name]
	return ok && s.Stream != nil
}

// RunStream exécute un outil streamant avec les mêmes garanties que Run.
func (r *Registry) RunStream(ctx context.Context, name string, args any, emit Emit) string {
	return r.run(name, args, func(s *Spec, a map[string]any) (string, error) { return s.Stream(ctx, a, emit) })
}

func (r *Registry) run(name string, args any, call func(*Spec, map[string]any) (string, error)) (out string) {
	spec, ok := r.byName[name]
	if !ok {
		if reason, gone := r.unavailable[name]; gone {
			return "erreur: " + reason
		}
		return r.unknown(name)
	}
	if r.RequiresSchema(name) {
		return fmt.Sprintf("erreur: outil différé '%s' — charge d'abord son schéma : tool_search(names=[\"%s\"]).", name, name)
	}
	defer func() {
		if p := recover(); p != nil {
			out = fmt.Sprintf("erreur inattendue: %v", p)
		}
	}()
	coerced, err := validate(name, spec.Parameters, args)
	if err == nil {
		applyFixes(r.fixes, name, coerced)
		if out, err = call(spec, coerced); err == nil {
			return out
		}
	}
	var te *Error
	if errors.As(err, &te) {
		return "erreur: " + te.Msg
	}
	return "erreur inattendue: " + err.Error()
}

// unknown rend l'erreur récupérable d'un outil inconnu (OUT-05).
func (r *Registry) unknown(name string) string {
	names := r.Names()
	sugg := ""
	if near, ok := closeMatch(name, names, 0.5); ok {
		sugg = fmt.Sprintf(" Tu voulais dire '%s' ?", near)
	}
	return fmt.Sprintf("erreur: outil inconnu '%s'.%s Outils disponibles : %s.", name, sugg, strings.Join(names, ", "))
}

// OK dit si un résultat d'outil est un succès (OUT-04).
func OK(result string) bool {
	for _, p := range []string{"erreur", "refusé", "différé"} {
		if strings.HasPrefix(result, p) {
			return false
		}
	}
	return true
}

// validate coerce les arguments et vérifie les requis (OUT-02, OUT-03).
func validate(name string, schema map[string]any, raw any) (map[string]any, error) {
	args, ok := raw.(map[string]any)
	if !ok {
		return nil, Errorf("arguments de '%s' invalides (objet JSON attendu). Réémets l'appel.", name)
	}
	props, _ := schema["properties"].(map[string]any)
	coerced := make(map[string]any, len(args))
	for k, v := range args {
		spec, _ := props[k].(map[string]any)
		if jtype, _ := spec["type"].(string); jtype != "" {
			v = coerceScalar(v, jtype)
		}
		if enum, _ := spec["enum"].([]any); len(enum) > 0 {
			aliases, _ := spec["x_aliases"].(map[string]any)
			v = coerceEnum(v, enum, aliases)
		}
		coerced[k] = v
	}

	var missing []string
	for _, r := range asStrings(schema["required"]) {
		v, present := args[r]
		spec, _ := props[r].(map[string]any)
		if !present || (v == nil && spec["type"] != "null") {
			missing = append(missing, r)
		}
	}
	if len(missing) == 0 {
		return coerced, nil
	}
	var unknown []string
	for k := range args {
		if _, known := props[k]; !known {
			unknown = append(unknown, k)
		}
	}
	// ponytail: ordre alphabétique (Loom garde l'ordre du JSON reçu) ; un décodage
	// ordonné des arguments s'impose si l'ordre des suggestions compte un jour.
	sort.Strings(unknown)
	matched := map[string]bool{}
	var hints []string
	for _, r := range missing {
		var pool []string
		for _, u := range unknown {
			if !matched[u] {
				pool = append(pool, u)
			}
		}
		if near, ok := closeMatch(r, pool, 0.6); ok {
			matched[near] = true
			hints = append(hints, fmt.Sprintf("'%s' manquant (tu as envoyé '%s' ? renomme-le)", r, near))
			continue
		}
		jtype := "valeur"
		if spec, ok := props[r].(map[string]any); ok {
			if t, ok := spec["type"].(string); ok {
				jtype = t
			}
		}
		hints = append(hints, fmt.Sprintf("'%s' manquant (%s attendu)", r, jtype))
	}
	var leftover []string
	for _, u := range unknown {
		if !matched[u] {
			leftover = append(leftover, u)
		}
	}
	extra := ""
	if len(leftover) > 0 {
		extra = fmt.Sprintf(" Champs non reconnus fournis : %s.", strings.Join(leftover, ", "))
	}
	return nil, Errorf("arguments de '%s' invalides : %s.%s Réémets l'appel corrigé (ne répète pas l'appel à l'identique).",
		name, strings.Join(hints, " ; "), extra)
}

func asStrings(v any) []string {
	var out []string
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

var (
	trueTokens  = map[string]bool{"true": true, "1": true, "yes": true, "oui": true, "vrai": true, "on": true}
	falseTokens = map[string]bool{"false": true, "0": true, "no": true, "non": true, "faux": true, "off": true}
)

// number normalise les nombres JSON (json.Number, float64, int) ; ok=false sinon.
func number(v any) (f float64, isInt bool, ok bool) {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return float64(i), true, true
		}
		f, err := t.Float64()
		return f, false, err == nil
	case float64:
		return t, false, true
	case int:
		return float64(t), true, true
	case int64:
		return float64(t), true, true
	}
	return 0, false, false
}

// coerceScalar rapproche une valeur du type attendu quand c'est évident ; sinon la
// rend inchangée (OUT-02, règles de `loom/tools/base.py:37-110`).
func coerceScalar(v any, jtype string) any {
	switch jtype {
	case "integer":
		if f, isInt, ok := number(v); ok {
			if isInt || f == math.Trunc(f) {
				return int64(f)
			}
			return v
		}
		if s, ok := v.(string); ok {
			s = strings.TrimSpace(s)
			if i, err := strconv.ParseInt(s, 10, 64); err == nil {
				return i
			}
			if f, err := strconv.ParseFloat(s, 64); err == nil && f == math.Trunc(f) {
				return int64(f)
			}
		}
	case "number":
		if s, ok := v.(string); ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				return f
			}
		}
	case "boolean":
		if s, ok := v.(string); ok {
			s = strings.ToLower(strings.TrimSpace(s))
			if trueTokens[s] {
				return true
			}
			if falseTokens[s] {
				return false
			}
		}
	case "string":
		if s, ok := scalarString(v); ok {
			return s
		}
		if l, ok := v.([]any); ok {
			parts := make([]string, 0, len(l))
			for _, x := range l {
				s, isStr := x.(string)
				if !isStr {
					if s, ok = scalarString(x); !ok {
						return v
					}
				}
				parts = append(parts, s)
			}
			return strings.Join(parts, " ")
		}
	case "array":
		if s, ok := v.(string); ok {
			if t := strings.TrimSpace(s); strings.HasPrefix(t, "[") {
				var l []any
				if json.Unmarshal([]byte(t), &l) == nil && l != nil {
					return l
				}
			}
		}
		if _, isList := v.([]any); v != nil && !isList {
			return []any{v}
		}
	case "object":
		if s, ok := v.(string); ok {
			if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") {
				var m map[string]any
				if json.Unmarshal([]byte(t), &m) == nil && m != nil {
					return m
				}
			}
		}
	}
	return v
}

// scalarString rend la forme texte Python (`str()`) d'un nombre ou d'un booléen.
func scalarString(v any) (string, bool) {
	if b, ok := v.(bool); ok {
		if b {
			return "True", true
		}
		return "False", true
	}
	f, isInt, ok := number(v)
	if !ok {
		return "", false
	}
	if isInt {
		return strconv.FormatInt(int64(f), 10), true
	}
	return pyFloat(f), true
}

// pyFloat reproduit repr() d'un float Python.
func pyFloat(f float64) string {
	if a := math.Abs(f); a != 0 && (a < 1e-4 || a >= 1e16) {
		return strconv.FormatFloat(f, 'e', -1, 64)
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".") {
		s += ".0"
	}
	return s
}

// coerceEnum ne renvoie que la valeur inchangée ou une valeur réellement autorisée.
func coerceEnum(v any, allowed []any, aliases map[string]any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	for _, a := range allowed {
		if a == s {
			return v
		}
	}
	norm := strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(s)))
	for _, a := range allowed {
		if as, ok := a.(string); ok && strings.ToLower(as) == norm {
			return as
		}
	}
	for _, key := range []string{s, strings.ToLower(strings.TrimSpace(s)), norm} {
		if cand, ok := aliases[key]; ok {
			for _, a := range allowed {
				if a == cand {
					return cand
				}
			}
		}
	}
	return v
}

// closeMatch reproduit difflib.get_close_matches(word, pool, n=1, cutoff).
func closeMatch(word string, pool []string, cutoff float64) (string, bool) {
	best, bestScore, found := "", -1.0, false
	for _, x := range pool {
		score := ratio([]rune(x), []rune(word))
		if score < cutoff {
			continue
		}
		if score > bestScore || (score == bestScore && x > best) {
			best, bestScore, found = x, score, true
		}
	}
	return best, found
}

// ratio reproduit difflib.SequenceMatcher(None, a, b).ratio() (sans heuristique de
// rebut : elle ne s'applique qu'aux séquences de 200 éléments et plus).
func ratio(a, b []rune) float64 {
	if len(a)+len(b) == 0 {
		return 1
	}
	b2j := map[rune][]int{}
	for j, c := range b {
		b2j[c] = append(b2j[c], j)
	}
	matches := 0
	type span struct{ alo, ahi, blo, bhi int }
	queue := []span{{0, len(a), 0, len(b)}}
	for len(queue) > 0 {
		q := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		i, j, k := longestMatch(a, b2j, q.alo, q.ahi, q.blo, q.bhi)
		if k == 0 {
			continue
		}
		matches += k
		if q.alo < i && q.blo < j {
			queue = append(queue, span{q.alo, i, q.blo, j})
		}
		if i+k < q.ahi && j+k < q.bhi {
			queue = append(queue, span{i + k, q.ahi, j + k, q.bhi})
		}
	}
	return 2 * float64(matches) / float64(len(a)+len(b))
}

func longestMatch(a []rune, b2j map[rune][]int, alo, ahi, blo, bhi int) (int, int, int) {
	besti, bestj, bestsize := alo, blo, 0
	j2len := map[int]int{}
	for i := alo; i < ahi; i++ {
		newj2len := map[int]int{}
		for _, j := range b2j[a[i]] {
			if j < blo {
				continue
			}
			if j >= bhi {
				break
			}
			k := j2len[j-1] + 1
			newj2len[j] = k
			if k > bestsize {
				besti, bestj, bestsize = i-k+1, j-k+1, k
			}
		}
		j2len = newj2len
	}
	return besti, bestj, bestsize
}
