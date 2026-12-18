package install

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
	"github.com/Tough-Respawn/go-loom/internal/searxng"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

func TestCatalogEntries(t *testing.T) { // CAL-14
	var got []string
	for _, e := range Fitting(12000) {
		got = append(got, e.Query)
	}
	want := "Qwen3.5-9B-GGUF,gemma-4-E4B,Qwen3.5-4B-GGUF,Ternary-Bonsai-2-4B,Qwen2.5-1.5B-Instruct-GGUF"
	if strings.Join(got, ",") != want {
		t.Fatalf("catalogue : %v", got)
	}
	if b := CatalogBudget(runtime.Hardware{GPU: true, Discrete: true, FreeMB: 5000}, 10000); b != 10904 {
		t.Fatalf("budget : %d", b)
	}
	if b := CatalogBudget(runtime.Hardware{GPU: true, FreeMB: 5000}, 3000); b != 0 {
		t.Fatalf("budget plancher, VRAM unifiée exclue : %d", b)
	}
}

// setupFor : installeur hors réseau (GitHub et Hugging Face sur un serveur fermé).
func TestInterruptedAbsoluteFilename(t *testing.T) { // CAL-23
	gguf := filepath.Join(t.TempDir(), "m.gguf")
	os.WriteFile(gguf, []byte("GGUF"), 0o644)
	cfg := &config.Config{Locals: []config.Local{{ID: "abs", Dir: t.TempDir(), Filename: gguf}}}
	if l, missing, ok := interrupted(cfg); ok {
		t.Fatalf("GGUF absolu présent jugé interrompu : %s %v", l.ID, missing)
	}
	dir := t.TempDir()
	cfg = &config.Config{Locals: []config.Local{{ID: "split", Dir: dir, Filename: "m-00001-of-00002.gguf"}}}
	os.WriteFile(filepath.Join(dir, "m-00001-of-00002.gguf"), nil, 0o644)
	if _, missing, ok := interrupted(cfg); !ok || len(missing) != 1 || missing[0] != "m-00002-of-00002.gguf" {
		t.Fatalf("partie manquante : %v %v", missing, ok)
	}
}

func setupFor(t *testing.T, root string, yes bool, input string) (*Setup, *bytes.Buffer) {
	out := &bytes.Buffer{}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	return &Setup{Root: root, In: strings.NewReader(input), Out: out, Yes: yes, GOOS: "windows", Arch: "x64",
		GitHub: &llamacpp.GitHub{API: closed.URL}, HF: &hf.Client{Base: closed.URL},
		Detect:   func(string) runtime.Hardware { return runtime.Hardware{Threads: 4} },
		RAMAvail: func() int { return 8000 }, RAMTotal: func() int { return 16000 },
		LookPath:        func(name string) (string, error) { return "", os.ErrNotExist },
		SkipCalibration: true}, out
}

func TestSetupOfflineReportsFailure(t *testing.T) { // CAL-02
	root := t.TempDir()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // réseau coupé
	s, out := setupFor(t, root, true, "")
	s.GitHub = &llamacpp.GitHub{API: srv.URL}
	code := s.Run()
	if code != 1 || !strings.Contains(out.String(), "[échec]") {
		t.Fatalf("code %d, sortie :\n%s", code, out)
	}
	log, err := os.ReadFile(filepath.Join(root, "var", "logs", "setup.log"))
	if err != nil || !strings.HasPrefix(string(log), "# loom-setup ") || strings.Contains(string(log), "\x1b[") || !strings.Contains(string(log), "[échec]") {
		t.Fatalf("journal : %v\n%s", err, log)
	}
	if !strings.Contains(out.String(), "[manuel]") || !strings.Contains(out.String(), "rg (ripgrep) absent") {
		t.Fatalf("outillage :\n%s", out)
	}
	if !strings.Contains(out.String(), "uv (Python des sessions, run_python) absent : installe uv (https://docs.astral.sh/uv/)") {
		t.Fatalf("uv absent non signalé :\n%s", out)
	}
	if !strings.Contains(out.String(), "[échec] transcription : ") { // DEP-07
		t.Fatalf("transcription :\n%s", out)
	}
}

