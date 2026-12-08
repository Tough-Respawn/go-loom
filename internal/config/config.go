// Package config charge la configuration effective (CFG-01) et les modèles distants
// (MOD-30).
package config

import (
	_ "embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"github.com/Tough-Respawn/go-loom/internal/permissions"
)

//go:embed defaults.toml
var defaultsTOML string

// Remote est un modèle distant OpenAI-compatible.
type Remote struct {
	ID, BaseURL, Model, APIKey string
	MaxTokens                  int  // 0 = aucun plafond envoyé (MOD-34)
	Strong                     bool // palier fort, défaut true (MOD-36)
	Context                    int  // fenêtre déclarée, prise dans la doc officielle (MOD-35)
	Vision                     bool // accepte les images
	ThinkingParam              bool // enable_thinking_param (MOD-33)
	// Prix en dollars par million de tokens, 0 = inconnu (MOD-30).
	PriceIn, PriceOut, PriceCached float64
}

// number lit un nombre TOML (entier ou flottant).
func number(v any) float64 {
	switch t := v.(type) {
	case int64:
		return float64(t)
	case float64:
		return t
	}
	return 0
}

// Server regroupe [server], [override] et les défauts machine (CFG-07, CFG-08, CFG-12).
type Server struct {
	Port, Context, NParallel int
	Bin                      string
	LogVerbosity             int    // -lv du journal par modèle, 0 = aucun fichier
	HeadroomMB               int    // gpu_kv_headroom_mb
	StartTimeout             int    // secondes (CFG-19)
	UBatch, Batch            int    // 0 = absent
	CheckpointMinStep        int    // 0 = absent
	CtxCheckpoints           *int   // checkpoints de contexte par slot ; nil = défaut de llama.cpp (32)
	OverrideNGL              *int   // [override] n_gpu_layers, nil = auto
	OverrideThreads          int    // [override] threads, 0 = auto
	UpdateCheck              bool   // veille llama.cpp (MOD-28)
	TrackPRs                 []int  // PR ggml-org/llama.cpp suivies
	RebuildHint              string // commande de recompilation affichée
	// [placement] (CAL-36) : « prefill_new_tokens en moins de prefill_max_s » et
	// plancher de confort relatif au meilleur prefill ; 0 = aucune contrainte.
	PrefillNewTokens               int
	PrefillMaxS, PrefillFloorRatio float64
}

// Config est la configuration effective.
type Config struct {
	WebPort, ServerPort int
	MaxIters            int
	MaxTokens           int // plafond de sortie des locaux (MOD-34)
	RequestTimeout      int
	MaxRetries          int
	DefaultModel        string // résolu (MOD-08)
	Workspace           string
	ReadFileMax         int
	Enabled             []string
	DeferredTools       bool   // [chat] deferred_tools (OUT-08)
	ShellTimeout        int    // [tools] shell_timeout, en secondes
	Rg                  string // [tools] rg : ripgrep de search_text ; vide = détection (OUT-14)
	Permissions         permissions.Config
	Server              Server
	ModelsRoots         []string // absolues, ordonnées (MOD-01)
	Locals              []Local  // triés par id
	Ignored             []string // une ligne par local ignoré, pour stderr (MOD-02)
	Remotes             []Remote // triés par id
	Media               []Media  // modèles image et vidéo, triés par id (MOD-39)
	Transcription       Transcription

	// Fenêtre d'application liée (WEB-02) ; Browser brut, variables non développées.
	AppWindow bool
	Browser   string

	contextInLocal bool // [server] context posé dans local.toml (CFG-06)
	WebSearch      WebSearch
	Memory         Memory // chemins de l'identité compris (soul, user, memory_md)

	// Sessions et réflexion (CFG-05) ; chemins relatifs à la racine de données.
	HistoryPath                         string
	IdentityMaxTokens, ProjectMaxTokens int
	LearnedSkillsDir                    string
	ReflectEnabled                      bool
	ReflectMinActions                   int
	KeepRecentMessages                  int // messages laissés intacts au résumé (CTX-08)

	// Cache KV local, maintien au chaud, skills utilisateur (CTX-22, MOD-27, CFG-10).
	SlotKV, HotResume, RestoreSafe bool
	KeepWarmEnabled                bool
	KeepWarmInterval               int // secondes
	// Extensions (09-extensions-delegation.md) ; chemins relatifs à la racine de données.
	SkillsDir, UserSkillsDir, PluginsRoot string
	DispatchModels                        []string    // [chat] dispatch_models (MOD-38)
	MCPServers                            []MCPServer // [[mcp_servers]] activés (EXT-21)
}

