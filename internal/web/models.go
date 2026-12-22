package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/Tough-Respawn/go-loom/internal/catalog"
	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
	"github.com/Tough-Respawn/go-loom/internal/sysmon"
)

// Admin branche l'administration des modèles et de la machine (WEB-47 à WEB-52) ;
// nil dans Options : routes absentes.
type Admin struct {
	Root    string           // racine de données (var/)
	Manager *runtime.Manager // serveur local géré
	Watch   *llamacpp.Watch  // veille llama.cpp ; nil = aucun bandeau
	Monitor *sysmon.Monitor
	Config  *config.Config // configuration courante au démarrage
	// Load relit la configuration ; Catalogue reconstruit le sélecteur depuis elle.
	// Appelés après chaque écriture de modèle (montage à chaud, sans redémarrage).
	Load      func() (*config.Config, error)
	Catalogue func(*config.Config) []Model
	// Calibrate et Apply portent /rebench (CAL-49, CAL-50) ; nil = panneau absent. full :
	// calibration complète (/rebench <id> complet), sinon le mode rapide.
	Calibrate func(m config.Local, full bool, say func(string)) (verdict []string, apply func() error, err error)
	// Add porte l'assistant /add-model (CAL-51, CAL-52) ; nil = panneau absent.
	Add func(sessionID string) Wizard
}

// Wizard est un dialogue d'ajout piloté message par message (WEB-47).
type Wizard interface {
	Step(message string) (reply string, choices []string, secret, done, modelsChanged bool)
	Status() (busy bool, status string, mounted bool) // mounted : une fois, modèle à monter
}

// adminState : état des panneaux, porté par le serveur.
type adminState struct {
	mu      sync.Mutex
	cfg     *config.Config
	adds    map[string]*addPanel // par session
	catalog *catalog.Catalog     // fournisseurs de modèles distants (models.dev)
	// Dernière liste lue chez un fournisseur, et son adresse.
	liveBase string
	live     []llm.ModelInfo
	rebench  rebenchPanel
}

type addPanel struct {
	w       Wizard
	reply   string
	choices []string
	secret  bool
	active  bool
	busy    bool // une étape tourne
}

type rebenchPanel struct {
	active, busy, running bool
	reply                 string
	choices               []string
	log                   []string
	target                *config.Local
	full                  bool // calibration complète demandée (« complet »)
	apply                 func() error
	confirm               string // "lancer" ou "appliquer"
}

// Durées annoncées, relevées sur Qwen4-35B-A3B (Radeon 860M, mémoire unifiée) : ~40 min
// en complet ; un petit modèle va plus vite.
const (
	rebenchQuick = "mode rapide, 8 à 12 min (placements triés par llama-bench puis départagés en usage réel, contexte calculé, vitesse vérifiée à un barreau)"
	rebenchFull  = "calibration complète, 15 à 45 min (placements, threads et batchs par le serveur, échelle de vitesse jusqu'au contexte maximal)"
)

func (s *server) adminRoutes() {
	a := s.o.Admin
	if a == nil {
		return
	}
	s.admin.cfg = a.Config
	s.admin.adds = map[string]*addPanel{}
	s.admin.catalog = &catalog.Catalog{Path: filepath.Join(a.Root, "var", "cache", "models.dev.json")}
	m := s.mux
	m.HandleFunc("GET /machine_state", s.machineState)
	m.HandleFunc("POST /machine/unload", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": a.Manager.Unload()})
	})
	m.HandleFunc("POST /machine/server/start", s.serverStart)
	m.HandleFunc("POST /machine/server/stop", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": a.Manager.Stop()})
	})
	m.HandleFunc("GET /sysmon", s.sysmon)
	m.HandleFunc("GET /server/log", s.serverLog)
	m.HandleFunc("GET /llama/update", func(w http.ResponseWriter, r *http.Request) {
		var notice *llamacpp.Notice
		build := 0
		if a.Watch != nil {
			notice, build = a.Watch.Snapshot()
		}
		var cur any
		if build > 0 {
			cur = build
		}
		writeJSON(w, http.StatusOK, map[string]any{"notice": notice, "current_build": cur})
	})
	m.HandleFunc("GET /models/local", s.localModels)
	m.HandleFunc("POST /models/local/set", s.localSet)
	m.HandleFunc("GET /models/config", func(w http.ResponseWriter, r *http.Request) {
		s.mountAdded()
		writeJSON(w, http.StatusOK, map[string]any{"remotes": s.remotesJSON(), "models": s.modelsJSON()})
	})
	m.HandleFunc("GET /models/providers", s.providers)
	m.HandleFunc("GET /models/providers/{pid}", s.providerModels)
	m.HandleFunc("GET /models/providers/{pid}/identity", s.providerIdentity)
	m.HandleFunc("POST /models/providers/approve", s.approveKey)
	m.HandleFunc("POST /models/remote/test", s.remoteTest)
	m.HandleFunc("POST /models/remote/list", s.remoteList)
	m.HandleFunc("POST /models/remote", s.remoteSave)
	m.HandleFunc("DELETE /models/remote/{mid}", s.remoteDelete)
	m.HandleFunc("GET /models/removable", s.removable)
	m.HandleFunc("DELETE /models/installed/{mid}", s.removeInstalled)
	m.HandleFunc("GET /models/rebench", s.rebenchGet)
	m.HandleFunc("POST /models/rebench", s.rebenchPost)
	m.HandleFunc("GET /models/add", s.addGet)
	m.HandleFunc("POST /models/add", s.addPost)
}

