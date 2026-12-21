package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/prompt"
	"github.com/Tough-Respawn/go-loom/internal/session"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Textes de Loom portés tels quels (`loom/web/routes/chat.py`, `loom/web/app.py`).
const (
	onlyThought = "(le modèle a seulement réfléchi — augmente max_tokens)"
	stopMarker  = "[Interrupted by the user here — the answer above is incomplete. Wait for the next instruction.]"
	goneMarker  = "[Interrupted by a new user submission — the answer above is incomplete.]"
	queueFull   = "file d'attente pleine — attendre le prochain point d'arrêt ou Stop"
	queuedMsg   = "message mis en file d'attente (génération en cours) — il sera pris en compte au prochain point d'arrêt"
	maxImages   = 6
	maxImage    = 10 << 20
	goalPrefix  = "Objectif à atteindre : "
	initPrefix  = "Génère la fiche projet du dossier de travail « "
	summarized  = "ce message a été résumé par la compaction : « repartir » n'est " +
		"possible que depuis un message encore présent dans le contexte (les plus récents)."
)

var goalClear = map[string]bool{"clear": true, "stop": true, "off": true, "none": true, "reset": true,
	"cancel": true, "efface": true, "annule": true}

// isFork dit si la requête rejoue un message déjà dans l'historique (WEB-33).
func isFork(r *http.Request) bool { return r.URL.Path == "/fork" }

// chat joue un tour (POST /chat), un transfert (POST /handoff) ou la reprise depuis un
// message (POST /fork) et le diffuse en SSE (WEB-09 à WEB-26, WEB-33).
func (s *server) chat(w http.ResponseWriter, r *http.Request) {
	handoff, fork := r.URL.Path == "/handoff", isFork(r)
	display := strings.TrimSpace(r.PostFormValue("message"))
	limit := 5000
	if handoff || fork { // la bulle rejouée peut être un transfert
		limit = 100_000
	}
	if display == "" || utf8.RuneCountInString(display) > limit {
		plain(w, http.StatusBadRequest, "message invalide")
		return
	}
	message := display
	var prov []session.Provenance
	var handoffID string
	var src *live
	if handoff {
		if src = s.get(strings.TrimSpace(r.PostFormValue("source_session_id"))); src == nil {
			plain(w, http.StatusNotFound, "session source introuvable")
			return
		}
		handoffID = truncRunes(strings.TrimSpace(r.PostFormValue("handoff_id")), 80)
		var err error
		if prov, err = provenance(r.PostFormValue("provenance"), src); err != nil {
			plain(w, http.StatusBadRequest, err.Error())
			return
		}
		message = handoffPrompt(display, prov)
	}
	var l *live
	if id := strings.TrimSpace(r.PostFormValue("session_id")); id != "" {
		l = s.get(id) // un id explicite inconnu ne retombe jamais sur la session focus
	} else {
		l = s.focused(true)
	}
	if l == nil {
		plain(w, http.StatusNotFound, "session introuvable")
		return
	}
	if handoff && l == src {
		plain(w, http.StatusBadRequest, "transfert vers la session source refusé")
		return
	}
	if !handoff {
		s.setFocus(l.id)
	}
	if !handoff && !fork {
		if code, resp := s.uiCommand(l, message); resp != nil {
			writeJSON(w, code, resp)
			return
		}
	}
	note := session.Note{Text: message}
	if handoff {
		note = session.Note{Text: message, Display: display, Provenance: prov, HandoffID: handoffID}
	}
	if handoff && r.PostFormValue("queue_only") == "1" {
		if l.tryLock() {
			l.unlock()
			plain(w, http.StatusConflict, "session cible disponible")
			return
		}
		if l.push(note, s.o.NotesCap) < 0 {
			plain(w, http.StatusTooManyRequests, queueFull)
			return
		}
		plain(w, http.StatusAccepted, "message transféré mis en file d'attente — il sera pris en compte au prochain point d'arrêt")
		return
	}
	if !l.tryLock() {
		// Après STOP, le message attend la fin du tour arrêté ; sinon il devient une note.
		if !(l.stopped() && l.lockWithin(s.o.InterruptWait)) {
			if fork {
				plain(w, http.StatusTooManyRequests, "occupé : cette session génère déjà")
				return
			}
			if l.push(note, s.o.NotesCap) < 0 {
				plain(w, http.StatusTooManyRequests, queueFull)
				return
			}
			msg := queuedMsg
			if r.MultipartForm != nil && len(r.MultipartForm.File["image"]) > 0 {
				msg += " (images ignorées : la file ne transporte que du texte)"
			}
			plain(w, http.StatusAccepted, msg)
			return
		}
	}
	defer l.unlock()
	l.mu.Lock()
	l.stop = false
	l.mu.Unlock()
	if !s.store.Exists(l.id) {
		plain(w, http.StatusNotFound, "session supprimée")
		return
	}
	if s.mediaTurn(w, r, l, message) { // modèle image ou vidéo (WEB-21)
		return
	}
	s.turn(w, r, l, message, display, note)
}

