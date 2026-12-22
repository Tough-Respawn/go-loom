package agent

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/calltrace"
	"github.com/Tough-Respawn/go-loom/internal/llm"
)

// Textes de compaction portés octet pour octet (`loom/agent/compaction.py:11-118`).
const (
	clearedTool = "[résultat d'outil ancien allégé pour tenir dans le contexte — son contenu n'est plus " +
		"ici. NE refais PAS le travail déjà fait (ne re-liste pas, ne re-lis pas en boucle) : " +
		"reprends depuis tes NOTES (read_note) et ton PLAN (manage_todos). Et désormais, dès " +
		"qu'un résultat te servira à une étape ULTÉRIEURE, consigne-le avec write_note PENDANT " +
		"que tu l'as encore.]"
	summaryMarker = "[SESSION SUMMARY — older turns compacted to fit the context window]"
	summarySystem = "You compact a coding agent's own conversation so it fits the model's context " +
		"window. Output a DENSE summary in terse English bullet points — no prose, no " +
		"preamble, never restate these instructions. Preserve VERBATIM every file path, " +
		"identifier, function/variable name, shell command, URL and numeric value. Capture, " +
		"in order: GOAL, what was DONE, what was LEARNED/DECIDED — including approaches " +
		"REJECTED and why (so they are not retried) — ERRORS hit with their exact messages, " +
		"current STATE of the code, and what remains TODO. Stay faithful; when unsure, keep " +
		"the literal token."
	irreducibleStop = "\n[génération interrompue : contexte irréductible même après compaction forcée — cas anormal " +
		"(prompt système trop grand pour la fenêtre ?). Le travail déjà écrit est conservé.]"
	tooSmallStop = "\n[génération interrompue : le contexte de ce modèle est trop petit : %d tokens, alors que les " +
		"consignes et les outils en prennent déjà au moins %d, avant toute conversation. Augmente son contexte dans la " +
		"configuration (32768 convient), ou choisis un autre modèle.]"
	clipFloor = 200
)

// threshold est le seuil de compaction en tokens (CTX-02) ; 0 sans fenêtre connue.
func (a *Agent) threshold() int {
	if a.Window <= 0 {
		return 0
	}
	reserve := a.MaxTokens
	if reserve <= 0 {
		reserve = 8192
	}
	return max(1024, a.Window-reserve-1024)
}

func totalChars(system string, convo []map[string]any) int {
	n := utf8.RuneCountInString(system)
	for _, m := range convo {
		n += llm.MessageChars(m)
	}
	return n
}

// estimate : 3 caractères par token, arguments d'outils compris (CTX-01).
func (t *turn) estimate() int { return totalChars(t.a.System, t.convo) / 3 }

// contextEstimate corrige la jauge en attendant l'usage réel du prochain appel.
func (t *turn) contextEstimate() {
	if t.a.Counters != nil {
		t.a.Counters.ContextTokens = t.estimate()
		t.totals()
	}
}

// synthetic émet un tool_result de compaction (sans id), affiché mais hors historique.
func (t *turn) synthetic(name, preview string) {
	if strings.HasPrefix(name, "(compaction") {
		t.sawCompaction = true
	}
	t.emit(Event{"tool_result", map[string]any{"name": name, "ok": true, "preview": preview}})
}

func (t *turn) refocus() {
	if (t.a.RefocusHandled == nil || !*t.a.RefocusHandled) && !t.refocusDone { // CTX-10
		t.refocusDone = true
		t.nudge("refocus", refocusNote)
	}
}

// updateRefocus tient l'état de session de la note de recentrage (CTX-10,
// `loom/web/routes/chat.py:1145-1152`).
func (t *turn) updateRefocus(reason string) {
	p := t.a.RefocusHandled
	switch {
	case p == nil:
	case !t.sawCompaction:
		*p = false
	case reason == "natural":
		*p = true
	case reason == "repeat_stop" || reason == "loop_degenerate":
		*p = false
	}
}

