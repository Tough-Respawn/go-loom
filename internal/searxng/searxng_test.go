package searxng

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDocker simule la CLI docker : état du conteneur et appels reçus.
type fakeDocker struct {
	mu      sync.Mutex
	daemon  bool
	state   string // absent, running, exited
	pullErr bool
	calls   []string
	onStart func()
	port    string // sortie de `docker port`, 8891 par défaut
	digest  string // empreinte de l'image du conteneur
	pulled  string // empreinte tirée par pull, prise par le conteneur recréé
}

func (f *fakeDocker) run(_ time.Duration, args ...string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(args, " "))
	if !f.daemon {
		return "", "error during connect", errors.New("exit status 1")
	}
	switch args[0] {
	case "version":
		return "27.0.1\n", "", nil
	case "inspect":
		if f.state == "absent" {
			return "", "No such object", errors.New("exit status 1")
		}
		if args[2] == "{{.Image}}" {
			return "sha256:imageid\n", "", nil
		}
		return f.state + "\n", "", nil
	case "image":
		return `["searxng/searxng@` + f.digest + `"]|2026-07-01T10:00:00.5Z` + "\n", "", nil
	case "run", "start":
		f.state = "running"
		if args[0] == "run" && f.pulled != "" {
			f.digest = f.pulled
		}
		if f.onStart != nil {
			f.onStart()
		}
	case "port":
		if f.port != "" {
			return "127.0.0.1:" + f.port + "\n", "", nil
		}
		return "127.0.0.1:8891\n", "", nil
	case "pull":
		if f.pullErr {
			return "", "net/http: TLS handshake timeout", errors.New("exit status 1")
		}
	case "rm":
		f.state = "absent"
	}
	return "", "", nil
}

// health sert /healthz sur un port libre ; ready dit s'il répond 200.
func health(t *testing.T) (port string, setReady func(bool)) {
	t.Helper()
	var mu sync.Mutex
	ready := false
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/healthz" && ready {
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return port, func(b bool) { mu.Lock(); ready = b; mu.Unlock() }
}

func manager(t *testing.T, d *fakeDocker) (*Manager, *bytes.Buffer) {
	out := &bytes.Buffer{}
	return &Manager{Root: t.TempDir(), Out: out, Docker: d.run, StartWait: 2 * time.Second, InstallWait: 2 * time.Second}, out
}

func TestInstallWithoutDocker(t *testing.T) {
	m, out := manager(t, &fakeDocker{})
	if url := m.Install(8890); url != "" || !strings.Contains(out.String(), "[searxng] Docker indisponible") {
		t.Fatalf("url=%q sortie=%q", url, out)
	}
	if _, err := os.Stat(filepath.Join(m.Root, "config", "local.toml")); err == nil {
		t.Fatal("config écrite sans Docker")
	}
}

