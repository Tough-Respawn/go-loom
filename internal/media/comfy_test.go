package media

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain : le binaire de test se relance en faux Python de ComfyUI
// (GOLOOM_FAKE_COMFY) ou en faux whisper-server (GOLOOM_FAKE_WHISPER).
func TestMain(m *testing.M) {
	switch {
	case os.Getenv("GOLOOM_FAKE_COMFY") == "1":
		fakeComfyProcess()
	case os.Getenv("GOLOOM_FAKE_WHISPER") == "1":
		fakeWhisperProcess()
	default:
		os.Exit(m.Run())
	}
}

func argValue(args []string, key string) string {
	for i, a := range args {
		if a == key && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// fakeComfyProcess imite `python main.py --port N` : /system_stats répond.
func fakeComfyProcess() {
	if f := os.Getenv("FAKE_ARGV"); f != "" {
		wd, _ := os.Getwd()
		os.WriteFile(f, []byte(strings.Join(os.Args[1:], " ")+"\n"+wd), 0o644)
	}
	http.HandleFunc("/system_stats", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{}`) })
	fmt.Println(http.ListenAndServe("127.0.0.1:"+argValue(os.Args[1:], "--port"), nil))
	os.Exit(1)
}

// fakeComfy est un faux serveur ComfyUI : il enregistre les graphes soumis.
type fakeComfy struct {
	srv     *httptest.Server
	dir     string
	mu      sync.Mutex
	graphs  []map[string]any
	uploads []string
	frees   []map[string]any
	status  string // "" = succès, "error" = échec d'exécution, "refuse" = POST /prompt refusé
	output  string // nom du fichier produit
	polls   int
}

func newFakeComfy(t *testing.T) *fakeComfy {
	f := &fakeComfy{dir: t.TempDir(), output: "loom_00001_.png"}
	os.MkdirAll(filepath.Join(f.dir, "output"), 0o755)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /system_stats", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{}`) })
	mux.HandleFunc("POST /upload/image", func(w http.ResponseWriter, r *http.Request) {
		file, hdr, err := r.FormFile("image")
		if err != nil || r.FormValue("overwrite") != "true" {
			http.Error(w, "bad", 400)
			return
		}
		b, _ := io.ReadAll(file)
		f.mu.Lock()
		f.uploads = append(f.uploads, hdr.Filename+":"+string(b))
		f.mu.Unlock()
		fmt.Fprintf(w, `{"name":"up_%s","subfolder":"","type":"input"}`, hdr.Filename)
	})
	mux.HandleFunc("POST /prompt", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Prompt map[string]any `json:"prompt"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.graphs = append(f.graphs, body.Prompt)
		st := f.status
		f.mu.Unlock()
		if st == "refuse" {
			fmt.Fprint(w, `{"error":{"type":"prompt_outputs_failed_validation","message":"Prompt outputs failed validation"},"node_errors":{}}`)
			return
		}
		fmt.Fprint(w, `{"prompt_id":"p1","number":1}`)
	})
	mux.HandleFunc("GET /history/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.polls++
		n, st, out := f.polls, f.status, f.output
		f.mu.Unlock()
		switch {
		case n < 2:
			fmt.Fprint(w, `{}`) // pas encore fini
		case st == "error":
			fmt.Fprint(w, `{"p1":{"status":{"status_str":"error","messages":[["execution_start",{}],["execution_error",{"exception_message":"CUDA out of memory"}]]},"outputs":{}}}`)
		default:
			os.WriteFile(filepath.Join(f.dir, "output", out), []byte("copie comfy"), 0o644)
			fmt.Fprintf(w, `{"p1":{"status":{"status_str":"success"},"outputs":{"9":{"images":[{"filename":%q,"subfolder":"","type":"output"}]},"12":{"images":[{"filename":"autre.png","subfolder":"","type":"output"}]}}}}`, out)
		}
	})
	mux.HandleFunc("GET /view", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "PNG:"+r.URL.Query().Get("filename")+":"+r.URL.Query().Get("type"))
	})
	mux.HandleFunc("POST /free", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.frees = append(f.frees, body)
		f.mu.Unlock()
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeComfy) engine() *Comfy {
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(f.srv.URL, "http://"))
	p, _ := strconv.Atoi(port)
	return &Comfy{Dir: f.dir, Port: p, PollEvery: 10 * time.Millisecond}
}

const workflow = `{"6":{"class_type":"CLIPTextEncode","inputs":{"text":"{PROMPT}"}},` +
	`"3":{"inputs":{"seed":"{SEED}","width":"{WIDTH}","height":"{HEIGHT}"}}}`

func TestGenerateInjectsAndDownloads(t *testing.T) {
	f := newFakeComfy(t)
	os.WriteFile(filepath.Join(f.dir, "output", "loom_vieux.png"), []byte("x"), 0o644)
	data, ext, err := f.engine().Generate(context.Background(), workflow, `un "chat"`+"\n<roux>", time.Second, "", 832, 1216)
	if err != nil || string(data) != "PNG:loom_00001_.png:output" || ext != ".png" {
		t.Fatalf("data %q ext %q err %v", data, ext, err)
	}
	g := f.graphs[0]
	inputs := g["3"].(map[string]any)["inputs"].(map[string]any)
	if g["6"].(map[string]any)["inputs"].(map[string]any)["text"] != "un \"chat\"\n<roux>" ||
		inputs["width"] != 832.0 || inputs["height"] != 1216.0 {
		t.Fatalf("graphe : %v", g)
	}
	if seed, ok := inputs["seed"].(float64); !ok || seed < 0 {
		t.Fatalf("graine : %v", inputs["seed"])
	}
	// Ancienne sortie purgée avant soumission, copie ComfyUI supprimée après lecture.
	if _, err := os.Stat(filepath.Join(f.dir, "output", "loom_vieux.png")); err == nil {
		t.Fatal("sortie loom_* non purgée")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "output", "loom_00001_.png")); err == nil {
		t.Fatal("copie ComfyUI non supprimée")
	}
	// Défaut 1024 ; vidéo : extension du fichier produit.
	f.output, f.polls = "loom_00002_.webm", 0
	_, ext, _ = f.engine().Generate(context.Background(), workflow, "x", time.Second, "", 0, 0)
	inputs = f.graphs[1]["3"].(map[string]any)["inputs"].(map[string]any)
	if ext != ".webm" || inputs["width"] != 1024.0 || inputs["height"] != 1024.0 {
		t.Fatalf("vidéo : %q %v", ext, inputs)
	}
}

func TestGenerateWithInputImage(t *testing.T) {
	f := newFakeComfy(t)
	edit := `{"1":{"inputs":{"image":"{IMAGE}","text":"{PROMPT}"}}}`
	_, _, err := f.engine().Generate(context.Background(), edit, "x", time.Second, "", 0, 0)
	if err == nil || err.Error() != "ce modèle ÉDITE une photo existante : mets le chemin du fichier "+
		"image (ex. C:/photos/moi.jpg) dans ton message, avec l'instruction." {
		t.Fatalf("sans photo : %v", err)
	}
	photo := filepath.Join(t.TempDir(), "moi.jpg")
	os.WriteFile(photo, []byte("JPEG"), 0o644)
	if _, _, err := f.engine().Generate(context.Background(), edit, "x", time.Second, photo, 0, 0); err != nil {
		t.Fatal(err)
	}
	if f.uploads[0] != "moi.jpg:JPEG" || f.graphs[0]["1"].(map[string]any)["inputs"].(map[string]any)["image"] != "up_moi.jpg" {
		t.Fatalf("upload %v graphe %v", f.uploads, f.graphs)
	}
}

func TestGenerateErrors(t *testing.T) {
	f := newFakeComfy(t)
	f.status = "refuse"
	_, _, err := f.engine().Generate(context.Background(), workflow, "x", time.Second, "", 0, 0)
	if err == nil || !strings.HasPrefix(err.Error(), `workflow refusé par ComfyUI : {"error":`) {
		t.Fatalf("refus : %v", err)
	}
	f.status, f.polls = "error", 0
	if _, _, err = f.engine().Generate(context.Background(), workflow, "x", time.Second, "", 0, 0); err == nil ||
		err.Error() != "génération échouée côté ComfyUI : CUDA out of memory" {
		t.Fatalf("échec : %v", err)
	}
	f.status, f.polls = "", -1000
	if _, _, err = f.engine().Generate(context.Background(), workflow, "x", 50*time.Millisecond, "", 0, 0); err == nil ||
		err.Error() != "génération sans réponse après 0 s (timeout)." {
		t.Fatalf("délai : %v", err)
	}
	if _, _, err = f.engine().Generate(context.Background(), `{"a": "{PROMPT}" ,}`, "x", time.Second, "", 0, 0); err == nil ||
		!strings.HasPrefix(err.Error(), "workflow.json invalide après injection : ") {
		t.Fatalf("json : %v", err)
	}
}

func TestFreeAndIsUp(t *testing.T) {
	f := newFakeComfy(t)
	e := f.engine()
	if !e.IsUp(500 * time.Millisecond) {
		t.Fatal("moteur vivant non vu")
	}
	e.Free(true)
	e.Free(false)
	if len(f.frees) != 2 || f.frees[0]["unload_models"] != true || f.frees[0]["free_memory"] != false || f.frees[1]["free_memory"] != true {
		t.Fatalf("free : %v", f.frees)
	}
	dead := &Comfy{Dir: t.TempDir(), Port: freePort(t)}
	if dead.IsUp(200 * time.Millisecond) {
		t.Fatal("moteur mort vu vivant")
	}
	dead.Free(false) // jamais bloquant ni en erreur
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestEnsureUpLaunchesComfyPython(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	missing := &Comfy{Dir: dir, Port: port}
	py := filepath.Join(dir, ".venv", "Scripts", "python.exe")
	if runtime.GOOS != "windows" {
		py = filepath.Join(dir, ".venv", "bin", "python")
	}
	if err := missing.EnsureUp(context.Background()); err == nil || err.Error() != "ComfyUI introuvable ("+py+") — vérifie comfy_dir dans model.toml." {
		t.Fatalf("python absent : %v", err)
	}
	self, _ := os.Executable()
	b, _ := os.ReadFile(self)
	os.MkdirAll(filepath.Dir(py), 0o755)
	os.WriteFile(py, b, 0o755)
	argv := filepath.Join(t.TempDir(), "argv")
	t.Setenv("GOLOOM_FAKE_COMFY", "1")
	t.Setenv("FAKE_ARGV", argv)
	e := &Comfy{Dir: dir, Port: port, ProbeEvery: 50 * time.Millisecond}
	if err := e.EnsureUp(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(argv)
	if string(got) != fmt.Sprintf("main.py --port %d\n%s", port, dir) {
		t.Fatalf("lancement : %q", got)
	}
	e.Stop()
	if e.IsUp(300 * time.Millisecond) {
		t.Fatal("ComfyUI lancé par go-loom toujours vivant après Stop")
	}
}

func TestEnginesOnePerDirAndPort(t *testing.T) {
	var es Engines
	a, b, c := es.For("D:/c", 8188), es.For("D:/c", 8188), es.For("D:/c", 8190)
	if a != b || a == c || len(es.All()) != 2 {
		t.Fatal("une instance par couple (comfy_dir, comfy_port)")
	}
}
