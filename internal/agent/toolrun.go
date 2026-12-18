package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Familles d'outils (`loom/agent/toolsets.py:9-42`).
var (
	serialWrite   = set("write_file", "append_file")                                                        // AGT-09
	verifyTools   = set("run_shell", "run_python", "check_page", "serve_and_check")                         // hors signature (AGT-15)
	browserChecks = set("check_page", "serve_and_check")                                                    // AGT-23
	stateChangers = set("write_file", "append_file", "edit_file", "run_shell", "run_python", "format_code") // AGT-23
	writeTools    = set("write_file", "append_file", "edit_file")                                           // AGT-19
	bugSignal     = set("run_shell", "run_python", "check_page", "format_code")                             // AGT-22
	execTools     = set("run_shell", "run_python", "dispatch_agent")                                        // AGT-20
	parallelSafe  = set("dispatch_agent", "find_files", "search_text", "list_dir", "read_file",
		"web_search", "fetch_url", "recall", "read_note", "list_plugins") // AGT-08
)

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

const deferredWrite = "différé : un seul write_file/append_file par tour. Réémets cet appel (seul) au prochain tour."

// InlineImagePrefix ouvre le résultat d'un outil qui fait voir une image au modèle
// (OUT-20) : InlineImagePrefix + légende + "\x00" + data URI. À déplacer dans
// internal/tools (read_image) à l'intégration : tools ne peut pas importer agent.
const InlineImagePrefix = "\x00LOOM_INLINE_IMAGE\x00"

// InlineImage encode une image pour la boucle (`loom/agent/inline_image.py:20-22`).
func InlineImage(caption, dataURL string) string {
	return InlineImagePrefix + caption + "\x00" + dataURL
}

// parallel dit si le lot part en parallèle (AGT-08, `loom/agent/client.py:1727-1738`).
func (t *turn) parallel(calls []llm.ToolCall) bool {
	if !t.a.Remote || len(calls) < 2 {
		return false
	}
	for _, tc := range calls {
		if !parallelSafe[tc.Name] {
			return false
		}
		if t.a.Permission == nil {
			continue
		}
		// La voie parallèle n'a ni confirmation ni refus : tout passe en séquentiel sinon.
		args, ok := parseArgs(tc.Arguments)
		if !ok {
			return false
		}
		argMap, _ := args.(map[string]any)
		if d := t.a.Permission(tc.Name, argMap); d.Action != "" && d.Action != "allow" {
			return false
		}
	}
	return true
}

// runParallel exécute un lot de lectures en parallèle ; les résultats rentrent dans
// l'ordre des appels (`loom/agent/toolrun.py:146-235`).
func (t *turn) runParallel(calls []llm.ToolCall) {
	ids, names := make([]string, len(calls)), make([]string, len(calls))
	for i, tc := range calls {
		ids[i], names[i] = tc.ID, tc.Name
	}
	t.emit(Event{"parallel", map[string]any{"ids": ids, "names": names}})
	for _, tc := range calls {
		t.emit(Event{"tool_call", map[string]any{"id": tc.ID, "name": tc.Name}})
	}
	orig, mu := t.emit, sync.Mutex{} // l'activité des sous-agents arrive de plusieurs fils
	t.emit = func(e Event) { mu.Lock(); orig(e); mu.Unlock() }
	defer func() { t.emit = orig }()
	results, argMaps := make([]string, len(calls)), make([]map[string]any, len(calls))
	var wg sync.WaitGroup
	for i, tc := range calls {
		wg.Go(func() {
			args, ok := parseArgs(tc.Arguments)
			if !ok {
				results[i] = "erreur: arguments tronqués (réponse coupée)."
				return
			}
			argMaps[i], _ = args.(map[string]any)
			results[i] = t.exec(tc.ID, tc.Name, args)
		})
	}
	wg.Wait()
	for i, tc := range calls {
		r := results[i]
		if strings.HasPrefix(r, "erreur: arguments tronqués") {
			t.truncStreak++
		} else {
			t.truncStreak = 0
		}
		t.convo = append(t.convo, map[string]any{"role": "tool", "tool_call_id": tc.ID, "content": r})
		ok := tools.OK(r)
		if tc.Name == "dispatch_agent" && !strings.HasPrefix(r, "refusé") {
			t.executed = true
		}
		if !ok && bugSignal[tc.Name] {
			t.failCount++
		}
		t.emit(Event{"tool_result", resultPayload(tc.ID, tc.Name, ok, r, argMaps[i])})
	}
}