func (s *server) cfg() *config.Config {
	s.admin.mu.Lock()
	defer s.admin.mu.Unlock()
	return s.admin.cfg
}

// reload relit la configuration, remonte le catalogue et reconfigure le serveur local
// (MOD-21) : un modèle ajouté, édité ou supprimé l'est sans redémarrage.
func (s *server) reload() error {
	a := s.o.Admin
	cfg, err := a.Load()
	if err != nil {
		return err
	}
	s.admin.mu.Lock()
	if old := s.admin.cfg; old != nil {
		// server.port est `restart` : clients locaux et cache KV visent le port du démarrage.
		cfg.Server.Port = old.Server.Port
	}
	s.admin.cfg = cfg
	s.admin.mu.Unlock()
	s.conf.tune.Store(tuningOf(cfg)) // WEB-56 : réglages de la boucle relus à chaud
	s.setCatalogue(a.Catalogue(cfg))
	a.Manager.Configure(cfg.Server, cfg.Locals)
	return nil
}

// focusModel : modèle de la session focus, sinon le défaut.
func (s *server) focusModel() string {
	if l := s.focused(false); l != nil {
		l.mu.Lock()
		id := l.s.Conv.Model
		l.mu.Unlock()
		if id != "" {
			return id
		}
	}
	return s.defaultModel()
}

// machineState : état du serveur local et du modèle de la session focus (WEB-51, MOD-22).
func (s *server) machineState(w http.ResponseWriter, r *http.Request) {
	id := s.focusModel()
	m := s.model(id)
	mode := "home"
	if !m.Local {
		mode = "remote"
	}
	st := s.o.Admin.Manager.State()
	writeJSON(w, http.StatusOK, map[string]any{
		"mode": mode, "model": id, "reachable": st.Reachable,
		"model_loaded": st.Ready && st.Model == id,
		"loading":      st.Managed && st.Reachable && !st.Ready && st.Model == id,
		"any_loaded":   st.Ready, "managed": st.Managed, "starting": st.Managed && !st.Reachable,
	})
}

// serverStart démarre le modèle local de la session focus (sinon le premier local) en
// fond, attente 90 s ; un modèle géré déjà vivant n'est jamais basculé (WEB-51).
func (s *server) serverStart(w http.ResponseWriter, r *http.Request) {
	a := s.o.Admin
	id := ""
	if m := s.model(s.focusModel()); m.Local {
		id = m.ID
	} else {
		for _, c := range s.catalogue() {
			if c.Local {
				id = c.ID
				break
			}
		}
	}
	if id == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false})
		return
	}
	if !a.Manager.State().Managed && s.machine.try("démarrage", nil) {
		go func() {
			defer s.machine.release()
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			if err := a.Manager.Ensure(ctx, id, nil); err != nil && ctx.Err() == nil {
				s.logf("machine: démarrage de %s : %v", id, err)
			}
		}()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) sysmon(w http.ResponseWriter, r *http.Request) {
	var locals []sysmon.Local
	if cfg := s.cfg(); cfg != nil {
		for _, l := range cfg.Locals {
			locals = append(locals, sysmon.Local{ID: l.ID, Dir: l.Dir, Filename: l.Filename, SizeMB: l.SizeMB})
		}
	}
	writeJSON(w, http.StatusOK, s.o.Admin.Monitor.Snapshot(locals))
}

