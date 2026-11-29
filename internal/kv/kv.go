// Package kv pilote le cache KV des slots du llama-server local : slots épinglés,
// sauvegarde et restauration du slot 0, disjoncteur, reprise à chaud (CTX-20 à
// CTX-24, `loom/agent/client.py:518-857`).
package kv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Slots rend le nombre de slots d'un modèle local : max(1, n_parallel), porté à 2
// avec cache_isolation (CTX-20).
func Slots(nParallel int, cacheIsolation bool) int {
	n := max(1, nParallel)
	if cacheIsolation {
		n = max(n, 2)
	}
	return n
}

// Annex rend le slot des appels annexes (titre, résumé, réflexion, sous-agent, ping) :
// 1 si le modèle a deux slots, sinon 0 (CTX-20).
func Annex(slots int) int {
	if slots >= 2 {
		return 1
	}
	return 0
}

// Cache pilote le slot 0 (fil principal) du serveur local. Livré : SlotKV, HotResume
// et RestoreSafe à faux (CTX-22).
type Cache struct {
	Root        string                  // racine du serveur local, sans /v1
	Dir         string                  // var/cache/slots : métadonnées de reprise
	SlotKV      bool                    // save et restore à chaque tour
	HotResume   bool                    // save en fin de tour, restore sur slot froid
	RestoreSafe bool                    // modèles hybrides admis à la reprise à chaud
	Hybrid      func(model string) bool // cache_isolation : restore qui perd les checkpoints
	Log         func(event string, kv ...any)
	Console     io.Writer     // message du disjoncteur
	Timeout     time.Duration // défaut 20 s
	LoadTimeout time.Duration // premier chemin, modèle pas encore chargé ; défaut 600 s

	mu          sync.Mutex
	broken      map[string]bool // disjoncteur, jusqu'au redémarrage
	warm        map[string]bool // slot présumé chaud (contient la conversation)
	last        string          // dernier modèle local vu
	unreachable bool            // dernière tentative : connexion refusée
}

type logKey struct{}

// WithLog porte dans le contexte le journal d'un appel (celui de la session) ; il
// prime sur Cache.Log.
func WithLog(ctx context.Context, log func(event string, kv ...any)) context.Context {
	return context.WithValue(ctx, logKey{}, log)
}

func (c *Cache) log(ctx context.Context, event string, kv ...any) {
	if l, ok := ctx.Value(logKey{}).(func(string, ...any)); ok && l != nil {
		l(event, kv...)
	} else if c.Log != nil {
		c.Log(event, kv...)
	}
}

func (c *Cache) timeout(loading bool) time.Duration {
	switch {
	case loading && c.LoadTimeout > 0:
		return c.LoadTimeout
	case loading:
		return 600 * time.Second
	case c.Timeout > 0:
		return c.Timeout
	}
	return 20 * time.Second
}

func (c *Cache) metaPath(name string) string { return filepath.Join(c.Dir, name+".meta.json") }

// Save écrit le cache du slot 0 dans `<slot-save-path>/<name>`. Avec HotResume et une
// session, un fichier voisin `<name>.meta.json` {model, session} permet la reprise.
func (c *Cache) Save(ctx context.Context, model, name, sessionID string) bool {
	c.mu.Lock()
	c.last = model // le tour vient de tourner sur ce modèle : une bascule le refroidira
	c.mu.Unlock()
	ok := c.action(ctx, model, "save", name, false)
	if ok && sessionID != "" && c.HotResume {
		meta, _ := json.Marshal(map[string]string{"model": model, "session": sessionID})
		os.MkdirAll(c.Dir, 0o755)
		if err := os.WriteFile(c.metaPath(name), meta, 0o644); err == nil {
			c.mu.Lock()
			c.warmSet()[model] = true
			c.mu.Unlock()
		}
	}
	return ok
}

// Restore relit une sauvegarde dans le slot 0 ; force (reprise à chaud) passe outre
// SlotKV, jamais le disjoncteur.
func (c *Cache) Restore(ctx context.Context, model, name string, force bool) bool {
	return c.action(ctx, model, "restore", name, force)
}