// preventive compacte avant l'appel modèle (CTX-05, CTX-03, CTX-04,
// `loom/agent/client.py:1181-1271`).
func (t *turn) preventive() {
	thr := t.a.threshold()
	sys := utf8.RuneCountInString(t.a.System)
	if t.truncStreak >= 2 && !t.a.Remote { // CTX-05
		t.truncStreak = 0
		t.convo, _ = microcompact(t.convo, t.lim.KeepRecentTools)
		t.convo = forceFit(t.convo, t.a.System, max(thr*3, sys+4000))
		t.synthetic("(compaction sur troncature)", "Appels d'outil coupés deux fois de suite : contexte "+
			"compacté pour redonner de la place à la génération. Je réémets l'appel.")
		t.contextEstimate()
	}
	if thr == 0 || t.estimate() <= thr {
		return
	}
	var cleared int
	if t.convo, cleared = microcompact(t.convo, t.lim.KeepRecentTools); cleared > 0 {
		t.contextEstimate()
	}
	if before := t.estimate(); !t.a.Remote && before > thr { // CTX-04 : un résultat récent géant survit
		t.convo = forceFit(t.convo, t.a.System, max(thr*3, sys+4000))
		if t.estimate() >= before {
			return // rien à réduire : ni annonce ni recentrage
		}
		t.refocus()
		t.synthetic("(compaction préventive)", "Contexte réduit AVANT saturation (un résultat récent trop gros pour la fenêtre). Je continue.")
		t.contextEstimate()
	}
}

// microcompact vide les gros résultats d'outils anciens, en gardant les keep derniers
// (CTX-03, `loom/agent/compaction.py:80-102`).
func microcompact(convo []map[string]any, keep int) ([]map[string]any, int) {
	var idx []int
	for i, m := range convo {
		if m["role"] == "tool" {
			idx = append(idx, i)
		}
	}
	n := 0
	for _, i := range idx[:max(0, len(idx)-keep)] {
		c := convo[i]["content"]
		if c == clearedTool {
			continue
		}
		if s, isStr := c.(string); isStr && utf8.RuneCountInString(s) <= 400 {
			continue
		}
		convo[i] = with(convo[i], "content", clearedTool)
		n++
	}
	return convo, n
}

// with rend une copie du message avec un champ remplacé.
func with(m map[string]any, k string, v any) map[string]any {
	c := maps.Clone(m)
	c[k] = v
	return c
}

// forceFit réduit le fil sans appel modèle jusqu'au budget en caractères (CTX-09,
// `loom/agent/compaction.py:178-264`).
func forceFit(convo []map[string]any, system string, budget int) []map[string]any {
	longest := func(skip int) (int, int) {
		idx, n := -1, 0
		for i, m := range convo {
			if l := llm.ContentChars(m["content"]); i != skip && l > n {
				idx, n = i, l
			}
		}
		return idx, n
	}
	for guard := 0; totalChars(system, convo) > budget && guard < 5000; guard++ {
		// La tâche courante : dernier message user qui n'est pas une voix du harnais
		// (`[LOOM]` exclu aussi, voir « À ne pas reproduire » de 01-boucle-agent.md).
		task := -1
		for i, m := range convo {
			if s, isStr := m["content"].(string); m["role"] == "user" &&
				!(isStr && (strings.HasPrefix(s, "[harnais") || strings.HasPrefix(s, "[LOOM]"))) {
				task = i
			}
		}
		idx, n := longest(task)
		if n <= clipFloor {
			idx, n = longest(-1)
		}
		argsIdx, argsLen := -1, 0
		for i, m := range convo[:max(0, len(convo)-2)] {
			if l := llm.ToolArgsChars(m); l > argsLen {
				argsIdx, argsLen = i, l
			}
		}
		if argsIdx >= 0 && argsLen > clipFloor && argsLen >= n {
			if shrunk := shrinkToolArgs(convo[argsIdx]); llm.ToolArgsChars(shrunk) < argsLen {
				convo[argsIdx] = shrunk
				continue
			}
		}
		switch {
		case idx >= 0 && n > clipFloor:
			convo[idx] = with(convo[idx], "content", clip(convo[idx]["content"]))
		case len(convo) > 2:
			victim := 0
			if task == 0 {
				victim = 1
			}
			convo = dropOrphanTools(slices.Delete(slices.Clone(convo), victim, victim+1))
		default:
			return convo
		}
	}
	return convo
}

