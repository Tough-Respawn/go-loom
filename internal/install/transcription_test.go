package install

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// whisperNet simule GitHub (releases de whisper.cpp, archives au faux whisper-server)
// et Hugging Face (modèle) ; hits compte toutes les requêtes.
type whisperNet struct {
	gh    *llamacpp.GitHub
	hf    *hf.Client
	model []byte
	hits  atomic.Int64
	mu    sync.Mutex
	got   []string // archives et reprises servies
}

func (n *whisperNet) note(s string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.got = append(n.got, s)
}

func (n *whisperNet) seen() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.got, ",")
}

func whisperExe() string {
	if goruntime.GOOS == "windows" {
		return "whisper-server.exe"
	}
	return "whisper-server"
}

func newWhisperNet(t *testing.T) *whisperNet {
	n := &whisperNet{model: bytes.Repeat([]byte("ggml"), 300_000)}
	self, _ := os.Executable()
	exe, _ := os.ReadFile(self)
	var zb bytes.Buffer
	z := zip.NewWriter(&zb)
	w, _ := z.Create("Release/" + whisperExe())
	w.Write(exe)
	z.Close()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.hits.Add(1)
		switch r.URL.Path {
		case "/repos/ggml-org/whisper.cpp/releases":
			fmt.Fprintf(w, `[{"tag_name":"v1.9.6","assets":[]},{"tag_name":"b5907","prerelease":true,"assets":[
				{"name":"whisper-bin-x64.zip","browser_download_url":"%[1]s/cpu.zip","size":%[2]d},
				{"name":"whisper-bin-win-cuda-12.4.0-x64.zip","browser_download_url":"%[1]s/cuda.zip","size":%[3]d}]}]`,
				srv.URL, zb.Len(), 735<<20)
		case "/cpu.zip", "/cuda.zip":
			n.note(r.URL.Path)
			w.Write(zb.Bytes())
		case "/api/models/ggerganov/whisper.cpp":
			fmt.Fprint(w, `{"siblings":[{"rfilename":"ggml-small-q8_0.bin","size":264464607}]}`)
		case "/ggerganov/whisper.cpp/resolve/main/ggml-small-q8_0.bin":
			start := 0
			if rg := r.Header.Get("Range"); rg != "" {
				n.note(rg)
				start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
				w.Header().Set("Content-Length", strconv.Itoa(len(n.model)-start))
				w.WriteHeader(http.StatusPartialContent)
			}
			w.Write(n.model[start:])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	n.gh = &llamacpp.GitHub{API: srv.URL, HTTP: srv.Client()}
	n.hf = &hf.Client{Base: srv.URL, HTTP: srv.Client()}
	t.Setenv("GOLOOM_FAKE_VERSION", "usage: whisper-server [options]") // réponse à `-h`
	return n
}

// transcriptionSetup : installeur sur le faux réseau, ffmpeg seul trouvé sur le PATH.
func transcriptionSetup(t *testing.T, root string, n *whisperNet, yes bool, input string) (*Setup, *bytes.Buffer) {
	s, out := setupFor(t, root, yes, input)
	s.GitHub, s.HF = n.gh, n.hf
	s.LookPath = func(name string) (string, error) {
		if name == "ffmpeg" {
			return "/usr/bin/ffmpeg", nil
		}
		return "", os.ErrNotExist
	}
	s.defaults()
	return s, out
}

func lastReport(s *Setup) [3]string { return s.report[len(s.report)-1] }

func TestSetupTranscriptionInstallsThenNothingToDo(t *testing.T) { // DEP-07, CAL-01
	root := t.TempDir()
	n := newWhisperNet(t)
	partial := filepath.Join(root, "models", "whisper", ".cache", "huggingface", "download", "ggml-small-q8_0.bin.incomplete")
	os.MkdirAll(filepath.Dir(partial), 0o755)
	os.WriteFile(partial, n.model[:1000], 0o644) // coupure d'un premier passage
	s, out := transcriptionSetup(t, root, n, true, "")
	s.stepTranscription(runtime.Hardware{})
	bin := filepath.Join(root, "var", "runtime", "whisper", "b5907", "Release", whisperExe())
	cfg, _ := config.Load(root)
	local, _ := os.ReadFile(filepath.Join(root, "config", "local.toml"))
	if r := lastReport(s); r[0] != "transcription" || r[1] != "fait" || cfg.Transcription.Bin != filepath.ToSlash(bin) ||
		!strings.Contains(string(local), `model = "models/whisper/ggml-small-q8_0.bin"`) {
		t.Fatalf("bilan %v, config %+v\n%s\n%s", lastReport(s), cfg.Transcription, local, out)
	}
	model, _ := os.ReadFile(filepath.Join(root, "models", "whisper", "ggml-small-q8_0.bin"))
	if !bytes.Equal(model, n.model) || n.seen() != "/cpu.zip,bytes=1000-" {
		t.Fatalf("modèle %d octets, servis : %s", len(model), n.seen())
	}
	if !strings.Contains(out.String(), "252 Mo") || !strings.Contains(out.String(), "var/runtime/whisper/b5907") {
		t.Fatalf("tailles et destination non annoncées :\n%s", out)
	}

	hits := n.hits.Load()
	s, out = transcriptionSetup(t, root, n, true, "")
	s.stepTranscription(runtime.Hardware{})
	if r := lastReport(s); r[1] != "ok" || n.hits.Load() != hits || !strings.Contains(out.String(), "rien à faire") {
		t.Fatalf("relance : %v, %d requêtes\n%s", r, n.hits.Load()-hits, out)
	}

	os.Remove(filepath.Join(root, "config", "local.toml")) // binaire déjà extrait : réemploi sans réseau
	s, out = transcriptionSetup(t, root, n, true, "")
	s.stepTranscription(runtime.Hardware{})
	cfg, _ = config.Load(root)
	if r := lastReport(s); r[1] != "fait" || cfg.Transcription.Bin != filepath.ToSlash(bin) || n.hits.Load() != hits {
		t.Fatalf("réemploi : %v, bin %q, %d requêtes\n%s", r, cfg.Transcription.Bin, n.hits.Load()-hits, out)
	}
}

// Sur GPU NVIDIA, la variante CUDA est proposée mais la réponse par défaut reste le CPU :
// le GPU est réservé au modèle local (OUT-39).
func TestSetupTranscriptionCUDAIsOptIn(t *testing.T) { // DEP-07
	nvidia := runtime.Hardware{GPU: true, Backend: "CUDA", Discrete: true}
	n := newWhisperNet(t)
	s, out := transcriptionSetup(t, t.TempDir(), n, true, "")
	s.stepTranscription(nvidia)
	if n.seen() != "/cpu.zip" || !strings.Contains(out.String(), "CUDA (735 Mo)") || !strings.Contains(out.String(), "(o/n) [n] (--yes)") {
		t.Fatalf("--yes : %s\n%s", n.seen(), out)
	}
	n = newWhisperNet(t)
	s, out = transcriptionSetup(t, t.TempDir(), n, false, "o\n\n\n")
	s.stepTranscription(nvidia)
	if n.seen() != "/cuda.zip" || lastReport(s)[1] != "fait" {
		t.Fatalf("CUDA acceptée : %s %v\n%s", n.seen(), lastReport(s), out)
	}
}

// ffmpeg absent : commande d'installation de la plateforme, étape non bloquante.
func TestSetupTranscriptionFFmpegMissing(t *testing.T) { // DEP-07
	for goos, hint := range map[string]string{"windows": "winget install Gyan.FFmpeg", "linux": "sudo apt install ffmpeg"} {
		root := t.TempDir()
		bin, model := filepath.Join(root, "ws", whisperExe()), filepath.Join(root, "ggml.bin")
		writeTestFile(t, bin, "x")
		writeTestFile(t, model, "ggml")
		writeTestFile(t, filepath.Join(root, "config", "local.toml"),
			fmt.Sprintf("[transcription]\nbin = %q\nmodel = %q\n", filepath.ToSlash(bin), filepath.ToSlash(model)))
		s, out := setupFor(t, root, true, "") // réseau fermé, rien sur le PATH
		s.GOOS = goos
		s.defaults()
		s.stepTranscription(runtime.Hardware{})
		if r := lastReport(s); r[1] != "manuel" || !strings.Contains(r[2], hint) || !strings.Contains(out.String(), "[attention] ffmpeg absent : "+hint) {
			t.Fatalf("%s : %v\n%s", goos, r, out)
		}
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
