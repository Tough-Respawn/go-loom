package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/calltrace"
	"github.com/Tough-Respawn/go-loom/internal/kv"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/prompt"
	"github.com/Tough-Respawn/go-loom/internal/session"
)

// afterTurn lance la maintenance de fin de tour sans retarder `done` (WEB-12, WEB-16).
// Local : une seule tâche sous le verrou machine, préemptée par un message ; distant :
// titre et réflexion en parallèle, sans verrou. Les tâches héritent du drapeau privé.
func (s *server) afterTurn(l *live, m Model, private bool, msgs []map[string]any, actions []string, answer string,
	doReflect, doTitle bool, titleMsg, provisional string) {
	if m.Local && s.runtimeAttached() { // cache KV : le slot 0 est remis en état à chaque tour (CTX-21)
		s.maintain(l, m, private, msgs, actions, answer, doReflect, doTitle, titleMsg, provisional)
		return
	}
	if !doReflect && !doTitle {
		return
	}
	base := s.traced(session.WithPrivate(context.Background(), private), l.id)
	if m.Local {
		if !doReflect && m.Slots < 2 {
			return // un seul slot : le titre évincerait le cache du fil, le provisoire reste
		}
		s.bg.Add(1)
		go func() {
			defer s.bg.Done()
			ctx, cancel := context.WithCancel(base)
			defer cancel()
			for !s.machine.try("maintenance", cancel) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(250 * time.Millisecond):
				}
			}
			defer s.machine.release()
			if doReflect {
				s.reflect(ctx, m, msgs, actions, answer)
			}
			if doTitle && m.Slots >= 2 && ctx.Err() == nil {
				s.retitle(ctx, l, m, titleMsg, provisional)
			}
		}()
		return
	}
	if doReflect {
		s.bg.Add(1)
		go func() { defer s.bg.Done(); s.reflect(base, m, msgs, actions, answer) }()
	}
	if doTitle {
		s.bg.Add(1)
		go func() { defer s.bg.Done(); s.retitle(base, l, m, titleMsg, provisional) }()
	}
}