var logPrefix = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+ [A-Z] `)

// LogLines rend les lignes du journal du serveur modèle (var/logs/serve.log), préfixe
// d'horodatage retiré, lignes vides sautées ; le rang d'une ligne est sa position.
func LogLines(root string) []string {
	b, err := os.ReadFile(filepath.Join(root, "var", "logs", "serve.log"))
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		if l = strings.TrimSpace(logPrefix.ReplaceAllString(l, "")); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// serverLog : lignes après le rang `since`, 400 au plus (WEB-52, MOD-26). Le journal
// est vidé à chaque lancement : un `since` au-delà du rang courant repart de zéro.
func (s *server) serverLog(w http.ResponseWriter, r *http.Request) {
	since, err := strconv.Atoi(r.URL.Query().Get("since"))
	if err != nil || since < 0 {
		since = 0
	}
	lines := LogLines(s.o.Admin.Root)
	if since > len(lines) {
		since = 0
	}
	out := lines[since:]
	if len(out) > 400 {
		out = out[len(out)-400:]
	}
	if out == nil {
		out = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"seq": len(lines), "lines": out})
}

// editable : champs du model.toml modifiables depuis l'interface (WEB-50, MOD-25).
var editable = map[string]string{"context": "int", "n_gpu_layers": "int", "n_cpu_moe": "int", "ubatch": "int", "batch": "int", "cpu_moe": "bool"}

func (s *server) localModels(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	if cfg := s.cfg(); cfg != nil {
		for _, l := range cfg.Locals {
			m := map[string]any{"id": l.ID, "repo": l.Repo, "filename": l.Filename, "n_layers": l.NLayers, "size_mb": l.SizeMB,
				"mmproj_filename": l.Mmproj, "description": l.Description, "cache_isolation": l.CacheIsolation}
			var raw map[string]any
			toml.DecodeFile(filepath.Join(l.Dir, "model.toml"), &raw)
			for k := range editable {
				m[k] = raw[k]
			}
			out = append(out, m)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": out})
}

func (s *server) local(id string) (config.Local, bool) {
	if cfg := s.cfg(); cfg != nil {
		for _, l := range cfg.Locals {
			if l.ID == id {
				return l, true
			}
		}
	}
	return config.Local{}, false
}

// localSet modifie un champ machine d'un modèle local ; effet au prochain chargement :
// le prochain Ensure relance le modèle en cours si sa définition a changé (MOD-21).
func (s *server) localSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID, Key string
		Value   any
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON invalide"})
		return
	}
	kind, ok := editable[req.Key]
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "champ non éditable"})
		return
	}
	l, ok := s.local(req.ID)
	path := filepath.Join(l.Dir, "model.toml")
	doc, err := config.ReadDoc(path)
	if !ok || err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "modèle local inconnu"})
		return
	}
	var v any
	switch x := req.Value.(type) {
	case nil:
	case string:
		switch {
		case kind == "bool":
			v = map[string]bool{"1": true, "true": true, "on": true, "yes": true}[strings.ToLower(strings.TrimSpace(x))]
		case strings.TrimSpace(x) == "":
		default:
			n, err := strconv.Atoi(strings.TrimSpace(x))
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "valeur entière invalide : " + x})
				return
			}
			v = n
		}
	case float64:
		if kind == "bool" {
			v = x != 0
		} else {
			v = int(x)
		}
	case bool:
		if kind != "bool" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "valeur entière attendue"})
			return
		}
		v = x
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "valeur invalide"})
		return
	}
	doc.Set(req.Key, v)
	if err := doc.WriteFile(path); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	applies := "model-reload"
	if s.reload() != nil {
		applies = "restart"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "applies": applies})
}

func keyHint(k string) string {
	if k == "" {
		return ""
	}
	r := []rune(k)
	return "…" + string(r[max(0, len(r)-4):])
}

func (s *server) remotesJSON() []map[string]any {
	out := []map[string]any{}
	if cfg := s.cfg(); cfg != nil {
		for _, r := range cfg.Remotes {
			out = append(out, map[string]any{"id": r.ID, "base_url": r.BaseURL, "model": r.Model, "context": nilIfZero(r.Context),
				"max_tokens": nilIfZero(r.MaxTokens), "vision": r.Vision, "has_key": r.APIKey != "", "key_hint": keyHint(r.APIKey), "managed": true})
		}
	}
	return out
}

func nilIfZero(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

func (s *server) modelsJSON() []map[string]any {
	out := []map[string]any{}
	descs := map[string]string{}
	if cfg := s.cfg(); cfg != nil {
		for _, l := range cfg.Locals {
			descs[l.ID] = l.Description
		}
	}
	for _, m := range s.catalogue() {
		out = append(out, map[string]any{"id": m.ID, "remote": !m.Local, "image": false, "video": false, "desc": descs[m.ID]})
	}
	return out
}

var remoteIDRe = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)

func cleanURL(u string) string { return strings.TrimRight(strings.TrimSpace(u), "/") }

func (s *server) remoteDef(id string) (config.Remote, bool) {
	if cfg := s.cfg(); cfg != nil {
		for _, r := range cfg.Remotes {
			if r.ID == id {
				return r, true
			}
		}
	}
	return config.Remote{}, false
}

// remoteTest : une requête d'un token, sans reprise, 15 s (WEB-49, MOD-37).
func (s *server) remoteTest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BaseURL string `json:"base_url"`
		Model   string `json:"model"`
		ID      string `json:"id"`
		APIKey  string `json:"api_key"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.BaseURL == "" || req.Model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "base_url et model requis"})
		return
	}
	if err := checkURL(req.BaseURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	key, confirm := s.remoteKey(req.ID, req.BaseURL, req.APIKey)
	if confirm != nil {
		writeConfirm(w, confirm)
		return
	}
	// Les modèles récents d'OpenAI refusent max_tokens : un second essai avec l'autre nom.
	status, head, err := ping(r.Context(), req.BaseURL, req.Model, key, "max_tokens", 1)
	if err == nil && status == http.StatusBadRequest && strings.Contains(head, "max_tokens") {
		status, head, err = ping(r.Context(), req.BaseURL, req.Model, key, "max_completion_tokens", 16)
	}
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "injoignable : " + err.Error()})
		return
	}
	if status != http.StatusOK {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": fmt.Sprintf("HTTP %d : %s", status, head)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "le modèle « " + req.Model + " » répond."})
}