// WebSearch : table [web_search] (CFG-10, CFG-19) ; durées en secondes.
type WebSearch struct {
	Backend, SearxngURL, TavilyKey string
	MaxResults, HTTPTimeout        int
	FetchPages                     bool
	MaxCharsPerPage                int
	FetchMaxBytes                  int
	FetchTotalTimeout              int
}

// Memory : table [memory] (CFG-10) ; chemins relatifs à la racine de données.
type Memory struct {
	Provider, DBPath, SoulPath, UserPath, MemoryMDPath string
	RecallSummarize                                    bool
	RecallSummarizeThreshold                           int
}

// LocalPath rend le chemin de config/local.toml sous la racine de données.
func LocalPath(root string) string { return filepath.Join(root, "config", "local.toml") }

// Layers rend les deux couches brutes : défauts embarqués et local.toml (nil s'il est
// absent).
func Layers(root string) (defaults, local map[string]any, err error) {
	if _, err = toml.Decode(defaultsTOML, &defaults); err != nil {
		return nil, nil, err
	}
	if _, err = toml.DecodeFile(LocalPath(root), &local); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	return defaults, local, nil
}

// Load lit config/local.toml sous la racine de données, par-dessus les défauts
// embarqués, puis découvre les modèles locaux et distants.
func Load(root string) (*Config, error) {
	merged, local, err := Layers(root)
	if err != nil {
		return nil, err
	}
	contextInLocal := integer(table(local, "server")["context"]) != 0
	merge(merged, local)

	chat, tools, server, over := table(merged, "chat"), table(merged, "tools"), table(merged, "server"), table(merged, "override")
	c := &Config{
		WebPort:        integer(chat["web_port"]),
		ServerPort:     integer(server["port"]),
		MaxIters:       integer(chat["max_iters"]),
		MaxTokens:      integer(chat["max_tokens"]),
		RequestTimeout: integer(chat["request_timeout"]),
		MaxRetries:     integer(chat["max_retries"]),
		Workspace:      text(tools["workspace_dir"]),
		ReadFileMax:    integer(tools["read_file_max_bytes"]),
		Enabled:        strs(tools["enabled"]),
		ShellTimeout:   integer(tools["shell_timeout"]),
		Rg:             text(tools["rg"]),
		Server: Server{
			Port:              integer(server["port"]),
			Context:           integer(server["context"]),
			NParallel:         integer(server["n_parallel"]),
			Bin:               text(server["bin"]),
			LogVerbosity:      integer(server["log_verbosity"]),
			HeadroomMB:        integer(server["gpu_kv_headroom_mb"]),
			StartTimeout:      integer(server["start_timeout"]),
			UBatch:            integer(server["ubatch"]),
			Batch:             integer(server["batch"]),
			CheckpointMinStep: integer(server["checkpoint_min_step"]),
			OverrideThreads:   integer(over["threads"]),
			UpdateCheck:       boolOr(server["update_check"], true),
			RebuildHint:       text(server["rebuild_hint"]),
		},
		contextInLocal:    contextInLocal,
		HistoryPath:       text(chat["history_path"]),
		IdentityMaxTokens: integer(chat["identity_max_tokens"]),
		ProjectMaxTokens:  integer(chat["project_memory_max_tokens"]),
		LearnedSkillsDir:  text(chat["learned_skills_dir"]),
		ReflectEnabled:    chat["reflect_enabled"] == true,
		ReflectMinActions: integer(chat["reflect_min_actions"]),
		SlotKV:            server["slot_kv"] == true,
		HotResume:         server["hot_resume"] == true,
		RestoreSafe:       server["restore_safe"] == true,
		KeepWarmEnabled:   chat["keepwarm_enabled"] == true,
		KeepWarmInterval:  integer(chat["keepwarm_interval"]),
		SkillsDir:         text(chat["skills_dir"]),
		UserSkillsDir:     text(chat["user_skills_dir"]),
		PluginsRoot:       text(chat["plugins_root"]),
		DispatchModels:    strs(chat["dispatch_models"]),
	}
	c.KeepRecentMessages = integer(chat["keep_recent_messages"])
	c.DeferredTools, _ = chat["deferred_tools"].(bool)
	c.AppWindow, _ = chat["app_window"].(bool)
	c.Browser = text(chat["browser"])
	if c.MCPServers, err = parseMCP(merged["mcp_servers"]); err != nil {
		return nil, err
	}
	if prs, ok := server["track_prs"].([]any); ok { // chaque élément converti en entier (CFG-02)
		for _, p := range prs {
			c.Server.TrackPRs = append(c.Server.TrackPRs, integer(p))
		}
	}
	perm := table(merged, "permissions")
	c.Permissions = permissions.Config{
		Mode: text(perm["mode"]), AllowCommands: strs(perm["allow_commands"]), AllowPaths: strs(perm["allow_paths"]),
		DenyCommands: strs(perm["deny_commands"]), DenyPaths: strs(perm["deny_paths"]),
	}
	pl := table(merged, "placement")
	c.Server.PrefillNewTokens, c.Server.PrefillMaxS, c.Server.PrefillFloorRatio = integer(pl["prefill_new_tokens"]), number(pl["prefill_max_s"]), number(pl["prefill_floor_ratio"])
	if v, ok := over["n_gpu_layers"]; ok {
		n := integer(v)
		c.Server.OverrideNGL = &n
	}
	if v, ok := server["ctx_checkpoints"]; ok {
		n := integer(v)
		c.Server.CtxCheckpoints = &n
	}
	for _, r := range strs(table(merged, "storage")["models_root"]) {
		if !filepath.IsAbs(r) {
			r = filepath.Join(root, r)
		}
		c.ModelsRoots = append(c.ModelsRoots, filepath.Clean(r))
	}
	c.Locals, c.Ignored = discoverLocals(c.ModelsRoots)
	base := remoteBase(table(merged, "remote"))
	c.Remotes = discoverRemotes(c.ModelsRoots, base)
	// Entrées héritées encore dans leur source (non migrées) : montées en mémoire pour ce
	// démarrage, sans écraser un dossier (MOD-31).
	for _, e := range legacyEntries(root, merged, c.HistoryPath) {
		id := text(e["id"])
		if id == "" || slices.ContainsFunc(c.Remotes, func(r Remote) bool { return r.ID == id }) {
			continue
		}
		if rm, ok := parseRemote(id, base, e); ok {
			c.Remotes = append(c.Remotes, rm)
		}
	}
	sort.Slice(c.Remotes, func(i, j int) bool { return c.Remotes[i].ID < c.Remotes[j].ID })
	var mediaIgnored []string
	c.Media, mediaIgnored = DiscoverMedia(c.ModelsRoots)
	c.Ignored = append(c.Ignored, mediaIgnored...)
	c.Transcription = transcription(table(merged, "transcription"))
	c.DefaultModel = defaultModel(text(chat["default_model"]), c.Locals, c.Remotes)
	// Défauts codés de Loom (`loom/tools/web.py:70-79`, `loom/config.py:67-77`) et CFG-19.
	ws, me := table(merged, "web_search"), table(merged, "memory")
	c.WebSearch = WebSearch{
		Backend: textOr(ws["backend"], "auto"), SearxngURL: text(ws["searxng_url"]), TavilyKey: text(ws["tavily_api_key"]),
		MaxResults: intOr(ws["max_results"], 5), HTTPTimeout: intOr(ws["http_timeout"], 6),
		FetchPages: boolOr(ws["fetch_pages"], false), MaxCharsPerPage: intOr(ws["max_chars_per_page"], 4000),
		FetchMaxBytes: intOr(ws["fetch_max_bytes"], 5000000), FetchTotalTimeout: intOr(ws["fetch_total_timeout"], 60),
	}
	c.Memory = Memory{
		Provider: textOr(me["provider"], "local"), DBPath: textOr(me["db_path"], "var/memory/memory.db"),
		SoulPath: textOr(me["soul_path"], "var/identity/SOUL.md"), UserPath: textOr(me["user_path"], "var/identity/USER.md"),
		MemoryMDPath:    textOr(me["memory_md_path"], "var/identity/MEMORY.md"),
		RecallSummarize: boolOr(me["recall_summarize"], true), RecallSummarizeThreshold: intOr(me["recall_summarize_threshold"], 5),
	}
	return c, nil
}