// turn prépare le message (commandes, titre, dossier, prompt figé, images), le
// persiste, puis diffuse la génération ; le verrou de session est tenu.
func (s *server) turn(w http.ResponseWriter, r *http.Request, l *live, message, display string, note session.Note) {
	handoff, fork := note.Provenance != nil, isFork(r)
	l.mu.Lock()
	c := &l.s.Conv
	m := s.model(c.Model)
	switch {
	case m.Client == nil:
		l.mu.Unlock()
		plain(w, http.StatusConflict, "Aucun modèle au catalogue : ajoute-en un avec /add-model.")
		return
	case c.Model != "" && m.ID != c.Model && !m.Local:
		// Écart avec Loom (WEB-09) : jamais de bascule silencieuse vers un distant.
		l.mu.Unlock()
		plain(w, http.StatusConflict, "Le modèle « "+c.Model+" » n'est plus installé : choisis un modèle avant d'envoyer (l'historique ne part pas chez un autre fournisseur sans ton choix).")
		return
	}
	c.Model = m.ID
	private := c.LocalOnly
	if private && !m.Local {
		l.mu.Unlock()
		plain(w, http.StatusConflict, "Session privée : le modèle « "+m.ID+" » est distant, rien ne doit sortir de la machine. Choisis un modèle local.")
		return
	}
	after := 0
	if fork {
		if after = l.rewind(r, message); after < 0 {
			l.mu.Unlock()
			plain(w, http.StatusBadRequest, summarized)
			return
		}
	}
	if !handoff && !fork {
		// Un ancien assistant d'interface resté dans la conversation ne capture plus rien.
		if c.Wizard != nil {
			c.Wizard = nil
			s.save(l)
		}
		if message == "/goal" || strings.HasPrefix(message, "/goal ") {
			arg := strings.TrimSpace(message[len("/goal"):])
			if arg == "" || goalClear[strings.ToLower(arg)] {
				ack := "Aucun objectif actif. Pose-en un : /goal <condition vérifiable>."
				switch {
				case arg != "":
					c.Goal = ""
					s.save(l)
					ack = "Objectif effacé - retour au mode normal (arrêt au stop naturel)."
				case c.Goal != "":
					ack = "Objectif courant : « " + c.Goal + " » (actif jusqu'à preuve d'atteinte, /goal clear pour l'effacer)."
				}
				l.mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.Write(frame(agent.Event{Type: "text", Fields: map[string]any{"text": ack}}))
				w.Write(frame(agent.Event{Type: "done"}))
				return
			}
			c.Goal = arg
			s.save(l)
			message = goalPrefix + arg + "\n" +
				"Commence MAINTENANT à agir pour l'atteindre, et PROUVE-le (exécute, montre " +
				"la sortie réelle). Ne t'arrête pas tant qu'il n'est pas démontré atteint."
		}
		if message == "/init" || strings.HasPrefix(message, "/init ") {
			target := l.s.Workspace
			if arg := strings.TrimSpace(message[len("/init"):]); arg != "" {
				if dir := absDir(expandHome(arg)); dir != "" {
					target = dir
					if dir != l.s.Workspace {
						l.s.Workspace = dir
						s.save(l)
					}
				}
			}
			message = initMessage(filepath.ToSlash(target))
		}
	}
	titleMsg := message
	if handoff {
		titleMsg = display
	}
	needsTitle := l.s.Title == "Nouvelle session"
	if needsTitle {
		l.s.Title = fallbackTitle(titleMsg)
		s.save(l)
	}
	provisional := l.s.Title
	adopted := ""
	if !handoff && !fork {
		if cand := detectWorkspace(message, s.o.Workspace); cand != "" && cand != l.s.Workspace && shouldAdopt(l.s.Workspace, cand) {
			l.s.Workspace, adopted = cand, cand
			s.save(l)
		}
	}
	system := s.systemPrompt(l, m)
	wsNote := prompt.WorkspaceNote(c.Messages, c.FrozenPrompt, l.s.Workspace, s.conf.tune.Load().projectMax)
	if fork { // le message est déjà là, avec ses images : seul le dossier a pu changer
		renote(c.Messages, wsNote)
	} else {
		content, err := userContent(wsNote+message, r, m.Vision, filepath.Join(s.store.Dir(l.id), "uploads"))
		if err != nil {
			s.save(l)
			l.mu.Unlock()
			plain(w, http.StatusBadRequest, err.Error())
			return
		}
		c.Messages = append(c.Messages, map[string]any{"role": "user", "content": content})
	}
	s.save(l)
	l.active = true
	l.mu.Unlock()
	userEvent := map[string]any{"content": message}
	if handoff {
		userEvent = map[string]any{"content": display, "provenance": note.Provenance, "handoff_id": note.HandoffID}
	}
	if fork {
		// Un transfert rejoué garde le parcours affiché par sa bulle (WEB-20).
		raw, _ := json.Marshal(s.store.CutTimeline(l.id, after).Data["provenance"])
		json.Unmarshal(raw, &note.Provenance)
	} else {
		s.store.Append(l.id, "user", userEvent)
	}
	defer func() {
		l.mu.Lock()
		l.active, l.cancel = false, nil
		l.mu.Unlock()
		s.touch() // activité réelle : le maintien au chaud repart d'ici (CTX-27)
	}()
	s.window(m) // fenêtre publiée par un distant, demandée une fois, avant le premier usage (CTX-29)

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	rc.Flush()
	var wmu sync.Mutex
	write := func(e agent.Event) {
		wmu.Lock()
		defer wmu.Unlock()
		w.Write(frame(e))
		rc.Flush()
	}
	t := &turn{s: s, l: l, m: m, write: write, group: -1, started: time.Now(), seen: map[string]bool{},
		scratch: s.scratch(l.id)}
	t.prov = note.Provenance
	if adopted != "" {
		write(agent.Event{Type: "workspace", Fields: map[string]any{"path": adopted}})
	}
	if needsTitle {
		write(agent.Event{Type: "session_title", Fields: map[string]any{"id": l.id, "title": provisional}})
	}
	ctx := s.traced(session.WithPrivate(r.Context(), private), l.id) // rôle par défaut : turn
	if s.o.StayAwake != nil {
		defer s.o.StayAwake()() // pas de veille par inactivité pendant le tour (MOD-47)
	}
	if m.Local {
		// STOP doit aussi couper l'attente du verrou machine et le chargement (WEB-25).
		pctx, pcancel := context.WithCancel(ctx)
		l.setCancel(pcancel)
		ok := s.acquireMachine(pctx, write)
		if !ok {
			pcancel()
			if l.stopped() {
				t.interrupted(stopMarker)
			} else {
				t.interrupted(goneMarker)
			}
			return
		}
		defer s.machine.release()
		if n := s.freeImageEngines(m.ID); n != "" { // VRAM rendue par les moteurs image (MOD-43)
			write(agent.Event{Type: "notice", Fields: map[string]any{"text": n}})
		}
		// Démarrage ou bascule du serveur local sous le verrou machine (WEB-13, WEB-23).
		if s.o.Ensure != nil {
			err := s.o.Ensure(pctx, m.ID, func(text string) {
				seq := 0 // rang courant de serve.log : le bloc terminal relit la suite (MOD-26)
				if s.o.Admin != nil {
					seq = len(LogLines(s.o.Admin.Root))
				}
				write(agent.Event{Type: "notice", Fields: map[string]any{"text": text, "terminal": true, "seq": seq}})
			})
			pcancel()
			switch {
			case err != nil && l.stopped():
				t.interrupted(stopMarker)
				return
			case err != nil && r.Context().Err() != nil:
				t.interrupted(goneMarker) // client parti pendant le chargement (WEB-26)
				return
			case err != nil:
				s.logf("chat: session %s, démarrage du modèle %s : %v", l.id, m.ID, err)
				write(agent.Event{Type: "error", Fields: map[string]any{"message": err.Error()}})
				return
			}
		}
		pcancel()
		s.hotResume(ctx, m, l) // slot froid : reprise de la sauvegarde de fin de tour (CTX-24)
	}
	for {
		tctx, cancel := context.WithCancel(ctx)
		l.setCancel(cancel)
		err := s.runAgent(tctx, t, system)
		cancel()
		switch {
		case err != nil && l.stopped():
			t.interrupted(stopMarker)
			pending := l.drain()
			if len(pending) == 0 {
				return // STOP sans note : flux fermé sans done (WEB-25)
			}
			t.replay(pending)
			l.mu.Lock()
			l.stop = false
			l.mu.Unlock()
			continue
		case err != nil && r.Context().Err() != nil:
			t.interrupted(goneMarker) // client parti (WEB-26)
			return
		case err != nil:
			var egress *session.EgressError
			var loopEgress *agent.PrivateEgressError
			if errors.As(err, &egress) || errors.As(err, &loopEgress) {
				s.logf("WARN prive.sortie_refusee session=%s msg=%q", l.id, err.Error())
				write(agent.Event{Type: "error", Fields: map[string]any{"message": err.Error()}})
			} else {
				s.logf("chat: session %s, modèle %s : %v", l.id, m.ID, err)
				write(agent.Event{Type: "error", Fields: map[string]any{"message": "erreur interne"}})
			}
			return
		}
		late := l.drain()
		if len(late) == 0 {
			break
		}
		t.persist()
		t.replay(late)
	}
	if strings.TrimSpace(t.answer) == "" {
		// Affiché et rejoué, jamais persisté comme réponse du modèle (« texte du harnais
		// déguisé en réponse », À ne pas reproduire).
		data := map[string]any{"text": onlyThought}
		if t.prov != nil {
			data["provenance"] = t.prov
		}
		t.tl("text", data)
	}
	t.persist()
	l.mu.Lock()
	msgs := slices.Clone(l.s.Conv.Messages)
	l.mu.Unlock()
	tune := s.conf.tune.Load()
	doReflect := tune.reflect && t.saved && !private && len(t.actions) >= tune.reflectMin
	s.afterTurn(l, m, private, msgs, slices.Clone(t.actions), t.answer, doReflect, needsTitle && t.saved, titleMsg, provisional)
	write(agent.Event{Type: "done"})
}

