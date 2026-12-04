package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
)

// TestMain : le binaire de test se relance lui-même en faux llama-server
// (GOLOOM_FAKE_LLAMA) ou en faux go-loom parent (GOLOOM_FAKE_PARENT).
func TestMain(m *testing.M) {
	switch {
	case os.Getenv("GOLOOM_FAKE_LLAMA") == "1":
		fakeLlama()
	case os.Getenv("GOLOOM_FAKE_PARENT") == "1":
		fakeParent()
	default:
		os.Exit(m.Run())
	}
}

// fakeLlama imite llama-server : --list-devices, --help, puis un serveur dont
// /health répond 503 pendant FAKE_LOAD_MS puis 200.
func fakeLlama() {
	args := os.Args[1:]
	if has(args, "--list-devices") {
		fmt.Print(os.Getenv("FAKE_DEVICES"))
		os.Exit(0)
	}
	if has(args, "--help") {
		fmt.Print(os.Getenv("FAKE_HELP"))
		os.Exit(0)
	}
	if len(args) > 0 && strings.HasPrefix(args[0], "--query-gpu=") { // faux nvidia-smi
		fmt.Print(os.Getenv("FAKE_SMI"))
		os.Exit(0)
	}
	if f := os.Getenv("FAKE_ARGV"); f != "" {
		line, _ := json.Marshal(args)
		fh, _ := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		fh.Write(append(line, '\n'))
		fh.Close()
	}
	fmt.Println("fake llama-server : démarrage de", value(args, "-m"))
	if lf := value(args, "--log-file"); lf != "" {
		os.WriteFile(lf, []byte("journal de "+value(args, "-m")+"\n"), 0o644)
	}
	if os.Getenv("FAKE_EXIT") == "1" {
		fmt.Println("boom : modèle refusé")
		os.Exit(1)
	}
	load, _ := strconv.Atoi(os.Getenv("FAKE_LOAD_MS"))
	ready := time.Now().Add(time.Duration(load) * time.Millisecond)
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if time.Now().Before(ready) {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":503,"message":"Loading model"}}`)
			return
		}
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	fmt.Println(http.ListenAndServe("127.0.0.1:"+value(args, "--port"), nil))
	os.Exit(1)
}

// fakeParent imite go-loom : démarre un modèle via le gestionnaire, affiche « prêt
// <pid de llama-server> » puis attend d'être tué. FAKE_BIN et FAKE_GGUF : vrai binaire
// et vrai modèle ; sinon le faux llama-server.
func fakeParent() {
	root := os.Getenv("FAKE_ROOT")
	port, _ := strconv.Atoi(os.Getenv("FAKE_PORT"))
	l, bin := local(root, "a"), os.Getenv("FAKE_BIN")
	if bin == "" {
		bin, _ = os.Executable()
		os.Setenv("GOLOOM_FAKE_LLAMA", "1")
	} else {
		l.Filename, l.Context = os.Getenv("FAKE_GGUF"), 4096
	}
	m := New(root, config.Server{Port: port, Context: 1024, NParallel: 1, Bin: bin, StartTimeout: 120}, []config.Local{l})
	if err := m.Ensure(context.Background(), "a", nil); err != nil {
		fmt.Println("erreur :", err)
		os.Exit(1)
	}
	fmt.Println("prêt", m.cur.child.Cmd.Process.Pid)
	select {}
}

func local(root, id string) config.Local {
	dir := filepath.Join(root, "models", "local", "text", id)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, id+".gguf"), []byte("GGUF"), 0o644)
	return config.Local{ID: id, Dir: dir, Repo: "org/" + id, Filename: id + ".gguf", NLayers: 4, SizeMB: 1}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// fixture prépare une racine de test, deux modèles a et b et un gestionnaire qui lance
// le faux llama-server.
type fixture struct {
	root, argv string
	port       int
	m          *Manager

	mu      sync.Mutex
	notices []string
}

func newFixture(t *testing.T, loadMS int) *fixture {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{root: t.TempDir(), port: freePort(t)}
	f.argv = filepath.Join(f.root, "argv.jsonl")
	t.Setenv("GOLOOM_FAKE_LLAMA", "1")
	t.Setenv("FAKE_ARGV", f.argv)
	t.Setenv("FAKE_LOAD_MS", strconv.Itoa(loadMS))
	t.Setenv("FAKE_DEVICES", "")
	t.Setenv("FAKE_HELP", "")
	srv := config.Server{Port: f.port, Context: 1024, NParallel: 1, Bin: self, LogVerbosity: 4, StartTimeout: 30}
	f.m = New(f.root, srv, []config.Local{local(f.root, "a"), local(f.root, "b")})
	t.Cleanup(func() { f.m.Stop() })
	return f
}

