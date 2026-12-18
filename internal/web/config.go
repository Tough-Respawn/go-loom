package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BurntSushi/toml"
	"github.com/Tough-Respawn/go-loom/internal/config"
)

// Console de configuration (WEB-56, CFG-13 à CFG-16). Toute écriture va dans
// config/local.toml : les défauts sont embarqués dans le binaire, il n'y a pas de fichier
// commun à éditer. `layer` ne fait que ranger le paramètre dans un onglet.

// param est un réglage éditable. Champs positionnels : section, clé, libellé, couche
// (commun ou systeme), type, application (live ou restart), aide, options, avancé.
type param struct {
	section, key, label, layer, typ, applies, help string
	options                                        []string
	advanced                                       bool
}

var configSections = []struct{ id, label string }{
	{"server", "Serveur (llama.cpp)"}, {"override", "Override GPU / CPU"}, {"chat", "Chat / runtime"}, {"tools", "Outils"},
	{"memory", "Mémoire"}, {"web_search", "Recherche web"}, {"permissions", "Permissions"},
}

// configParams : `live` = appliqué sans redémarrer go-loom ([server] et [override] au
// prochain chargement du modèle). server.port reste `restart` : le cache KV des slots
// garde l'adresse du démarrage.
var configParams = []param{
	{"server", "context", "Contexte serveur (tokens)", "commun", "int", "live", "Contexte par slot du serveur local ; borne le cache KV en VRAM. Effet au prochain chargement.", nil, false},
	{"server", "n_parallel", "Slots parallèles", "commun", "int", "live", "Slots de base du serveur local.", nil, true},
	{"server", "gpu_kv_headroom_mb", "Marge VRAM (Mo)", "systeme", "int", "live", "Réserve VRAM hors couches offloadées (KV, tampons). Trop bas : débordement en mémoire partagée.", nil, false},
	{"server", "port", "Port du modèle local", "systeme", "int", "restart", "Port de llama-server sur 127.0.0.1.", nil, true},
	{"server", "bin", "Binaire llama-server", "systeme", "str", "live", "Nom sur le PATH ou chemin de llama-server sur cette machine.", nil, false},
	{"override", "n_gpu_layers", "Forcer couches GPU", "systeme", "int", "live", "Force l'offload GPU (nombre de couches). Vide : automatique.", nil, false},
	{"override", "threads", "Forcer threads CPU", "systeme", "int", "live", "Force le nombre de threads CPU. Vide : automatique.", nil, true},
	{"chat", "default_model", "Modèle par défaut", "commun", "str", "restart", "Modèle d'une session neuve ; vide : premier modèle local.", nil, false},
	{"chat", "max_tokens", "Sortie max / tour (local)", "commun", "int", "live", "Plafond de sortie par tour des modèles locaux ; les distants suivent leur propre max_tokens.", nil, false},
	{"chat", "request_timeout", "Timeout requête (s)", "commun", "int", "live", "Délai max d'une requête au modèle.", nil, true},
	{"chat", "max_retries", "Retries API", "commun", "int", "live", "Tentatives sur erreur transitoire.", nil, true},
	{"chat", "keep_recent_messages", "Messages récents gardés", "commun", "int", "live", "Messages récents laissés intacts au résumé.", nil, true},
	{"chat", "web_port", "Port de l'UI", "systeme", "int", "restart", "Port de l'interface go-loom.", nil, true},
	{"chat", "identity_max_tokens", "Budget identité", "commun", "int", "live", "Budget du bloc identité (SOUL, USER, MEMORY) du prompt.", nil, true},
	{"chat", "project_memory_max_tokens", "Budget fiche projet", "commun", "int", "live", "Budget de la fiche projet loom.md (générée par /init).", nil, true},
	{"chat", "keepwarm_enabled", "Maintien au chaud", "systeme", "bool", "live", "Ré-amorce le préfixe du modèle local après une inactivité.", nil, false},
	{"chat", "keepwarm_interval", "Intervalle maintien au chaud (s)", "systeme", "int", "live", "Inactivité avant le ré-amorçage.", nil, true},
	{"chat", "reflect_enabled", "Auto-apprentissage", "commun", "bool", "live", "Réflexion après le tour (mémoire et skills appris).", nil, false},
	{"chat", "reflect_min_actions", "Réflexion : actions min", "commun", "int", "live", "Actions minimales d'un tour pour déclencher la réflexion.", nil, true},
	{"chat", "deferred_tools", "Schémas d'outils différés", "commun", "bool", "restart", "Expose les outils longue traîne via tool_search pour alléger le préfixe.", nil, false},
	{"tools", "workspace_dir", "Racine des projets", "systeme", "str", "restart", "Dossier de travail par défaut des sessions neuves.", nil, false},
	{"tools", "read_file_max_bytes", "read_file max (car.)", "commun", "int", "restart", "Plafond par appel read_file ; au-delà, lecture par tranches.", nil, true},
	{"tools", "shell_timeout", "Timeout run_shell (s)", "commun", "int", "restart", "Délai max d'une commande shell ou d'un script run_python.", nil, false},
	{"memory", "recall_summarize", "Résumer le recall", "commun", "bool", "restart", "Condense les souvenirs rappelés en une note dense.", nil, true},
	{"memory", "recall_summarize_threshold", "Seuil de résumé recall", "commun", "int", "restart", "Nombre de résultats au-delà duquel recall condense.", nil, true},
	{"web_search", "backend", "Backend", "commun", "select", "restart", "auto : SearXNG si URL, sinon Tavily si clé, sinon ddgs.", []string{"auto", "searxng", "tavily", "ddgs"}, true},
	{"web_search", "searxng_url", "URL SearXNG", "systeme", "str", "restart", "Instance SearXNG auto-hébergée.", nil, true},
	{"web_search", "tavily_api_key", "Clé Tavily", "systeme", "secret", "restart", "Clé API Tavily (backend tavily).", nil, true},
	{"web_search", "max_results", "Résultats max", "commun", "int", "restart", "Résultats par recherche.", nil, true},
	{"web_search", "fetch_pages", "Scraper les pages", "commun", "bool", "restart", "Non : extraits seulement (rapide) ; oui : contenu complet.", nil, false},
	{"web_search", "http_timeout", "Timeout HTTP (s)", "commun", "int", "restart", "Délai des requêtes de recherche et de lecture.", nil, true},
	{"web_search", "max_chars_per_page", "Car. max / page", "commun", "int", "restart", "Troncature du contenu lu par page.", nil, true},
	{"permissions", "mode", "Mode d'exécution", "commun", "select", "live", "allow : outils sans confirmation ; ask : confirmation. La deny-list dure reste active.", []string{"allow", "ask", "allowlist", "deny_all"}, false},
}