// systemPrompt rend le prompt figé de la session, rerendu seulement sur un choix
// explicite ou une mise à jour du harnais (WEB-38, CTX-18) ; l.mu doit être tenu.
func (s *server) systemPrompt(l *live, m Model) string {
	c := &l.s.Conv
	build := prompt.Build(s.o.PromptLocal, s.o.PromptStrong, s.o.SystemBlock)
	if c.FrozenPrompt != nil && c.FrozenPrompt.Build != build {
		c.SystemPrompt = s.o.PromptLocal // la session reprend le gabarit livré
	}
	key := prompt.Key(m.ID, m.Strong, c.SystemPrompt, c.Goal, c.DisabledSkills, c.SkillOverrides, build, c.LocalOnly)
	scratch := s.scratch(l.id)
	f, reason := prompt.Freeze(c.FrozenPrompt, key, build, l.s.Workspace, m.Strong, func() string {
		if err := prompt.InitScratch(scratch); err != nil {
			s.logf("session %s : bac à sable : %v", l.id, err)
		}
		base := c.SystemPrompt
		if m.Strong {
			base = s.o.PromptStrong
		}
		tune := s.conf.tune.Load()
		identity, dropped := prompt.IdentityBlock(s.o.IdentitySoul, s.o.IdentityUser, s.o.IdentityMemory, tune.identityMax)
		if dropped > 0 {
			s.logf("WARN identity.tronquee lignes_perdues=%d plafond=%d", dropped, tune.identityMax*4)
		}
		skills := ""
		if s.o.Skills != nil {
			skills = s.o.Skills(c.DisabledSkills, c.SkillOverrides)
		}
		return prompt.Render(prompt.Parts{Identity: identity, Base: base, Strong: m.Strong, Skills: skills,
			Remote: !m.Local, ModelID: m.ID, ModelName: m.Name, System: s.o.SystemBlock, Workspace: l.s.Workspace,
			ProjectMaxTokens: tune.projectMax, Scratch: filepath.ToSlash(scratch), Private: c.LocalOnly, Goal: c.Goal})
	})
	if reason != "" {
		c.FrozenPrompt = f
		// ponytail: journal serveur ; la trace par session (debug.log, AGT-37) le reprendra.
		s.logf("prompt.fige raison=%s chars=%d", reason, utf8.RuneCountInString(f.Text))
	}
	return f.Text
}

func (s *server) scratch(id string) string { return filepath.Join(s.store.Dir(id), "scratch") }

// toolEnv : environnement d'outils d'une session pour le modèle m, l.mu tenu. Le tour et
// l'amorçage (WEB-53) le partagent : un seul outil de plus ou de moins change le préfixe
// et jette le cache du serveur local à chaque tour.
func (s *server) toolEnv(l *live, m Model) ToolEnv {
	return ToolEnv{SessionID: l.id, Workspace: l.s.Workspace, Scratch: s.scratch(l.id),
		Active: slices.Clone(l.s.Conv.ActiveTools), Private: l.s.Conv.LocalOnly, Vision: m.Vision,
		DisabledSkills: slices.Clone(l.s.Conv.DisabledSkills), SkillOverrides: maps.Clone(l.s.Conv.SkillOverrides), Model: m.ID,
		Work: s.work(l)}
}