// ping envoie un message d'essai et rend le statut et le début de la réponse.
func ping(ctx context.Context, base, model, key, limit string, n int) (int, string, error) {
	body, _ := json.Marshal(map[string]any{"model": model, limit: n, "messages": []any{map[string]any{"role": "user", "content": "ping"}}})
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, cleanURL(base)+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	hr.Header.Set("Content-Type", "application/json")
	if key != "" {
		hr.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second, CheckRedirect: llm.KeepHost}).Do(hr)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	return resp.StatusCode, strings.TrimSpace(string(head)), nil
}

// remoteKey : clé collée, sinon celle du distant id s'il vise déjà ce base_url, sinon la
// variable du fournisseur du catalogue à cette adresse. Le client ne nomme jamais la
// variable : une clé ne part jamais vers une autre adresse que la sienne. confirm non nil :
// l'utilisateur doit d'abord accepter d'envoyer cette clé là.
func (s *server) remoteKey(id, base, pasted string) (key string, confirm *keyConfirm) {
	p, known := s.admin.catalog.At(base)
	if pasted != "" {
		if known {
			confirm = s.unapproved(p, true)
		}
		return pasted, confirm
	}
	if m, ok := s.remoteDef(id); ok && m.APIKey != "" && cleanURL(m.BaseURL) == cleanURL(base) {
		return m.APIKey, nil
	}
	if known && p.Key() != "" {
		return p.Key(), s.unapproved(p, false)
	}
	return "", nil
}

// checkURL refuse une adresse inutilisable, dont une adresse du catalogue aux trous non remplis.
func checkURL(base string) error {
	base = cleanURL(base)
	if strings.Contains(base, "${") {
		return errors.New("adresse incomplète : remplacer ${...} par sa valeur")
	}
	if u, err := url.Parse(base); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("adresse invalide : http(s)://hôte/chemin attendu")
	}
	return nil
}

func sameHost(a, b string) bool {
	x, errX := url.Parse(cleanURL(a))
	y, errY := url.Parse(cleanURL(b))
	return errX == nil && errY == nil && x.Scheme == y.Scheme && strings.EqualFold(x.Host, y.Host)
}