// runSequential exécute les appels un par un : arguments tronqués, écriture unique,
// permission, image, anti-sur-vérification (SEC-03, `loom/agent/toolrun.py:238-397`).
func (t *turn) runSequential(calls []llm.ToolCall) {
	wrote := false
	var images []map[string]any // après le dernier message tool, pour les garder contigus
	for _, tc := range calls {
		name := tc.Name
		t.emit(Event{"tool_call", map[string]any{"id": tc.ID, "name": name}})
		raw, valid := parseArgs(tc.Arguments)
		if !valid { // AGT-10
			t.truncStreak++
			t.toolMsg(tc.ID, truncatedArgs)
			t.emit(Event{"tool_result", map[string]any{"id": tc.ID, "name": name, "ok": false, "preview": truncatedArgs}})
			continue
		}
		t.truncStreak = 0
		args, _ := raw.(map[string]any)
		if serialWrite[name] && wrote { // AGT-09
			t.toolMsg(tc.ID, deferredWrite)
			t.emit(Event{"tool_result", map[string]any{"id": tc.ID, "name": name, "ok": false, "preview": deferredWrite, "path": args["path"]}})
			continue
		}
		var d Decision
		if t.a.Permission != nil {
			d = t.a.Permission(name, args)
		}
		var result string
		switch d.Action {
		case "deny":
			result = "refusé par la politique de sécurité: " + d.Reason
		case "ask":
			summary := str(args["command"])
			if summary == "" {
				summary = str(args["path"])
			}
			if summary == "" { // run_python : le code à approuver
				summary = trunc(str(args["code"]), 400)
			}
			t.emit(Event{"tool_request", map[string]any{"id": tc.ID, "name": name, "summary": summary}})
			if t.a.Confirm != nil && t.a.Confirm(t.ctx, tc.ID, name, args) {
				result = t.exec(tc.ID, name, raw)
			} else {
				result = "refusé par l'utilisateur"
			}
		default:
			result = t.exec(tc.ID, name, raw)
		}
		ok, content := tools.OK(result), result
		if rest, isImage := strings.CutPrefix(result, InlineImagePrefix); isImage { // AGT-11
			caption, dataURL, _ := strings.Cut(rest, "\x00")
			content, ok = "[image « "+caption+" » chargée — fournie ci-dessous]", true
			images = append(images, map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "Image « " + caption + " » (demandée via read_image) :"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURL}},
			}})
		}
		switch { // AGT-23
		case stateChangers[name]:
			t.verifyStreak = 0
		case browserChecks[name] && ok:
			t.verifyStreak++
		case browserChecks[name]:
			t.verifyStreak = 0
		}
		if t.lim != nil && !t.a.Strong && ok && browserChecks[name] && t.verifyStreak >= 3 {
			content += fmt.Sprintf("\n[harnais : %d vérifications vertes d'affilée sans changement d'état entre-temps — la preuve est faite. "+
				"Conclus MAINTENANT ; ne re-vérifie que si tu modifies quelque chose.]", t.verifyStreak)
		}
		t.toolMsg(tc.ID, content)
		t.emit(Event{"tool_result", resultPayload(tc.ID, name, ok, content, args)})
		if serialWrite[name] {
			wrote = true
		}
		if execTools[name] && !strings.HasPrefix(result, "refusé") {
			t.executed = true // un refus n'est pas une exécution (AGT-20)
		}
		if p := str(args["path"]); ok && writeTools[name] && p != "" {
			t.filesWritten[p] = true
		}
		if bugSignal[name] { // AGT-22
			if ok {
				t.failCount = 0
			} else {
				t.failCount++
			}
		}
	}
	t.convo = append(t.convo, images...)
}