// runAgent joue un passage de la boucle sur l'historique de la session, qui finit par
// le message user.
func (s *server) runAgent(ctx context.Context, t *turn, system string) error {
	l := t.l
	l.mu.Lock()
	history := slices.Clone(l.s.Conv.Messages)
	env := s.toolEnv(l, t.m)
	thinking := l.s.Conv.Thinking
	l.mu.Unlock()
	if len(history) == 0 || history[len(history)-1]["role"] != "user" {
		return nil // conversation réinitialisée pendant l'attente du tour : rien à jouer
	}
	var reg *tools.Registry
	if s.o.NewTools != nil {
		reg = s.o.NewTools(env)
	}
	l.mu.Lock()
	refocus := &l.refocus
	l.mu.Unlock()
	window, source := s.contextWindow(t.m) // seuil de compaction sur la fenêtre publiée (MOD-35)
	limits := agent.DefaultLimits()
	if k := s.conf.tune.Load().keepRecent; k > 0 { // [chat] keep_recent_messages relu à chaud (CFG-16)
		limits.KeepRecentMessages = k
	}
	a := &agent.Agent{Client: t.m.Client, Model: t.m.Name, MaxTokens: t.m.MaxTokens, Extra: extra(t.m, thinking),
		Tools: reg, System: system, MaxIters: s.o.MaxIters,
		Limits: limits, Strong: t.m.Strong, Remote: !t.m.Local, NoThinking: !thinking,
		ThinkingParam: t.m.ThinkingParam,
		Private:       env.Private, Window: window, WindowSource: source, RefocusHandled: refocus,
		// metrics et totals viennent de la couche web (turn.on) : pas de Counters ici.
		Confirm: t.confirm,
		SubUsage: func(p, c, cached int) { // EXT-40 : coût du sous-agent compté, jauge intacte (CTX-28)
			l.mu.Lock()
			gauge := l.s.Conv.ContextTokens
			l.s.Conv.AddUsage(p, c, cached, t.m.PriceIn, t.m.PriceOut, t.m.PriceCached)
			l.s.Conv.ContextTokens = gauge
			tot := s.totals(&l.s.Conv)
			l.mu.Unlock()
			t.write(agent.Event{Type: "totals", Fields: tot})
		},
		Notes: func() []string { // AGT-27 : la note d'origine suit son texte jusqu'à midNote
			notes := l.drain()
			texts := make([]string, len(notes))
			for i, n := range notes {
				texts[i] = n.Text
			}
			t.notes = append(t.notes, notes...)
			return texts
		},
	}
	if s.o.MonitorEvents != nil {
		a.Monitor = func() []agent.MonitorEvent { return s.o.MonitorEvents(l.id) }
	}
	if s.o.Permission != nil {
		a.Permission = func(name string, args map[string]any) agent.Decision {
			if reg != nil && reg.RequiresSchema(name) {
				// Un outil différé non chargé renvoie sa marche à suivre sans confirmation (OUT-05).
				return agent.Decision{Action: "allow"}
			}
			return s.o.Permission(name, args)
		}
	}
	// Le message user part tel quel, images en ligne comprises (WEB-14).
	_, _, err := a.TurnMessage(ctx, history[:len(history)-1], history[len(history)-1], t.on)
	return err
}

// work rend la mémoire de travail de la session (MEM-06, OUT-43, OUT-44) : chaque appel
// la lit dans la conversation et l'y réécrit sous l.mu, session.json sauvé si elle a
// changé. Rien n'est gardé hors de la conversation : un reset est vu à l'appel suivant.
func (s *server) work(l *live) tools.EditWork {
	return func(fn func(*tools.Work)) {
		l.mu.Lock()
		defer l.mu.Unlock()
		c := &l.s.Conv
		var w tools.Work
		raw, _ := json.Marshal(map[string]any{"todos": c.Todos, "notes": c.Notes})
		json.Unmarshal(raw, &w) // lecture tolérante : un élément illisible est sauté
		todos, notes := slices.Clone(w.Todos), slices.Clone(w.Notes)
		fn(&w)
		if slices.Equal(todos, w.Todos) && slices.Equal(notes, w.Notes) {
			return
		}
		c.Todos, c.Notes = []any{}, []any{}
		for _, t := range w.Todos { // forme de Loom : {content, status}
			c.Todos = append(c.Todos, map[string]any{"content": t.Content, "status": t.Status})
		}
		for _, n := range w.Notes {
			c.Notes = append(c.Notes, n)
		}
		s.save(l)
	}
}

