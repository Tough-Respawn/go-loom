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
)

//go:embed defaults.toml
var defaultsTOML string

// Remote est un modèle distant OpenAI-compatible.
type Remote struct {
	ID, BaseURL, Model, APIKey string
	MaxTokens                  int  // 0 = aucun plafond envoyé (MOD-34)
	Strong                     bool // palier fort, défaut true (MOD-36)
}

// Config est la configuration effective.
type Config struct {
	WebPort, ServerPort int
	MaxIters            int
	RequestTimeout      int
	MaxRetries          int
	DefaultModel        string
	Workspace           string
	ReadFileMax         int
	Enabled             []string
	Remotes             []Remote // triés par id
	WebSearch           WebSearch
	Memory              Memory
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

// Load lit config/local.toml sous la racine de données, par-dessus les défauts
// embarqués, puis découvre les modèles distants.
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
	merge(merged, local)

	chat, tools, server := table(merged, "chat"), table(merged, "tools"), table(merged, "server")
	c := &Config{
		WebPort:        integer(chat["web_port"]),
		ServerPort:     integer(server["port"]),
		MaxIters:       integer(chat["max_iters"]),
		RequestTimeout: integer(chat["request_timeout"]),
		MaxRetries:     integer(chat["max_retries"]),
		DefaultModel:   text(chat["default_model"]),
		Workspace:      text(tools["workspace_dir"]),
		ReadFileMax:    integer(tools["read_file_max_bytes"]),
		Enabled:        strs(tools["enabled"]),
	}
	c.Remotes = discoverRemotes(root, strs(table(merged, "storage")["models_root"]), table(merged, "remote"))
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
func discoverRemotes(root string, roots []string, base map[string]any) []Remote {
	seen := map[string]bool{}
	var out []Remote
	for _, r := range roots {
		if !filepath.IsAbs(r) {
			r = filepath.Join(root, r)
		}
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