// clip garde tête et queue d'un contenu : la conclusion ou l'erreur est souvent à la fin.
func clip(content any) any {
	switch c := content.(type) {
	case string:
		r := []rune(c)
		keep := max(120, len(r)/2)
		head := keep * 2 / 3
		return string(r[:head]) + " …[milieu tronqué pour tenir dans le contexte]… " + string(r[len(r)-(keep-head):])
	case []any:
		parts := make([]any, len(c))
		for i, p := range c {
			parts[i] = p
			pm, _ := p.(map[string]any)
			if s, ok := pm["text"].(string); ok && utf8.RuneCountInString(s) > 120 {
				parts[i] = with(pm, "text", trunc(s, max(120, utf8.RuneCountInString(s)/2))+" …[tronqué]")
			}
		}
		return parts
	}
	return "…[tronqué]"
}

// shrinkToolArgs remplace les longues valeurs d'arguments par un marqueur, JSON valide.
// ponytail: clés réémises triées (Loom garde l'ordre reçu).
func shrinkToolArgs(m map[string]any) map[string]any {
	calls, _ := m["tool_calls"].([]any)
	out := make([]any, len(calls))
	for i, c := range calls {
		out[i] = c
		cm, _ := c.(map[string]any)
		fn, _ := cm["function"].(map[string]any)
		raw, _ := fn["arguments"].(string)
		if utf8.RuneCountInString(raw) <= clipFloor {
			continue
		}
		var args map[string]any
		if json.Unmarshal([]byte(raw), &args) == nil && args != nil {
			for k, v := range args {
				if n := utf8.RuneCountInString(pyJSON(v)); n > clipFloor {
					args[k] = fmt.Sprintf("…[%d car. retirés pour tenir dans le contexte]", n)
				}
			}
		} else {
			args = map[string]any{"_omis": fmt.Sprintf("%d car. retirés pour tenir dans le contexte", utf8.RuneCountInString(raw))}
		}
		out[i] = with(cm, "function", with(fn, "arguments", pyJSON(args)))
	}
	return with(m, "tool_calls", out)
}