// extra rend l'extra_body d'un tour : thinking coupé en local (AGT-33).
func extra(m Model, thinking bool) map[string]any {
	out := map[string]any{}
	for k, v := range m.Extra {
		out[k] = v
	}
	if !thinking && m.Local {
		out["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}
	if m.Local {
		out["id_slot"] = 0 // fil principal, amorçage et sauvegarde sur le slot 0 (CTX-20)
	}
	return out
}

// turn suit un tour en cours : traduction des événements, persistance, métriques.
type turn struct {
	s       *server
	l       *live
	m       Model
	write   func(agent.Event)
	prov    []session.Provenance      // provenance portée par les `text` (WEB-20)
	notes   []session.Note            // notes rendues à la boucle, en attente de leur événement `note`
	answer  string                    // texte du segment de réponse courant
	resp    string                    // texte reçu, pas encore rangé dans l'historique
	calls   map[string]map[string]any // appels annoncés par la boucle, en attente de leur résultat
	respN   any                       // rang de la réponse qui porte ces appels
	group   int                       // message assistant qui porte les appels de la réponse ; -1 : aucun
	emoji   emojiFilter               // emojis retirés du texte affiché et enregistré (CTX-15)
	actions []string                  // trace compacte des outils du tour, pour la réflexion
	saved   bool
	scratch string
	started time.Time
	seen    map[string]bool

	sent, recv, cur int // tokens envoyés, reçus confirmés, fragments depuis le dernier usage
	rate            float64
	burst, last     time.Time
	burstN          int
}

// tl émet un événement et l'ajoute au journal d'affichage.
func (t *turn) tl(typ string, data map[string]any) {
	t.s.store.Append(t.l.id, typ, data)
	t.write(agent.Event{Type: typ, Fields: data})
}

func (t *turn) on(e agent.Event) {
	switch e.Type {
	case "text":
		text, _ := e.Fields["text"].(string)
		if text = t.emoji.clean(text); text == "" {
			t.tick() // morceau fait d'emojis seulement : rien à afficher
			return
		}
		t.answer += text
		t.resp += text
		data := map[string]any{"text": text}
		if t.prov != nil {
			data["provenance"] = t.prov
		}
		t.tl("text", data)
		t.tick()
	case "reasoning":
		t.tl("reasoning", e.Fields)
		t.tick()
	case "tool_args":
		t.write(e)
		t.tick()
	case "tool_call":
		t.announce(e.Fields)
		t.tl(e.Type, e.Fields)
	case "harness":
		// Le recadrage suit le texte qu'il reprend, comme pendant le tour (WEB-17).
		t.persist()
		text, _ := e.Fields["text"].(string)
		t.s.update(t.l, func(s *session.Session) {
			s.Conv.Messages = append(s.Conv.Messages, map[string]any{"role": "user", "content": agent.HarnessPrefix + text})
		})
		t.group = -1
		t.tl(e.Type, e.Fields)
	case "tool_result":
		if line := traceLine(e.Fields); line != "" && !slices.Contains(t.actions, line) {
			t.actions = append(t.actions, line)
		}
		t.tl("tool_result", e.Fields)
		for _, a := range t.artifacts() {
			t.tl("artifact", a)
		}
		t.keepResult(e.Fields)
	case "usage":
		p, c, cached := num(e.Fields["prompt_tokens"]), num(e.Fields["completion_tokens"]), num(e.Fields["cached_tokens"])
		t.sent += p
		t.recv += c
		t.cur = 0
		t.l.mu.Lock()
		t.l.s.Conv.AddUsage(p, c, cached, t.m.PriceIn, t.m.PriceOut, t.m.PriceCached)
		tot := t.s.totals(&t.l.s.Conv)
		t.l.mu.Unlock()
		t.write(e)
		t.write(agent.Event{Type: "metrics", Fields: map[string]any{"sent": t.sent, "recv": t.recv, "tok_s": t.rate}})
		t.write(agent.Event{Type: "totals", Fields: tot})
	case "sub_usage":
		// Usage d'un sous-agent : totaux et coût, jamais la jauge (CTX-28).
		t.l.mu.Lock()
		t.l.s.Conv.AddSubUsage(num(e.Fields["prompt_tokens"]), num(e.Fields["completion_tokens"]), num(e.Fields["cached_tokens"]),
			t.m.PriceIn, t.m.PriceOut, t.m.PriceCached)
		tot := t.s.totals(&t.l.s.Conv)
		t.l.mu.Unlock()
		t.write(agent.Event{Type: "totals", Fields: tot})
	case "note":
		if len(t.notes) > 0 {
			e.Fields["note"], t.notes = t.notes[0], t.notes[1:]
		}
		t.midNote(e)
	case "monitor_event":
		// La paire appel/résultat vue par le modèle est persistée à sa position, après la
		// réponse déjà reçue ; le flux ne garde que les champs de WEB-11 (AGT-31).
		if pair, ok := e.Fields["_pair"].([]map[string]any); ok {
			delete(e.Fields, "_pair")
			t.persist()
			t.s.update(t.l, func(s *session.Session) { s.Conv.Messages = append(s.Conv.Messages, pair...) })
			t.answer, t.group = "", -1
		}
		t.tl(e.Type, e.Fields)
	case "user", "tool_request":
		// Émis côté web : midNote persiste et diffuse la note, confirm diffuse la demande.
	case "parallel", "artifact", "subagent_start", "subagent_tool_call",
		"subagent_tool_result", "subagent_usage", "subagent_end":
		t.tl(e.Type, e.Fields)
	default:
		t.write(e)
	}
}

// tick émet le débit après un fragment ; une pause de plus d'une seconde ouvre une
// nouvelle rafale (WEB-11).
func (t *turn) tick() {
	now := time.Now()
	if t.last.IsZero() || now.Sub(t.last) > time.Second {
		t.burst, t.burstN = now, 0
	}
	t.burstN++
	t.cur++
	t.last = now
	if span := now.Sub(t.burst).Seconds(); span > 0 {
		t.rate = math.Round(float64(t.burstN)/span*10) / 10
	} else {
		t.rate = 0
	}
	t.write(agent.Event{Type: "metrics", Fields: map[string]any{"sent": t.sent, "recv": t.recv + t.cur, "tok_s": t.rate}})
}

// persist range dans l'historique le texte reçu depuis le dernier rangement et rend
// l'index de son message assistant, -1 s'il n'y a rien à ranger (WEB-17).
func (t *turn) persist() int {
	if t.resp == "" {
		return -1
	}
	t.l.mu.Lock()
	defer t.l.mu.Unlock()
	t.l.s.Conv.Messages = append(t.l.s.Conv.Messages, map[string]any{"role": "assistant", "content": t.resp})
	t.resp = ""
	t.s.save(t.l)
	t.saved = true
	return len(t.l.s.Conv.Messages) - 1
}

// announce retient l'appel d'outil joint à un tool_call, pour le ranger avec son
// résultat. `_call` et `_resp` sont des champs internes, retirés ici avant diffusion.
// Au premier appel d'une réponse, le texte de cette réponse est rangé : c'est son
// message qui portera les appels (WEB-17).
func (t *turn) announce(f map[string]any) {
	call, _ := f["_call"].(map[string]any)
	resp := f["_resp"]
	delete(f, "_call")
	delete(f, "_resp")
	if call == nil {
		return
	}
	if t.calls == nil || resp != t.respN {
		t.group, t.calls, t.respN = t.persist(), map[string]map[string]any{}, resp
	}
	if id, _ := call["id"].(string); id != "" {
		t.calls[id] = cloneCall(call)
	}
}

// keepResult range un appel d'outil et son résultat dans l'historique, le résultat tel
// que le modèle l'a reçu mais abrégé (WEB-17). L'historique garde ainsi ce que le modèle
// a fait : relire des textes collés lui apprend à écrire « c'est fait » sans appeler
// d'outil. Un résultat sans appel annoncé (compaction) n'y entre pas.
func (t *turn) keepResult(f map[string]any) {
	id, _ := f["id"].(string)
	call := t.calls[id]
	if call == nil {
		return
	}
	delete(t.calls, id)
	out, full := f["out_full"].(string)
	if !full {
		out, _ = f["preview"].(string)
	}
	t.l.mu.Lock()
	defer t.l.mu.Unlock()
	t.l.s.Conv.Messages, t.group = storeResult(t.l.s.Conv.Messages, t.group, call, storedResult(out))
	t.s.save(t.l)
	t.saved = true
}

// storeResult ajoute à l'historique un appel d'outil et son résultat. L'appel rejoint le
// message assistant de sa réponse (index group) tant que seuls des résultats l'en
// séparent ; sinon il ouvre le sien. Un message tool n'est donc jamais sans son appel,
// ce qu'un gabarit de chat refuse (400 de llama.cpp). Rend l'historique et l'index du
// message qui porte l'appel.
func storeResult(ms []map[string]any, group int, call map[string]any, content string) ([]map[string]any, int) {
	j := len(ms) - 1
	for j >= 0 && ms[j]["role"] == "tool" {
		j--
	}
	if j >= 0 && j == group && ms[j]["role"] == "assistant" {
		// Copie, jamais de modification en place : un clone de l'historique peut être lu
		// ailleurs au même moment.
		list, _ := ms[j]["tool_calls"].([]any)
		m := maps.Clone(ms[j])
		m["tool_calls"] = append(slices.Clone(list), call)
		ms[j] = m
	} else {
		ms = append(ms, map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{call}})
		group = len(ms) - 1
	}
	return append(ms, map[string]any{"role": "tool", "tool_call_id": call["id"], "content": content}), group
}

// storedResultRunes borne un résultat d'outil gardé dans l'historique : le seuil sous
// lequel la microcompaction laisse un résultat intact (CTX-03).
const storedResultRunes = 400

const storedResultCut = "\n[… résultat abrégé dans l'historique : relance l'outil si tu as besoin du détail]"

// storedResult abrège un résultat d'outil pour l'historique : son début, puis une ligne
// qui dit la coupe. Le tour suivant a besoin de voir l'appel et son résultat, pas le
// détail, que le modèle retrouve en relançant l'outil.
func storedResult(s string) string {
	r := []rune(s)
	if len(r) <= storedResultRunes {
		return s
	}
	return string(r[:storedResultRunes-utf8.RuneCountInString(storedResultCut)]) + storedResultCut
}

// cloneCall copie un appel d'outil annoncé par la boucle, qui garde le sien.
func cloneCall(c map[string]any) map[string]any {
	out := maps.Clone(c)
	if fn, ok := c["function"].(map[string]any); ok {
		out["function"] = maps.Clone(fn)
	}
	return out
}

// fromHarness dit si un message de rôle user vient du harnais (recadrage), pas de
// l'utilisateur.
func fromHarness(m map[string]any) bool {
	s, _ := m["content"].(string)
	return m["role"] == "user" && strings.HasPrefix(s, agent.HarnessPrefix)
}

// interrupted persiste la réponse partielle puis le marqueur qui la qualifie (le
// marqueur ne précède jamais la réponse, À ne pas reproduire).
func (t *turn) interrupted(marker string) {
	t.persist()
	t.s.update(t.l, func(s *session.Session) {
		s.Conv.Messages = append(s.Conv.Messages, map[string]any{"role": "user", "content": marker})
	})
}

// replay injecte des notes restées en file à la fin du tour : la réponse qui suit
// ouvre un nouveau message assistant, après les notes (WEB-24).
func (t *turn) replay(notes []session.Note) {
	for _, n := range notes {
		data := map[string]any{"content": n.Text}
		var prov any
		if n.Provenance != nil {
			t.prov = n.Provenance
			prov = n.Provenance
			data = map[string]any{"content": n.Shown(), "provenance": n.Provenance, "handoff_id": n.HandoffID}
		}
		t.s.update(t.l, func(s *session.Session) {
			s.Conv.Messages = append(s.Conv.Messages, map[string]any{"role": "user", "content": n.Text})
		})
		t.s.store.Append(t.l.id, "user", data)
		t.write(agent.Event{Type: "note", Fields: map[string]any{"text": n.Shown(), "provenance": prov, "handoff_id": n.HandoffID}})
	}
	// La boucle repart : le rang de ses réponses recommence, les appels en attente sont oubliés.
	t.answer, t.group, t.calls = "", -1, nil
}

// midNote persiste une note injectée par la boucle à un point d'arrêt (AGT-27) :
// Fields "text" = texte injecté, "note" = la session.Note d'origine (facultatif).
func (t *turn) midNote(e agent.Event) {
	text, _ := e.Fields["text"].(string)
	n, _ := e.Fields["note"].(session.Note)
	data := map[string]any{"content": text}
	var prov any
	if n.Provenance != nil {
		t.prov = n.Provenance
		prov = n.Provenance
		data = map[string]any{"content": n.Shown(), "provenance": n.Provenance, "handoff_id": n.HandoffID}
	}
	t.persist() // la réponse déjà reçue reste avant la note (AGT-27)
	t.s.update(t.l, func(s *session.Session) {
		s.Conv.Messages = append(s.Conv.Messages, map[string]any{"role": "user", "content": text})
	})
	t.tl("user", data)
	t.write(agent.Event{Type: "note", Fields: map[string]any{"text": data["content"], "provenance": prov, "handoff_id": n.HandoffID}})
	t.answer, t.group = "", -1 // la suite ouvre un nouveau segment
}

var artifactExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".svg": true}

