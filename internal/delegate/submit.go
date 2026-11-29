package delegate

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// submitSink garde le premier résultat valide.
type submitSink struct {
	mu    sync.Mutex
	value map[string]any
	set   bool
}

func (s *submitSink) get() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.value
}

// SubmitResult : outil de sortie dont les paramètres sont le schéma demandé ; le
// premier appel valide gagne (EXT-45, `loom/tools/agent.py:233-280`).
func SubmitResult(schema map[string]any, sink *submitSink) tools.Spec {
	return tools.Spec{
		Name: "submit_result",
		Description: "Reports your final result in structured form. Call this exactly once, when your task is complete: " +
			"the FIRST valid call is recorded, any further call is rejected. A non-conforming result returns an error " +
			"naming the faulty fields — fix them and call again. This is the ONLY way your result is recorded — plain " +
			"text is discarded.",
		Parameters: schema,
		Run: func(args map[string]any) (string, error) {
			sink.mu.Lock()
			defer sink.mu.Unlock()
			if sink.set {
				return "", tools.Errorf("résultat déjà enregistré (le premier appel valide fait foi) — ne rappelle plus submit_result, termine ta réponse.")
			}
			if f := faults(args, schema, ""); len(f) > 0 {
				shown := strings.Join(f[:min(6, len(f))], " ; ")
				if len(f) > 6 {
					shown += fmt.Sprintf(" (+%d autres)", len(f)-6)
				}
				return "", tools.Errorf("résultat non conforme au schéma : %s. Corrige ces champs et rappelle submit_result.", shown)
			}
			sink.value, sink.set = args, true
			return "ok: résultat enregistré. Termine maintenant (ne réémets aucun appel).", nil
		},
	}
}

// typeOK vérifie un type du sous-ensemble supporté.
func typeOK(jtype string, v any) (ok, known bool) {
	switch jtype {
	case "string":
		_, ok = v.(string)
	case "integer":
		ok = isInteger(v)
	case "number":
		_, isFloat := v.(float64)
		ok = isInteger(v) || isFloat || isJSONNumber(v)
	case "boolean":
		_, ok = v.(bool)
	case "object":
		_, ok = v.(map[string]any)
	case "array":
		_, ok = v.([]any)
	case "null":
		ok = v == nil
	default:
		return false, false
	}
	return ok, true
}

func isJSONNumber(v any) bool { _, ok := v.(json.Number); return ok }

func isInteger(v any) bool {
	switch n := v.(type) {
	case int, int64:
		return true
	case json.Number:
		_, err := n.Int64()
		return err == nil
	}
	return false
}

