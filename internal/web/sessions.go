package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/prompt"
	"github.com/Tough-Respawn/go-loom/internal/session"
)

func (s *server) routes() {
	m := s.mux
	m.HandleFunc("GET /{$}", s.index)
	m.HandleFunc("GET /static/{path...}", func(w http.ResponseWriter, r *http.Request) { serveStatic(w, r, r.PathValue("path")) })
	m.HandleFunc("POST /chat", s.chat)
	m.HandleFunc("POST /handoff", s.chat)
	m.HandleFunc("POST /note", s.note)
	m.HandleFunc("POST /cancel", s.cancel)
	m.HandleFunc("POST /tool_decision", s.toolDecision)
	m.HandleFunc("GET /sessions", s.sessions)
	m.HandleFunc("GET /session_state", s.sessionState)
	m.HandleFunc("GET /session/{sid}/timeline", s.timeline)
	m.HandleFunc("GET /session/{sid}/journal", s.journal)
	m.HandleFunc("GET /session/{sid}/export", s.export)
	m.HandleFunc("GET /session/{sid}/scratch/{name...}", s.scratchFile)
	m.HandleFunc("POST /session/new", s.sessionNew)
	m.HandleFunc("POST /session/activate", s.activate)
	m.HandleFunc("POST /session/workspace", s.setWorkspace)
	m.HandleFunc("POST /pick-folder", s.pickFolder)
	m.HandleFunc("POST /session/delete", s.deleteSession)
	m.HandleFunc("POST /session/import", s.importSession)
	m.HandleFunc("POST /reset", s.reset)
	m.HandleFunc("POST /fork", s.chat)
	m.HandleFunc("POST /compact", s.compact)
	m.HandleFunc("POST /tools", s.setTools)
	m.HandleFunc("POST /thinking", s.thinking)
	m.HandleFunc("POST /local_only", s.localOnly)
	m.HandleFunc("POST /model", s.setModel)
	m.HandleFunc("POST /skills", s.setSkills)
	m.HandleFunc("GET /commands", s.commands)
	s.mediaRoutes(m)
	s.adminRoutes()
}

// target rend la session d'un `session_id` explicite, sinon la session focus (créée au
// besoin) ; nil si l'id explicite est inconnu.
func (s *server) target(r *http.Request) *live {
	if id := strings.TrimSpace(r.PostFormValue("session_id")); id != "" {
		return s.get(id)
	}
	return s.focused(true)
}

func (s *server) rows() []map[string]any {
	out := []map[string]any{}
	for _, m := range s.store.List() {
		out = append(out, map[string]any{"id": m.ID, "title": m.Title, "workspace": m.Workspace, "model": m.Model,
			"kind": s.kind(m.Model), "updated_at": m.UpdatedAt})
	}
	return out
}

// index sert la page avec l'état initial de la session focus (WEB-30).
func (s *server) index(w http.ResponseWriter, r *http.Request) {
	page, _ := staticFS.ReadFile("static/index.html")
	conv := session.NewConversation()
	init := map[string]any{"active_session": "", "title": "", "workspace": s.o.Workspace}
	if l := s.focused(false); l != nil {
		l.mu.Lock()
		conv = l.s.Conv
		conv.Messages, conv.ActiveTools = slices.Clone(conv.Messages), slices.Clone(conv.ActiveTools)
		conv.DisabledSkills, conv.SkillOverrides = slices.Clone(conv.DisabledSkills), maps.Clone(conv.SkillOverrides)
		init = map[string]any{"active_session": l.id, "title": l.s.Title, "workspace": l.s.Workspace}
		l.mu.Unlock()
	} else {
		conv.Model, conv.ActiveTools = s.defaultModel(), append([]string{}, s.o.Enabled...) // comme une session neuve
	}
	init["messages"], init["thinking"], init["local_only"] = conv.Messages, conv.Thinking, conv.LocalOnly
	init["usage_totals"], init["model"] = s.totals(&conv), conv.Model
	init["sessions"], init["sessions_root"] = s.rows(), s.o.SessionsDir
	init["tools"], init["active_tools"] = s.availableTools(), conv.ActiveTools
	init["skills"] = s.skillRows(conv.DisabledSkills, conv.SkillOverrides)
	b, _ := json.Marshal(init) // échappe < en < : le bloc ne peut pas fermer sa balise
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write([]byte(strings.Replace(string(page), "{{INIT}}", string(b), 1)))
}