func (c *Cache) warmSet() map[string]bool {
	if c.warm == nil {
		c.warm = map[string]bool{}
	}
	return c.warm
}

// MarkAllCold : serveur arrêté, démarré ou injoignable, plus aucun slot n'est chaud.
func (c *Cache) MarkAllCold() {
	c.mu.Lock()
	c.warm = nil
	c.mu.Unlock()
}

// action fait une tentative de save ou restore et la journalise (`slot.action`).
func (c *Cache) action(ctx context.Context, model, action, name string, force bool) bool {
	allowed := force || c.SlotKV || (action == "save" && c.HotResume)
	c.mu.Lock()
	broken := c.broken[model]
	c.mu.Unlock()
	reason := ""
	switch {
	case !allowed && action == "restore":
		reason = "refuse_slot_kv_off"
	case !allowed:
		reason = "refuse_desactive"
	case broken:
		reason = "refuse_disjoncteur"
	}
	start := time.Now()
	var body map[string]any
	ok := false
	if reason == "" {
		ok, body = c.post(ctx, model, action, name)
	}
	result := "ok"
	if !ok {
		result = reason
		if result == "" {
			result = "echec"
		}
	}
	fields := []any{"action", action, "fichier", name, "model", model, "force", force, "resultat", result,
		"duree_s", float64(time.Since(start).Milliseconds()/10) / 100}
	for _, k := range []string{"n_saved", "n_restored", "n_written", "n_read"} {
		if v, ok := body[k]; ok {
			if f, isNum := v.(float64); isNum && f == float64(int64(f)) {
				v = int64(f) // compteurs entiers de llama-server, journalisés comme tels
			}
			fields = append(fields, k, v)
		}
	}
	c.log(ctx, "slot.action", fields...)
	return ok
}