// providers : le catalogue, relu s'il a changé ; présence (jamais la valeur) de chaque clé.
func (s *server) providers(w http.ResponseWriter, r *http.Request) {
	c := s.admin.catalog
	warning := ""
	if err := c.Refresh(r.Context()); err != nil {
		warning = "catalogue models.dev non mis à jour (" + err.Error() + ") : dernière copie connue"
	}
	out := []map[string]any{}
	for _, p := range c.Providers() {
		out = append(out, map[string]any{"id": p.ID, "label": p.Label, "base_url": p.BaseURL, "template": p.Template, "doc": p.Doc,
			"key_env": p.KeyEnv(), "key_set": p.Key() != "", "approved": s.unapproved(p, false) == nil, "builtin": p.Builtin, "models": len(p.Models)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": out, "warning": warning})
}

// providerModels : les modèles d'un fournisseur selon le catalogue, sans l'appeler ni lire sa clé.
func (s *server) providerModels(w http.ResponseWriter, r *http.Request) {
	p, ok := s.admin.catalog.ByID(r.PathValue("pid"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "fournisseur inconnu"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": append([]catalog.Model{}, p.Models...)})
}

// remoteList : modèles proposés par le fournisseur, GET <base_url>/models (UI-61).
func (s *server) remoteList(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BaseURL string `json:"base_url"`
		ID      string `json:"id"`
		APIKey  string `json:"api_key"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if cleanURL(req.BaseURL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": "base_url requis"})
		return
	}
	if err := checkURL(req.BaseURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	key, confirm := s.remoteKey(req.ID, req.BaseURL, req.APIKey)
	if confirm != nil {
		writeConfirm(w, confirm)
		return
	}
	infos, err := s.liveModels(r.Context(), req.BaseURL, key)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	ids := []string{}
	for _, m := range infos {
		ids = append(ids, m.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "models": ids, "infos": append([]llm.ModelInfo{}, infos...)})
}

// liveModels demande sa liste au fournisseur (10 s) et la garde pour l'enregistrement qui suit.
func (s *server) liveModels(ctx context.Context, base, key string) ([]llm.ModelInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	infos, err := llm.Models(ctx, cleanURL(base), key)
	if err == nil {
		s.admin.mu.Lock()
		s.admin.liveBase, s.admin.live = cleanURL(base), infos
		s.admin.mu.Unlock()
	}
	return infos, err
}

// modelFacts : la fiche d'un modèle. Ce que le fournisseur publie prime sur le catalogue.
func (s *server) modelFacts(ctx context.Context, p catalog.Provider, base, key, model string) (catalog.Model, bool) {
	m, found := p.Model(model)
	s.admin.mu.Lock()
	infos, cached := s.admin.live, s.admin.liveBase == cleanURL(base)
	s.admin.mu.Unlock()
	if !cached {
		infos, _ = s.liveModels(ctx, base, key)
	}
	for _, x := range infos {
		if x.ID != strings.TrimSpace(model) {
			continue
		}
		found = true
		if x.Context > 0 {
			m.Context = x.Context
		}
		if x.Vision != nil {
			m.Vision = *x.Vision
		}
		if x.PriceIn > 0 || x.PriceOut > 0 {
			m.PriceIn, m.PriceOut, m.PriceCached = x.PriceIn, x.PriceOut, x.PriceCached
		}
	}
	return m, found
}

// remoteSave crée ou édite un distant, puis le monte sans redémarrage ; la clé ne
// ressort jamais (WEB-49, MOD-37).
func (s *server) remoteSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID        string `json:"id"`
		BaseURL   string `json:"base_url"`
		Model     string `json:"model"`
		APIKey    string `json:"api_key"`
		Context   *int   `json:"context"`
		MaxTokens *int   `json:"max_tokens"`
		Vision    *bool  `json:"vision"`
		// Provider : fournisseur du catalogue dont vient la fiche du modèle, quand l'adresse a
		// été saisie. Ne sert jamais à choisir une clé.
		Provider string `json:"provider"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	cfg := s.cfg()
	switch {
	case !remoteIDRe.MatchString(req.ID):
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "id invalide (lettres, chiffres, -_., 100 au plus, pas de point initial)"})
		return
	case cfg == nil || len(cfg.ModelsRoots) == 0:
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "aucune racine de modèles"})
		return
	case cleanURL(req.BaseURL) == "" || strings.TrimSpace(req.Model) == "":
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "base_url et model requis"})
		return
	}
	if err := checkURL(req.BaseURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if _, isLocal := s.local(req.ID); isLocal {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "id déjà utilisé par un modèle local"})
		return
	}
	dir := filepath.Join(cfg.ModelsRoots[0], "remote", req.ID)
	for _, root := range cfg.ModelsRoots {
		if fi, err := os.Stat(filepath.Join(root, "remote", req.ID)); err == nil && fi.IsDir() {
			dir = filepath.Join(root, "remote", req.ID)
			break
		}
	}
	path := filepath.Join(dir, "model.toml")
	doc, err := config.ReadDoc(path)
	if err != nil {
		doc = config.ParseDoc("")
	}
	old, _ := s.remoteDef(req.ID)
	moved := old.BaseURL != "" && cleanURL(old.BaseURL) != cleanURL(req.BaseURL)
	provider, known := s.admin.catalog.At(req.BaseURL)
	doc.Set("base_url", cleanURL(req.BaseURL))
	doc.Set("model", strings.TrimSpace(req.Model))
	// La variable de clé suit l'adresse : jamais la clé d'un fournisseur vers un autre. Une
	// variable déjà écrite pour cette adresse reste.
	if moved {
		doc.Set("api_key_env", nil)
		if !sameHost(old.BaseURL, req.BaseURL) {
			doc.Set("api_key", nil) // clé collée pour un autre fournisseur
		}
	}
	key := req.APIKey
	if key == "" && !moved {
		key = old.APIKey
	}
	if req.APIKey != "" {
		if c := s.unapproved(provider, true); known && c != nil {
			writeConfirm(w, c)
			return
		}
	} else if env := provider.KeyEnv(); env != "" && key == "" && !doc.Has("api_key_env") && !doc.Has("api_key") {
		if c := s.unapproved(provider, false); c != nil {
			writeConfirm(w, c)
			return
		}
		doc.Set("api_key_env", env)
		key = provider.Key()
	}
	// Fiche du modèle : prix, et contexte et vision que la requête ne donne pas. Écrits à
	// la création ou au changement de modèle, jamais par-dessus un réglage existant.
	if !known {
		provider, _ = s.admin.catalog.ByID(req.Provider)
	}
	if moved || old.Model != strings.TrimSpace(req.Model) {
		m, found := s.modelFacts(r.Context(), provider, req.BaseURL, key, req.Model)
		for _, f := range []config.Field{{Key: "price_in", Value: m.PriceIn}, {Key: "price_out", Value: m.PriceOut}, {Key: "price_cached", Value: m.PriceCached}} {
			if f.Value == 0.0 {
				f.Value = nil // inconnu : ne pas garder le prix du modèle précédent
			}
			doc.Set(f.Key, f.Value)
		}
		if found && req.Context == nil && m.Context > 0 {
			req.Context = &m.Context
		}
		if found && req.Vision == nil {
			req.Vision = &m.Vision
		}
	}
	if req.APIKey != "" {
		doc.Set("api_key", req.APIKey)
	}
	if req.Context != nil {
		doc.Set("context", *req.Context)
	}
	if req.MaxTokens != nil {
		doc.Set("max_tokens", *req.MaxTokens)
	}
	if req.Vision != nil {
		doc.Set("vision", *req.Vision)
	}
	os.MkdirAll(dir, 0o755)
	if err := doc.WriteFile(path); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if err := s.reload(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "models": s.modelsJSON(), "remotes": s.remotesJSON()})
}