func (s *server) sessions(w http.ResponseWriter, r *http.Request) {
	active := ""
	if l := s.focused(false); l != nil {
		active = l.id
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": s.rows(), "active": active})
}

func (s *server) sessionState(w http.ResponseWriter, r *http.Request) {
	l := s.get(strings.TrimSpace(r.URL.Query().Get("id")))
	if l == nil {
		plain(w, http.StatusNotFound, "session inconnue")
		return
	}
	l.mu.Lock()
	c := &l.s.Conv
	st := map[string]any{"id": l.id, "title": l.s.Title, "workspace": l.s.Workspace, "messages": slices.Clone(c.Messages),
		"thinking": c.Thinking, "local_only": c.LocalOnly, "model": c.Model, "active_tools": slices.Clone(c.ActiveTools),
		"disabled_skills": slices.Clone(c.DisabledSkills), "usage_totals": s.totals(c)}
	l.mu.Unlock()
	st["has_timeline"] = s.store.HasTimeline(l.id)
	writeJSON(w, http.StatusOK, st)
}

// timeline rend le journal d'affichage à rejouer (WEB-32).
func (s *server) timeline(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	out := []map[string]any{}
	pending := map[string]map[string]any{}
	var order []string
	for _, e := range s.store.Timeline(sid) {
		key := ""
		if e.Event == "tool_call" || e.Event == "tool_result" {
			key = fmt.Sprint(firstSet(e.Data["id"], e.Data["name"]))
		}
		switch {
		case e.Event == "tool_call" && key != "":
			if _, ok := pending[key]; !ok {
				order = append(order, key)
			}
			pending[key] = e.Data
		case e.Event == "tool_result" && key != "":
			delete(pending, key)
		}
		if n := len(out); (e.Event == "text" || e.Event == "reasoning") && n > 0 && out[n-1]["event"] == e.Event {
			d := out[n-1]["data"].(map[string]any)
			a, _ := d["text"].(string)
			b, _ := e.Data["text"].(string)
			d["text"] = a + b
			continue
		}
		data := map[string]any{}
		for k, v := range e.Data {
			data[k] = v
		}
		out = append(out, map[string]any{"event": e.Event, "data": data})
	}
	s.mu.Lock()
	l := s.live[sid]
	s.mu.Unlock()
	streaming := false
	if l != nil {
		l.mu.Lock()
		streaming = l.active
		l.mu.Unlock()
	}
	if !streaming { // pendant un vrai flux, le résultat peut encore arriver
		const msg = "interrompu : Loom a été arrêté ou redémarré avant que l'outil ne rende son résultat"
		for _, key := range order {
			call, ok := pending[key]
			if !ok {
				continue
			}
			out = append(out, map[string]any{"event": "tool_result", "data": map[string]any{
				"id": firstSet(call["id"], key), "name": firstSet(call["name"], "outil"), "ok": false, "preview": msg, "out_full": msg}})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": out})
}

// firstSet rend la première valeur non vide, comme `a or b` en Python.
func firstSet(vs ...any) any {
	for _, v := range vs {
		if v != nil && v != "" {
			return v
		}
	}
	return vs[len(vs)-1]
}

func (s *server) journal(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	if s.store.Load(sid) == nil {
		jsonError(w, http.StatusNotFound, "session inconnue")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="journal-`+sid+`.md"`)
	io.WriteString(w, session.Transcript(s.store.Timeline(sid)))
}

func (s *server) export(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	data, err := s.store.Export(sid)
	if err != nil {
		jsonError(w, http.StatusNotFound, "session inconnue")
		return
	}
	title := "session"
	if sess := s.store.Load(sid); sess != nil {
		title = sess.Title
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="loom-session-`+session.Slug(title)+"-"+sid+`.zip"`)
	w.Write(data)
}

// importSession recrée une session depuis un export, sous un id neuf (WEB-37).
func (s *server) importSession(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, session.MaxImport+(1<<20))
	f, _, err := r.FormFile("file")
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			jsonError(w, http.StatusRequestEntityTooLarge, "archive trop grosse — import refusé")
			return
		}
		jsonError(w, http.StatusBadRequest, "fichier manquant (champ multipart « file »)")
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, session.MaxImport+1))
	if err != nil || len(data) > session.MaxImport {
		jsonError(w, http.StatusRequestEntityTooLarge, "archive trop grosse — import refusé")
		return
	}
	sess, err := s.store.Import(data, s.known, s.defaultModel())
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	l := s.get(sess.ID)
	s.setFocus(l.id)
	s.primeAsync(l, 0) // amorçage en fond si le serveur local tourne (WEB-53)
	writeJSON(w, http.StatusOK, s.row(l))
}