func (f *fixture) notice(s string) {
	f.mu.Lock()
	f.notices = append(f.notices, s)
	f.mu.Unlock()
}

func (f *fixture) takeNotices() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.notices
	f.notices = nil
	return n
}

// launches rend l'argv de chaque lancement du faux serveur.
func (f *fixture) launches(t *testing.T) [][]string {
	t.Helper()
	fh, err := os.Open(f.argv)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	var out [][]string
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		var a []string
		json.Unmarshal(sc.Bytes(), &a)
		out = append(out, a)
	}
	return out
}

func (f *fixture) reachable() bool {
	c := http.Client{Timeout: time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/health", f.port))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

func TestEnsureStartsAndWaitsForHealth(t *testing.T) { // MOD-09, WEB-13, MOD-19
	f := newFixture(t, 1500)
	if st := f.m.State(); st.Reachable || st.Managed {
		t.Fatalf("état avant démarrage : %+v", st)
	}
	if err := f.m.Ensure(context.Background(), "a", f.notice); err != nil {
		t.Fatal(err)
	}
	n := f.takeNotices()
	want := []string{"serveur modèle éteint : démarrage de la stack en cours…", "serveur modèle démarré.",
		"chargement du modèle en mémoire : la première réponse met plus de temps à démarrer…"}
	if strings.Join(n, "|") != strings.Join(want, "|") {
		t.Fatalf("notices :\n%q\nattendu :\n%q", n, want)
	}
	st := f.m.State()
	if !st.Reachable || !st.Ready || !st.Managed || st.Model != "a" {
		t.Fatalf("état après démarrage : %+v", st)
	}
	if l := f.launches(t); len(l) != 1 || value(l[0], "--port") != strconv.Itoa(f.port) || value(l[0], "-c") != "1024" {
		t.Fatalf("lancements : %v", l)
	}
	if f.m.URL() != fmt.Sprintf("http://127.0.0.1:%d/v1", f.port) {
		t.Fatalf("URL : %s", f.m.URL())
	}
	log, _ := os.ReadFile(filepath.Join(f.root, "var", "logs", "serve.log"))
	if !strings.Contains(string(log), "[loom] Lancement : ") || !strings.Contains(string(log), "fake llama-server : démarrage") {
		t.Fatalf("serve.log :\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(f.root, "var", "cache", "slots")); err != nil {
		t.Fatalf("dossier des slots : %v", err)
	}

	// Même modèle, même définition : aucun relancement, aucune notice.
	if err := f.m.Ensure(context.Background(), "a", f.notice); err != nil {
		t.Fatal(err)
	}
	if n := f.takeNotices(); len(n) != 0 || len(f.launches(t)) != 1 {
		t.Fatalf("second Ensure : notices %q, %d lancements", n, len(f.launches(t)))
	}
}

// TestEnsureLaunchesLazyTableOnce : l'engram lu dans l'en-tête active --lazy-mode, sans
// que la table lue fasse croire à une définition modifiée au Ensure suivant.
func TestEnsureLaunchesLazyTableOnce(t *testing.T) {
	f := newFixture(t, 0)
	t.Setenv("FAKE_HELP", "--load-mode MODE\n--lazy-mode MODE\n")
	a := local(f.root, "a")
	ggufTensors(t, filepath.Join(a.Dir, a.Filename), []string{"per_layer_token_embd.weight", "fin"}, []uint64{0, 11000 << 20})
	for range 2 {
		if err := f.m.Ensure(context.Background(), "a", nil); err != nil {
			t.Fatal(err)
		}
	}
	if l := f.launches(t); len(l) != 1 || value(l[0], "--lazy-mode") != "on" {
		t.Fatalf("lancements : %v", l)
	}
}

// TestManagerResidentMB : taille gardée en RAM pour la garde des moteurs image (MOD-43).
func TestManagerResidentMB(t *testing.T) {
	f := newFixture(t, 0)
	t.Setenv("FAKE_HELP", "--load-mode MODE\n--lazy-mode MODE\n")
	a := local(f.root, "a")
	a.SizeMB = 16000
	ggufTensors(t, filepath.Join(a.Dir, a.Filename), []string{"per_layer_token_embd.weight", "fin"}, []uint64{0, 11000 << 20})
	if got := f.m.ResidentMB(a); got != 5000 {
		t.Fatalf("ResidentMB : %d", got)
	}
}

func TestEnsureSwitchesModelAndArchivesLogs(t *testing.T) { // MOD-24, MOD-19
	f := newFixture(t, 0)
	ctx := context.Background()
	for _, id := range []string{"a", "b", "a"} {
		if err := f.m.Ensure(ctx, id, f.notice); err != nil {
			t.Fatal(err)
		}
	}
	l := f.launches(t)
	if len(l) != 3 || !strings.HasSuffix(value(l[1], "-m"), "b.gguf") || !strings.HasSuffix(value(l[2], "-m"), "a.gguf") {
		t.Fatalf("lancements : %v", l)
	}
	n := f.takeNotices()
	if n[len(n)-1] != "chargement du modèle en mémoire : la première réponse met plus de temps à démarrer…" {
		t.Fatalf("notice de bascule : %q", n)
	}
	if st := f.m.State(); st.Model != "a" || !st.Ready {
		t.Fatalf("état : %+v", st)
	}
	logs := filepath.Join(f.root, "var", "logs", "llama")
	arch, _ := filepath.Glob(filepath.Join(logs, "archive", "a-*.log"))
	if len(arch) == 0 {
		t.Fatal("aucune archive a-*.log")
	}
	if _, err := os.Stat(filepath.Join(logs, "a.log")); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureRelaunchesOnlyWhenRunningModelChanges(t *testing.T) { // MOD-21
	f := newFixture(t, 0)
	ctx := context.Background()
	if err := f.m.Ensure(ctx, "a", nil); err != nil {
		t.Fatal(err)
	}
	a, b := local(f.root, "a"), local(f.root, "b")
	b.UBatch = 4096
	srv := f.m.server()
	f.m.Configure(srv, []config.Local{a, b})
	if err := f.m.Ensure(ctx, "a", nil); err != nil || len(f.launches(t)) != 1 {
		t.Fatalf("édition d'un autre modèle : %v, %d lancements", err, len(f.launches(t)))
	}
	a.Context = 2048
	f.m.Configure(srv, []config.Local{a, b})
	if err := f.m.Ensure(ctx, "a", nil); err != nil {
		t.Fatal(err)
	}
	if l := f.launches(t); len(l) != 2 || value(l[1], "-c") != "2048" {
		t.Fatalf("édition du modèle en cours : %v", l)
	}
}

func TestEnsureReportsDeathDuringStart(t *testing.T) { // WEB-13
	f := newFixture(t, 0)
	t.Setenv("FAKE_EXIT", "1")
	err := f.m.Ensure(context.Background(), "a", f.notice)
	if err == nil {
		t.Fatal("Ensure sans erreur alors que le serveur est mort")
	}
	n := f.takeNotices()
	if !strings.HasPrefix(n[len(n)-1], "le serveur modèle s'est ARRÊTÉ pendant le démarrage") {
		t.Fatalf("notices : %q", n)
	}
	log, _ := os.ReadFile(filepath.Join(f.root, "var", "logs", "serve.log"))
	if !strings.Contains(string(log), "boom : modèle refusé") {
		t.Fatalf("serve.log :\n%s", log)
	}
	if st := f.m.State(); st.Managed {
		t.Fatalf("état : %+v", st)
	}
}

func TestEnsureTimeoutNoticesAndCancel(t *testing.T) { // WEB-13, CFG-19
	f := newFixture(t, 60000)
	defer func(d time.Duration) { noticeEvery = d }(noticeEvery)
	noticeEvery = 300 * time.Millisecond
	srv := f.m.server()
	srv.StartTimeout = 2
	f.m.Configure(srv, []config.Local{local(f.root, "a")})
	if err := f.m.Ensure(context.Background(), "a", f.notice); err != nil {
		t.Fatal(err)
	}
	n := f.takeNotices()
	joined := strings.Join(n, "\n")
	if !strings.Contains(joined, "chargement du modèle en cours… (") || !strings.HasPrefix(n[len(n)-1], "le serveur modèle charge encore après 2 s") {
		t.Fatalf("notices : %q", n)
	}
	if st := f.m.State(); !st.Managed || !st.Reachable || st.Ready {
		t.Fatalf("état pendant le chargement : %+v", st)
	}

	// STOP de l'utilisateur : l'attente cesse, le chargement continue.
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	if err := f.m.Ensure(ctx, "a", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("annulation : %v", err)
	}
	if st := f.m.State(); !st.Managed || len(f.launches(t)) != 1 {
		t.Fatalf("après annulation : %+v, %d lancements", st, len(f.launches(t)))
	}
}

func TestStopAndUnload(t *testing.T) { // MOD-10, MOD-23
	f := newFixture(t, 0)
	if f.m.Stop() {
		t.Fatal("Stop sans instance gérée doit rendre false")
	}
	if !f.m.Unload() {
		t.Fatal("Unload sans rien de chargé doit rendre true")
	}
	if err := f.m.Ensure(context.Background(), "a", nil); err != nil {
		t.Fatal(err)
	}
	if !f.m.Stop() {
		t.Fatal("Stop d'une instance gérée doit rendre true")
	}
	if f.reachable() {
		t.Fatal("le serveur répond encore après Stop")
	}
	if st := f.m.State(); st.Reachable || st.Managed {
		t.Fatalf("état après Stop : %+v", st)
	}
	if err := f.m.Ensure(context.Background(), "b", nil); err != nil {
		t.Fatal(err)
	}
	if !f.m.Unload() || f.reachable() {
		t.Fatal("Unload doit arrêter le modèle géré")
	}
}

func TestExternalServerIsNeverTouched(t *testing.T) { // MOD-09
	f := newFixture(t, 0)
	ext := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"ok"}`) }))
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", f.port))
	if err != nil {
		t.Fatal(err)
	}
	ext.Listener = ln
	ext.Start()
	defer ext.Close()
	if err := f.m.Ensure(context.Background(), "a", f.notice); err != nil {
		t.Fatal(err)
	}
	if len(f.launches(t)) != 0 || len(f.takeNotices()) != 0 {
		t.Fatal("un serveur hors go-loom a déclenché un lancement")
	}
	if st := f.m.State(); !st.Reachable || st.Managed {
		t.Fatalf("état : %+v", st)
	}
	if f.m.Stop() || f.m.Unload() {
		t.Fatal("Stop ou Unload a prétendu agir sur un serveur hors go-loom")
	}
}

func TestEnsureDownloadsMissingWeights(t *testing.T) { // MOD-05
	f := newFixture(t, 0)
	split := local(f.root, "s")
	os.Remove(filepath.Join(split.Dir, "s.gguf"))
	split.Filename, split.Mmproj = "s-00001-of-00002.gguf", "mmproj.gguf"
	os.WriteFile(filepath.Join(split.Dir, split.Filename), []byte("GGUF"), 0o644) // partie 1 seule : coupure
	f.m.Configure(f.m.server(), []config.Local{split})
	awake := NewStayAwake()
	f.m.Awake = awake
	var got []string
	f.m.Fetch = func(ctx context.Context, repo, name, dir string) error {
		if awake.Active() != 1 {
			t.Errorf("garde-éveil non tenu pendant le téléchargement de %s", name)
		}
		got = append(got, repo+" "+name)
		return os.WriteFile(filepath.Join(dir, name), []byte("GGUF"), 0o644)
	}
	if err := f.m.Ensure(context.Background(), "s", f.notice); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != "org/s s-00002-of-00002.gguf|org/s mmproj.gguf" || awake.Active() != 0 {
		t.Fatalf("téléchargements : %q, garde %d", got, awake.Active())
	}
	if n := f.takeNotices(); !strings.HasPrefix(n[0], "téléchargement du modèle manquant") {
		t.Fatalf("notices : %q", n)
	}
	f.m.Stop()
	os.Remove(filepath.Join(split.Dir, "mmproj.gguf"))
	f.m.Fetch = func(context.Context, string, string, string) error {
		return errors.New("Modèle indisponible : réseau")
	}
	if err := f.m.Ensure(context.Background(), "s", nil); err == nil || !strings.Contains(err.Error(), "Modèle indisponible") || awake.Active() != 0 {
		t.Fatalf("échec : %v, garde %d", err, awake.Active())
	}
}

func TestEnsureErrors(t *testing.T) {
	f := newFixture(t, 0)
	if err := f.m.Ensure(context.Background(), "inconnu", nil); err == nil {
		t.Fatal("modèle inconnu accepté")
	}
	os.Remove(filepath.Join(f.root, "models", "local", "text", "b", "b.gguf"))
	err := f.m.Ensure(context.Background(), "b", nil)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(f.root, "models", "local", "text", "b", "b.gguf")) {
		t.Fatalf("GGUF absent : %v", err)
	}
	srv := f.m.server()
	srv.Bin = filepath.Join(f.root, "absent", "llama-server.exe")
	f.m.Configure(srv, []config.Local{local(f.root, "a")})
	if err := f.m.Ensure(context.Background(), "a", nil); err == nil || !strings.Contains(err.Error(), "introuvable") {
		t.Fatalf("binaire absent : %v", err)
	}
}

func TestDetectAndHelpProbe(t *testing.T) { // MOD-11, MOD-15
	self, _ := os.Executable()
	t.Setenv("GOLOOM_FAKE_LLAMA", "1")
	t.Setenv("PATH", "") // pas de nvidia-smi
	t.Setenv("FAKE_DEVICES", "Vulkan0: Radeon (8192 MiB, 6000 MiB free)\n")
	hw := Detect(self)
	if !hw.GPU || hw.Backend != "Vulkan" || hw.Discrete || hw.FreeMB != 6000 || hw.Threads < 1 {
		t.Fatalf("Vulkan : %+v", hw)
	}
	t.Setenv("FAKE_DEVICES", "Available devices:\n")
	if hw := Detect(self); hw.GPU {
		t.Fatalf("binaire sans device : %+v", hw)
	}
	if hw := Detect(filepath.Join(t.TempDir(), "absent.exe")); hw.GPU || hw.Threads < 1 {
		t.Fatalf("binaire absent, sans nvidia-smi : %+v", hw)
	}

	// Repli nvidia-smi : VRAM totale lue ; GPU exploitable pour la calibration seulement
	// si un backend GPU en bibliothèque est à côté du binaire.
	smiDir := t.TempDir()
	if b, err := os.ReadFile(self); err != nil || os.WriteFile(filepath.Join(smiDir, "nvidia-smi"+filepath.Ext(self)), b, 0o755) != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", smiDir)
	t.Setenv("FAKE_SMI", "NVIDIA GeForce RTX 2060, 5013, 6144\n")
	// Le faux nvidia-smi est une copie fraîche du binaire de test : un antivirus l'analyse
	// au premier lancement (2 à 3,5 s mesurées au repos), ce qui dépasse les 10 s de
	// production quand toute la suite tourne en parallèle.
	oldSMI := smiTimeout
	smiTimeout = time.Minute
	t.Cleanup(func() { smiTimeout = oldSMI })
	binDir := t.TempDir()
	bin := filepath.Join(binDir, "llama-server.exe") // absent : le binaire ne répond pas
	hw = Detect(bin)
	if !hw.GPU || hw.Backend != "" || !hw.Discrete || hw.FreeMB != 5013 || hw.TotalMB != 6144 || hw.Name != "NVIDIA GeForce RTX 2060" {
		t.Fatalf("repli nvidia-smi : %+v", hw)
	}
	if c := ForCalibration(hw, bin); c.GPU || c.TotalMB != 0 || c.Threads != hw.Threads {
		t.Fatalf("sans bibliothèque GPU : %+v", c)
	}
	os.WriteFile(filepath.Join(binDir, "ggml-cuda.dll"), nil, 0o644)
	if c := ForCalibration(hw, bin); c != hw {
		t.Fatalf("avec ggml-cuda.dll : %+v", c)
	}
	if vk := (Hardware{GPU: true, Backend: "Vulkan", TotalMB: 8192}); ForCalibration(vk, filepath.Join(t.TempDir(), "x")) != vk {
		t.Fatal("profil --list-devices : le backend fait foi, sans bibliothèque (build statique)")
	}

	m := New(t.TempDir(), config.Server{}, nil)
	t.Setenv("FAKE_HELP", "-lm, --load-mode MODE   model loading mode\n")
	if !m.loadMode(self) {
		t.Fatal("--load-mode non détecté")
	}
	t.Setenv("FAKE_HELP", "--no-mmap\n")
	if !m.loadMode(self) {
		t.Fatal("la sonde --help doit être mise en cache par binaire")
	}
	if New(t.TempDir(), config.Server{}, nil).loadMode(filepath.Join(t.TempDir(), "absent.exe")) {
		t.Fatal("binaire injoignable : --no-mmap attendu")
	}
}

func TestKilledParentLeavesNoOrphan(t *testing.T) { // MOD-09, DEP-02
	self, _ := os.Executable()
	root, port := t.TempDir(), freePort(t)
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), "GOLOOM_FAKE_PARENT=1", "FAKE_ROOT="+root, "FAKE_PORT="+strconv.Itoa(port), "FAKE_LOAD_MS=0")
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	if !strings.HasPrefix(line, "prêt ") {
		cmd.Process.Kill()
		t.Fatalf("parent : %q", line)
	}
	f := &fixture{port: port}
	if !f.reachable() {
		t.Fatal("le faux llama-server ne répond pas")
	}
	cmd.Process.Kill() // comme taskkill /F : aucun code de sortie du parent ne s'exécute
	cmd.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for f.reachable() {
		if time.Now().After(deadline) {
			t.Fatal("llama-server orphelin 5 s après la mort du parent")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