func (s *server) remoteDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("mid")
	if _, ok := s.remoteDef(id); !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "modèle distant inconnu"})
		return
	}
	code, out := s.remove(id)
	out["remotes"] = s.remotesJSON()
	writeJSON(w, code, out)
}

// busyModel : un flux actif ou une session qui génère utilise ce modèle (WEB-48).
func (s *server) busyModel(id string) bool {
	s.mu.Lock()
	lives := make([]*live, 0, len(s.live))
	for _, l := range s.live {
		lives = append(lives, l)
	}
	s.mu.Unlock()
	for _, l := range lives {
		l.mu.Lock()
		busy := l.active && l.s.Conv.Model == id
		l.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}

func dirMB(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// removable liste tout ce qui est supprimable, dossiers locaux non montés compris (WEB-48).
func (s *server) removable(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	cfg := s.cfg()
	if cfg == nil {
		writeJSON(w, http.StatusOK, map[string]any{"models": out})
		return
	}
	mounted := map[string]bool{}
	for _, l := range cfg.Locals {
		mounted[l.ID] = true
		out = append(out, map[string]any{"id": l.ID, "kind": "local", "label": fmt.Sprintf("local, %.1f Go", float64(dirMB(l.Dir))/(1<<30)), "busy": s.busyModel(l.ID)})
	}
	for _, root := range cfg.ModelsRoots {
		entries, _ := os.ReadDir(filepath.Join(root, "local", "text"))
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), "_") || mounted[e.Name()] {
				continue
			}
			dir := filepath.Join(root, "local", "text", e.Name())
			why := "non monté"
			var raw map[string]any
			if _, err := toml.DecodeFile(filepath.Join(dir, "model.toml"), &raw); err != nil {
				why = "model.toml illisible"
			} else if raw["unloadable"] != nil {
				why = "non chargeable"
			}
			mounted[e.Name()] = true
			out = append(out, map[string]any{"id": e.Name(), "kind": "local", "label": fmt.Sprintf("local %s, %.1f Go", why, float64(dirMB(dir))/(1<<30)), "busy": false, "dir": dir})
		}
	}
	for _, rm := range cfg.Remotes {
		out = append(out, map[string]any{"id": rm.ID, "kind": "remote", "label": "distant, " + rm.Model, "busy": s.busyModel(rm.ID), "is_default": rm.ID == cfg.DefaultModel})
	}
	for _, m := range cfg.Media { // définition seule : les poids ComfyUI sont partagés
		label := m.Kind + " (ComfyUI), définition seule"
		if m.Label != "" && m.Label != m.ID { // libellé humain du model.toml (l'id le remplace à défaut)
			label = m.Label + ", ComfyUI, définition seule"
		}
		out = append(out, map[string]any{"id": m.ID, "kind": m.Kind, "label": label, "busy": s.busyModel(m.ID)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": out})
}

func (s *server) removeInstalled(w http.ResponseWriter, r *http.Request) {
	code, out := s.remove(r.PathValue("mid"))
	writeJSON(w, code, out)
}

// remove supprime un local (dossier entier, renommé d'abord : des fichiers verrouillés
// ne laissent rien de partiel) ou un distant (sur toutes les racines) (MOD-07).
func (s *server) remove(id string) (int, map[string]any) {
	cfg := s.cfg()
	if cfg == nil || id == "" || strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return http.StatusNotFound, map[string]any{"error": "modèle introuvable"}
	}
	var dirs []string
	for _, root := range cfg.ModelsRoots {
		for _, sub := range []string{"local/text", "local/image", "local/video", "remote"} {
			d := filepath.Join(root, filepath.FromSlash(sub), id)
			if fi, err := os.Stat(d); err == nil && fi.IsDir() {
				dirs = append(dirs, d)
			}
		}
	}
	if len(dirs) == 0 {
		return http.StatusNotFound, map[string]any{"error": "modèle introuvable"}
	}
	if s.busyModel(id) {
		return http.StatusConflict, map[string]any{"ok": false, "message": "« " + id + " » génère en ce moment : réessaie à la fin du tour.", "models": s.modelsJSON()}
	}
	for _, d := range dirs {
		trash := d + ".suppression-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		if err := os.Rename(d, trash); err != nil {
			return http.StatusConflict, map[string]any{"ok": false, "message": "fichiers de « " + id + " » verrouillés, probablement chargé : éteins le serveur modèle (ou charge un autre modèle) puis relance /remove-model. Rien n'a été supprimé.", "models": s.modelsJSON()}
		}
		os.RemoveAll(trash)
	}
	s.reload()
	return http.StatusOK, map[string]any{"ok": true, "message": "« " + id + " » supprimé.", "models": s.modelsJSON()}
}

// --- /rebench (WEB-47, CAL-49, CAL-50) ---