func intOr(v any, def int) int {
	if v == nil {
		return def
	}
	return integer(v)
}

func textOr(v any, def string) string {
	if s, ok := v.(string); ok {
		return s
	}
	return def
}

func boolOr(v any, def bool) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}

// defaultModel : `[chat] default_model`, sinon le premier local, sinon le premier
// distant ; sans local, un défaut qui n'est pas un distant connu cède au premier
// distant (MOD-08).
func defaultModel(want string, locals []Local, remotes []Remote) string {
	if len(locals) > 0 {
		if want == "" {
			return locals[0].ID
		}
		return want
	}
	for _, r := range remotes {
		if r.ID == want {
			return want
		}
	}
	if len(remotes) > 0 {
		return remotes[0].ID
	}
	return want
}

// merge applique `over` sur `base` : récursif pour les tables, remplacement en bloc
// pour toute autre valeur (CFG-01).
func merge(base, over map[string]any) {
	for k, v := range over {
		bt, bok := base[k].(map[string]any)
		ot, ook := v.(map[string]any)
		if bok && ook {
			merge(bt, ot)
			continue
		}
		base[k] = v
	}
}

// remoteBaseKeys : clés de [remote] retenues comme base commune ; toute autre est
// ignorée, api_key_env compris (CFG-04).
var remoteBaseKeys = []string{"base_url", "model", "api_key", "context", "max_tokens", "vision", "strong",
	"enable_thinking_param", "price_in", "price_out", "price_cached", "description"}

