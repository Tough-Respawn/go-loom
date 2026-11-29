// Commande go-loom : sert l'interface et l'API sur 127.0.0.1 (WEB-01). La racine de
// données est le dossier courant (config/local.toml, models/, var/).
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/prompts"
	"github.com/Tough-Respawn/go-loom/internal/tools"
	"github.com/Tough-Respawn/go-loom/internal/web"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	cfg, err := config.Load(root)
	if err != nil {
		return fmt.Errorf("[loom] config illisible : %w", err)
	}
	// ponytail: modèles distants seulement ; le serveur llama.cpp local géré et
	// l'installation guidée (WEB-01, MOD-09) viennent dans une tranche suivante.
	if len(cfg.Remotes) == 0 {
		return fmt.Errorf("[loom] Binaire llama-server ou modèle manquant")
	}
	timeout := time.Duration(cfg.RequestTimeout) * time.Second
	models := make([]web.Model, len(cfg.Remotes))
	for i, r := range cfg.Remotes {
		models[i] = web.Model{
			ID: r.ID, Name: r.Model, MaxTokens: r.MaxTokens, Strong: r.Strong,
			Client: &llm.Client{BaseURL: r.BaseURL, APIKey: r.APIKey, MaxRetries: cfg.MaxRetries,
				ConnectTimeout: timeout, ReadTimeout: timeout},
		}
	}

	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(root, p)
	}
	makers := map[string]func(web.ToolEnv) tools.Spec{
		"list_dir":  func(env web.ToolEnv) tools.Spec { return tools.ListDir(env.Workspace) },
		"read_file": func(env web.ToolEnv) tools.Spec { return tools.ReadFile(env.Workspace, cfg.ReadFileMax) },
	}
	var missing, available []string
	for _, name := range cfg.Enabled {
		if makers[name] == nil {
			missing = append(missing, name)
		} else {
			available = append(available, name)
		}
	}
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "[go-loom] outils pas encore portés, ignorés : %s\n", strings.Join(missing, ", "))
	}
	// Outils d'un tour : ceux que la session a activés, liés à son dossier de travail.
	newTools := func(env web.ToolEnv) *tools.Registry {
		var specs []tools.Spec
		for _, name := range env.Active {
			if mk := makers[name]; mk != nil {
				specs = append(specs, mk(env))
			}
		}
		return tools.NewRegistry(specs...)
	}

	handler := web.New(web.Options{
		Models: models, DefaultModel: cfg.DefaultModel, NewTools: newTools,
		Available: available, Enabled: cfg.Enabled,
		PromptLocal: prompts.Local(), PromptStrong: prompts.Strong(),
		MaxIters: cfg.MaxIters, Log: os.Stderr,
		SessionsDir:  filepath.Join(filepath.Dir(abs(cfg.HistoryPath)), "sessions"),
		Workspace:    abs(cfg.Workspace),
		IdentitySoul: abs(cfg.SoulPath), IdentityUser: abs(cfg.UserPath), IdentityMemory: abs(cfg.MemoryPath),
		IdentityMaxTokens: cfg.IdentityMaxTokens, ProjectMaxTokens: cfg.ProjectMaxTokens,
		Reflect: cfg.ReflectEnabled, ReflectMinActions: cfg.ReflectMinActions, ReflectPrompt: prompts.Reflect(),
		LearnedSkillsDir: abs(cfg.LearnedSkillsDir),
	})
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.WebPort))
	if err != nil {
		return err
	}
	fmt.Printf("[loom-chat] http://127.0.0.1:%d/  (modèle: http://127.0.0.1:%d/v1)\n", cfg.WebPort, cfg.ServerPort)
	return http.Serve(ln, handler)
}