// artifacts rend les images du bac à sable écrites depuis le début du tour et pas
// encore annoncées (WEB-19) ; un balayage en échec ne rend rien.
func (t *turn) artifacts() []map[string]any {
	entries, _ := os.ReadDir(t.scratch) // triés par nom
	var out []map[string]any
	for _, e := range entries {
		if !e.Type().IsRegular() || !artifactExts[strings.ToLower(filepath.Ext(e.Name()))] {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().Before(t.started) {
			continue
		}
		key := fmt.Sprintf("%s@%d", e.Name(), info.ModTime().UnixNano())
		if t.seen[key] {
			continue
		}
		t.seen[key] = true
		out = append(out, map[string]any{"name": e.Name(), "url": "/session/" + t.l.id + "/scratch/" + e.Name(), "size": info.Size()})
	}
	return out
}

// confirm suspend l'outil jusqu'à la décision du client (POST /tool_decision) ; délai
// dépassé ou STOP (ctx terminé) : refus (WEB-18).
func (s *server) confirm(ctx context.Context, write func(agent.Event), sid, id, name string, args map[string]any) bool {
	// Clé par session : deux sessions peuvent attendre un appel de même id (salvage-0).
	key := pendingKey(sid, id)
	ch := make(chan bool, 1)
	s.mu.Lock()
	s.pending[key] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, key)
		s.mu.Unlock()
	}()
	summary, _ := args["command"].(string)
	if summary == "" {
		summary, _ = args["path"].(string)
	}
	write(agent.Event{Type: "tool_request", Fields: map[string]any{"id": id, "name": name, "summary": summary}})
	select {
	case ok := <-ch:
		return ok
	case <-ctx.Done():
		return false
	case <-time.After(s.o.ConfirmTimeout):
		return false
	}
}

// confirm est la confirmation à brancher sur la boucle pour ce tour.
func (t *turn) confirm(ctx context.Context, id, name string, args map[string]any) bool {
	return t.s.confirm(ctx, t.write, t.l.id, id, name, args)
}

func pendingKey(sid, id string) string { return sid + "\x00" + id }