func TestInstallCreatesContainerAndWiresConfig(t *testing.T) {
	port, setReady := health(t)
	d := &fakeDocker{daemon: true, state: "absent"}
	d.onStart = func() { setReady(true) }
	m, out := manager(t, d)
	local := filepath.Join(m.Root, "config", "local.toml")
	os.MkdirAll(filepath.Dir(local), 0o755)
	os.WriteFile(local, []byte("# perso\n[chat]\nweb_port = 9000\n\n[web_search]\nmax_results = 3\nsearxng_url = \"http://vieux\"\n"), 0o644)
	p := 0
	for _, c := range port {
		p = p*10 + int(c-'0')
	}
	url := m.Install(p)
	want := "http://127.0.0.1:" + port
	if url != want || !strings.Contains(out.String(), "[searxng] PRÊT : "+want+" (searxng_url écrit dans config/local.toml).") {
		t.Fatalf("url=%q sortie=%q", url, out)
	}
	run := ""
	for _, c := range d.calls {
		if strings.HasPrefix(c, "run ") {
			run = c
		}
	}
	vol := filepath.ToSlash(filepath.Join(m.Root, "var", "searxng"))
	if run != "run -d --name loom-searxng --restart unless-stopped -p 127.0.0.1:"+port+":8080 -v "+vol+":/etc/searxng searxng/searxng" {
		t.Fatalf("docker run : %q", run)
	}
	b, _ := os.ReadFile(local)
	if string(b) != "# perso\n[chat]\nweb_port = 9000\n\n[web_search]\nmax_results = 3\nsearxng_url = \""+want+"\"\n" {
		t.Fatalf("local.toml : %q", b)
	}
	settings, _ := os.ReadFile(filepath.Join(m.Root, "var", "searxng", "settings.yml"))
	if !regexp.MustCompile(`(?s)use_default_settings: true\nserver:\n  secret_key: "[0-9a-f]{64}"\n  limiter: false\nsearch:\n  formats:\n    - html\n    - json\n$`).Match(settings) {
		t.Fatalf("settings.yml : %q", settings)
	}
	// settings.yml écrit une seule fois : une réinstallation ne l'écrase pas.
	os.WriteFile(filepath.Join(m.Root, "var", "searxng", "settings.yml"), []byte("perso"), 0o644)
	m.Install(p)
	if b, _ := os.ReadFile(filepath.Join(m.Root, "var", "searxng", "settings.yml")); string(b) != "perso" {
		t.Fatalf("settings.yml écrasé : %q", b)
	}
}

func TestEnsureRunningRestartsStoppedContainerOnce(t *testing.T) {
	port, setReady := health(t)
	url := "http://127.0.0.1:" + port
	d := &fakeDocker{daemon: true, state: "exited"}
	d.onStart = func() { setReady(true) }
	m, _ := manager(t, d)
	if !m.EnsureRunning(url) || d.state != "running" {
		t.Fatalf("relance : état %s, appels %v", d.state, d.calls)
	}
	starts := 0
	for _, c := range d.calls {
		if c == "start loom-searxng" {
			starts++
		}
	}
	if starts != 1 {
		t.Fatalf("docker start : %v", d.calls)
	}
	if !m.EnsureRunning(url) || len(d.calls) != 3 {
		t.Fatalf("déjà prêt : aucun appel docker de plus, %v", d.calls)
	}
	setReady(false)
	d.state = "absent"
	if m.EnsureRunning(url) {
		t.Fatal("conteneur absent : jamais d'installation implicite")
	}
	for _, c := range d.calls {
		if strings.HasPrefix(c, "pull") || strings.HasPrefix(c, "run") {
			t.Fatalf("image tirée sans demande : %v", d.calls)
		}
	}
}

func TestUpdateKeepsRunningContainerWhenPullFails(t *testing.T) {
	d := &fakeDocker{daemon: true, state: "running", pullErr: true}
	m, out := manager(t, d)
	if m.Update() != "" || d.state != "running" || !strings.Contains(out.String(), "[searxng] téléchargement de l'image en échec : net/http: TLS handshake timeout") {
		t.Fatalf("état %s, sortie %q, appels %v", d.state, out, d.calls)
	}
	if strings.Join(d.calls, ",") != "port loom-searxng 8080,pull searxng/searxng" {
		t.Fatalf("appels : %v", d.calls)
	}
}

