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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/delegate"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/install"
	"github.com/Tough-Respawn/go-loom/internal/kv"
	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/mcp"
	"github.com/Tough-Respawn/go-loom/internal/media"
	"github.com/Tough-Respawn/go-loom/internal/memory"
	"github.com/Tough-Respawn/go-loom/internal/permissions"
	"github.com/Tough-Respawn/go-loom/internal/plugins"
	"github.com/Tough-Respawn/go-loom/internal/prompts"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
	"github.com/Tough-Respawn/go-loom/internal/searxng"
	"github.com/Tough-Respawn/go-loom/internal/skills"
	"github.com/Tough-Respawn/go-loom/internal/tools"
	"github.com/Tough-Respawn/go-loom/internal/web"
	"github.com/Tough-Respawn/go-loom/internal/workflow"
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
	// WEB-01 : titre de la console Windows.
	setConsoleTitle()
	if len(os.Args) > 1 && os.Args[1] == "searxng" { // MOD-45
		os.Exit((&searxng.Manager{Root: root, Out: os.Stdout}).Main(os.Args[2:]))
	}
	setup := func(yes bool) int { // installeur guidé (CAL-01, CAL-02)
		return (&install.Setup{Root: root, In: os.Stdin, Out: os.Stdout, Yes: yes, GOOS: goruntime.GOOS, Arch: llamacpp.Arch(goruntime.GOARCH)}).Run()
	}
	if len(os.Args) > 1 && os.Args[1] == "setup" {
		os.Exit(setup(len(os.Args) > 2 && os.Args[2] == "--yes"))
	}
	for _, line := range config.MigrateLegacy(root) { // distants hérités de Loom (MOD-31)
		fmt.Fprintln(os.Stderr, line)
	}
	cfg, err := config.Load(root)
	if err != nil {
		return fmt.Errorf("[loom] config illisible : %w", err)
	}
	pluginStore := &plugins.Store{Root: filepath.Join(root, cfg.PluginsRoot)}
	if filepath.IsAbs(cfg.PluginsRoot) {
		pluginStore.Root = cfg.PluginsRoot
	}
	if len(os.Args) > 1 && os.Args[1] == "plugins" { // EXT-20 : administration du store
		os.Exit(plugins.Main(os.Args[2:], pluginStore.Root, os.Stdout))
	}
	for _, line := range cfg.Ignored {
		fmt.Fprintln(os.Stderr, line)
	}
	// Machine à installer (binaire introuvable ou aucun local) et aucun distant : un
	// distant suffit pour discuter (CAL-01, MOD-29).
	if install.NeedsSetup(cfg) && len(cfg.Remotes) == 0 {
		if !runtime.IsTerminal(os.Stdin) { // NUL et /dev/null ne sont pas des terminaux
			return fmt.Errorf("[loom] Binaire llama-server ou modèle manquant — lance '%s' pour l'installation guidée (racines des modèles : %q).", llamacpp.SetupCommand, cfg.ModelsRoots)
		}
		fmt.Println("[loom] Premier lancement : installation guidée…")
		setup(false)
		if cfg, err = config.Load(root); err != nil {
			return fmt.Errorf("[loom] config illisible : %w", err)
		}
		if install.NeedsSetup(cfg) && len(cfg.Remotes) == 0 {
			return fmt.Errorf("[loom] Configuration incomplète — relance '%s' (ou complète config/local.toml à la main).", llamacpp.SetupCommand)
		}
	}

	// Serveur llama.cpp local : rien n'est lancé avant le premier Ensure ; il meurt
	// avec go-loom (Job Object, Pdeathsig) et à Ctrl+C (DEP-02).
	mgr := runtime.New(root, cfg.Server, cfg.Locals)
	defer mgr.Stop()
	// Serveurs MCP : lancés à la première construction d'un registre, fermés à l'arrêt (EXT-22).
	var servers []mcp.Server
	for _, s := range cfg.MCPServers {
		servers = append(servers, mcp.Server{Name: s.Name, Command: s.Command, Args: s.Args, Env: s.Env,
			Timeout: time.Duration(s.TimeoutS * float64(time.Second)), Trusted: s.Trusted,
			Transport: s.Transport, URL: s.URL, Headers: s.Headers}) // http : signalé indisponible (CFG-11)
	}
	hub := &mcp.Hub{Servers: servers, Log: os.Stderr}
	defer hub.Close()
	awake := runtime.NewStayAwake()
	// Monitors et serveurs de serve_and_check : tués à l'arrêt de go-loom (OUT-31, OUT-35).
	history := cfg.HistoryPath
	if !filepath.IsAbs(history) {
		history = filepath.Join(root, history)
	}
	monitors := tools.NewMonitorHub(filepath.Join(filepath.Dir(history), "logs", "monitors"))
	checkServers := tools.NewServers() // serveurs lancés par serve_and_check (OUT-35)
	defer monitors.StopAll()
	defer checkServers.StopAll()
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
	// Poids manquants téléchargés au lancement, garde-éveil tenu (MOD-05).
	mgr.Fetch, mgr.Awake = (&hf.Client{}).Ensure, awake
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	exit := func() { // Ctrl+C ou fenêtre liée fermée (WEB-02)
		shutdown([]func(){monitors.StopAll, checkServers.StopAll, engines.StopAll, whisper.Stop, hub.Close,
			func() { mgr.Stop() }}, 5*time.Second, sig)
		os.Exit(0)
	}
	go func() { <-sig; exit() }()

	// Catalogue du sélecteur, reconstruit à chaud après un ajout ou une édition (WEB-48 à WEB-50).
	var hybrid sync.Map // id local -> restore qui perd les checkpoints (CTX-24), lu par le cache KV
	var sizes sync.Map  // id local -> config.Local, pour la garde RAM des modèles image (MOD-43)
	// liveModels : dernier catalogue construit ; délégation et workflows le relisent à chaque
	// appel (un modèle ajouté à chaud sert aussi aux ouvriers).
	var live atomic.Pointer[[]web.Model]
	liveModels := func() []web.Model { return *live.Load() }
	build := func(cfg *config.Config) []web.Model {
		timeout := time.Duration(cfg.RequestTimeout) * time.Second
		var models []web.Model
		for _, l := range cfg.Locals {
			window := l.Context
			if window == 0 {
				window = cfg.Server.Context
			}
			slots := kv.Slots(cfg.Server.NParallel, l.CacheIsolation)
			hybrid.Store(l.ID, l.CacheIsolation)
			sizes.Store(l.ID, l)
			models = append(models, web.Model{
				ID: l.ID, Name: l.ID, MaxTokens: cfg.MaxTokens, Strong: false, Extra: runtime.LocalExtra(),
				Local: true, Vision: l.Mmproj != "", Context: window, Slots: slots,
				// Le prefill local peut rester muet des minutes : lecture max(600, request_timeout) (MOD-32).
				Client: &llm.Client{BaseURL: mgr.URL(), APIKey: "loom-local", MaxRetries: cfg.MaxRetries,
					ConnectTimeout: timeout, ReadTimeout: max(600*time.Second, timeout)},
			})
		}
		for _, r := range cfg.Remotes {
			window := r.Context // sans `context`, repli sur [server] context (MOD-35)
			if window == 0 {
				window = cfg.Server.Context
			}
			models = append(models, web.Model{
				ID: r.ID, Name: r.Model, MaxTokens: r.MaxTokens, Strong: r.Strong,
				Vision: r.Vision, Context: window, ThinkingParam: r.ThinkingParam,
				PriceIn: r.PriceIn, PriceOut: r.PriceOut, PriceCached: r.PriceCached,
				Client: &llm.Client{BaseURL: r.BaseURL, APIKey: r.APIKey, MaxRetries: cfg.MaxRetries,
					ConnectTimeout: timeout, ReadTimeout: timeout},
			})
		}
		return models
	}
	// current : dernière config chargée. catalogue reçoit chaque config relue (démarrage,
	// modèles, console WEB-56) et la publie : réglages lus à chaud sans copie figée.
	var current atomic.Pointer[config.Config]
	catalogue := func(cfg *config.Config) []web.Model {
		ms := build(cfg)
		live.Store(&ms)
		current.Store(cfg)
		return ms
	}
	models := catalogue(cfg)
	admin := newAdmin(root, cfg, mgr, catalogue, func() func() { awake.Acquire(); return awake.Release })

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
	if cfg.Memory.RecallSummarize { // modèle relu à chaque appel : le catalogue change à chaud
		summarize = func(query string, hits []memory.Hit) (string, error) {
			ms := liveModels()
			if len(ms) == 0 {
				return "", fmt.Errorf("aucun modèle") // recall rend alors les souvenirs bruts
			}
			m := ms[0]
			for _, x := range ms {
				if x.ID == cfg.DefaultModel {
					m = x
				}
			}
			// ponytail: thinking non coupé (extra nil) ; dépend du profil du modèle (MOD).
			return tools.RecallSummarizer(m.Client, m.Name, nil)(query, hits)
		}
	}
	ws := cfg.WebSearch
	webCfg := tools.DefaultWebConfig()
	webCfg.Backend, webCfg.SearxngURL, webCfg.TavilyKey, webCfg.MaxResults = ws.Backend, ws.SearxngURL, ws.TavilyKey, ws.MaxResults
	webCfg.HTTPTimeout, webCfg.FetchTotal = time.Duration(ws.HTTPTimeout)*time.Second, time.Duration(ws.FetchTotalTimeout)*time.Second
	webCfg.FetchPages, webCfg.MaxCharsPerPage, webCfg.FetchMaxBytes = ws.FetchPages, ws.MaxCharsPerPage, ws.FetchMaxBytes
	webCfg.EnsureSearxng = (&searxng.Manager{Root: root}).EnsureRunning
	shellTimeout := time.Duration(cfg.ShellTimeout) * time.Second
	// Modèles image et vidéo : choix du sélecteur, générés par ComfyUI (WEB-21, MOD-39 à MOD-43).
	mediaOpts := &web.MediaOptions{RefinePrompt: prompts.ImageRefine(), UnloadLocal: mgr.Unload,
		RAMAvailableMB: media.RAMAvailableMB, LocalSizeMB: func(id string) int {
			v, _ := sizes.Load(id)
			if l, ok := v.(config.Local); ok {
				return mgr.ResidentMB(l) // l'engram lu sur le disque ne prend pas de RAM
			}
			return 0
		}}
	for _, m := range cfg.Media {
		mediaOpts.Add(web.MediaModel{Media: m, Engine: engines.For(m.ComfyDir, m.ComfyPort)})
	}

	browserOpts := func(env web.ToolEnv) tools.BrowserOptions { return tools.BrowserOptions{Offline: env.Private} }
	skillStore := &skills.Store{LoomDir: abs(cfg.SkillsDir), UserDir: abs(cfg.UserSkillsDir), LearnedDir: abs(cfg.LearnedSkillsDir)}
	if err := skillStore.Materialize(); err != nil { // EXT-11 : skills livrés sur une installation neuve
		fmt.Fprintf(os.Stderr, "[go-loom] skills livrés non écrits dans %s : %v\n", skillStore.LoomDir, err)
	}
	skillStore.Plugins = func() []skills.PluginSkills { // EXT-02 : skills des plugins installés, relus à chaque appel
		var out []skills.PluginSkills
		for _, p := range pluginStore.Discover() {
			out = append(out, skills.PluginSkills{Name: p.Name, Files: p.Skills})
		}
		return out
	}

	// Outils construits par session, liés à son dossier de travail (WEB-31).
	var toolNames []string // tous les outils connus : use_skill y reconnaît un outil pris pour un skill
	makers := map[string]func(web.ToolEnv) tools.Spec{
		// read_image : modèle vision seulement, sinon retiré du préfixe (OUT-20, voir newTools).
		"read_image": func(env web.ToolEnv) tools.Spec { return tools.ReadImage(env.Workspace, 10<<20) },
		"monitor":    func(env web.ToolEnv) tools.Spec { return monitors.Tool(env.SessionID, env.Workspace, env.Private) },
		"check_page": func(env web.ToolEnv) tools.Spec { return tools.CheckPage(env.Workspace, browserOpts(env)) },
		"serve_and_check": func(env web.ToolEnv) tools.Spec {
			return tools.ServeAndCheck(env.Workspace, checkServers, browserOpts(env))
		},
		"find_files":       func(env web.ToolEnv) tools.Spec { return tools.FindFiles(env.Workspace) },
		"search_text":      func(env web.ToolEnv) tools.Spec { return tools.SearchText(env.Workspace, cfg.Rg) },
		"list_dir":         func(env web.ToolEnv) tools.Spec { return tools.ListDir(env.Workspace) },
		"read_file":        func(env web.ToolEnv) tools.Spec { return tools.ReadFile(env.Workspace, cfg.ReadFileMax) },
		"code_outline":     func(env web.ToolEnv) tools.Spec { return tools.CodeOutline(env.Workspace) },
		"code_diagnostics": func(env web.ToolEnv) tools.Spec { return tools.CodeDiagnostics(env.Workspace) },
		"write_file": func(env web.ToolEnv) tools.Spec {
			return tools.WriteFile(env.Workspace, cfg.ReadFileMax, current.Load().MaxTokens)
		},
		"append_file": func(env web.ToolEnv) tools.Spec {
			return tools.AppendFile(env.Workspace, cfg.ReadFileMax, current.Load().MaxTokens)
		},
		"edit_file":   func(env web.ToolEnv) tools.Spec { return tools.EditFile(env.Workspace) },
		"format_code": func(env web.ToolEnv) tools.Spec { return tools.FormatCode(env.Workspace) },
		"run_shell": func(env web.ToolEnv) tools.Spec {
			return tools.RunShell(env.Workspace, shellTimeout, tools.ShellOptions{Offline: env.Private})
		},
		"run_python": func(env web.ToolEnv) tools.Spec { // l'environnement Python du bac à sable de la session
			return tools.RunPython(env.Workspace, env.Scratch, shellTimeout, tools.PythonOptions{Offline: env.Private})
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
		"use_skill": func(env web.ToolEnv) tools.Spec { // EXT-04 : skills actifs de la session, relus à chaque appel
			return skills.UseSkill(func() []skills.Skill {
				return skills.Effective(skillStore.All(), env.DisabledSkills, env.SkillOverrides)
			}, toolNames)
		},
	}
	// Outils à mémoire de travail : todos et notes de la session (MEM-06).
	work := map[string]func(tools.EditWork) tools.Spec{
		"manage_todos": tools.ManageTodos, "write_note": tools.WriteNote, "read_note": tools.ReadNote,
	}
	// Session privée : la mémoire partagée est en lecture seule (SEC-22).
	const rememberPrivate = "session privée : la mémoire partagée est en lecture seule (recall reste permis), " +
		"rien de cette session n'y est écrit. Pour retenir quelque chose dans cette session, utilise write_note."
	// Un outil MCP de serveur de confiance ne demande pas confirmation (EXT-25).
	permission := hub.Permission(func(name string, args map[string]any) agent.Decision {
		d := permissions.Evaluate(current.Load().Permissions, name, args) // relue à chaud (WEB-56)
		return agent.Decision{Action: d.Action, Reason: d.Reason}
	})
	// mcpSpecs rend les outils MCP d'un registre et les outils indisponibles avec leur
	// cause ; session privée : tous coupés (EXT-24, EXT-27, EXT-34).
	mcpSpecs := func(env web.ToolEnv) ([]tools.Spec, map[string]string) {
		if len(servers) == 0 {
			return nil, nil
		}
		specs, gone := hub.Build()
		if !env.Private {
			return specs, gone
		}
		var names []string
		for _, s := range specs {
			names = append(names, s.Name)
		}
		for n := range gone {
			names = append(names, n)
		}
		return nil, delegate.PrivateUnavailable(names)
	}

	// Session privée : outils réseau, MCP, run_workflow et remember coupés avec leur message
	// (SEC-21, SEC-22, EXT-34).
	privateCut := func(env web.ToolEnv) map[string]string {
		if !env.Private {
			return nil
		}
		cut := delegate.PrivateUnavailable(env.Active)
		if slices.Contains(env.Active, "remember") {
			cut["remember"] = rememberPrivate
		}
		return cut
	}
	markCut := func(reg *tools.Registry, cut map[string]string) *tools.Registry {
		for name, msg := range cut {
			reg.MarkUnavailable(name, msg)
		}
		return reg
	}

	// Délégation (EXT-29 à EXT-44, MOD-38) : l'ouvrier reçoit les outils actifs de la
	// session (les décochés restent absents) moins ceux réservés au fil principal.
	subSystem := prompts.Subagent() + "\n\n" + tools.SystemBlock()
	tiers := func() []delegate.Model {
		var out []delegate.Model
		for _, m := range liveModels() {
			out = append(out, delegate.Model{ID: m.ID, Name: m.Name, Client: m.Client, Extra: m.Extra, Remote: !m.Local,
				Strong: m.Strong, MaxTokens: m.MaxTokens, Context: m.Context, Vision: m.Vision})
		}
		return out
	}
	// OUT-48 : exclus de tout ouvrier ; les outils de session, seulement sans session.
	workerExcluded := map[string]bool{"dispatch_agent": true, "run_workflow": true, "manage_todos": true, "list_plugins": true,
		"add_marketplace": true, "install_plugin": true, "monitor": true}
	sessionOnly := map[string]bool{"write_note": true, "read_note": true, "recall": true, "remember": true, "use_skill": true}
	runnerFor := func(env web.ToolEnv) *delegate.Runner {
		cur := current.Load()
		return &delegate.Runner{Models: tiers(), Session: env.Model, Chain: cfg.DispatchModels, Private: env.Private,
			SessionID: env.SessionID, System: subSystem, MaxTokens: cur.MaxTokens, Context: cur.Server.Context,
			Permission: permission,
			Tools: func(cancel <-chan struct{}, vision bool, extra ...tools.Spec) *tools.Registry {
				var specs []tools.Spec
				cut := privateCut(env)
				blind := false
				for _, name := range env.Active {
					switch {
					case workerExcluded[name] || cut[name] != "" || env.SessionID == "" && sessionOnly[name]:
					case name == "read_image" && !vision: // EXT-30 : modèle vision seulement
						blind = true
					case name == "run_shell": // EXT-44 : l'annulation de l'ouvrier tue sa commande
						specs = append(specs, tools.RunShell(env.Workspace, shellTimeout, tools.ShellOptions{Offline: env.Private, Cancel: cancel}))
					case name == "run_python":
						specs = append(specs, tools.RunPython(env.Workspace, env.Scratch, shellTimeout, tools.PythonOptions{Offline: env.Private, Cancel: cancel}))
					case makers[name] != nil:
						specs = append(specs, makers[name](env))
					case work[name] != nil && env.Work != nil: // notes de la session, sous son verrou (MEM-06)
						s := work[name](env.Work)
						if name == "write_note" {
							s = tools.AppendOnlyNotes(s) // jamais d'effacement des notes du parent
						}
						specs = append(specs, s)
					}
				}
				ext, gone := mcpSpecs(env) // EXT-30 : les outils MCP aussi
				specs = append(append(specs, ext...), extra...)
				reg := markCut(markCut(tools.NewRegistryWith(tools.Options{DeferAll: cfg.DeferredTools}, specs...), cut), gone)
				if blind {
					reg.MarkUnavailable("read_image", tools.VisionUnavailable)
				}
				return reg
			}}
	}
	makers["dispatch_agent"] = func(env web.ToolEnv) tools.Spec { return delegate.Dispatch(runnerFor(env)) }
	for name, spec := range plugins.Tools(pluginStore) { // EXT-19 : hors des outils activés par défaut
		makers[name] = func(web.ToolEnv) tools.Spec { return spec }
	}
	makers["run_workflow"] = func(env web.ToolEnv) tools.Spec { // EXT-47 : 1 agent à la fois en local (EXT-37)
		remote := true
		for _, m := range liveModels() {
			if m.ID == env.Model {
				remote = !m.Local
			}
		}
		return workflow.Tool(workflow.Config{Runner: runnerFor(env), Workspace: env.Workspace, Remote: remote})
	}
	for name := range makers {
		toolNames = append(toolNames, name)
	}
	for name := range work {
		toolNames = append(toolNames, name)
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
	for _, name := range []string{"list_plugins", "add_marketplace", "install_plugin"} { // activables par /tools (EXT-19)
		if !slices.Contains(available, name) {
			available = append(available, name)
		}
	}
	// Outils d'un tour : ceux que la session a activés, liés à son dossier de travail.
	newTools := func(env web.ToolEnv) *tools.Registry {
		var specs []tools.Spec
		edit := env.Work // todos et notes de la session, dans session.json (MEM-06)
		if edit == nil {
			edit = (&tools.Work{}).Edit // amorçage du cache : schémas seulement
		}
		cut := privateCut(env)
		blind := false
		for _, name := range env.Active {
			if cut[name] != "" {
				continue
			}
			if name == "read_image" && !env.Vision { // OUT-20 : seulement pour un modèle qui voit
				blind = true
				continue
			}
			if mk := makers[name]; mk != nil {
				specs = append(specs, mk(env))
			} else if wk := work[name]; wk != nil {
				specs = append(specs, wk(edit))
			}
		}
		ext, gone := mcpSpecs(env)
		reg := markCut(markCut(tools.NewRegistryWith(tools.Options{DeferAll: cfg.DeferredTools}, append(specs, ext...)...), cut), gone)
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
		IdentityMaxTokens: cfg.IdentityMaxTokens, ProjectMaxTokens: cfg.ProjectMaxTokens, KeepRecent: cfg.KeepRecentMessages,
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
		Admin:      admin,
		SkillStore: skillStore, Skills: skillStore.Catalog, SkillNames: skillStore.Names,
		Ensure:          mgr.Ensure,
		Permission:      permission, // même politique pour le fil principal et ses ouvriers (EXT-31)
		CancelSubagents: func(sid string) { delegate.Default.CancelSession(sid) },
		CancelSubagent:  delegate.Default.Request,
		StayAwake:       func() func() { awake.Acquire(); return awake.Release },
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
				Hybrid: func(id string) bool { v, _ := hybrid.Load(id); b, _ := v.(bool); return b }},
			LocalReady: func() bool { return mgr.State().Reachable },
			KeepWarm: func() (bool, time.Duration) { // relus à chaud (WEB-56)
				c := current.Load()
				return c.KeepWarmEnabled, time.Duration(c.KeepWarmInterval) * time.Second
			},
		},
	})
	addr, err := listenAddr(os.Getenv("LOOM_LISTEN_HOST"), cfg.WebPort)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") { // conteneur seulement (DEP-03)
		fmt.Printf("[loom] écoute sur %s (LOOM_LISTEN_HOST) : ne publier le port que sur 127.0.0.1 de l'hôte\n", addr)
	}
	if w := cfg.ContextWarning(); w != "" {
		fmt.Println(w)
	}
	fmt.Printf("[loom-chat] http://127.0.0.1:%d/  (modèle: http://127.0.0.1:%d/v1)\n", cfg.WebPort, cfg.ServerPort)
	if slices.Contains(os.Args[1:], "--app") || cfg.AppWindow { // WEB-02
		go openAppWindow(browserPath(cfg.Browser), fmt.Sprintf("http://127.0.0.1:%d/", cfg.WebPort),
			filepath.Join(root, "var", "browser-profile"), os.Stdout, func() {
				fmt.Println("[loom] fenêtre d'application fermée : arrêt de go-loom")
				exit()
			})
	}
	return http.Serve(ln, handler)
}

// listenAddr rend l'adresse d'écoute : 127.0.0.1 (WEB-01), ou l'IP de LOOM_LISTEN_HOST,
// posée par le compose.yaml pour un conteneur dont le port n'est publié que sur
// 127.0.0.1 de l'hôte (DEP-03). Le contrôle d'hôte (WEB-60) reste actif dans tous les cas.
func listenAddr(env string, port int) (string, error) {
	host := "127.0.0.1"
	if env != "" {
		if net.ParseIP(env) == nil {
			return "", fmt.Errorf("[loom] LOOM_LISTEN_HOST=%q : adresse IP attendue (0.0.0.0 en conteneur)", env)
		}
		host = env
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// shutdown exécute les arrêts dans l'ordre, au plus `wait` ou jusqu'à un second signal :
// mgr.Stop attend la fin d'un téléchargement de poids. Sortir sans attendre est sûr, les
// enfants meurent avec go-loom (Job Object, Pdeathsig ; DEP-02).
func shutdown(steps []func(), wait time.Duration, again <-chan os.Signal) {
	done := make(chan struct{})
	go func() {
		for _, f := range steps {
			f()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-again:
	case <-time.After(wait):
	}
}