const noConfig = "chemins de config indisponibles"

// tuning : réglages de la boucle et de la réflexion relus à chaud (CFG-16) ; Options en
// porte les valeurs de départ, chaque rechargement de la config les remplace.
type tuning struct {
	identityMax, projectMax, reflectMin, keepRecent int
	reflect                                         bool
}

// confState : écritures de local.toml sérialisées (CFG-14), réglages relus à chaud.
type confState struct {
	mu   sync.Mutex
	tune atomic.Pointer[tuning]
}

func tuningOf(c *config.Config) *tuning {
	return &tuning{identityMax: c.IdentityMaxTokens, projectMax: c.ProjectMaxTokens, reflectMin: c.ReflectMinActions,
		keepRecent: c.KeepRecentMessages, reflect: c.ReflectEnabled}
}

func (s *server) configRoutes() {
	s.conf.tune.Store(&tuning{identityMax: s.o.IdentityMaxTokens, projectMax: s.o.ProjectMaxTokens,
		reflectMin: s.o.ReflectMinActions, keepRecent: s.o.KeepRecent, reflect: s.o.Reflect})
	s.mux.HandleFunc("GET /config", s.configDescribe)
	s.mux.HandleFunc("POST /config/set", func(w http.ResponseWriter, r *http.Request) { s.configWrite(w, r, true) })
	s.mux.HandleFunc("POST /config/reset", func(w http.ResponseWriter, r *http.Request) { s.configWrite(w, r, false) })
	s.mux.HandleFunc("GET /config/effective", s.configEffective)
}

