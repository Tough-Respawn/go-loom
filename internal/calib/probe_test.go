package calib

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// TestMain : le binaire de test se relance en faux llama-server (GOLOOM_FAKE_CALIB).
func TestMain(m *testing.M) {
	if os.Getenv("GOLOOM_FAKE_CALIB") == "1" {
		fakeServer()
		return
	}
	os.Exit(m.Run())
}

func arg(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// fakeServer : /health 200, /tokenize un token pour 4 octets, /completion avec des timings ; chaque
// requête /completion est ajoutée à FAKE_LOG (corps JSON).
func fakeServer() {
	args := os.Args[1:]
	if f := os.Getenv("FAKE_ARGV"); f != "" {
		b, _ := json.Marshal(args)
		fh, _ := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		fh.Write(append(b, '\n'))
		fh.Close()
	}
	if os.Getenv("FAKE_EXIT") == "1" {
		fmt.Println("0.00.01 I chargement")
		fmt.Println("0.00.02 E llama_model_load: error loading model: out of memory")
		os.Exit(1)
	}
	fmt.Println("srv  load: context checkpoints enabled, max = 32, min spacing = 64")
	calls := 0
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"ok"}`) })
	http.HandleFunc("/tokenize", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Content string }
		json.NewDecoder(r.Body).Decode(&body)
		fmt.Fprintf(w, `{"tokens":[%s1]}`, strings.Repeat("1,", len(body.Content)/4))
	})
	http.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fh, _ := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		fh.Write(append(b, '\n'))
		fh.Close()
		fmt.Fprint(w, `{"choices":[],"timings":{"prompt_n":9,"predicted_n":128,"predicted_per_second":21.37,"prompt_per_second":512,"draft_n":40,"draft_n_accepted":30}}`)
	})
	http.HandleFunc("/completion", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		b, _ := json.Marshal(body)
		fh, _ := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		fh.Write(append(b, '\n'))
		fh.Close()
		calls++
		prompt, _ := body["prompt"].(string)
		n := len(prompt) / 5
		if calls == 3 && os.Getenv("FAKE_BACK") != "" { // retour de A après pollution
			n, _ = strconv.Atoi(os.Getenv("FAKE_BACK"))
		}
		fmt.Printf("slot update_slots: id  0 | task %d | created context checkpoint %d of 32 (pos_min = 0, pos_max = 9, size = 12.5 MiB)\n", calls, calls)
		fmt.Fprintf(w, `{"content":"x","timings":{"prompt_n":%d,"predicted_n":96,"predicted_per_second":21.37,"prompt_per_second":512.04}}`, n)
	})
	fmt.Println(http.ListenAndServe("127.0.0.1:"+arg(args, "--port"), nil))
	os.Exit(1)
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func strip(args []string, flags ...string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		drop := false
		for _, f := range flags {
			if args[i] == f {
				drop = true
			}
		}
		if drop {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

func newProbe(t *testing.T) (*ServerProbe, string) {
	self, _ := os.Executable()
	dir := t.TempDir()
	t.Setenv("GOLOOM_FAKE_CALIB", "1")
	t.Setenv("FAKE_LOG", filepath.Join(dir, "completions.jsonl"))
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	t.Setenv("TMPDIR", dir)
	m := config.Local{ID: "m", Dir: dir, Filename: "m.gguf", NLayers: 26, SizeMB: 2048, Threads: 6, CacheIsolation: true, CtxCheckpoints: ptr(8)}
	s := config.Server{Port: 18091, Context: 8192, NParallel: 1, Bin: self, LogVerbosity: 4, HeadroomMB: 640, UBatch: 1024}
	hw := runtime.Hardware{GPU: true, Backend: "CUDA", FreeMB: 5000, TotalMB: 6144, Count: 1, Discrete: true, Threads: 12}
	p := &ServerProbe{Model: m, Server: s, HW: hw, LoadMode: true, Port: freePort(t), HealthEvery: 50 * time.Millisecond,
		Settle: 10 * time.Millisecond, Mem: func(pid int) (int, error) { return 1234, nil }}
	return p, dir
}

func ptr(n int) *int { return &n }

func TestProbeSimulatesExecutor(t *testing.T) { // CAL-28
	p, _ := newProbe(t)
	exec := runtime.Args(p.Model, p.Server, p.HW, true, "R")
	probe := p.Args(8192)
	if arg(probe, "-c") != "16384" || arg(probe, "--parallel") != "2" || arg(probe, "-lv") != "4" || arg(probe, "--slot-save-path") != "" || arg(probe, "--log-file") != "" {
		t.Fatalf("argv de la sonde : %v", probe)
	}
	a := strings.Join(strip(exec, "--port", "-c", "--slot-save-path", "--log-file"), " ")
	b := strings.Join(strip(probe, "--port", "-c"), " ")
	if a != b {
		t.Fatalf("la sonde diverge de l'exécutant :\n%s\n%s", a, b)
	}
}

func TestProbeRunProtocol(t *testing.T) { // CAL-38, CAL-43
	p, dir := newProbe(t)
	pt, err := p.Run(16384, 4000)
	if err != nil {
		t.Fatal(err)
	}
	if pt.MemMB != 1234 || pt.TG != 21.4 || pt.PP != 512 || pt.PredictedN != 96 || pt.PromptN == 0 {
		t.Fatalf("mesure : %+v", pt)
	}
	if pt.Check == nil || pt.Check.Created != 2 || pt.Check.Cap != 32 {
		t.Fatalf("checkpoints du journal : %+v", pt.Check)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "completions.jsonl"))
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], `"n_predict":96`) || !strings.Contains(lines[1], `"cache_prompt":false`) || !strings.Contains(lines[0], `"n_predict":16`) {
		t.Fatalf("requêtes /completion : %q", lines)
	}
	var req struct{ Prompt string }
	json.Unmarshal([]byte(lines[1]), &req)
	words := map[string]bool{}
	for _, w := range strings.Fields(req.Prompt) {
		words[w] = true
	}
	// Une phrase répétée gonfle le prefill d'un MoE ; 4000 tokens à 4 octets (faux serveur).
	if len(words) < 300 || len(req.Prompt) < 15000 || len(req.Prompt) > 16000 {
		t.Fatalf("texte de mesure : %d mots distincts, %d octets", len(words), len(req.Prompt))
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "loom-sonde-*.log")); len(left) != 0 {
		t.Fatalf("journal temporaire resté : %v", left)
	}
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(p.Port), time.Second); err == nil {
		c.Close()
		t.Fatal("le serveur sondé tourne encore")
	}
	t.Setenv("FAKE_EXIT", "1")
	if _, err := p.Run(8192, 0); err == nil || !strings.Contains(err.Error(), "chargement KO à ctx=8192") || !strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("serveur mort : %v", err)
	}
}

// CAL-38 : un serveur qui répond déjà sur le port (llama-server orphelin) ferait passer la
// sonde pour prête et fausserait les mesures : refus avant tout lancement.
func TestProbeRefusesBusyPort(t *testing.T) {
	p, dir := newProbe(t)
	orphan := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"ok"}`) }))
	defer orphan.Close()
	p.Port = orphan.Listener.Addr().(*net.TCPAddr).Port
	argv := filepath.Join(dir, "argv.jsonl")
	t.Setenv("FAKE_ARGV", argv)
	_, err := p.Run(8192, 0)
	if err == nil || !strings.Contains(err.Error(), "déjà occupé") || !strings.Contains(err.Error(), strconv.Itoa(p.Port)) {
		t.Fatalf("port occupé : %v", err)
	}
	if _, err := os.Stat(argv); err == nil {
		t.Fatal("llama-server lancé malgré le port occupé")
	}
}

