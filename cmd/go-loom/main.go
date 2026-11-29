// Commande go-loom : sert l'interface et l'API sur 127.0.0.1 (WEB-01). La racine de
// données est le dossier courant (config/local.toml, models/).
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/memory"
	"github.com/Tough-Respawn/go-loom/internal/prompts"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
	"github.com/Tough-Respawn/go-loom/internal/searxng"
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
	if len(os.Args) > 1 && os.Args[1] == "searxng" { // MOD-45
		os.Exit((&searxng.Manager{Root: root, Out: os.Stdout}).Main(os.Args[2:]))
	}
	cfg, err := config.Load(root)
	if err != nil {
		return fmt.Errorf("[loom] config illisible : %w", err)
	}
	for _, line := range cfg.Ignored {
		fmt.Fprintln(os.Stderr, line)
	}
	// ponytail: l'installation guidée d'une machine vierge (WEB-01, MOD-29) vient
	// avec la vague installation.
	if len(cfg.Locals) == 0 && len(cfg.Remotes) == 0 {
		return fmt.Errorf("[loom] Binaire llama-server ou modèle manquant : aucun modèle sous les racines %q (attendu : <racine>/local/text/<id>/model.toml ou <racine>/remote/<id>/model.toml)", cfg.ModelsRoots)
	}

	// Serveur llama.cpp local : rien n'est lancé avant le premier Ensure ; il meurt
	// avec go-loom (Job Object, Pdeathsig) et à Ctrl+C (DEP-02).
	mgr := runtime.New(root, cfg.Server, cfg.Locals)
	defer mgr.Stop()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		mgr.Stop()
		os.Exit(0)
	}()

	timeout := time.Duration(cfg.RequestTimeout) * time.Second
	var models []web.Model
	for _, l := range cfg.Locals {
		models = append(models, web.Model{
			ID: l.ID, Name: l.ID, MaxTokens: cfg.MaxTokens, Strong: false, Extra: runtime.LocalExtra(),
			// Le prefill local peut rester muet des minutes : lecture max(600, request_timeout) (MOD-32).
			Client: &llm.Client{BaseURL: mgr.URL(), APIKey: "loom-local", MaxRetries: cfg.MaxRetries,
				ConnectTimeout: timeout, ReadTimeout: max(600*time.Second, timeout)},
		})
	}
	for _, r := range cfg.Remotes {
		models = append(models, web.Model{
			ID: r.ID, Name: r.Model, MaxTokens: r.MaxTokens, Strong: r.Strong,
			Client: &llm.Client{BaseURL: r.BaseURL, APIKey: r.APIKey, MaxRetries: cfg.MaxRetries,
				ConnectTimeout: timeout, ReadTimeout: timeout},
		})
	}

	workspace := cfg.Workspace
	if !filepath.IsAbs(workspace) {
		workspace = filepath.Join(root, workspace)
	}
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(root, p)
	}
	mem, err := memory.Open(cfg.Memory.Provider, abs(cfg.Memory.DBPath))
	if err != nil {
		return fmt.Errorf("[loom] mémoire illisible : %w", err)
	}
	identity := tools.IdentityPaths{Memory: abs(cfg.Memory.MemoryMDPath), User: abs(cfg.Memory.UserPath), Soul: abs(cfg.Memory.SoulPath)}
	var summarize tools.Summarizer
	if cfg.Memory.RecallSummarize {
		m := models[0]
		for _, x := range models {
			if x.ID == cfg.DefaultModel {
				m = x
			}
		}
		// ponytail: thinking non coupé (extra nil) ; dépend du profil du modèle (MOD).
		summarize = tools.RecallSummarizer(m.Client, m.Name, nil)
	}
	ws := cfg.WebSearch
	webCfg := tools.DefaultWebConfig()
	webCfg.Backend, webCfg.SearxngURL, webCfg.TavilyKey, webCfg.MaxResults = ws.Backend, ws.SearxngURL, ws.TavilyKey, ws.MaxResults
	webCfg.HTTPTimeout, webCfg.FetchTotal = time.Duration(ws.HTTPTimeout)*time.Second, time.Duration(ws.FetchTotalTimeout)*time.Second
	webCfg.FetchPages, webCfg.MaxCharsPerPage, webCfg.FetchMaxBytes = ws.FetchPages, ws.MaxCharsPerPage, ws.FetchMaxBytes
	webCfg.EnsureSearxng = (&searxng.Manager{Root: root}).EnsureRunning

	shellTimeout := time.Duration(cfg.ShellTimeout) * time.Second
	// ponytail: read_image absent tant que la session ne connaît pas la vision du modèle
	// (tools.ReadImage + Registry.MarkUnavailable(VisionUnavailable), OUT-20).
	makers := map[string]func() tools.Spec{
		"find_files":       func() tools.Spec { return tools.FindFiles(workspace) },
		"search_text":      func() tools.Spec { return tools.SearchText(workspace) },
		"list_dir":         func() tools.Spec { return tools.ListDir(workspace) },
		"read_file":        func() tools.Spec { return tools.ReadFile(workspace, cfg.ReadFileMax) },
		"code_outline":     func() tools.Spec { return tools.CodeOutline(workspace) },
		"code_diagnostics": func() tools.Spec { return tools.CodeDiagnostics(workspace) },
		"write_file":       func() tools.Spec { return tools.WriteFile(workspace, cfg.ReadFileMax, cfg.MaxTokens) },
		"append_file":      func() tools.Spec { return tools.AppendFile(workspace, cfg.ReadFileMax, cfg.MaxTokens) },
		"edit_file":        func() tools.Spec { return tools.EditFile(workspace) },
		"format_code":      func() tools.Spec { return tools.FormatCode(workspace) },
		"run_shell":        func() tools.Spec { return tools.RunShell(workspace, shellTimeout, tools.ShellOptions{}) },
		"calculate":        func() tools.Spec { return tools.Calculate(workspace) },
		"current_date":     func() tools.Spec { return tools.CurrentDate(time.Now) },
		"web_search":       func() tools.Spec { return tools.WebSearch(webCfg) },
		"fetch_url":        func() tools.Spec { return tools.FetchURL(webCfg) },
		"watch_video": func() tools.Spec {
			return tools.WatchVideo(tools.VideoConfig{Workspace: workspace, CacheDir: abs("var/cache/videos"), MaxChars: 24000, Web: webCfg})
		},
		"recall":   func() tools.Spec { return tools.Recall(mem, summarize, cfg.Memory.RecallSummarizeThreshold) },
		"remember": func() tools.Spec { return tools.Remember(mem, identity) },
	}
	// Outils à mémoire de travail : un Work par session (todos, notes ; MEM-06).
	work := map[string]func(*tools.Work) tools.Spec{
		"manage_todos": tools.ManageTodos, "write_note": tools.WriteNote, "read_note": tools.ReadNote,
	}
	var missing []string
	for _, name := range cfg.Enabled {
		if makers[name] == nil && work[name] == nil {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "[go-loom] outils pas encore portés, ignorés : %s\n", strings.Join(missing, ", "))
	}
	newTools := func() *tools.Registry {
		var specs []tools.Spec
		w := &tools.Work{}
		for _, name := range cfg.Enabled {
			if mk := makers[name]; mk != nil {
				specs = append(specs, mk())
			} else if wk := work[name]; wk != nil {
				specs = append(specs, wk(w))
			}
		}
		return tools.NewRegistryWith(tools.Options{DeferAll: cfg.DeferredTools}, specs...)
	}

	handler := web.New(web.Options{
		Models: models, DefaultModel: cfg.DefaultModel, NewTools: newTools,
		PromptLocal: prompts.Local(), PromptStrong: prompts.Strong(),
		MaxIters: cfg.MaxIters, Log: os.Stderr,
	})
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.WebPort))
	if err != nil {
		return err
	}
	if w := cfg.ContextWarning(); w != "" {
		fmt.Println(w)
	}
	fmt.Printf("[loom-chat] http://127.0.0.1:%d/  (modèle: http://127.0.0.1:%d/v1)\n", cfg.WebPort, cfg.ServerPort)
	return http.Serve(ln, handler)
}