// CAL-02 : local.toml illisible : arrêt avant toute écriture, erreur et chemin affichés ;
// jamais d'étape sur une config vide (bin de l'utilisateur réécrit, « modèle en place »).
func TestSetupStopsOnUnreadableConfig(t *testing.T) {
	root := t.TempDir()
	local := filepath.Join(root, "config", "local.toml")
	broken := "[transcription]\nbin = \"C:/outils/whisper-server.exe\"\n[[[\n"
	os.MkdirAll(filepath.Dir(local), 0o755)
	os.WriteFile(local, []byte(broken), 0o644)
	s, out := setupFor(t, root, true, "")
	if code := s.Run(); code != 1 || !strings.Contains(out.String(), "config illisible") || !strings.Contains(out.String(), local) {
		t.Fatalf("code %d, sortie :\n%s", code, out)
	}
	if strings.Contains(out.String(), "en place") || strings.Contains(out.String(), "[2/6]") {
		t.Fatalf("étapes déroulées sur une config vide :\n%s", out)
	}
	if b, _ := os.ReadFile(local); string(b) != broken {
		t.Fatalf("local.toml réécrit :\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(root, "var")); err == nil {
		t.Fatal("écriture sous var/ malgré la config illisible")
	}
	if st, detail := s.whisperModel(""); st == "ok" || strings.Contains(detail, "en place") {
		t.Fatalf("modèle vide : %s %s", st, detail)
	}
}

// CAL-01 : on ne calibre que les modèles locaux ; un défaut distant est sauté en le
// disant, avec le chemin pour un local (/rebench), pas « pas de modèle local ».
func TestCalibrationSkipsRemoteDefault(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "config"), 0o755)
	os.WriteFile(filepath.Join(root, "config", "local.toml"), []byte("[chat]\ndefault_model = \"glm\"\n"), 0o644)
	os.MkdirAll(filepath.Join(root, "models", "remote", "glm"), 0o755)
	os.WriteFile(filepath.Join(root, "models", "remote", "glm", "model.toml"), []byte("base_url = \"http://127.0.0.1:1/v1\"\nmodel = \"glm\"\n"), 0o644)
	s, _ := setupFor(t, root, true, "")
	s.stepCalibration(runtime.Hardware{})
	got := s.report[len(s.report)-1]
	if got[0] != "calibration" || got[1] != "ignore" || !strings.Contains(got[2], "« glm » est distant") || !strings.Contains(got[2], "/rebench") {
		t.Fatalf("bilan : %v", got)
	}
}