// post envoie l'action sur la route llama-swap puis, en repli, sur llama-server direct.
func (c *Cache) post(ctx context.Context, model, action, name string) (bool, map[string]any) {
	payload, _ := json.Marshal(map[string]string{"filename": name})
	paths := []string{"/upstream/" + url.PathEscape(model) + "/slots/0?action=" + action, "/slots/0?action=" + action}
	loading := c.notLoaded(ctx, model)
	c.mu.Lock()
	c.unreachable = false
	c.mu.Unlock()
	for i, p := range paths {
		rctx, cancel := context.WithTimeout(ctx, c.timeout(loading && i == 0))
		req, _ := http.NewRequestWithContext(rctx, http.MethodPost, c.Root+p, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			timedOut := errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
			if timedOut && !(loading && i == 0) {
				c.trip(model, "hang serveur")
				return false, nil
			}
			c.mu.Lock()
			c.unreachable = refused(err)
			c.mu.Unlock()
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		cancel()
		switch {
		case resp.StatusCode == http.StatusNotImplemented:
			detail := []rune(string(raw))
			if len(detail) > 120 {
				detail = detail[:120]
			}
			cause := "501 : mmproj (multimodal) chargé — limitation llama.cpp"
			if len(detail) > 0 {
				cause += " [" + string(detail) + "]"
			}
			c.trip(model, cause)
			return false, nil
		case resp.StatusCode != http.StatusOK:
			continue
		}
		var body map[string]any
		json.Unmarshal(raw, &body)
		if action == "save" && body["n_saved"] == 0.0 {
			// Le serveur a déjà écrasé le fichier : la meta mentirait.
			os.Remove(c.metaPath(name))
			c.mu.Lock()
			delete(c.warmSet(), model)
			c.mu.Unlock()
			return false, body
		}
		if action == "restore" && body["n_restored"] == 0.0 {
			return false, body
		}
		return true, body
	}
	return false, nil
}

func refused(err error) bool {
	var op *net.OpError
	return errors.Is(err, syscall.ECONNREFUSED) || (errors.As(err, &op) && op.Op == "dial")
}

// trip coupe save et restore du modèle jusqu'au redémarrage (CTX-23).
func (c *Cache) trip(model, cause string) {
	c.mu.Lock()
	if c.broken == nil {
		c.broken = map[string]bool{}
	}
	c.broken[model] = true
	c.mu.Unlock()
	if c.Console != nil {
		fmt.Fprintf(c.Console, "[slot] save/restore KV désactivé pour %s (%s) — repli sur le ré-amorçage par re-prefill\n", model, cause)
	}
}

// running rend les modèles chargés selon llama-swap (GET /running), nil si le serveur
// ne publie pas cet inventaire (llama-server direct), et s'il a répondu.
func (c *Cache) running(ctx context.Context) (models map[string]bool, reachable bool) {
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(rctx, http.MethodGet, c.Root+"/running", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	var body struct {
		Running []struct {
			Model string `json:"model"`
		} `json:"running"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil || body.Running == nil {
		return nil, true
	}
	models = map[string]bool{}
	for _, r := range body.Running {
		models[r.Model] = true
	}
	return models, true
}

// notLoaded : llama-swap répond et ne liste pas le modèle (son chargement n'est pas
// un blocage du slot).
func (c *Cache) notLoaded(ctx context.Context, model string) bool {
	models, _ := c.running(ctx)
	return models != nil && !models[model]
}

// slotState dit si le slot 0 contient encore la conversation : "chaud", "froid" ou
// "inconnu" (serveur muet, réponse illisible : la confiance est gardée).
func (c *Cache) slotState(ctx context.Context, model string) string {
	models, reachable := c.running(ctx)
	if !reachable {
		return "inconnu"
	}
	if models != nil && !models[model] {
		return "froid"
	}
	for _, p := range []string{"/upstream/" + url.PathEscape(model) + "/slots", "/slots"} {
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		req, _ := http.NewRequestWithContext(rctx, http.MethodGet, c.Root+p, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			continue
		}
		var slots []map[string]any
		err = json.NewDecoder(resp.Body).Decode(&slots)
		resp.Body.Close()
		cancel()
		if resp.StatusCode != http.StatusOK || err != nil {
			continue
		}
		for _, s := range slots {
			if s["id"] == 0.0 {
				if n, ok := s["n_prompt_tokens"].(float64); ok && n > 0 {
					return "chaud"
				}
				return "froid"
			}
		}
		return "inconnu"
	}
	return "inconnu"
}

// HotResumeTry restaure une seule fois, sur slot froid, la sauvegarde de fin de tour de
// cette session et de ce modèle (CTX-24). Vrai si un restore a réussi.
func (c *Cache) HotResumeTry(ctx context.Context, model, sessionID string) bool {
	if !c.HotResume || model == "" {
		return false
	}
	c.mu.Lock()
	warm := c.warmSet()
	if c.last != "" && c.last != model {
		delete(warm, c.last) // une bascule tue le serveur précédent et refroidit son slot
	}
	c.last = model
	wasWarm := warm[model]
	c.mu.Unlock()
	if wasWarm {
		if c.slotState(ctx, model) != "froid" {
			return false
		}
		c.log(ctx, "hot_resume.froid", "model", model)
	}
	c.mu.Lock()
	c.warmSet()[model] = true // un seul essai par période froide, succès ou pas
	c.mu.Unlock()
	raw, err := os.ReadFile(c.metaPath("turnend.kv"))
	var meta map[string]string
	if err != nil || json.Unmarshal(raw, &meta) != nil || meta["model"] != model || meta["session"] != sessionID {
		return false
	}
	if c.Hybrid != nil && c.Hybrid(model) && !c.RestoreSafe {
		c.log(ctx, "hot_resume.saute", "model", model, "raison", "hybride sans restore_safe")
		return false
	}
	ok := c.Restore(ctx, model, "turnend.kv", true)
	c.mu.Lock()
	unreachable := c.unreachable
	if !ok && unreachable {
		delete(c.warmSet(), model) // l'essai n'a pas eu lieu : le prochain tour retentera
	}
	c.mu.Unlock()
	c.log(ctx, "hot_resume", "model", model, "ok", ok, "serveur_injoignable", unreachable)
	return ok
}
