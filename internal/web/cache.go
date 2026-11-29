package web

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/calltrace"
	"github.com/Tough-Respawn/go-loom/internal/kv"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/session"
)

// CacheOptions branchent le cache KV du serveur local et le maintien au chaud (CTX-20
// à CTX-27, WEB-53 à WEB-55). Sans LocalReady, aucun runtime local n'est attaché :
// ni amorçage, ni sauvegarde, ni maintien au chaud.
type CacheOptions struct {
	Slots           *kv.Cache                                     // save, restore et reprise à chaud du slot 0
	LocalReady      func() bool                                   // le serveur local répond déjà
	Calibrating     func() bool                                   // une calibration tient la machine
	KeepWarm        func() (enabled bool, interval time.Duration) // relu à chaque pas ; nil : coupé
	KeepWarmStep    time.Duration                                 // 0 : max(15 s, min(intervalle / 3, 60 s))
	MaintenanceWait time.Duration                                 // attente du verrou machine, défaut 600 s
	PrimeWait       time.Duration                                 // démarrage du serveur pour /model, défaut 90 s
}

// cacheState est l'état du cache côté serveur web.
type cacheState struct {
	last    atomic.Int64 // dernière activité réelle (UnixNano), 0 = aucune
	mu      sync.Mutex
	windows map[string]int // fenêtre publiée par un fournisseur ; 0 = rien publié
	stop    chan struct{}  // ferme la boucle de maintien au chaud
	loop    sync.WaitGroup
	once    sync.Once
}

// stopCache arrête le maintien au chaud et attend la fin de son pas en cours (tests ;
// en production, la boucle vit autant que le processus).
func (s *server) stopCache() {
	s.cache.once.Do(func() {
		if s.cache.stop != nil {
			close(s.cache.stop)
		}
	})
	s.cache.loop.Wait()
}

// touch note une activité réelle : le maintien au chaud repart d'un intervalle.
func (s *server) touch() { s.cache.last.Store(time.Now().UnixNano()) }