// CAL-13 : l'étape SearXNG compare l'image du conteneur géré au tag publié.
func TestSetupSearxngStep(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"digest":"sha256:a","last_updated":"2026-11-20T08:00:00Z"}`))
	}))
	defer hub.Close()
	s, out := setupFor(t, t.TempDir(), true, "")
	s.LookPath = func(n string) (string, error) {
		if n == "docker" {
			return n, nil
		}
		return "", os.ErrNotExist
	}
	s.SearXNG = &searxng.Manager{HubURL: hub.URL, Docker: func(_ time.Duration, args ...string) (string, string, error) {
		switch {
		case args[0] == "image":
			return `["searxng/searxng@sha256:a"]|2026-07-01T00:00:00Z`, "", nil
		case args[0] == "inspect" && args[2] == "{{.Image}}":
			return "sha256:id", "", nil
		case args[0] == "inspect":
			return "running", "", nil
		}
		return "", "", nil
	}}
	s.Run()
	if !strings.Contains(out.String(), "SearXNG (image du 2026-07-01) : à jour, rien à faire.") || !strings.Contains(out.String(), "[ok] searxng : à jour") {
		t.Fatalf("sortie :\n%s", out)
	}
	root := t.TempDir()
	s, out = setupFor(t, root, true, "") // docker absent : étape silencieuse
	s.Run()
	if strings.Contains(out.String(), "image du") || strings.Contains(out.String(), "] searxng") {
		t.Fatalf("sans docker :\n%s", out)
	}
	if cfg, _ := config.Load(root); cfg.WebSearch.SearxngURL != "" {
		t.Fatalf("sans docker, searxng_url écrit : %q", cfg.WebSearch.SearxngURL)
	}
}

// MOD-45 : conteneur géré présent et searxng_url absent : le setup écrit searxng_url
// vers le port publié, comme l'installeur, et web_search passe par cette instance.
func TestSetupWiresExistingSearxng(t *testing.T) {
	inst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"results":[{"title":"T","url":"https://t.test/","content":"via searxng"}]}`))
	}))
	defer inst.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"digest":"sha256:a","last_updated":"2026-11-20T08:00:00Z"}`))
	}))
	defer hub.Close()
	var calls []string
	fakeDocker := func(_ time.Duration, args ...string) (string, string, error) {
		calls = append(calls, strings.Join(args, " "))
		switch {
		case args[0] == "image":
			return `["searxng/searxng@sha256:a"]|2026-07-01T00:00:00Z`, "", nil
		case args[0] == "inspect" && args[2] == "{{.Image}}":
			return "sha256:id", "", nil
		case args[0] == "inspect":
			return "running", "", nil
		case args[0] == "port":
			return inst.Listener.Addr().String() + "\n", "", nil
		}
		return "", "", nil
	}
	run := func(local string) (*config.Config, string) {
		root := t.TempDir()
		if local != "" {
			os.MkdirAll(filepath.Join(root, "config"), 0o755)
			os.WriteFile(filepath.Join(root, "config", "local.toml"), []byte(local), 0o644)
		}
		s, out := setupFor(t, root, true, "")
		s.LookPath = func(n string) (string, error) {
			if n == "docker" {
				return n, nil
			}
			return "", os.ErrNotExist
		}
		s.SearXNG = &searxng.Manager{HubURL: hub.URL, Docker: fakeDocker}
		s.Run()
		cfg, err := config.Load(root)
		if err != nil {
			t.Fatal(err)
		}
		return cfg, out.String()
	}

	cfg, out := run("")
	if cfg.WebSearch.SearxngURL != inst.URL || !strings.Contains(out, "searxng_url = "+inst.URL+" écrit dans config/local.toml") {
		t.Fatalf("searxng_url = %q\n%s", cfg.WebSearch.SearxngURL, out)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "run") || strings.HasPrefix(c, "pull") || strings.HasPrefix(c, "start") || strings.HasPrefix(c, "rm") {
			t.Fatalf("conteneur touché : %v", calls)
		}
	}
	web := tools.DefaultWebConfig()
	web.Backend, web.SearxngURL = cfg.WebSearch.Backend, cfg.WebSearch.SearxngURL
	web.DDGURL = hub.URL + "/ddg-coupe" // jamais DuckDuckGo réel
	if got := tools.NewRegistry(tools.WebSearch(web)).Run("web_search", map[string]any{"query": "x"}); !strings.Contains(got, "via searxng") {
		t.Fatalf("web_search : %q", got)
	}

	// URL déjà réglée : jamais réécrite.
	cfg, out = run("[web_search]\nsearxng_url = \"http://ailleurs:1\"\n")
	if cfg.WebSearch.SearxngURL != "http://ailleurs:1" || strings.Contains(out, "écrit dans config/local.toml") {
		t.Fatalf("URL existante réécrite : %q\n%s", cfg.WebSearch.SearxngURL, out)
	}
}

func TestSetupReusesExtractedBinary(t *testing.T) { // CAL-07, CAL-01
	root := t.TempDir()
	self, _ := os.Executable()
	exe, _ := os.ReadFile(self)
	name := "llama-server"
	if goruntime.GOOS == "windows" {
		name += ".exe"
	}
	build := filepath.Join(root, "var", "runtime", "llama", "b5")
	os.MkdirAll(build, 0o755)
	os.WriteFile(filepath.Join(build, name), exe, 0o755)
	t.Setenv("GOLOOM_FAKE_VERSION", "version: 5 (abc)")
	var hits atomic.Int64
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/llama.cpp/") { // whisper.cpp : étape transcription (DEP-07)
			hits.Add(1)
		}
		http.NotFound(w, r)
	}))
	defer gh.Close()
	s, out := setupFor(t, root, false, "\xef\xbb\xbfo\n0\n") // BOM d'un pipe PowerShell
	s.GitHub = &llamacpp.GitHub{API: gh.URL}
	s.Run()
	cfg, _ := config.Load(root)
	if hits.Load() != 0 || cfg.Server.Bin != filepath.ToSlash(filepath.Join(build, name)) {
		t.Fatalf("réemploi : %d requêtes GitHub, bin %q\n%s", hits.Load(), cfg.Server.Bin, out)
	}
	if !NeedsSetup(cfg) {
		t.Fatal("aucun modèle local : installation encore nécessaire")
	}
}