// configRoot rend la racine de données, ou "" après un 500 si aucune n'est branchée.
func (s *server) configRoot(w http.ResponseWriter) string {
	if s.o.Admin == nil || s.o.Admin.Root == "" {
		jsonError(w, http.StatusInternalServerError, noConfig)
		return ""
	}
	return s.o.Admin.Root
}

func tomlTable(m map[string]any, k string) map[string]any {
	t, _ := m[k].(map[string]any)
	return t
}

// configSource : valeur et source d'une clé (CFG-13) ; systeme = local.toml, commun =
// défauts embarqués, defaut = absente des deux.
func configSource(def, loc map[string]any, section, key string) (any, string) {
	if v, ok := tomlTable(loc, section)[key]; ok {
		return v, "systeme"
	}
	if v, ok := tomlTable(def, section)[key]; ok {
		return v, "commun"
	}
	return nil, "defaut"
}

func (s *server) configDescribe(w http.ResponseWriter, r *http.Request) {
	root := s.configRoot(w)
	if root == "" {
		return
	}
	def, loc, err := config.Layers(root)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, truncRunes("config illisible : "+err.Error(), 160))
		return
	}
	var out []map[string]any
	for _, sec := range configSections {
		var params []map[string]any
		for _, p := range configParams {
			if p.section != sec.id {
				continue
			}
			v, src := configSource(def, loc, p.section, p.key)
			if k, ok := v.(string); ok && p.typ == "secret" {
				v = keyHint(k) // jamais la clé en clair (CFG-18)
			}
			m := map[string]any{"section": p.section, "key": p.key, "label": p.label, "layer": p.layer, "type": p.typ,
				"applies": p.applies, "help": p.help, "value": v, "source": src, "advanced": p.advanced}
			if p.options != nil {
				m["options"] = p.options
			}
			params = append(params, m)
		}
		out = append(out, map[string]any{"section": sec.id, "label": sec.label, "params": params})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sections": out})
}

// intBounds : bornes des entiers (inclusives) ; les autres entiers vont de 0 à l'infini. Une
// valeur hors bornes empêcherait go-loom de redémarrer (port) ou serait absurde.
var intBounds = map[string][2]int64{
	"server.port": {1, 65535}, "chat.web_port": {1, 65535}, "server.context": {512, math.MaxInt32},
	"server.n_parallel": {1, 64}, "chat.max_tokens": {1, math.MaxInt32}, "chat.request_timeout": {1, math.MaxInt32},
	"chat.keepwarm_interval": {15, math.MaxInt32}, "tools.read_file_max_bytes": {1, math.MaxInt32},
	"tools.shell_timeout": {1, math.MaxInt32}, "web_search.max_results": {1, 100}, "web_search.http_timeout": {1, math.MaxInt32},
}

// coerce convertit la valeur reçue selon le type du paramètre (CFG-15) ; nil ou une
// chaîne vide vaut réinitialisation (un `bin = ""` écraserait le défaut embarqué).
func (p param) coerce(raw any) (any, error) {
	if s, ok := raw.(string); raw == nil || ok && strings.TrimSpace(s) == "" {
		return nil, nil
	}
	v, err := p.convert(raw)
	if n, ok := v.(int64); ok && err == nil {
		b, has := intBounds[p.section+"."+p.key]
		if !has {
			b = [2]int64{0, math.MaxInt64}
		}
		if n < b[0] || n > b[1] {
			return nil, fmt.Errorf("valeur hors bornes pour %s.%s : %d (de %d à %d)", p.section, p.key, n, b[0], b[1])
		}
	}
	return v, err
}