// faults rend les écarts de value au sous-ensemble supporté du schéma, en chemins
// (`bugs[2].confidence`) ; jamais d'erreur sur un schéma malformé.
func faults(value any, schema map[string]any, path string) []string {
	if jtype, _ := schema["type"].(string); jtype != "" {
		if ok, known := typeOK(jtype, value); known && !ok {
			return []string{fmt.Sprintf("%s : %s attendu, reçu %s (%s)", path, jtype, pyRepr(value), pyType(value))}
		}
	}
	var out []string
	if enum, _ := schema["enum"].([]any); len(enum) > 0 && !inEnum(value, enum) {
		out = append(out, fmt.Sprintf("%s : valeur hors enum %s, reçu %s", path, pyRepr(enum), pyRepr(value)))
	}
	switch v := value.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		req, _ := schema["required"].([]any)
		for _, r := range req {
			if name, ok := r.(string); ok {
				if _, present := v[name]; !present {
					out = append(out, strings.TrimPrefix(path+"."+name, ".")+" : champ requis manquant")
				}
			}
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys) // ponytail: ordre alphabétique (Loom garde l'ordre reçu)
		for _, k := range keys {
			child := strings.TrimPrefix(path+"."+k, ".")
			if sub, ok := props[k].(map[string]any); ok {
				out = append(out, faults(v[k], sub, child)...)
			} else if _, declared := props[k]; !declared && schema["additionalProperties"] == false {
				out = append(out, child+" : champ non déclaré (additionalProperties=false)")
			}
		}
	case []any:
		if items, ok := schema["items"].(map[string]any); ok {
			for i, x := range v {
				out = append(out, faults(x, items, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	}
	return out
}

func inEnum(v any, enum []any) bool {
	for _, e := range enum {
		if a, okA := toFloat(v); okA {
			if b, okB := toFloat(e); okB && a == b {
				return true
			}
			continue
		}
		if fmt.Sprint(e) == fmt.Sprint(v) && pyType(e) == pyType(v) {
			return true
		}
	}
	return false
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// pyType et pyRepr imitent type(v).__name__ et repr(v) de Python pour les messages.
func pyType(v any) string {
	switch n := v.(type) {
	case string:
		return "str"
	case bool:
		return "bool"
	case nil:
		return "NoneType"
	case map[string]any:
		return "dict"
	case []any:
		return "list"
	case float64:
		return "float"
	case json.Number:
		if isInteger(n) {
			return "int"
		}
		return "float"
	}
	return "int"
}

func pyRepr(v any) string {
	switch n := v.(type) {
	case string:
		return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(n) + "'"
	case bool:
		if n {
			return "True"
		}
		return "False"
	case nil:
		return "None"
	case float64:
		if n == math.Trunc(n) && math.Abs(n) < 1e16 {
			return strconv.FormatFloat(n, 'f', 1, 64)
		}
		return strconv.FormatFloat(n, 'g', -1, 64)
	case []any:
		parts := make([]string, len(n))
		for i, x := range n {
			parts[i] = pyRepr(x)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(n))
		for k := range n {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = pyRepr(k) + ": " + pyRepr(n[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprint(v)
}

var supported = map[string]bool{"string": true, "integer": true, "number": true, "boolean": true, "object": true, "array": true, "null": true}

// CheckSchema refuse un schéma malformé avant tout appel modèle, en nommant la faute
// et son emplacement (EXT-46, `loom/workflow/runtime.py:150-260`).
func CheckSchema(schema any) error {
	root, ok := schema.(map[string]any)
	if !ok {
		return fmt.Errorf("agent(schema=…) : un dict JSON Schema est attendu, reçu %s. Exemple : "+
			`schema={"type": "object", "properties": {"bug": {"type": "string"}}, "required": ["bug"]}`, pyType(schema))
	}
	if root["type"] != "object" {
		return fmt.Errorf(`agent(schema=…) : le schéma racine doit être {"type": "object", …} — c'est le schéma des ` +
			"ARGUMENTS d'un outil, pas une valeur libre. Enveloppe une liste dans une propriété : " +
			`{"type": "object", "properties": {"bugs": {"type": "array", …}}}`)
	}
	props, ok := root["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return fmt.Errorf("agent(schema=…) : `properties` manquant ou vide — sans champ à remplir, l'agent n'a rien " +
			"à renvoyer. Déclare au moins une propriété.")
	}
	if req, present := root["required"]; present {
		list, ok := req.([]any)
		if !ok {
			return fmt.Errorf("agent(schema=…) : `required` doit être une liste de noms.")
		}
		var unknown []string
		for _, r := range list {
			if _, ok := props[fmt.Sprint(r)]; !ok {
				unknown = append(unknown, fmt.Sprint(r))
			}
		}
		if len(unknown) > 0 {
			return fmt.Errorf("agent(schema=…) : `required` cite des champs absents de `properties` : %s.", strings.Join(unknown, ", "))
		}
	}
	return checkNode(root, "racine")
}

func checkNode(node map[string]any, where string) error {
	if t, present := node["type"]; present {
		if s, ok := t.(string); !ok || !supported[s] {
			return fmt.Errorf("agent(schema=…) : `type` non supporté en %s : %s (supportés : array, boolean, integer, null, "+
				"number, object, string).", where, pyRepr(t))
		}
	}
	if e, present := node["enum"]; present {
		if l, ok := e.([]any); !ok || len(l) == 0 {
			return fmt.Errorf("agent(schema=…) : `enum` en %s doit être une liste NON vide (`enum: []` n'accepterait "+
				"aucune valeur), reçu %s.", where, pyRepr(e))
		}
	}
	if ap, present := node["additionalProperties"]; present {
		if _, ok := ap.(bool); !ok {
			return fmt.Errorf("agent(schema=…) : `additionalProperties` en %s : seul un booléen est supporté (la forme "+
				"schéma ne l'est pas), reçu %s.", where, pyType(ap))
		}
	}
	var props map[string]any
	if p, present := node["properties"]; present {
		var ok bool
		if props, ok = p.(map[string]any); !ok {
			return fmt.Errorf("agent(schema=…) : `properties` en %s doit être un objet.", where)
		}
	}
	if r, present := node["required"]; present {
		list, ok := r.([]any)
		for _, x := range list {
			if _, isStr := x.(string); !isStr {
				ok = false
			}
		}
		if !ok {
			return fmt.Errorf("agent(schema=…) : `required` en %s doit être une liste de noms (chaînes).", where)
		}
		var unknown []string
		for _, x := range list {
			if _, ok := props[x.(string)]; !ok {
				unknown = append(unknown, x.(string))
			}
		}
		if len(unknown) > 0 {
			return fmt.Errorf("agent(schema=…) : `required` en %s cite des champs absents de `properties` : %s.", where, strings.Join(unknown, ", "))
		}
	}
	if it, present := node["items"]; present {
		sub, ok := it.(map[string]any)
		if !ok {
			return fmt.Errorf("agent(schema=…) : `items` en %s doit être un objet-schéma.", where)
		}
		if err := checkNode(sub, where+".items"); err != nil {
			return err
		}
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sub, ok := props[k].(map[string]any)
		if !ok {
			return fmt.Errorf("agent(schema=…) : le schéma de `%s.%s` doit être un objet.", where, k)
		}
		if err := checkNode(sub, where+"."+k); err != nil {
			return err
		}
	}
	return nil
}