// toolDecision transmet la décision à l'appel en attente (WEB-18). `session_id`,
// facultatif, désigne la session ; sans lui, la décision ne part que si un seul appel
// en attente porte cet id.
func (s *server) toolDecision(w http.ResponseWriter, r *http.Request) {
	id, approve := r.PostFormValue("id"), r.PostFormValue("approve") == "1"
	sid := strings.TrimSpace(r.PostFormValue("session_id"))
	s.mu.Lock()
	var ch chan bool
	if sid != "" {
		ch = s.pending[pendingKey(sid, id)]
	} else {
		n := 0
		for k, c := range s.pending {
			if strings.HasSuffix(k, "\x00"+id) {
				ch, n = c, n+1
			}
		}
		if n != 1 {
			ch = nil
		}
	}
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- approve:
		default:
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// note met un message en file pour la génération en cours (WEB-24).
func (s *server) note(w http.ResponseWriter, r *http.Request) {
	text := strings.TrimSpace(r.PostFormValue("text"))
	if text == "" {
		jsonError(w, http.StatusBadRequest, "note vide")
		return
	}
	target := func() *live {
		if id := strings.TrimSpace(r.PostFormValue("session_id")); id != "" {
			return s.get(id)
		}
		return s.focused(false)
	}
	if first := strings.Fields(text)[0]; first == "/remove-model" || first == "/add-model" || first == "/rebench" || first == "/cancel" {
		l := target()
		if l == nil {
			jsonError(w, http.StatusNotFound, "session inconnue")
			return
		}
		code, resp := s.uiCommand(l, text)
		writeJSON(w, code, resp)
		return
	}
	if utf8.RuneCountInString(text) > 5000 {
		jsonError(w, http.StatusRequestEntityTooLarge, "note trop longue (max 5000 caractères)")
		return
	}
	l := target()
	if l == nil {
		jsonError(w, http.StatusNotFound, "session inconnue")
		return
	}
	q := l.push(session.Note{Text: text}, s.o.NotesCap)
	if q < 0 {
		jsonError(w, http.StatusTooManyRequests, "file de notes pleine — attendre le prochain point d'arrêt")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "queued": q})
}

// cancel arrête la génération d'une seule session (WEB-25).
func (s *server) cancel(w http.ResponseWriter, r *http.Request) {
	var l *live
	if id := strings.TrimSpace(r.PostFormValue("session_id")); id != "" {
		l = s.get(id)
	} else {
		l = s.focused(false)
	}
	if l != nil {
		l.mu.Lock()
		l.stop = true
		c := l.cancel
		l.mu.Unlock()
		if c != nil {
			c() // ferme le flux du modèle en cours, même figé
		}
		if s.o.CancelSubagents != nil {
			s.o.CancelSubagents(l.id)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// uiCommand répond aux commandes d'interface, reconnues sur le premier mot exact,
// sans génération ni mise en file (WEB-41) ; resp nil = pas une commande d'interface.
func (s *server) uiCommand(l *live, text string) (int, map[string]any) {
	f := strings.Fields(text)
	if len(f) == 0 {
		return 0, nil
	}
	switch f[0] {
	case "/remove-model":
		return http.StatusOK, map[string]any{"ui_action": "manage_models"}
	case "/add-model", "/rebench":
		return http.StatusOK, map[string]any{"ui_action": map[string]string{"/add-model": "add_model", "/rebench": "rebench"}[f[0]],
			"argument": strings.TrimSpace(text[len(f[0]):])}
	case "/cancel":
		// ponytail: panneaux d'ajout et de recalibration hors tranche (WEB-47) : seul
		// l'ancien assistant resté dans une conversation au repos est fermé.
		if l.tryLock() {
			l.mu.Lock()
			if l.s.Conv.Wizard != nil {
				l.s.Conv.Wizard = nil
				s.save(l)
			}
			l.mu.Unlock()
			l.unlock()
		}
		return http.StatusOK, map[string]any{"ui_action": "cancel_interface", "message": "Commande d’interface annulée."}
	}
	return 0, nil
}

// fallbackTitle : première ligne du message, 48 caractères (WEB-16).
func fallbackTitle(message string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
	if t := strings.TrimSpace(truncRunes(line, 48)); t != "" {
		return t
	}
	return "Session"
}

func truncRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// initMessage est la consigne dépliée par /init (WEB-43, `loom/web/app.py:268`).
func initMessage(target string) string {
	return initPrefix + target + " ». Explore-le " +
		"avec tes outils (list_dir, find_files, read_file) — n'invente RIEN, base-toi " +
		"seulement sur ce que tu lis vraiment. Repère : le but du projet, la " +
		"stack/langages/frameworks, l'arborescence importante, comment l'installer / le " +
		"lancer / le tester, et les conventions (lint, gestionnaire de paquets, CI/CD). " +
		"Puis ÉCRIS le fichier avec write_file au chemin EXACT " +
		"« " + target + "/loom.md » (à la racine de CE dossier, nulle part ailleurs), " +
		"en markdown structuré : titre du projet, puis les sections `## But`, `## Stack`, " +
		"`## Arborescence`, `## Lancer / Tester`, `## Conventions`, `## Points d'attention`. " +
		"Concis et factuel ; si une info manque, dis-le plutôt que de la deviner. Termine " +
		"en confirmant le chemin écrit."
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

// absDir rend le chemin absolu d'un dossier existant, sinon "".
// ponytail: chemin absolu sans résolution des liens symboliques (Path.resolve de Loom
// les suit) ; à ajouter si un workspace lié pose problème.
func absDir(p string) string {
	st, err := os.Stat(p)
	if err != nil || !st.IsDir() {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	return abs
}

var (
	pathRe = regexp.MustCompile("(?:[A-Za-z]:[\\\\/]|[\\\\/])[^\\s\"'`<>|*?]*")
	wordRe = regexp.MustCompile(`[A-Za-z0-9][\p{L}\p{N}_.\-]{2,}`)
)

// detectWorkspace rend le dossier existant le plus spécifique cité dans le message,
// absolu, ou "" (WEB-15, `loom/web/app.py:49`).
func detectWorkspace(message, root string) string {
	var found []string
	for _, raw := range pathRe.FindAllString(message, -1) {
		p := strings.TrimSpace(strings.TrimRight(raw, ".,;:!?)]}»\"'`"))
		if utf8.RuneCountInString(p) < 3 {
			continue
		}
		st, err := os.Stat(p)
		switch {
		case err != nil:
		case st.IsDir():
			found = append(found, p)
		case st.Mode().IsRegular():
			found = append(found, filepath.Dir(p))
		}
	}
	if root != "" {
		subdirs := map[string]string{}
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if e.IsDir() && strings.ContainsAny(e.Name(), "-_.") {
				subdirs[strings.ToLower(e.Name())] = filepath.Join(root, e.Name())
			}
		}
		for _, tok := range wordRe.FindAllString(message, -1) {
			if hit, ok := subdirs[strings.ToLower(tok)]; ok {
				found = append(found, hit)
			}
		}
	}
	best := ""
	for _, f := range found {
		if utf8.RuneCountInString(f) > utf8.RuneCountInString(best) {
			best = f
		}
	}
	if best == "" {
		return ""
	}
	abs, err := filepath.Abs(best)
	if err != nil {
		return ""
	}
	return abs
}

// shouldAdopt : un chemin à l'intérieur d'un projet (.git ou loom.md) n'est pas un
// changement de contexte (WEB-15, `loom/web/app.py:119`).
func shouldAdopt(current, candidate string) bool {
	if current == "" {
		return true
	}
	cur, err1 := filepath.Abs(current)
	cand, err2 := filepath.Abs(candidate)
	if err1 != nil || err2 != nil {
		return true
	}
	rel, err := filepath.Rel(cur, cand)
	if err == nil && rel == "." {
		return false
	}
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return true
	}
	for _, marker := range []string{".git", "loom.md"} {
		if _, err := os.Stat(filepath.Join(cur, marker)); err == nil {
			return false
		}
	}
	return true
}

var unsafeName = regexp.MustCompile(`[^\p{L}\p{N}_.\-]`)

// userContent construit le message user et ses images jointes : en ligne pour un
// modèle vision, sinon enregistrées dans uploads/ avec leurs chemins (WEB-14).
func userContent(text string, r *http.Request, vision bool, uploads string) (any, error) {
	var files []*multipart.FileHeader
	if r.MultipartForm != nil {
		for _, fh := range r.MultipartForm.File["image"] {
			if fh.Filename != "" {
				files = append(files, fh)
			}
		}
	}
	if len(files) > maxImages {
		files = files[:maxImages]
	}
	if len(files) == 0 {
		return text, nil
	}
	type image struct {
		name, mime string
		data       []byte
	}
	var imgs []image
	for _, fh := range files {
		f, err := fh.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(f, maxImage+1))
		f.Close()
		if err != nil {
			return nil, err
		}
		if len(data) > maxImage {
			return nil, errors.New("image trop grande : " + fh.Filename)
		}
		mt, _, _ := strings.Cut(fh.Header.Get("Content-Type"), ";")
		if mt = strings.TrimSpace(mt); mt == "" {
			mt = "image/png"
		}
		if !strings.HasPrefix(mt, "image/") {
			return nil, errors.New("fichier non-image : " + fh.Filename)
		}
		imgs = append(imgs, image{fh.Filename, mt, data})
	}
	if vision {
		parts := []any{map[string]any{"type": "text", "text": fmt.Sprintf("[%d image(s) jointe(s) à ce message — tu les VOIS déjà directement "+
			"ci-dessous. N'utilise PAS read_image pour elles, ne devine aucun chemin.]\n", len(imgs)) + text}}
		for _, im := range imgs {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{
				"url": "data:" + im.mime + ";base64," + base64.StdEncoding.EncodeToString(im.data)}})
		}
		return parts, nil
	}
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		return nil, err
	}
	var listing []string
	for i, im := range imgs {
		safe := unsafeName.ReplaceAllString(im.name, "_")
		if safe == "" {
			safe = fmt.Sprintf("image%d", i)
		}
		p, err := filepath.Abs(filepath.Join(uploads, fmt.Sprintf("%02d_%s", i, safe)))
		if err == nil {
			err = os.WriteFile(p, im.data, 0o644)
		}
		if err != nil {
			return nil, err
		}
		listing = append(listing, "- "+p)
	}
	return fmt.Sprintf("[%d image(s) jointe(s) à ce message, enregistrée(s) sur disque. Tu es "+
		"un modèle SANS vision : tu ne peux ni les voir ni les lire — ne devine pas leur "+
		"contenu. Dis-le franchement et propose à l'utilisateur de basculer sur un modèle "+
		"marqué VISION dans le sélecteur : dans cette même session, read_image saura alors "+
		"lire ces chemins :\n", len(imgs)) + strings.Join(listing, "\n") + "]\n" + text, nil
}