// sessionNew crée une session vide et la rend focus ; les sessions vierges inutilisées
// sont supprimées au passage (WEB-29).
func (s *server) sessionNew(w http.ResponseWriter, r *http.Request) {
	ws := strings.TrimSpace(r.PostFormValue("workspace"))
	if ws == "" {
		ws = s.o.Workspace
	}
	for _, meta := range s.store.List() {
		if meta.Title != "Nouvelle session" {
			continue
		}
		l := s.get(meta.ID)
		if l == nil || !l.tryLock() {
			continue
		}
		l.mu.Lock()
		blank := len(l.s.Conv.Messages) == 0
		l.mu.Unlock()
		if blank && !s.store.HasTimeline(meta.ID) {
			s.drop(meta.ID)
		}
		l.unlock()
	}
	def := s.defaultModel()
	wanted := strings.TrimSpace(r.PostFormValue("model"))
	l, err := s.create(ws, strings.TrimSpace(r.PostFormValue("title")), wanted)
	if err != nil {
		s.logf("session: création impossible : %v", err)
		plain(w, http.StatusInternalServerError, "erreur interne")
		return
	}
	if wanted != "" && wanted != def && s.known(wanted) {
		s.store.SetLastModel(wanted)
	}
	s.primeAsync(l, 0) // amorçage en fond si le serveur local tourne (WEB-53)
	writeJSON(w, http.StatusOK, s.row(l))
}

// drop supprime une session au repos : moniteurs, dossier, mémoire.
func (s *server) drop(id string) {
	if s.o.StopMonitors != nil {
		s.o.StopMonitors(id)
	}
	s.store.Delete(id)
	s.forget(id)
}

func (s *server) activate(w http.ResponseWriter, r *http.Request) {
	l := s.get(strings.TrimSpace(r.PostFormValue("id")))
	if l == nil {
		plain(w, http.StatusNotFound, "session inconnue")
		return
	}
	s.store.SetActive(l.id)
	s.setFocus(l.id)
	s.primeAsync(l, 0) // amorçage en fond si le serveur local tourne (WEB-53)
	l.mu.Lock()
	defer l.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"id": l.id, "title": l.s.Title, "workspace": l.s.Workspace, "model": l.s.Conv.Model})
}

func (s *server) setWorkspace(w http.ResponseWriter, r *http.Request) {
	ws := strings.TrimSpace(r.PostFormValue("workspace"))
	if ws == "" {
		plain(w, http.StatusBadRequest, "workspace manquant")
		return
	}
	l := s.target(r)
	if l == nil {
		plain(w, http.StatusNotFound, "session introuvable")
		return
	}
	s.update(l, func(ss *session.Session) { ss.Workspace = ws })
	writeJSON(w, http.StatusOK, map[string]any{"workspace": ws})
}

