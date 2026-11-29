// Package config charge la configuration effective (CFG-01) et les modèles distants
// (MOD-30).
package config

import (
	_ "embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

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
}

// Server regroupe [server], [override] et les défauts machine (CFG-07, CFG-08, CFG-12).
type Server struct {
	Port, Context, NParallel int
	Bin                      string
	LogVerbosity             int  // -lv du journal par modèle, 0 = aucun fichier
	HeadroomMB               int  // gpu_kv_headroom_mb
	StartTimeout             int  // secondes (CFG-19)
	UBatch, Batch            int  // 0 = absent
	CheckpointMinStep        int  // 0 = absent
	OverrideNGL              *int // [override] n_gpu_layers, nil = auto
	OverrideThreads          int  // [override] threads, 0 = auto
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
	DeferredTools       bool // [chat] deferred_tools (OUT-08)
	ShellTimeout        int  // [tools] shell_timeout, en secondes
	Permissions         permissions.Config
	Server              Server
	ModelsRoots         []string // absolues, ordonnées (MOD-01)
	Locals              []Local  // triés par id
	Ignored             []string // une ligne par local ignoré, pour stderr (MOD-02)
	Remotes             []Remote // triés par id

	contextInLocal bool // [server] context posé dans local.toml (CFG-06)
}

// Load lit config/local.toml sous la racine de données, par-dessus les défauts
// embarqués, puis découvre les modèles locaux et distants.
func Load(root string) (*Config, error) {
	var merged map[string]any
	if _, err := toml.Decode(defaultsTOML, &merged); err != nil {
		return nil, err
	}
	var local map[string]any
	_, err := toml.DecodeFile(filepath.Join(root, "config", "local.toml"), &local)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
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
		},
		contextInLocal: contextInLocal,
	}
	c.DeferredTools, _ = chat["deferred_tools"].(bool)
	perm := table(merged, "permissions")
	c.Permissions = permissions.Config{
		Mode: text(perm["mode"]), AllowCommands: strs(perm["allow_commands"]), AllowPaths: strs(perm["allow_paths"]),
		DenyCommands: strs(perm["deny_commands"]), DenyPaths: strs(perm["deny_paths"]),
	}
	if v, ok := over["n_gpu_layers"]; ok {
		n := integer(v)
		c.Server.OverrideNGL = &n
	}
	for _, r := range strs(table(merged, "storage")["models_root"]) {
		if !filepath.IsAbs(r) {
			r = filepath.Join(root, r)
		}
		c.ModelsRoots = append(c.ModelsRoots, filepath.Clean(r))
	}
	c.Locals, c.Ignored = discoverLocals(c.ModelsRoots)
	c.Remotes = discoverRemotes(c.ModelsRoots, table(merged, "remote"))
	c.DefaultModel = defaultModel(text(chat["default_model"]), c.Locals, c.Remotes)
	return c, nil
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
			}
			if s, ok := fields["strong"].(bool); ok {
				rm.Strong = s
			}
			if rm.APIKey == "" {
				if env := text(fields["api_key_env"]); env != "" {
					rm.APIKey = os.Getenv(env)
				}
			}
			if rm.BaseURL == "" || rm.Model == "" {
				continue
			}
			seen[id] = true
			out = append(out, rm)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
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