func (s *server) rebenchSnapshot() map[string]any {
	p := &s.admin.rebench
	log := append([]string{}, p.log...)
	return map[string]any{"reply": p.reply, "choices": nonNil(p.choices), "active": p.active, "secret": false, "busy": p.busy || p.running, "status": status(p.running), "log": log}
}

func status(running bool) string {
	if running {
		return "Calibration en cours…"
	}
	return ""
}

func nonNil(c []string) []string {
	if c == nil {
		return []string{}
	}
	return c
}

func (s *server) rebenchGet(w http.ResponseWriter, r *http.Request) {
	s.admin.mu.Lock()
	defer s.admin.mu.Unlock()
	writeJSON(w, http.StatusOK, s.rebenchSnapshot())
}

func yes(msg string) bool {
	switch strings.ToLower(strings.TrimSpace(msg)) {
	case "oui", "o", "yes":
		return true
	}
	return false
}

// rebenchPost fait avancer le panneau : /rebench liste ou cible, « oui » lance puis
// applique ; une seule calibration à la fois pour la machine.
func (s *server) rebenchPost(w http.ResponseWriter, r *http.Request) {
	msg := strings.TrimSpace(r.PostFormValue("message"))
	if msg == "" || strings.HasPrefix(msg, "/add-model") || strings.HasPrefix(msg, "/remove-model") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "message invalide pour /rebench"})
		return
	}
	code, out, applied := s.rebenchStep(msg)
	if code != http.StatusOK {
		writeJSON(w, code, out)
		return
	}
	// Hors du verrou du panneau : reload le reprend.
	out["models_changed"] = applied && s.reload() == nil
	writeJSON(w, http.StatusOK, out)
}

// rebenchStep fait avancer le panneau sous son verrou ; applied : le model.toml a été
// écrit, le catalogue est à recharger.
func (s *server) rebenchStep(msg string) (int, map[string]any, bool) {
	s.admin.mu.Lock()
	defer s.admin.mu.Unlock()
	p := &s.admin.rebench
	applied := false
	switch {
	case msg == "/cancel":
		if !p.running {
			*p = rebenchPanel{log: p.log}
		}
	case strings.HasPrefix(msg, "/rebench"):
		if p.running {
			return http.StatusConflict, map[string]any{"error": "Une calibration est déjà en cours."}, false
		}
		arg := strings.TrimSpace(strings.TrimPrefix(msg, "/rebench"))
		*p = rebenchPanel{active: true}
		if f := strings.Fields(arg); len(f) > 1 && f[len(f)-1] == "complet" {
			p.full, arg = true, strings.Join(f[:len(f)-1], " ")
		}
		if arg == "" {
			var lines, choices []string
			for _, l := range s.admin.cfg.Locals {
				ctx := l.Context
				if ctx == 0 {
					ctx = s.admin.cfg.Server.Context
				}
				lines = append(lines, fmt.Sprintf("- %s : contexte %d, %.1f Go", l.ID, ctx, float64(l.SizeMB)/1024))
				choices = append(choices, "/rebench "+l.ID)
			}
			p.reply, p.choices = "Modèles calibrables :\n"+strings.Join(lines, "\n")+
				"\n\n/rebench <id> : "+rebenchQuick+".\n/rebench <id> complet : "+rebenchFull+".", choices
			break
		}
		var target *config.Local
		for _, l := range s.admin.cfg.Locals {
			if l.ID == arg {
				l := l
				target = &l
			}
		}
		if target == nil {
			p.reply = "modèle inconnu : " + arg
			for _, cm := range s.catalogue() {
				if cm.ID == arg && !cm.Local {
					p.reply = "seuls les modèles LOCAUX texte-à-texte se mesurent."
				}
			}
			p.active = false
			break
		}
		p.target, p.confirm = target, "lancer"
		mode := rebenchQuick + " ; « /rebench " + target.ID + " complet » pour la calibration complète"
		if p.full {
			mode = rebenchFull
		}
		p.reply = fmt.Sprintf("Recalibrer « %s » (%s) ? Les modèles locaux seront indisponibles pendant la mesure, les distants restent utilisables. Réponds « oui ».", target.ID, mode)
		p.choices = []string{"oui", "/cancel"}
	case !p.active:
		return http.StatusConflict, map[string]any{"error": "Ouvre d’abord le panneau avec /rebench."}, false
	case p.running:
		return http.StatusConflict, map[string]any{"error": "Une étape est déjà en cours."}, false
	case p.confirm == "lancer" && yes(msg):
		p.running, p.choices, p.reply, p.log = true, nil, "Calibration lancée.", nil
		go s.runRebench(*p.target, p.full)
	case p.confirm == "appliquer" && yes(msg):
		if err := p.apply(); err != nil {
			p.reply = "application impossible : " + err.Error()
		} else {
			p.reply = "Appliqué dans model.toml de « " + p.target.ID + " » : effet au prochain chargement du modèle."
			applied = true
		}
		p.active, p.choices, p.confirm = false, nil, ""
	default:
		p.reply, p.active, p.choices, p.confirm = "Rien n'a été changé.", false, nil, ""
	}
	return http.StatusOK, s.rebenchSnapshot(), applied
}