func (s *server) deleteSession(w http.ResponseWriter, r *http.Request) {
	l := s.get(strings.TrimSpace(r.PostFormValue("id")))
	if l == nil {
		plain(w, http.StatusNotFound, "session introuvable")
		return
	}
	if !l.tryLock() {
		plain(w, http.StatusConflict, "occupé : cette session génère — Stop d'abord")
		return
	}
	s.mu.Lock()
	wasFocus := s.focus == l.id
	s.mu.Unlock()
	s.drop(l.id)
	l.unlock()
	if wasFocus || s.store.Active() == "" {
		s.focused(true) // la session focus supprimée en désigne une autre (WEB-31)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// reset vide la conversation de la session focus (WEB-33, MEM-09).
func (s *server) reset(w http.ResponseWriter, r *http.Request) {
	l := s.focused(true)
	if l == nil {
		plain(w, http.StatusInternalServerError, "erreur interne")
		return
	}
	if s.o.StopMonitors != nil {
		s.o.StopMonitors(l.id)
	}
	s.update(l, func(ss *session.Session) { ss.Conv.Reset() })
	s.store.ClearTimeline(l.id)
	s.index(w, r)
}

// rewind tronque l'historique juste après le message affiché text, qu'un tour va rejouer
// (WEB-33) : au rang user_index s'il y est, sinon le dernier égal. Rend le nombre de
// messages utilisateur retirés après lui, -1 s'il n'est plus dans l'historique. l.mu tenu.
func (l *live) rewind(r *http.Request, text string) int {
	idx, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("user_index")))
	if err != nil {
		idx = -1 // entier invalide : recherche par contenu, jamais un 500
	}
	msgs := l.s.Conv.Messages
	var users []int
	for i, m := range msgs {
		// Ni un recadrage ni une marque d'interruption n'est un message affiché.
		if m["role"] == "user" && !fromHarness(m) && m["content"] != stopMarker && m["content"] != goneMarker {
			users = append(users, i)
		}
	}
	found := -1
	if idx >= 0 && idx < len(users) && showsAs(msgs[users[idx]], text) {
		found = idx
	}
	for i := len(users) - 1; found < 0 && i >= 0; i-- {
		if showsAs(msgs[users[i]], text) {
			found = i
		}
	}
	if found < 0 {
		return -1
	}
	l.s.Conv.Messages = slices.Clone(msgs[:users[found]+1])
	return len(users) - 1 - found
}

// showsAs dit si la bulle du message m porte text : le message rangé a pu recevoir un
// en-tête (dossier, images, transfert, note de mi-tour) ou développer une commande.
func showsAs(m map[string]any, text string) bool {
	s := strings.TrimSpace(prompt.StripWorkspaceNote(prompt.TextOf(m["content"])))
	if s == text || strings.HasPrefix(s, "[") && (strings.HasSuffix(s, "\n"+text) || strings.HasSuffix(s, "] "+text)) {
		return true
	}
	if arg, ok := strings.CutPrefix(text, "/goal "); ok {
		return strings.HasPrefix(s, goalPrefix+strings.TrimSpace(arg)+"\n")
	}
	return (text == "/init" || strings.HasPrefix(text, "/init ")) && strings.HasPrefix(s, initPrefix)
}

// renote remplace la note de dossier du dernier message ; note vide : rien à changer.
func renote(msgs []map[string]any, note string) {
	if note == "" {
		return
	}
	m := maps.Clone(msgs[len(msgs)-1])
	switch c := m["content"].(type) {
	case string:
		m["content"] = note + prompt.StripWorkspaceNote(c)
	case []any:
		m["content"] = append([]any{map[string]any{"type": "text", "text": note}}, c...)
	}
	msgs[len(msgs)-1] = m
}

// compact réduit l'historique sans appel modèle (WEB-33, CTX-11). Le budget se mesure
// sur le prompt figé réellement envoyé, pas sur le prompt de base.
func (s *server) compact(w http.ResponseWriter, r *http.Request) {
	l := s.target(r)
	if l == nil {
		plain(w, http.StatusNotFound, "session introuvable")
		return
	}
	if !l.tryLock() {
		plain(w, http.StatusTooManyRequests, "occupé : cette session génère déjà")
		return
	}
	defer l.unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	c := &l.s.Conv
	system := c.SystemPrompt
	if c.FrozenPrompt != nil && c.FrozenPrompt.Text != "" {
		system = c.FrozenPrompt.Text
	}
	freed := 0
	if s.o.Compact != nil {
		var msgs []map[string]any
		msgs, freed = s.o.Compact(slices.Clone(c.Messages), system, utf8.RuneCountInString(system)+4000)
		if freed > 0 {
			c.Messages = msgs
			c.ContextTokens = max(0, c.ContextTokens-freed)
			s.save(l)
		}
	}
	out := s.totals(c)
	out["collapsed"] = freed
	writeJSON(w, http.StatusOK, out)
}