// retitle pose le titre inféré si personne n'a changé le provisoire entre-temps.
func (s *server) retitle(ctx context.Context, l *live, m Model, message, provisional string) {
	title := s.inferTitle(s.traced(ctx, l.id), m, message)
	if title == "" || title == provisional {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.s.Title == provisional && s.store.Exists(l.id) {
		l.s.Title = title
		s.save(l)
	}
}

// annex rend l'extra d'un appel annexe : slot 1 si le modèle local en a deux.
func annex(m Model, extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range extra {
		out[k] = v
	}
	if m.Local {
		out["id_slot"] = kv.Annex(m.Slots) // 1 avec deux slots, sinon 0 (CTX-20)
	}
	return out
}

// call fait un appel annexe borné, sans nouvelle tentative, après la garde de sortie.
func (s *server) call(ctx context.Context, m Model, timeout time.Duration, req llm.Request) (llm.Result, error) {
	if !m.Local {
		if err := session.CheckRemote(ctx, m.ID); err != nil {
			return llm.Result{}, err
		}
	}
	if m.Client == nil {
		return llm.Result{}, errors.New("modèle sans client")
	}
	c := &llm.Client{BaseURL: m.Client.BaseURL, APIKey: m.Client.APIKey, ConnectTimeout: timeout, ReadTimeout: timeout}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req.Model = m.Name
	return c.Stream(ctx, req, nil)
}

// inferTitle rend un titre de 3 à 5 mots, ou "" (AGT-35, `loom/agent/client.py:924`).
func (s *server) inferTitle(ctx context.Context, m Model, message string) string {
	user := "Donne un titre TRÈS court (3 à 5 mots) résumant cette demande, en français, " +
		"sans guillemets ni ponctuation finale. Réponds UNIQUEMENT par le titre.\n\n" +
		"Demande : " + truncRunes(message, 500)
	msgs := []map[string]any{
		{"role": "system", "content": "Tu génères des titres de conversation courts et clairs."},
		{"role": "user", "content": user},
	}
	timeout := 20 * time.Second
	attempts := []map[string]any{
		{"thinking": map[string]any{"type": "disabled"}},
		{"chat_template_kwargs": map[string]any{"enable_thinking": false}},
		{"reasoning": map[string]any{"enabled": false}},
		{},
	}
	if m.Local {
		timeout = 60 * time.Second // interruptible : un message coupe la maintenance
		attempts = attempts[1:2:2]
		attempts = append(attempts, map[string]any{})
	}
	s.mu.Lock()
	thinks := s.thinks[m.ID]
	s.mu.Unlock()
	if thinks {
		attempts = nil
	}
	ctx = calltrace.WithDefault(ctx, "title")
	once := func(extra map[string]any, maxTokens int) (string, bool, error) {
		res, err := s.call(ctx, m, timeout, llm.Request{Messages: msgs, MaxTokens: maxTokens, Extra: annex(m, extra)})
		if err != nil {
			return "", false, err
		}
		return cleanTitle(res.Text), res.Reasoning != "", nil
	}
	for _, extra := range attempts {
		title, reasoned, err := once(extra, 96)
		var status *llm.StatusError
		switch {
		case err != nil && ctx.Err() != nil:
			return ""
		case err != nil && strings.Contains(err.Error(), "always engages in thinking"):
			thinks = true
		case err != nil && !errors.As(err, &status):
			return "" // panne de transport : les autres variantes n'y feront rien
		case err != nil:
			continue // paramètre refusé par ce fournisseur
		case title != "":
			return title
		case reasoned:
			thinks = true // il a raisonné malgré la consigne : les autres variantes aussi
		default:
			continue
		}
		break
	}
	if !thinks {
		return ""
	}
	s.mu.Lock()
	s.thinks[m.ID] = true // retenu jusqu'au redémarrage
	s.mu.Unlock()
	title, _, _ := once(nil, 1024)
	return title
}

// cleanTitle : bords et guillemets retirés, première ligne, 60 caractères.
func cleanTitle(txt string) string {
	txt = strings.TrimSpace(strings.Trim(strings.Trim(strings.TrimSpace(txt), `"`), "'"))
	if txt == "" {
		return ""
	}
	line, _, _ := strings.Cut(strings.ReplaceAll(txt, "\r\n", "\n"), "\n")
	return strings.TrimSpace(truncRunes(line, 60))
}

var (
	skillName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}$`)
	jsonSpan  = regexp.MustCompile(`(?s)\{.*\}`)
)

// reflection est le résultat validé d'une réflexion (MEM-04).
type reflection struct {
	newSkills, improved          []map[string]string
	episodes, memory, user, soul []string
}

func (r reflection) empty() bool {
	return len(r.newSkills)+len(r.improved)+len(r.episodes)+len(r.memory)+len(r.user)+len(r.soul) == 0
}

// validateReflection filtre le JSON de réflexion ; le hors-schéma est ignoré en silence
// (MEM-04, `loom/agent/reflect.py:42`).
func validateReflection(obj map[string]any) reflection {
	var res reflection
	str := func(v any) string {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
		if v == nil {
			return ""
		}
		return strings.TrimSpace(fmt.Sprint(v))
	}
	list := func(k string) []any { l, _ := obj[k].([]any); return l }
	for _, it := range list("new_skills") {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name, body, desc := strings.ToLower(str(m["name"])), str(m["body"]), str(m["description"])
		if skillName.MatchString(name) && runeLen(body) >= 80 && runeLen(desc) >= 12 {
			res.newSkills = append(res.newSkills, map[string]string{"name": name, "description": desc, "body": body})
		}
	}
	for _, it := range list("improved_skills") {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name, body := str(m["name"]), str(m["body"])
		base, found := strings.CutPrefix(name, "learned:")
		if found && skillName.MatchString(base) && runeLen(body) >= 80 {
			res.improved = append(res.improved, map[string]string{"name": name, "body": body})
		}
	}
	text := func(v any) string {
		if m, ok := v.(map[string]any); ok {
			return str(m["text"])
		}
		return str(v)
	}
	for _, it := range list("episodes") {
		if t := text(it); t != "" {
			res.episodes = append(res.episodes, t)
		}
	}
	for k, dst := range map[string]*[]string{"memory_updates": &res.memory, "user_updates": &res.user, "soul_updates": &res.soul} {
		seen := map[string]bool{}
		for _, it := range list(k) {
			if t := text(it); t != "" && !seen[t] {
				seen[t] = true
				*dst = append(*dst, t)
			}
		}
	}
	return res
}

func runeLen(s string) int { return len([]rune(s)) }

// reflect décide après un tour ce qui mérite d'être retenu, puis l'écrit ; toute erreur
// est ignorée, la réponse est déjà rendue (MEM-03).
func (s *server) reflect(ctx context.Context, m Model, msgs []map[string]any, actions []string, answer string) {
	last := ""
	for i := len(msgs) - 1; i >= 0; i-- {
		if c, ok := msgs[i]["content"].(string); ok && msgs[i]["role"] == "user" && !fromHarness(msgs[i]) {
			last = c
			break
		}
	}
	acts := "(aucune action)"
	if len(actions) > 0 {
		acts = "- " + strings.Join(actions, "\n- ")
	}
	user := "DEMANDE :\n" + truncRunes(last, 1000) + "\n\nACTIONS DU TOUR :\n" + acts +
		"\n\nRÉPONSE FINALE :\n" + truncRunes(answer, 1500)
	extra := map[string]any{}
	if m.Local {
		extra["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}
	res, err := s.call(calltrace.WithDefault(ctx, "reflect"), m, 600*time.Second, llm.Request{MaxTokens: 800, Extra: annex(m, extra),
		Messages: []map[string]any{{"role": "system", "content": s.o.ReflectPrompt}, {"role": "user", "content": user}}})
	if err != nil {
		s.logf("[reflect] erreur ignorée : %v", err)
		return
	}
	var obj map[string]any
	r := reflection{}
	if span := jsonSpan.FindString(res.Text); span != "" && json.Unmarshal([]byte(span), &obj) == nil {
		r = validateReflection(obj)
	}
	if r.empty() {
		s.logf("[reflect] rien retenu (tour peu généralisable)")
		return
	}
	for _, sk := range r.newSkills {
		s.writeSkill(sk["name"], sk["description"], sk["body"], false)
	}
	for _, sk := range r.improved {
		s.writeSkill(sk["name"], "", sk["body"], true)
	}
	for _, e := range r.episodes {
		if s.o.Remember != nil {
			if err := s.o.Remember(e, "reflect"); err != nil {
				s.logf("[reflect] épisode non écrit : %v", err)
			}
		}
	}
	for path, lines := range map[string][]string{s.o.IdentityMemory: r.memory, s.o.IdentityUser: r.user, s.o.IdentitySoul: r.soul} {
		for _, line := range lines {
			if path == "" {
				continue
			}
			if err := prompt.AppendLine(path, line); err != nil {
				s.logf("[reflect] identité non écrite : %v", err)
			}
		}
	}
	s.logf("[reflect] retenu : %d skill(s), %d amélioré(s), %d épisode(s), %d note(s) identité",
		len(r.newSkills), len(r.improved), len(r.episodes), len(r.memory)+len(r.user)+len(r.soul))
}

// writeSkill écrit `<learned>/<nom>/SKILL.md`, chemin résolu confiné au dossier (MEM-04).
func (s *server) writeSkill(name, description, body string, improve bool) {
	base := strings.TrimPrefix(name, "learned:")
	if !skillName.MatchString(base) || s.o.LearnedSkillsDir == "" {
		return
	}
	root, err := filepath.Abs(s.o.LearnedSkillsDir)
	if err != nil {
		return
	}
	dir := filepath.Join(root, base)
	if rel, err := filepath.Rel(root, dir); err != nil || rel != base {
		return
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00")
	uses, created := 0, now
	if old, err := os.ReadFile(filepath.Join(dir, "SKILL.md")); err == nil {
		meta := frontMatter(string(old))
		u, _ := strconv.Atoi(meta["uses"])
		uses = u
		if improve {
			uses++
		}
		if meta["created_at"] != "" {
			created = meta["created_at"]
		}
		if description == "" {
			description = meta["description"]
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.logf("[reflect] skill non écrit : %v", err)
		return
	}
	front := "---\nname: " + base + "\ndescription: " + description + "\nlearned: true\ncreated_at: " + created +
		"\nupdated_at: " + now + "\nuses: " + strconv.Itoa(uses) + "\n---\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(front+strings.TrimSpace(body)+"\n"), 0o644); err != nil {
		s.logf("[reflect] skill non écrit : %v", err)
	}
}

// frontMatter lit les lignes `clé: valeur` d'un en-tête `---`.
// ponytail: lecture minimale (pas de YAML complet) ; le lecteur de skills complet
// (09-extensions-delegation.md) la remplacera.
func frontMatter(md string) map[string]string {
	out := map[string]string{}
	md = strings.ReplaceAll(md, "\r\n", "\n")
	rest, ok := strings.CutPrefix(md, "---\n")
	if !ok {
		return out
	}
	head, _, _ := strings.Cut(rest, "\n---")
	for _, line := range strings.Split(head, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}