// hub simule le tag latest de Docker Hub ; hits compte les requêtes.
func hub(t *testing.T, digest string) (url string, hits *int) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.Write([]byte(`{"name":"latest","digest":"` + digest + `","last_updated":"2026-11-20T08:00:00.123Z"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &n
}

// CAL-13 : comparaison par empreinte avec le tag publié, proposition, mise à jour.
func TestSetupStepComparesDigests(t *testing.T) {
	never := func(string) bool { t.Fatal("question posée"); return false }

	// Pas de conteneur géré : étape silencieuse, aucune requête au registre.
	url, hits := hub(t, "sha256:neuf")
	m, out := manager(t, &fakeDocker{daemon: true, state: "absent"})
	m.HubURL = url
	if _, _, ok := m.Step(never); ok || out.Len() != 0 || *hits != 0 {
		t.Fatalf("sans conteneur : ok=%v sortie=%q requêtes=%d", ok, out, *hits)
	}

	// Hors ligne : « mise à jour non vérifiée ».
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	m, out = manager(t, &fakeDocker{daemon: true, state: "running", digest: "sha256:vieux"})
	m.HubURL = closed.URL
	if st, detail, ok := m.Step(never); !ok || st != "ok" || detail != "mise à jour non vérifiée" ||
		!strings.Contains(out.String(), "SearXNG (image du 2026-07-01) : mise à jour non vérifiée : Docker Hub injoignable") {
		t.Fatalf("hors ligne : %s %s %q", st, detail, out)
	}

	// Même empreinte : à jour.
	m, out = manager(t, &fakeDocker{daemon: true, state: "running", digest: "sha256:neuf"})
	m.HubURL = url
	if st, detail, _ := m.Step(never); st != "ok" || detail != "à jour" || !strings.Contains(out.String(), "SearXNG (image du 2026-07-01) : à jour, rien à faire.") {
		t.Fatalf("à jour : %s %s %q", st, detail, out)
	}

	// Autre empreinte : proposée ; refusée, rien ne bouge.
	d := &fakeDocker{daemon: true, state: "running", digest: "sha256:vieux", pulled: "sha256:neuf"}
	m, out = manager(t, d)
	m.HubURL = url
	var asked string
	if st, _, _ := m.Step(func(q string) bool { asked = q; return false }); st != "ignore" || asked != "Mettre à jour SearXNG (~200 Mo, conteneur recréé, réglages conservés) ?" ||
		!strings.Contains(out.String(), "SearXNG : image du 2026-07-01 en service, version du 2026-11-20 disponible.") {
		t.Fatalf("refus : %s %q %q", st, asked, out)
	}
	for _, c := range d.calls {
		if strings.HasPrefix(c, "pull") || strings.HasPrefix(c, "rm") {
			t.Fatalf("mise à jour sans accord : %v", d.calls)
		}
	}

	// Acceptée : le conteneur tourne sur la nouvelle empreinte.
	port, setReady := health(t)
	d.port, d.onStart = port, func() { setReady(true) }
	if st, detail, _ := m.Step(func(string) bool { return true }); st != "fait" || detail != "image du 2026-11-20" {
		t.Fatalf("mise à jour : %s %s %q %v", st, detail, out, d.calls)
	}
	if digests, _, ok := m.InstalledImage(); !ok || len(digests) != 1 || digests[0] != "sha256:neuf" {
		t.Fatalf("empreinte après mise à jour : %v", digests)
	}

	// Échec du téléchargement : statut manuel, conteneur intact.
	d = &fakeDocker{daemon: true, state: "running", digest: "sha256:vieux", pullErr: true}
	m, out = manager(t, d)
	m.HubURL = url
	if st, _, _ := m.Step(func(string) bool { return true }); st != "manuel" || d.state != "running" || !strings.Contains(out.String(), "la recherche web passe sur le repli") {
		t.Fatalf("échec : %s %q", st, out)
	}
}

func TestMainCommands(t *testing.T) {
	d := &fakeDocker{daemon: true, state: "exited"}
	m, out := manager(t, d)
	if code := m.Main([]string{"status"}); code != 0 || out.String() != "conteneur : exited\n" {
		t.Fatalf("status : %d %q", code, out)
	}
	out.Reset()
	if code := m.Main([]string{"stop"}); code != 0 || out.String() != "arrêté.\n" {
		t.Fatalf("stop : %d %q", code, out)
	}
	out.Reset()
	if code := m.Main([]string{"x"}); code != 2 || out.String() != "usage : go-loom searxng [install|update|status|stop]\n" {
		t.Fatalf("usage : %d %q", code, out)
	}
}