func (s *server) setTools(w http.ResponseWriter, r *http.Request) {
	r.ParseMultipartForm(1 << 20) // la page envoie du multipart (FormData), que ParseForm seul ignore
	l := s.focused(true)
	names := append([]string{}, r.PostForm["tool"]...)
	s.update(l, func(ss *session.Session) { ss.Conv.ActiveTools = names })
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, s.toolsFragment(names))
}

// availableTools : outils proposés au panneau Outils ([tools] enabled à défaut).
func (s *server) availableTools() []string {
	if len(s.o.Available) == 0 {
		return append([]string{}, s.o.Enabled...)
	}
	return s.o.Available
}

func (s *server) toolsFragment(active []string) string {
	avail := s.availableTools()
	var b strings.Builder
	b.WriteString(`<div id="tools-panel">`)
	for _, n := range avail {
		checked := ""
		if slices.Contains(active, n) {
			checked = " checked"
		}
		fmt.Fprintf(&b, `<label class="skill"><input type="checkbox" name="tool" value="%s"%s> %s</label>`,
			html.EscapeString(n), checked, html.EscapeString(n))
	}
	if len(avail) == 0 {
		b.WriteString(`<span class="muted">Aucun outil disponible.</span>`)
	}
	b.WriteString(`</div>`)
	return b.String()
}

func (s *server) thinking(w http.ResponseWriter, r *http.Request) {
	on := r.PostFormValue("thinking") == "1"
	s.update(s.focused(true), func(ss *session.Session) { ss.Conv.Thinking = on })
	plain(w, http.StatusOK, map[bool]string{true: "1", false: "0"}[on])
}

func (s *server) remote(id string) bool { return s.known(id) && s.kind(id) == "remote" }

// localOnly marque la session focus privée (WEB-39, SEC-19).
func (s *server) localOnly(w http.ResponseWriter, r *http.Request) {
	want := r.PostFormValue("local_only") == "1"
	l := s.focused(true)
	l.mu.Lock()
	defer l.mu.Unlock()
	c := &l.s.Conv
	if want && s.remote(c.Model) {
		plain(w, http.StatusConflict, "Session privée impossible : le modèle « "+c.Model+" » est distant. Choisis d'abord un modèle local.")
		return
	}
	if !want && c.LocalOnly && len(c.Messages) > 0 {
		plain(w, http.StatusConflict, "Une session privée le reste : son historique ne doit jamais partir vers une API distante. "+
			"Ouvre une nouvelle session pour un modèle distant.")
		return
	}
	c.LocalOnly = want
	s.save(l)
	plain(w, http.StatusOK, map[bool]string{true: "1", false: "0"}[want])
}

// setModel change le modèle de la session focus et le mémorise comme défaut (WEB-34).
func (s *server) setModel(w http.ResponseWriter, r *http.Request) {
	id := r.PostFormValue("model")
	l := s.focused(true)
	l.mu.Lock()
	c := &l.s.Conv
	if c.LocalOnly && s.remote(id) {
		current := c.Model
		l.mu.Unlock()
		toast, _ := json.Marshal(map[string]string{"loomToast": "Session privée : « " + id + " » est distant, il ne " +
			"peut pas servir cette session. Ouvre une nouvelle session pour l'utiliser."})
		w.Header().Set("HX-Trigger", asciiJSON(toast))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, s.modelsFragment(current))
		return
	}
	c.Model = id
	s.save(l)
	l.mu.Unlock()
	s.store.SetLastModel(id)
	wait := s.o.PrimeWait
	if wait == 0 {
		wait = 90 * time.Second
	}
	s.primeAsync(l, wait) // modèle local choisi : démarre le serveur et amorce (WEB-53)
	// ponytail: préchauffage d'un modèle image (WEB-21) hors de cette tranche.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, s.modelsFragment(id))
}

