// Commande go-loom : sert l'interface et l'API sur 127.0.0.1 (WEB-01). La racine de
// données est le dossier courant (config/local.toml, models/, var/).
package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/kv"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/media"
	"github.com/Tough-Respawn/go-loom/internal/memory"
	"github.com/Tough-Respawn/go-loom/internal/permissions"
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
	awake := runtime.NewStayAwake()
	// Monitors et serveurs de serve_and_check : tués à l'arrêt de go-loom (OUT-31, OUT-35).
	history := cfg.HistoryPath
	if !filepath.IsAbs(history) {
		history = filepath.Join(root, history)
	}
	monitors := tools.NewMonitorHub(filepath.Join(filepath.Dir(history), "logs", "monitors"))
	servers := tools.NewServers()
	defer monitors.StopAll()
	defer servers.StopAll()
	// Moteurs multimédia externes, lancés à la demande et tués avec go-loom (DEP-02) :
	// ComfyUI par couple (comfy_dir, comfy_port) (MOD-40), whisper-server (OUT-39).
	var engines media.Engines
	defer engines.StopAll()
	tr := cfg.Transcription
	whisperModel := tr.Model
	if !filepath.IsAbs(whisperModel) {
		whisperModel = filepath.Join(root, whisperModel)
	}
	whisper := &media.Whisper{Bin: tr.Bin, Model: whisperModel, Threads: tr.Threads, FFmpeg: tr.FFmpeg,
		LogPath: filepath.Join(root, "var", "logs", "whisper.log")}
	if whisper.Threads <= 0 {
		whisper.Threads = max(1, goruntime.NumCPU()/2) // cœurs physiques : mieux que tous les fils (banc 2026-11-29)
	}
	defer whisper.Stop()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		mgr.Stop()
		monitors.StopAll()
		servers.StopAll()
		engines.StopAll()
		whisper.Stop()
		os.Exit(0)
	}()

	timeout := time.Duration(cfg.RequestTimeout) * time.Second
	var models []web.Model
	hybrid := map[string]bool{}
	for _, l := range cfg.Locals {
		window := l.Context
		if window == 0 {
			window = cfg.Server.Context
		}
		slots := kv.Slots(cfg.Server.NParallel, l.CacheIsolation)
		hybrid[l.ID] = l.CacheIsolation // restore qui perd les checkpoints (CTX-24)
		models = append(models, web.Model{
			ID: l.ID, Name: l.ID, MaxTokens: cfg.MaxTokens, Strong: false, Extra: runtime.LocalExtra(),
			Local: true, Vision: l.Mmproj != "", Context: window, Slots: slots,
			// Le prefill local peut rester muet des minutes : lecture max(600, request_timeout) (MOD-32).
			Client: &llm.Client{BaseURL: mgr.URL(), APIKey: "loom-local", MaxRetries: cfg.MaxRetries,
				ConnectTimeout: timeout, ReadTimeout: max(600*time.Second, timeout)},
		})
	}
	for _, r := range cfg.Remotes {
		models = append(models, web.Model{
			ID: r.ID, Name: r.Model, MaxTokens: r.MaxTokens, Strong: r.Strong,
			Vision: r.Vision, Context: r.Context, ThinkingParam: r.ThinkingParam,
			PriceIn: r.PriceIn, PriceOut: r.PriceOut, PriceCached: r.PriceCached,
			Client: &llm.Client{BaseURL: r.BaseURL, APIKey: r.APIKey, MaxRetries: cfg.MaxRetries,
				ConnectTimeout: timeout, ReadTimeout: timeout},
		})
	}

	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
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
	if cfg.Memory.RecallSummarize && len(models) > 0 {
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
	// Modèles image et vidéo : choix du sélecteur, générés par ComfyUI (WEB-21, MOD-39 à MOD-43).
	sizes := map[string]int{}
	for _, l := range cfg.Locals {
		sizes[l.ID] = l.SizeMB
	}
	mediaOpts := &web.MediaOptions{RefinePrompt: prompts.ImageRefine(), UnloadLocal: mgr.Unload,
		RAMAvailableMB: media.RAMAvailableMB, LocalSizeMB: func(id string) int { return sizes[id] }}
	for _, m := range cfg.Media {
		mediaOpts.Add(web.MediaModel{Media: m, Engine: engines.For(m.ComfyDir, m.ComfyPort)})
	}

	// Outils construits par session, liés à son dossier de travail (WEB-31).
	browserOpts := func(env web.ToolEnv) tools.BrowserOptions { return tools.BrowserOptions{Offline: env.Private} }
	makers := map[string]func(web.ToolEnv) tools.Spec{
		// read_image : modèle vision seulement, sinon retiré du préfixe (OUT-20, voir newTools).
		"read_image": func(env web.ToolEnv) tools.Spec { return tools.ReadImage(env.Workspace, 10<<20) },
		"monitor":    func(env web.ToolEnv) tools.Spec { return monitors.Tool(env.SessionID, env.Workspace, env.Private) },
		"check_page": func(env web.ToolEnv) tools.Spec { return tools.CheckPage(env.Workspace, browserOpts(env)) },
		"serve_and_check": func(env web.ToolEnv) tools.Spec {
			return tools.ServeAndCheck(env.Workspace, servers, browserOpts(env))
		},
		"find_files":       func(env web.ToolEnv) tools.Spec { return tools.FindFiles(env.Workspace) },
		"search_text":      func(env web.ToolEnv) tools.Spec { return tools.SearchText(env.Workspace) },
		"list_dir":         func(env web.ToolEnv) tools.Spec { return tools.ListDir(env.Workspace) },
		"read_file":        func(env web.ToolEnv) tools.Spec { return tools.ReadFile(env.Workspace, cfg.ReadFileMax) },
		"code_outline":     func(env web.ToolEnv) tools.Spec { return tools.CodeOutline(env.Workspace) },
		"code_diagnostics": func(env web.ToolEnv) tools.Spec { return tools.CodeDiagnostics(env.Workspace) },
		"write_file": func(env web.ToolEnv) tools.Spec {
			return tools.WriteFile(env.Workspace, cfg.ReadFileMax, cfg.MaxTokens)
		},
		"append_file": func(env web.ToolEnv) tools.Spec {
			return tools.AppendFile(env.Workspace, cfg.ReadFileMax, cfg.MaxTokens)
		},
		"edit_file":   func(env web.ToolEnv) tools.Spec { return tools.EditFile(env.Workspace) },
		"format_code": func(env web.ToolEnv) tools.Spec { return tools.FormatCode(env.Workspace) },
		"run_shell": func(env web.ToolEnv) tools.Spec {
			return tools.RunShell(env.Workspace, shellTimeout, tools.ShellOptions{Offline: env.Private})
		},
		"calculate":    func(env web.ToolEnv) tools.Spec { return tools.Calculate(env.Workspace) },
		"current_date": func(web.ToolEnv) tools.Spec { return tools.CurrentDate(time.Now) },
		"web_search":   func(web.ToolEnv) tools.Spec { return tools.WebSearch(webCfg) },
		"fetch_url":    func(web.ToolEnv) tools.Spec { return tools.FetchURL(webCfg) },
		"watch_video": func(env web.ToolEnv) tools.Spec {
			return tools.WatchVideo(tools.VideoConfig{Workspace: env.Workspace, CacheDir: abs("var/cache/videos"), MaxChars: 24000, Web: webCfg,
				Transcribe: func(ctx context.Context, path string) ([]tools.Speech, string, error) {
					segs, lang, err := whisper.Transcribe(ctx, path)
					out := make([]tools.Speech, len(segs))
					for i, s := range segs {
						out[i] = tools.Speech(s)
					}
					return out, lang, err
				}})
		},
		"recall": func(env web.ToolEnv) tools.Spec {
			if env.Private { // SEC-22 : pas de résumé par un modèle en session privée
				return tools.Recall(mem, nil, cfg.Memory.RecallSummarizeThreshold)
			}
			return tools.Recall(mem, summarize, cfg.Memory.RecallSummarizeThreshold)
		},
		"remember": func(web.ToolEnv) tools.Spec { return tools.Remember(mem, identity) },
	}
	// Outils à mémoire de travail : un Work par session (todos, notes ; MEM-06).
	work := map[string]func(*tools.Work) tools.Spec{
		"manage_todos": tools.ManageTodos, "write_note": tools.WriteNote, "read_note": tools.ReadNote,
	}
	// Outils retirés d'une session privée et raison renvoyée au modèle (SEC-21, SEC-22).
	const offline = "session privée : cet outil enverrait des données hors de la machine, il est coupé. " +
		"Travaille avec ce qui est déjà sur la machine, ou dis à l'utilisateur ce qui manque."
	egress := map[string]string{
		"web_search": offline, "fetch_url": offline, "watch_video": offline,
		"remember": "session privée : la mémoire partagée est en lecture seule (recall reste permis), " +
			"rien de cette session n'y est écrit. Pour retenir quelque chose dans cette session, utilise write_note.",
	}
	var missing, available []string
	for _, name := range cfg.Enabled {
		if makers[name] == nil && work[name] == nil {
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
		w := &tools.Work{} // ponytail: todos et notes en mémoire, pas encore dans session.json (MEM-06)
		var cut []string
		blind := false
		for _, name := range env.Active {
			if env.Private && egress[name] != "" {
				cut = append(cut, name)
				continue
			}
			if name == "read_image" && !env.Vision {
				blind = true
				continue
			}
			if mk := makers[name]; mk != nil {
				specs = append(specs, mk(env))
			} else if wk := work[name]; wk != nil {
				specs = append(specs, wk(w))
			}
		}
		reg := tools.NewRegistryWith(tools.Options{DeferAll: cfg.DeferredTools}, specs...)
		for _, name := range cut { // schéma absent, raison renvoyée au modèle (SEC-21, SEC-22)
			reg.MarkUnavailable(name, egress[name])
		}
		if blind {
			reg.MarkUnavailable("read_image", tools.VisionUnavailable)
		}
		return reg
	}

	handler := web.New(web.Options{
		Models: models, DefaultModel: cfg.DefaultModel, NewTools: newTools,
		Available: available, Enabled: cfg.Enabled,
		PromptLocal: prompts.Local(), PromptStrong: prompts.Strong(),
		MaxIters: cfg.MaxIters, Log: os.Stderr,
		SessionsDir:  filepath.Join(filepath.Dir(abs(cfg.HistoryPath)), "sessions"),
		Workspace:    abs(cfg.Workspace),
		IdentitySoul: abs(cfg.Memory.SoulPath), IdentityUser: abs(cfg.Memory.UserPath), IdentityMemory: abs(cfg.Memory.MemoryMDPath),
		IdentityMaxTokens: cfg.IdentityMaxTokens, ProjectMaxTokens: cfg.ProjectMaxTokens,
		Reflect: cfg.ReflectEnabled, ReflectMinActions: cfg.ReflectMinActions, ReflectPrompt: prompts.Reflect(),
		LearnedSkillsDir: abs(cfg.LearnedSkillsDir),
		Media:            mediaOpts,
		SystemBlock:      tools.SystemBlock(),
		StopMonitors:     func(id string) { monitors.StopSession(id) },
		MonitorEvents: func(id string) []agent.MonitorEvent {
			var out []agent.MonitorEvent
			for _, e := range monitors.Drain(id) {
				out = append(out, agent.MonitorEvent(e))
			}
			return out
		},
		Ensure: mgr.Ensure,
		Permission: func(name string, args map[string]any) agent.Decision {
			d := permissions.Evaluate(cfg.Permissions, name, args)
			return agent.Decision{Action: d.Action, Reason: d.Reason}
		},
		StayAwake: func() func() { awake.Acquire(); return awake.Release },
		Remember: func(text, source string) error {
			mem.Remember(text, "episodic", source)
			return nil
		},
		Compact: func(msgs []map[string]any, system string, _ int) ([]map[string]any, int) {
			return agent.CompactManual(msgs, system)
		},
		SoulOptions: web.SoulOptions{MemoryDB: abs(cfg.Memory.DBPath), UserSkillsDir: abs(cfg.UserSkillsDir)},
		CacheOptions: web.CacheOptions{
			Slots: &kv.Cache{Root: strings.TrimSuffix(mgr.URL(), "/v1"), Dir: filepath.Join(root, "var", "cache", "slots"),
				SlotKV: cfg.SlotKV, HotResume: cfg.HotResume, RestoreSafe: cfg.RestoreSafe, Console: os.Stdout,
				Hybrid: func(id string) bool { return hybrid[id] }},
			LocalReady: func() bool { return mgr.State().Reachable },
			// ponytail: réglages lus au démarrage ; relus à chaud avec la console de config (WEB-56).
			KeepWarm: func() (bool, time.Duration) {
				return cfg.KeepWarmEnabled, time.Duration(cfg.KeepWarmInterval) * time.Second
			},
		},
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