// exec exécute un outil ; un outil streamant voit son activité relayée en tool_stream
// et sa télémétrie subagent_* transmise. Si le dernier subagent_end relayé n'est pas
// `completed`, le résultat devient une erreur de sous-agent (EXT-40, EXT-55,
// `loom/agent/toolrun.py:65-103`).
func (t *turn) exec(id, name string, args any) string {
	if !t.a.Tools.Streaming(name) {
		return t.a.Tools.Run(name, args)
	}
	var end map[string]any
	out := t.a.Tools.RunStream(t.ctx, name, args, func(typ string, f map[string]any) {
		switch typ {
		case "tool_stream":
			t.emit(Event{"tool_stream", map[string]any{"id": id, "text": f["text"]}})
		case "sub_usage":
			t.subUsage(f)
		default:
			if typ == "subagent_end" {
				end = f
			}
			t.emit(Event{typ, f})
		}
	})
	if end != nil && end["status"] != "completed" {
		status, reason := str(end["status"]), str(end["stop_reason"])
		if status == "" {
			status = "failed"
		}
		if reason == "" {
			reason = "unknown"
		}
		out = fmt.Sprintf("erreur: sous-agent %s (stop_reason=%s).\nSynthèse partielle non fiable :\n%s", status, reason, out)
	}
	return out
}

// subUsage compte l'usage d'un sous-agent dans les totaux, hors jauge.
func (t *turn) subUsage(f map[string]any) {
	num := func(k string) int { n, _ := f[k].(int); return n }
	p, c, cached := num("prompt_tokens"), num("completion_tokens"), num("cached_tokens")
	t.usageMu.Lock()
	if t.a.SubUsage != nil {
		t.a.SubUsage(p, c, cached)
	}
	var tot map[string]any
	if t.a.Counters != nil {
		t.a.Counters.Add(p, c, cached, t.a.Prices, false)
		tot = t.a.Counters.Totals(t.a.Window, t.windowSource())
	}
	t.usageMu.Unlock()
	if tot != nil {
		t.emit(Event{"totals", tot})
	}
}

func (t *turn) toolMsg(id, content string) {
	t.convo = append(t.convo, map[string]any{"role": "tool", "tool_call_id": id, "content": content})
}

// resultPayload construit l'événement tool_result (AGT-06, `loom/agent/toolrun.py:106-143`).
func resultPayload(id, name string, ok bool, out string, args map[string]any) map[string]any {
	detail := out
	switch name {
	case "write_file":
		detail = str(args["content"])
	case "edit_file":
		detail = "- " + str(args["old_string"]) + "\n+ " + str(args["new_string"])
	}
	var in string
	switch name {
	case "run_shell":
		in = str(args["command"])
	case "run_python":
		if in = str(args["code"]); in == "" {
			in = str(args["path"])
		}
		if pkgs, _ := args["packages"].([]any); len(pkgs) > 0 {
			names := make([]string, len(pkgs))
			for i, p := range pkgs {
				names[i] = fmt.Sprint(p)
			}
			in = "# packages : " + strings.Join(names, ", ") + "\n" + in
		}
	case "write_file", "append_file":
		in = str(args["path"]) + "\n" + str(args["content"])
	case "edit_file":
		in = str(args["path"]) + "\n- " + str(args["old_string"]) + "\n+ " + str(args["new_string"])
	default:
		if in = str(args["path"]); in == "" {
			if args == nil {
				args = map[string]any{}
			}
			b, _ := json.Marshal(args)
			in = string(b)
		}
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
	if detail != "" {
		p["detail"] = trunc(detail, 4000)
	}
	return p
}