// asciiJSON échappe les non-ASCII en \uXXXX : un en-tête HTTP reste ASCII, comme le
// json.dumps par défaut de Loom.
func asciiJSON(b []byte) string {
	var out strings.Builder
	for _, r := range string(b) {
		switch {
		case r < 128:
			out.WriteRune(r)
		case r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(&out, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}
	return out.String()
}

func (s *server) modelsFragment(current string) string {
	var local, remote []string
	for _, m := range s.catalogue() {
		sel := ""
		if m.ID == current {
			sel = " selected"
		}
		opt := fmt.Sprintf(`<option value="%s"%s>%s</option>`, html.EscapeString(m.ID), sel, html.EscapeString(m.ID))
		if m.Local {
			local = append(local, opt)
		} else {
			remote = append(remote, opt)
		}
	}
	local = append(local, s.mediaOptionsHTML(current)...) // texte, puis image, puis vidéo
	var b strings.Builder
	b.WriteString(`<select id="model-select" name="model">`)
	for _, g := range []struct {
		label string
		opts  []string
	}{{"sur cette machine", local}, {"distant (API)", remote}} {
		if len(g.opts) > 0 {
			b.WriteString(`<optgroup label="` + g.label + `">` + strings.Join(g.opts, "") + `</optgroup>`)
		}
	}
	b.WriteString(`</select>`)
	return b.String()
}

// setSkills désactive pour la session focus les skills absents du formulaire (WEB-34).
func (s *server) setSkills(w http.ResponseWriter, r *http.Request) {
	r.ParseMultipartForm(1 << 20) // multipart, comme setTools
	enabled := r.PostForm["skill"]
	var all []string
	if s.o.SkillNames != nil {
		all = s.o.SkillNames()
	}
	disabled := []string{}
	for _, n := range all {
		if !slices.Contains(enabled, n) {
			disabled = append(disabled, n)
		}
	}
	s.update(s.focused(true), func(ss *session.Session) { ss.Conv.DisabledSkills = disabled })
	w.WriteHeader(http.StatusNoContent)
}

// commandCatalog est la palette « / » (WEB-40, `loom/web/routes/chat.py:58`).
var commandCatalog = []map[string]string{
	{"name": "/add-model", "usage": "/add-model · /add-model <recherche HF> · /add-model distant [url]",
		"description": "Ouvrir le panneau d’ajout hors conversation : local (recherche Hugging Face, quant " +
			"recommandé selon ta machine) ou distant (API OpenAI-compatible — la clé " +
			"se donne à une étape dédiée, jamais dans la commande)."},
	{"name": "/remove-model", "usage": "/remove-model",
		"description": "Ouvrir la gestion des modèles, hors conversation, sans interrompre la génération."},
	{"name": "/rebench", "usage": "/rebench · /rebench <id modèle local> [complet]",
		"description": "Ouvrir le panneau de recalibration d'un modèle LOCAL texte tel que " +
			"configuré (contexte par pente mesurée + vitesse en profondeur) : progression, " +
			"verdict comparé à l'actuel et application sur confirmation, hors conversation. " +
			"Mode rapide par défaut (8 à 12 min) ; « complet » pour la calibration complète (15 à 45 min)."},
	{"name": "/goal", "usage": "/goal <condition> · /goal (statut) · /goal clear",
		"description": "Poser un objectif vérifiable pour la session, le consulter, ou l'effacer."},
	{"name": "/init", "usage": "/init [dossier]",
		"description": "Analyser le workspace et générer sa fiche projet loom.md (injectée ensuite au contexte)."},
	{"name": "/cancel", "usage": "/cancel",
		"description": "Annuler un assistant d’interface (ex. ajout de modèle), sans appeler le modèle. Stop arrête une génération."},
}

func (s *server) commands(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"commands": commandCatalog})
}

// scratchFile sert une image du bac à sable d'une session, inerte même ouverte en
// pleine page (WEB-08, WEB-19).
func (s *server) scratchFile(w http.ResponseWriter, r *http.Request) {
	sid, name := r.PathValue("sid"), r.PathValue("name")
	if !session.ValidID(sid) {
		plain(w, http.StatusNotFound, "session invalide")
		return
	}
	ext := strings.ToLower(filepath.Ext(name))
	if !artifactExts[ext] {
		plain(w, http.StatusNotFound, "type non servi")
		return
	}
	root := s.scratch(sid)
	full := filepath.Join(root, filepath.FromSlash(name))
	if rel, err := filepath.Rel(root, full); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", withCharset(mime.TypeByExtension(ext)))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(b)
}