// remoteBase garde de [remote] les clés retenues (CFG-04).
func remoteBase(remote map[string]any) map[string]any {
	base := map[string]any{}
	for _, k := range remoteBaseKeys {
		if v, ok := remote[k]; ok {
			base[k] = v
		}
	}
	return base
}

// parseRemote applique m sur la base commune ; faux sans base_url ou model (MOD-30).
func parseRemote(id string, base, m map[string]any) (Remote, bool) {
	fields := map[string]any{}
	merge(fields, base)
	merge(fields, m)
	rm := Remote{
		ID:        id,
		BaseURL:   strings.TrimRight(text(fields["base_url"]), "/"),
		Model:     text(fields["model"]),
		APIKey:    text(fields["api_key"]),
		MaxTokens: integer(fields["max_tokens"]),
		Strong:    true,
		Context:   integer(fields["context"]),
		Vision:    fields["vision"] == true,
		// Extensions natives acceptées par l'endpoint (MOD-33).
		ThinkingParam: fields["enable_thinking_param"] == true,
		PriceIn:       number(fields["price_in"]),
		PriceOut:      number(fields["price_out"]),
		PriceCached:   number(fields["price_cached"]),
	}
	if s, ok := fields["strong"].(bool); ok {
		rm.Strong = s
	}
	if env := text(fields["api_key_env"]); env != "" {
		keyEnvs.Store(strings.ToUpper(env), true)
		if rm.APIKey == "" {
			rm.APIKey = os.Getenv(env)
		}
	}
	return rm, rm.BaseURL != "" && rm.Model != ""
}

// keyEnvs : noms (en majuscules) des variables api_key_env déjà lues, jamais oubliés ;
// retirés de l'environnement des commandes du modèle (OUT-27).
var keyEnvs sync.Map

// IsKeyEnv dit si name porte la clé d'un distant (api_key_env), casse ignorée.
func IsKeyEnv(name string) bool {
	_, ok := keyEnvs.Load(strings.ToUpper(name))
	return ok
}

// discoverRemotes lit <racine>/remote/<id>/model.toml ; la première racine gagne en
// cas d'id en double (MOD-01, MOD-30).
func discoverRemotes(roots []string, base map[string]any) []Remote {
	seen := map[string]bool{}
	var out []Remote
	for _, r := range roots {
		entries, _ := os.ReadDir(filepath.Join(r, "remote"))
		for _, e := range entries {
			id := e.Name()
			if !e.IsDir() || strings.HasPrefix(id, ".") || seen[id] {
				continue
			}
			var m map[string]any
			if _, err := toml.DecodeFile(filepath.Join(r, "remote", id, "model.toml"), &m); err != nil {
				continue
			}
			if rm, ok := parseRemote(id, base, m); ok {
				seen[id] = true
				out = append(out, rm)
			}
		}
	}
	return out
}

func table(m map[string]any, k string) map[string]any {
	t, _ := m[k].(map[string]any)
	return t
}

func integer(v any) int {
	switch t := v.(type) {
	case int64:
		return int(t)
	case float64:
		return int(t)
	}
	return 0
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

func strs(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