func (p param) convert(raw any) (any, error) {
	bad := fmt.Errorf("valeur invalide pour %s.%s : %v", p.section, p.key, raw)
	switch x := raw.(type) {
	case float64:
		switch {
		case p.typ == "int" && x == math.Trunc(x):
			return int64(x), nil
		case p.typ == "bool":
			return x != 0, nil
		}
	case bool:
		if p.typ == "bool" {
			return x, nil
		}
	case string:
		switch p.typ {
		case "int":
			if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
				return n, nil
			}
		case "bool":
			return slices.Contains([]string{"1", "true", "on", "yes"}, strings.ToLower(x)), nil
		case "select":
			if slices.Contains(p.options, x) {
				return x, nil
			}
			return nil, fmt.Errorf("%w (attendu : %s)", bad, strings.Join(p.options, ", "))
		default: // str, secret
			return x, nil
		}
	}
	return nil, bad
}

// writeLocal pose, ou retire (v nil), une clé de local.toml, commentaires gardés ; un
// document qui ne se relirait plus n'est jamais écrit.
func writeLocal(path, section, key string, v any) error {
	doc, err := config.ReadDoc(path)
	if errors.Is(err, fs.ErrNotExist) {
		if v == nil {
			return nil
		}
		doc, err = config.ParseDoc(""), os.MkdirAll(filepath.Dir(path), 0o755)
	}
	if err != nil {
		return err
	}
	doc.SetIn(section, key, v)
	var check map[string]any
	if _, err := toml.Decode(doc.String(), &check); err != nil {
		return fmt.Errorf("local.toml illisible, rien n'est écrit : %w", err)
	}
	return doc.WriteFile(path)
}

// configWrite porte /config/set et /config/reset : écriture, rechargement à chaud et, pour
// [server] et [override] modifiés, déchargement du modèle local (CFG-14, CFG-16, MOD-21).
func (s *server) configWrite(w http.ResponseWriter, r *http.Request, set bool) {
	root := s.configRoot(w)
	if root == "" {
		return
	}
	var req struct {
		Section, Key string
		Value        any
	}
	json.NewDecoder(r.Body).Decode(&req) // corps illisible : section et key vides
	section, key := strings.TrimSpace(req.Section), strings.TrimSpace(req.Key)
	if section == "" || key == "" {
		jsonError(w, http.StatusBadRequest, "section et key requis")
		return
	}
	i := slices.IndexFunc(configParams, func(p param) bool { return p.section == section && p.key == key })
	if i < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "paramètre inconnu: " + section + "." + key})
		return
	}
	var v any
	if set {
		var err error
		if v, err = configParams[i].coerce(req.Value); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": truncRunes(err.Error(), 160)})
			return
		}
	}
	s.conf.mu.Lock()
	defer s.conf.mu.Unlock()
	if err := writeLocal(config.LocalPath(root), section, key, v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": truncRunes(err.Error(), 160)})
		return
	}
	old := s.cfg()
	if err := s.reload(); err != nil {
		s.logf("[loom] reload config échoué: %v", err) // anciennes valeurs gardées
	} else if (section == "server" || section == "override") && old != nil && !reflect.DeepEqual(old.Server, s.cfg().Server) {
		// Machine occupée : rien n'est coupé, le prochain Ensure relance de toute façon le
		// modèle avec la nouvelle définition (MOD-21).
		if s.machine.try("configuration", nil) {
			s.o.Admin.Manager.Unload()
			s.machine.release()
		}
	}
	src := "systeme"
	if v == nil {
		def, _, _ := config.Layers(root)
		_, src = configSource(def, nil, section, key)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "source": src})
}

// configEffective rend les réglages appliqués à chaud, tels qu'en mémoire (CFG-16).
func (s *server) configEffective(w http.ResponseWriter, r *http.Request) {
	c := s.cfg()
	if c == nil {
		jsonError(w, http.StatusInternalServerError, noConfig)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"max_tokens": c.MaxTokens, "keep_recent": c.KeepRecentMessages,
		"identity_max_tokens": c.IdentityMaxTokens, "project_memory_max_tokens": c.ProjectMaxTokens,
		"reflect_enabled": c.ReflectEnabled, "reflect_min_actions": c.ReflectMinActions,
		"keepwarm_enabled": c.KeepWarmEnabled, "keepwarm_interval": c.KeepWarmInterval, "permission_mode": c.Permissions.Mode})
}