// CAL-38 : l'arrêt du serveur est différé ; une panique pendant la mesure ne laisse aucun
// llama-server en vie.
func TestProbeStopsServerOnPanic(t *testing.T) {
	p, _ := newProbe(t)
	pid := 0
	p.Mem = func(n int) (int, error) { pid = n; panic("mesure") }
	t.Cleanup(func() { // filet si l'arrêt n'est pas différé : arrêt par PID
		if pr, err := os.FindProcess(pid); pid != 0 && err == nil {
			pr.Kill()
		}
	})
	func() {
		defer func() { recover() }()
		p.Run(8192, 0)
	}()
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(p.Port), time.Second); err == nil {
		c.Close()
		t.Fatal("le serveur sondé tourne encore après la panique")
	}
}

func TestProbeIsolationAndCache(t *testing.T) { // CAL-33, CAL-42
	p, dir := newProbe(t)
	t.Setenv("FAKE_BACK", "6")
	first, back, err := p.Isolation()
	if err != nil || first == 0 || back != 6 {
		t.Fatalf("isolation : %d %d %v", first, back, err)
	}
	argv := filepath.Join(dir, "argv.jsonl")
	t.Setenv("FAKE_ARGV", argv)
	os.Remove(filepath.Join(dir, "completions.jsonl"))
	c, err := p.VerifyCache(8192)
	if err != nil || c.AnnexSlot != 1 || c.Slots != 2 || c.Reused == nil || !*c.Reused {
		t.Fatalf("vérification du cache : %+v %v", c, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "completions.jsonl"))
	var slots []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		json.Unmarshal([]byte(l), &m)
		slots = append(slots, fmt.Sprint(m["id_slot"]))
	}
	if strings.Join(slots, ",") != "0,1,0" {
		t.Fatalf("slots : %v", slots)
	}
}