func debugOff() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOOM_DEBUG"))) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// debug écrit une ligne d'événement dans `sessions/<id>/debug.log` au format de Loom
// (AGT-37, `loom/agent/debuglog.py:131`) ; jamais d'échec visible.
// ponytail: lignes d'événement seulement ; blocs et dumps de requête (AGT-37) à venir.
func (s *server) debug(sid, level, event string, kv ...any) {
	if debugOff() || !session.ValidID(sid) {
		return
	}
	var b strings.Builder
	b.WriteString(time.Now().UTC().Format("2006-01-02T15:04:05.000Z") + " [" + level + "] " + event)
	for i := 0; i+1 < len(kv); i += 2 {
		b.WriteString(" " + fmt.Sprint(kv[i]) + "=" + fmtVal(kv[i+1]))
	}
	f, err := os.OpenFile(filepath.Join(s.store.Dir(sid), "debug.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	f.WriteString(b.String() + "\n")
	f.Close()
}

// fmtVal : chaîne tronquée à 140 caractères, entre guillemets si vide ou avec espace
// ou `=` ; booléens en minuscules ; flottants comme Python.
func fmtVal(v any) string {
	switch t := v.(type) {
	case bool:
		return strconv.FormatBool(t)
	case string:
		s := strings.ReplaceAll(strings.ReplaceAll(t, "\n", `\n`), "\r", "")
		if r := []rune(s); len(r) > 140 {
			s = string(r[:140]) + fmt.Sprintf(" ...[+%d car.]", len(r)-140)
		}
		if s == "" || strings.ContainsAny(s, " =") {
			return `"` + s + `"`
		}
		return s
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1e16 {
			return strconv.FormatFloat(t, 'f', 1, 64)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// logger rend la journalisation d'une session pour le cache KV.
func (s *server) logger(sid string) func(string, ...any) {
	return func(event string, kv ...any) { s.debug(sid, "DEBUG", event, kv...) }
}

// traced : les appels modèle faits sous ce contexte se tracent dans le journal de la
// session (CTX-30) ; le rôle est posé par le point d'appel.
func (s *server) traced(ctx context.Context, sid string) context.Context {
	return calltrace.WithLog(ctx, func(level, event string, kv ...any) { s.debug(sid, level, event, kv...) })
}

func (s *server) runtimeAttached() bool { return s.o.LocalReady != nil }

// hotResume tente au début d'un tour local la reprise à chaud du slot (CTX-24).
func (s *server) hotResume(ctx context.Context, m Model, l *live) {
	if s.o.Slots != nil && m.Local {
		s.o.Slots.HotResumeTry(kv.WithLog(ctx, s.logger(l.id)), m.ID, l.id)
	}
}

// prime pré-calcule sur le slot 0 le préfixe du prochain tour : même prompt figé,
// mêmes messages, mêmes schémas, même thinking, un token (CTX-25). Faux si rien à
// amorcer, en cas d'échec ou de préemption (ctx annulé).
func (s *server) prime(ctx context.Context, l *live) bool {
	l.mu.Lock()
	m := s.model(l.s.Conv.Model)
	l.mu.Unlock()
	if !m.Local || m.Client == nil {
		return false // distant : cache du fournisseur, appel payant
	}
	ctx = calltrace.WithDefault(s.traced(ctx, l.id), "prime") // keepwarm garde son rôle
	if s.o.Slots != nil && s.o.Slots.HotResumeTry(kv.WithLog(ctx, s.logger(l.id)), m.ID, l.id) {
		s.debug(l.id, "INFO", "prime.reprise_a_chaud", "model", m.ID)
	}
	l.mu.Lock()
	system := s.systemPrompt(l, m) // le tour réel rendrait le même ; rien n'est sauvegardé
	msgs := slices.Clone(l.s.Conv.Messages)
	env := ToolEnv{SessionID: l.id, Workspace: l.s.Workspace, Scratch: s.scratch(l.id),
		Active: slices.Clone(l.s.Conv.ActiveTools), Private: l.s.Conv.LocalOnly}
	thinking := l.s.Conv.Thinking
	l.mu.Unlock()
	if len(msgs) == 0 {
		// Certains gabarits exigent un message user (« No user query found »).
		msgs = []map[string]any{{"role": "user", "content": "."}}
	}
	var schemas []map[string]any
	if s.o.NewTools != nil {
		if reg := s.o.NewTools(env); reg != nil {
			schemas = reg.Schemas()
		}
	}
	messages := append([]map[string]any{{"role": "system", "content": system}}, msgs...)
	_, err := m.Client.Stream(ctx, llm.Request{Model: m.Name, Messages: messages, Tools: schemas, MaxTokens: 1,
		Extra: extra(m, thinking)}, nil)
	if err != nil && ctx.Err() == nil {
		s.debug(l.id, "WARN", "prime.erreur", "msg", err.Error())
	}
	return err == nil
}

// primeAsync amorce en fond quand un modèle local devient la cible du prochain tour
// (WEB-53). wait > 0 démarre le serveur et l'attend ; sinon seulement s'il tourne
// déjà. Sauté pendant une calibration ou si le verrou machine est pris ; préempté par
// un message (WEB-23).
func (s *server) primeAsync(l *live, wait time.Duration) {
	if !s.runtimeAttached() || l == nil {
		return
	}
	l.mu.Lock()
	m := s.model(l.s.Conv.Model)
	l.mu.Unlock()
	if !m.Local {
		return
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		if s.o.Calibrating != nil && s.o.Calibrating() {
			return
		}
		// Verrou d'abord : Ensure bascule le serveur, il tuerait le modèle d'une génération
		// ou d'une calibration en cours (WEB-23, CAL-49).
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if !s.machine.try("prime", cancel) {
			return // une génération ou une calibration tient la machine
		}
		defer s.machine.release()
		if wait > 0 && s.o.Ensure != nil {
			// Démarrage non préemptible : le message qui préempte en a besoin, l'interrompre
			// rechargerait le même modèle.
			ectx, ecancel := context.WithTimeout(context.Background(), wait)
			err := s.o.Ensure(ectx, m.ID, nil)
			ecancel()
			if err != nil {
				s.debug(l.id, "WARN", "prime.serveur_indisponible", "msg", err.Error())
				return
			}
		} else if !s.o.LocalReady() {
			return
		}
		ok := s.prime(ctx, l)
		s.debug(l.id, "DEBUG", "prime", "ok", ok)
		if ok {
			s.touch()
		}
	}()
}

// maintain remet la conversation dans le slot 0 après un tour local, sans retarder
// `done` : sauvegarde, réflexion, restauration sinon ré-amorçage, titre (CTX-21,
// WEB-54). Un message qui attend le verrou interrompt tout ce qui n'a pas démarré.
func (s *server) maintain(l *live, m Model, private bool, msgs []map[string]any, actions []string, answer string,
	doReflect, doTitle bool, titleMsg, provisional string) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		started := time.Now()
		s.debug(l.id, "DEBUG", "maint.start", "model", m.ID, "local", true, "reflect", doReflect, "titre", doTitle)
		ctx, cancel := context.WithCancel(s.traced(session.WithPrivate(context.Background(), private), l.id))
		defer cancel()
		ctx = kv.WithLog(ctx, s.logger(l.id))
		step := func(etape string, t0 time.Time, kv ...any) {
			s.debug(l.id, "DEBUG", "maint.step", append([]any{"etape", etape, "duree_s", seconds(t0)}, kv...)...)
		}
		wait := s.o.MaintenanceWait
		if wait == 0 {
			wait = 600 * time.Second
		}
		t0 := time.Now()
		deadline := t0.Add(wait)
		for !s.machine.try("maintenance", cancel) {
			if time.Now().After(deadline) {
				step("verrou", t0, "resultat", "timeout")
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		step("verrou", t0, "resultat", "obtenu")
		defer func() {
			s.machine.release()
			s.debug(l.id, "DEBUG", "maint.end", "duree_s", seconds(started), "interrompue", ctx.Err() != nil)
		}()
		saved := false
		if s.o.Slots != nil && ctx.Err() == nil {
			t0 = time.Now()
			saved = s.o.Slots.Save(ctx, m.ID, "turnend.kv", l.id)
			step("sauvegarde", t0, "resultat", map[bool]string{true: "ok", false: "echec"}[saved])
		}
		if doReflect && ctx.Err() == nil {
			t0 = time.Now()
			s.reflect(ctx, m, msgs, actions, answer)
			step("reflect", t0)
		}
		if ctx.Err() != nil {
			step("restauration", time.Now(), "resultat", "sautee_message_en_attente")
			return
		}
		t0 = time.Now()
		restored := false
		if s.o.Slots != nil && saved {
			restored = s.o.Slots.Restore(ctx, m.ID, "turnend.kv", false)
		}
		result := "ok"
		if !restored {
			result = map[bool]string{true: "refusee_ou_echec", false: "pas_de_sauvegarde"}[saved]
		}
		step("restauration", t0, "resultat", result)
		if !restored && ctx.Err() == nil {
			t0 = time.Now()
			ok := s.prime(ctx, l)
			result := "ok"
			if !ok {
				result = map[bool]string{true: "annule", false: "echec_ou_sans_objet"}[ctx.Err() != nil]
			}
			step("reamorcage", t0, "resultat", result)
		}
		s.touch()
		if doTitle && m.Slots >= 2 && ctx.Err() == nil {
			t0 = time.Now()
			s.retitle(ctx, l, m, titleMsg, provisional)
			step("titre", t0)
		}
	}()
}

func seconds(t0 time.Time) float64 { return math.Round(time.Since(t0).Seconds()*10) / 10 }

// startCache amorce la session active si le serveur local tourne déjà (WEB-04 ; ne
// crée ni session ni serveur), puis lance le maintien au chaud (CTX-27, WEB-55, MOD-27).
func (s *server) startCache() {
	if !s.runtimeAttached() {
		return
	}
	if l := s.get(s.store.Active()); l != nil {
		s.primeAsync(l, 0)
	}
	if s.o.KeepWarm == nil {
		return
	}
	s.cache.stop = make(chan struct{})
	s.cache.loop.Add(1)
	go func() {
		defer s.cache.loop.Done()
		for {
			enabled, interval := s.o.KeepWarm() // relu à chaud
			step := s.o.KeepWarmStep
			if step == 0 {
				step = max(15*time.Second, min(interval/3, 60*time.Second))
			}
			select {
			case <-s.cache.stop:
				return
			case <-time.After(step):
			}
			last := s.cache.last.Load()
			if enabled && last > 0 && time.Since(time.Unix(0, last)) >= interval {
				s.keepWarmTick()
			}
		}
	}()
}

// keepWarmTick ré-amorce le préfixe de la session focus si la machine est libre ; une
// session vide se contente d'un ping d'un token, thinking coupé.
func (s *server) keepWarmTick() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !s.machine.try("keepwarm", cancel) {
		return // travail local en cours : déjà chaud
	}
	defer s.machine.release()
	l := s.focused(false)
	if l == nil {
		return
	}
	l.mu.Lock()
	m := s.model(l.s.Conv.Model)
	empty := len(l.s.Conv.Messages) == 0
	l.mu.Unlock()
	s.debug(l.id, "DEBUG", "keepwarm.tick", "model", m.ID)
	if !m.Local {
		return // distant : payant à l'appel, pas de démarrage à froid
	}
	ctx = calltrace.WithPurpose(s.traced(ctx, l.id), "keepwarm") // ré-amorçage et ping
	primed := s.prime(ctx, l)
	// Ping de repli seulement s'il n'écrase pas le cache du fil : session vide ou slot
	// annexe (« À ne pas reproduire » : le ping de Loom écrasait le slot 0 d'un modèle à
	// un slot).
	if !primed && ctx.Err() == nil && (empty || m.Slots >= 2) && m.Client != nil {
		extra := annex(m, map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}})
		m.Client.Stream(ctx, llm.Request{Model: m.Name, MaxTokens: 1, Extra: extra,
			Messages: []map[string]any{{"role": "user", "content": "ping"}}}, nil)
	}
	s.touch()
}

// window rend la fenêtre publiée par le fournisseur d'un distant (GET <base>/models),
// demandée une fois par route, absence comprise (CTX-29, MOD-35). Jamais appelée pour
// une session privée : le tour refuse un distant avant.
func (s *server) window(m Model) int {
	if m.Local || m.Client == nil {
		return 0
	}
	key := route(m)
	s.cache.mu.Lock()
	if w, ok := s.cache.windows[key]; ok {
		s.cache.mu.Unlock()
		return w
	}
	s.cache.mu.Unlock()
	w := fetchWindow(m)
	s.cache.mu.Lock()
	if s.cache.windows == nil {
		s.cache.windows = map[string]int{}
	}
	s.cache.windows[key] = w
	s.cache.mu.Unlock()
	return w
}

// route identifie ce que la sonde interroge : un distant édité vers une autre URL, un
// autre modèle ou une autre clé n'hérite jamais de la fenêtre de l'ancienne route.
// ponytail: les entrées des routes abandonnées restent (quelques octets chacune).
func route(m Model) string { return m.Client.BaseURL + "\n" + m.Name + "\n" + m.Client.APIKey }

// cachedWindow rend la fenêtre déjà connue, sans requête.
func (s *server) cachedWindow(m Model) int {
	if m.Local || m.Client == nil {
		return 0
	}
	s.cache.mu.Lock()
	defer s.cache.mu.Unlock()
	return s.cache.windows[route(m)]
}

// contextWindow rend la fenêtre d'un modèle et sa source, pour la jauge et le seuil de
// compaction (MOD-35) : un local garde sa fenêtre allouée ; un distant prend la fenêtre
// publiée, sinon `context` déclaré (repli `[server] context` posé par le catalogue).
func (s *server) contextWindow(m Model) (int, string) {
	if m.Local {
		return m.Context, "local"
	}
	if w := s.cachedWindow(m); w > 0 {
		return w, "provider"
	}
	return m.Context, "config"
}

func fetchWindow(m Model) int {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(m.Client.BaseURL, "/")+"/models", nil)
	if req == nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+m.Client.APIKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	var body struct {
		Data []map[string]any `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil {
		return 0
	}
	for _, e := range body.Data {
		if e["id"] != m.Name {
			continue
		}
		for _, k := range []string{"context_length", "context_window", "max_context_length", "max_model_len", "max_input_tokens"} {
			if n, ok := e[k].(float64); ok && n > 0 {
				return int(n)
			}
		}
		if tp, ok := e["top_provider"].(map[string]any); ok {
			if n, ok := tp["context_length"].(float64); ok && n > 0 {
				return int(n)
			}
		}
	}
	return 0
}