// provenance valide la chaîne reçue puis ajoute la source vérifiée (WEB-20).
func provenance(raw string, src *live) ([]session.Provenance, error) {
	bad := errors.New("provenance de transfert invalide")
	var out []session.Provenance
	if raw != "" {
		var decoded any
		if json.Unmarshal([]byte(raw), &decoded) != nil {
			return nil, bad
		}
		items, ok := decoded.([]any)
		if !ok {
			return nil, bad
		}
		field := func(m map[string]any, k string, n int) string {
			if v, ok := m[k]; ok && v != nil {
				if s, ok := v.(string); ok {
					return truncRunes(s, n)
				}
				return truncRunes(fmt.Sprint(v), n)
			}
			return ""
		}
		for _, it := range items {
			m, ok := it.(map[string]any)
			if !ok {
				return nil, bad
			}
			out = append(out, session.Provenance{SessionID: field(m, "session_id", 80), Title: field(m, "title", 120), Model: field(m, "model", 120)})
		}
	}
	src.mu.Lock()
	title, model := src.s.Title, src.s.Conv.Model
	src.mu.Unlock()
	if title == "" {
		title = "session"
	}
	if model == "" {
		model = "modèle par défaut"
	}
	return append(out, session.Provenance{SessionID: src.id, Title: truncRunes(title, 120), Model: truncRunes(model, 120)}), nil
}

// handoffPrompt est le message envoyé au modèle pour un transfert (WEB-20).
func handoffPrompt(content string, prov []session.Provenance) string {
	direct := prov[len(prov)-1]
	var route []string
	for _, p := range prov {
		route = append(route, p.Model+" (session « "+p.Title+" »)")
	}
	return "[Message transferred from another Loom session]\n" +
		"Direct source: model " + direct.Model + ", session « " + direct.Title + " ».\n" +
		"Transfer route: " + strings.Join(route, " → ") + ".\n" +
		"Use the transferred content below as context and respond to it.\n\n" +
		"--- transferred content ---\n" + content
}

var traceVerb = map[string]string{"read_file": "lu", "read_image": "vu", "write_file": "créé", "append_file": "complété",
	"edit_file": "modifié", "run_shell": "exécuté", "run_python": "exécuté", "dispatch_agent": "délégué"}

// traceLine rend un résultat d'outil en ligne de trace, ou "" (AGT-32).
func traceLine(f map[string]any) string {
	name, _ := f["name"].(string)
	verb, ok := traceVerb[name]
	if !ok {
		return ""
	}
	success := f["ok"] == true
	if !success && (name == "write_file" || name == "append_file" || name == "edit_file") {
		return ""
	}
	mark := ""
	if !success {
		mark = "✗ "
	}
	switch name {
	case "run_shell", "run_python":
		preview, _ := f["preview"].(string)
		head, _, _ := strings.Cut(preview, "\n")
		return strings.TrimSpace(mark + verb + " " + strings.TrimPrefix(name, "run_") + ": " + truncRunes(head, 60))
	case "dispatch_agent":
		return mark + verb + " une sous-tâche"
	}
	p := "?"
	if s, ok := f["path"].(string); ok && s != "" {
		p = s
	} else if f["path"] != nil && f["path"] != "" {
		p = fmt.Sprint(f["path"])
	}
	return mark + verb + " " + p
}

func num(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}