func (s *server) runRebench(target config.Local, full bool) {
	a := s.o.Admin
	say := func(line string) {
		line = time.Now().Format("15:04:05") + " " + line
		fmt.Fprintf(s.o.Log, "[rebench %s] %s\n", target.ID, line)
		s.admin.mu.Lock()
		p := &s.admin.rebench
		p.log = append(p.log, line)
		if len(p.log) > 400 {
			p.log = p.log[len(p.log)-400:]
		}
		s.admin.mu.Unlock()
	}
	// Verrou machine pendant toute la mesure : aucun tour local ne relance le serveur
	// (CAL-49) ; une génération en cours finit d'abord.
	for !s.machine.try("calibration", nil) {
		time.Sleep(500 * time.Millisecond)
	}
	defer s.machine.release()
	a.Manager.Stop() // la VRAM est libérée pour la mesure
	verdict, apply, err := a.Calibrate(target, full, say)
	s.admin.mu.Lock()
	defer s.admin.mu.Unlock()
	p := &s.admin.rebench
	p.running = false
	switch {
	case err != nil:
		p.reply, p.active = "Calibration en échec, configuration inchangée : "+err.Error(), false
	case apply == nil:
		p.reply, p.active = strings.Join(verdict, "\n"), false
	default:
		p.reply = strings.Join(verdict, "\n") + "\nRéponds « oui » pour appliquer, toute autre réponse laisse tout en l'état."
		p.apply, p.confirm, p.choices = apply, "appliquer", []string{"oui", "non"}
	}
}

// --- /add-model (WEB-47, CAL-51, CAL-52) ---

// addSnapshot rend l'instantané du panneau (verrou du panneau tenu) ; mounted : un
// modèle vient d'être installé, le catalogue est à recharger hors du verrou.
func (s *server) addSnapshot(p *addPanel) (map[string]any, bool) {
	busy, st, mounted := false, "", false
	if p.w != nil {
		busy, st, mounted = p.w.Status()
	}
	return map[string]any{"reply": p.reply, "choices": nonNil(p.choices), "active": p.active, "secret": p.secret, "busy": busy || p.busy, "status": st}, mounted
}

// mountAdded recharge le catalogue si un modèle a fini de s'installer sans page pour le
// suivre (onglet fermé pendant le téléchargement).
func (s *server) mountAdded() {
	s.admin.mu.Lock()
	added := false
	for _, p := range s.admin.adds {
		if p.w != nil {
			_, _, mounted := p.w.Status()
			added = added || mounted
		}
	}
	s.admin.mu.Unlock()
	if added {
		s.reload()
	}
}

func (s *server) addGet(w http.ResponseWriter, r *http.Request) {
	sid := r.URL.Query().Get("session_id")
	s.admin.mu.Lock()
	p := s.admin.adds[sid]
	if p == nil {
		p = &addPanel{}
	}
	out, mounted := s.addSnapshot(p)
	s.admin.mu.Unlock()
	out["models_changed"] = mounted && s.reload() == nil
	writeJSON(w, http.StatusOK, out)
}

func (s *server) addPost(w http.ResponseWriter, r *http.Request) {
	a := s.o.Admin
	sid, msg := r.PostFormValue("session_id"), strings.TrimSpace(r.PostFormValue("message"))
	if s.get(sid) == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "session introuvable"})
		return
	}
	if msg == "" || strings.HasPrefix(msg, "/rebench") || strings.HasPrefix(msg, "/remove-model") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "message invalide pour /add-model"})
		return
	}
	s.admin.mu.Lock()
	p := s.admin.adds[sid]
	if p == nil {
		p = &addPanel{}
		s.admin.adds[sid] = p
	}
	switch {
	case p.busy:
		s.admin.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Une étape est déjà en cours."})
		return
	case p.w != nil && func() bool { b, _, _ := p.w.Status(); return b }():
		s.admin.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Téléchargement en cours."})
		return
	case msg == "/cancel":
		*p = addPanel{}
		out, _ := s.addSnapshot(p)
		s.admin.mu.Unlock()
		out["models_changed"] = false
		writeJSON(w, http.StatusOK, out)
		return
	case strings.HasPrefix(msg, "/add-model"):
		if a.Add == nil {
			s.admin.mu.Unlock()
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "assistant d'ajout indisponible"})
			return
		}
		*p = addPanel{w: a.Add(sid), active: true}
	case !p.active:
		s.admin.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Ouvre d’abord l’assistant d’ajout."})
		return
	}
	p.busy = true
	wz := p.w
	s.admin.mu.Unlock()
	reply, choices, secret, done, changed := wz.Step(msg) // réseau possible : hors verrou
	if changed {
		s.reload()
	}
	s.admin.mu.Lock()
	p.busy, p.reply, p.choices, p.secret, p.active = false, reply, choices, secret, !done
	out, mounted := s.addSnapshot(p)
	s.admin.mu.Unlock()
	out["models_changed"] = changed || (mounted && s.reload() == nil)
	writeJSON(w, http.StatusOK, out)
}