// dropOrphanTools retire tout message tool dont l'appel a disparu : il ferait échouer le
// template (400 llama.cpp).
func dropOrphanTools(convo []map[string]any) []map[string]any {
	out := convo[:0]
	for _, m := range convo {
		if m["role"] == "tool" {
			j := len(out) - 1
			for j >= 0 && out[j]["role"] == "tool" {
				j--
			}
			if j < 0 {
				continue
			}
			if calls, _ := out[j]["tool_calls"].([]any); out[j]["role"] != "assistant" || len(calls) == 0 {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// summarize est la primitive unique de résumé (CTX-07, `loom/agent/client.py:184-229`) :
// "" si rien à résumer ou en cas d'échec, sans jamais lever.
func (t *turn) summarize(old []map[string]any) string {
	body := flattenForSummary(old, 30000)
	if strings.TrimSpace(body) == "" || t.a.egress() != nil {
		return ""
	}
	// ponytail: pas d'id_slot annexe (CTX-20) tant que les slots ne sont pas portés.
	out, err := t.a.Client.Complete(calltrace.WithPurpose(t.ctx, "summary"), llm.Request{Model: t.a.Model, MaxTokens: 700, Messages: []map[string]any{
		{"role": "system", "content": summarySystem}, {"role": "user", "content": body}}}, 0.2)
	if err != nil {
		return ""
	}
	if i := strings.LastIndex(out, "</think>"); i >= 0 {
		out = out[i+len("</think>"):]
	}
	return strings.TrimSpace(out)
}

func flattenContent(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		var out []string
		for _, p := range v {
			pm, isMap := p.(map[string]any)
			s := fmt.Sprint(p)
			if isMap {
				if s = str(pm["text"]); s == "" {
					s = str(pm["content"])
				}
			}
			if s != "" {
				out = append(out, s)
			}
		}
		return strings.Join(out, "\n")
	case nil:
		return ""
	}
	return fmt.Sprint(c)
}

// flattenForSummary garde le 1er message (le but) puis les plus récents jusqu'au budget.
func flattenForSummary(old []map[string]any, budget int) string {
	if len(old) == 0 {
		return ""
	}
	seg := func(m map[string]any) string {
		role := str(m["role"])
		if role == "" {
			role = "?"
		}
		return "[" + role + "] " + flattenContent(m["content"])
	}
	head := seg(old[0])
	used := utf8.RuneCountInString(head)
	var tail []string
	for i := len(old) - 1; i >= 1; i-- {
		s := seg(old[i])
		if used+utf8.RuneCountInString(s)+40 > budget {
			tail = append(tail, "[...older turns elided...]")
			break
		}
		tail = append(tail, s)
		used += utf8.RuneCountInString(s) + 2
	}
	slices.Reverse(tail)
	return head + "\n\n" + strings.Join(tail, "\n\n")
}

// summarizeOldTurns résume tout sauf les keep derniers messages (CTX-06 étage 3) ; la
// coupe embarque les messages tool qui suivent. Rend le nombre de messages remplacés.
func (t *turn) summarizeOldTurns(keep int) int {
	cut := len(t.convo) - keep
	if cut < 2 {
		return 0
	}
	for cut < len(t.convo) && t.convo[cut]["role"] == "tool" {
		cut++
	}
	s := t.summarize(t.convo[:cut])
	if s == "" {
		return 0
	}
	t.convo = append([]map[string]any{{"role": "user", "content": summaryMarker + "\n" + s}}, t.convo[cut:]...)
	return cut
}

// tokens4 : estimateur pré-tour, 4 caractères par token, image 1000, arguments ignorés
// (CTX-08, `loom/agent/context.py:21-37`).
func tokens4(system string, convo []map[string]any) int {
	n := utf8.RuneCountInString(system) / 4
	for _, m := range convo {
		switch c := m["content"].(type) {
		case string:
			n += utf8.RuneCountInString(c) / 4
		case []any:
			for _, p := range c {
				pm, _ := p.(map[string]any)
				switch pm["type"] {
				case "text":
					n += utf8.RuneCountInString(str(pm["text"])) / 4
				case "image_url":
					n += 1000
				}
			}
		}
	}
	return n
}

// preTurnSummary résume, en local, un historique trop long avant l'appel (CTX-08).
// Mesure le prompt réellement envoyé (Loom mesure le prompt de base, voir « À ne pas
// reproduire »).
func (t *turn) preTurnSummary() {
	thr, keep := t.a.threshold(), t.lim.KeepRecentMessages
	if t.a.Remote || thr == 0 || len(t.convo) <= keep || tokens4(t.a.System, t.convo) <= thr {
		return
	}
	t.emit(Event{"status", map[string]any{"label": "compaction du contexte…"}})
	cut := len(t.convo) - keep
	for cut < len(t.convo) && t.convo[cut]["role"] == "tool" {
		cut++ // un résultat d'outil ne reste jamais sans son appel (400 du gabarit)
	}
	if s := t.summarize(t.convo[:cut]); s != "" {
		t.convo = append([]map[string]any{{"role": "user", "content": "[Conversation summary so far: " + s + "]"}},
			t.convo[cut:]...)
		t.emit(Event{"tool_result", map[string]any{"name": "(compaction)", "ok": true, "preview": "Contexte résumé pour libérer de la place. Je reprends."}})
		t.contextEstimate()
	}
	t.emit(Event{"status", map[string]any{"label": ""}})
}

var overflowRe = regexp.MustCompile(`request \((\d+) tokens\) exceeds the available context size \((\d+) tokens\)`)

// tooSmall dit si la fenêtre annoncée par le serveur ne tient même pas les consignes et
// les outils : compacter ne servirait à rien (CTX-06). La conversation est comptée à un
// token par caractère, large ; avec une image, dont le coût est inconnu, jamais vrai.
func (t *turn) tooSmall(err error) (window, fixed int, ok bool) {
	m := overflowRe.FindStringSubmatch(err.Error())
	if m == nil || slices.ContainsFunc(t.convo, func(c map[string]any) bool { _, parts := c["content"].([]any); return parts }) {
		return 0, 0, false
	}
	need, _ := strconv.Atoi(m[1])
	window, _ = strconv.Atoi(m[2])
	fixed = need - totalChars("", t.convo)
	return window, fixed, fixed >= window
}

// apiError traite une erreur d'appel : échelle de débordement de contexte (CTX-06),
// débordement de sortie (AGT-26), sinon arrêt lisible (AGT-25).
func (t *turn) apiError(err error) (string, bool) {
	kind := classify(err)
	switch kind {
	case "context_overflow":
		if window, fixed, ok := t.tooSmall(err); ok {
			return t.stop(fmt.Sprintf(tooSmallStop, window, fixed), "context_irreducible"), true
		}
		t.contextEstimate()
		if t.overflowRetries < t.lim.MaxOverflowRetries { // étages 1 et 2
			t.overflowRetries++
			keep := 0
			if t.overflowRetries == 1 {
				keep = 1
			}
			var cleared int
			t.convo, cleared = microcompact(t.convo, keep)
			t.synthetic("(compaction)", fmt.Sprintf("Contexte saturé : %d ancien(s) résultat(s) d'outil allégé(s) pour libérer de la place. Je reprends où j'en étais.", cleared))
			t.contextEstimate()
			return "", false
		}
		if !t.a.Remote && t.summaryRetries < t.lim.MaxSummaries { // étage 3
			t.summaryRetries++
			t.emit(Event{"status", map[string]any{"label": "compaction du contexte (résumé)…"}})
			if n := t.summarizeOldTurns(6); n > 0 {
				t.overflowRetries = 0
				t.synthetic("(résumé de session)", fmt.Sprintf("Contexte saturé : %d anciens tours résumés en un bloc dense pour libérer de la place. Je reprends à partir du résumé.", n))
				t.contextEstimate()
				return "", false
			}
		}
		t.forceFits++ // étage 4
		base := t.a.threshold()
		if base == 0 {
			base = t.estimate()
		}
		if base == 0 {
			base = 8000
		}
		budget := max(utf8.RuneCountInString(t.a.System)+1500, int(float64(base)*3*math.Max(0.12, math.Pow(0.7, float64(t.forceFits)))))
		t.convo = forceFit(t.convo, t.a.System, budget)
		t.refocus()
		t.synthetic("(compaction forcée)", fmt.Sprintf("Contexte réduit de force (passe %d) pour tenir dans la fenêtre. Je continue.", t.forceFits))
		t.contextEstimate()
		if t.forceFits < 8 {
			return "", false
		}
		return t.stop(irreducibleStop, "context_irreducible"), true
	case "overflow":
		if t.overflowRetries >= t.lim.MaxOverflowRetries {
			return t.stop("\n[génération interrompue : "+trunc(err.Error(), 160)+". Fichiers déjà écrits conservés.]", "output_overflow"), true
		}
		t.overflowRetries++
		t.nudge("troncature", overflowNudge)
		return "", false
	}
	t.a.StopKind = kind
	return t.stop("\n[génération interrompue : "+t.a.errorReason(kind, err)+"]", "api_error"), true
}

// CompactManual réduit une copie de l'historique sans appel modèle (CTX-11) et rend les
// tokens libérés estimés (caractères // 3) ; 0 = rien à faire.
func CompactManual(history []map[string]any, system string) ([]map[string]any, int) {
	convo := slices.Clone(history)
	before := totalChars(system, convo)
	convo, _ = microcompact(convo, 2)
	convo = forceFit(convo, system, utf8.RuneCountInString(system)+4000)
	return convo, max(0, (before-totalChars(system, convo))/3)
}
