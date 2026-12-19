package install

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/hf"
)

func wizardConfig(t *testing.T, root string) func() *config.Config {
	return func() *config.Config {
		c, err := config.Load(root)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
}

func TestWizardRemoteInheritsKey(t *testing.T) { // CAL-51
	var auth string
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"data":[{"id":"glm-5"},{"id":"glm-4.7"}]}`)
	}))
	defer prov.Close()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "models", "remote", "glm-a"), 0o755)
	os.WriteFile(filepath.Join(root, "models", "remote", "glm-a", "model.toml"), []byte(fmt.Sprintf("base_url = %q\nmodel = \"glm-4.7\"\napi_key = \"sk-secret-a\"\n", prov.URL+"/")), 0o644)
	w := NewWizard(WizardDeps{Config: wizardConfig(t, root)})
	var replies []string
	step := func(m string) (string, []string, bool, bool, bool) {
		r, c, s, d, ch := w.Step(m)
		replies = append(replies, r+strings.Join(c, ","))
		return r, c, s, d, ch
	}
	if r, _, secret, _, _ := step("/add-model distant " + prov.URL + " sk-colle"); !secret || !strings.Contains(r, "glm-a") || !strings.Contains(r, "régénère") {
		t.Fatalf("étape clé : %q secret=%v", r, secret)
	}
	r, choices, _, _, _ := step("hériter")
	if auth != "Bearer sk-secret-a" || len(choices) != 2 || choices[0] != "glm-4.7" {
		t.Fatalf("liste des modèles : %q %v (auth %q)", r, choices, auth)
	}
	step("glm-5")
	_, _, _, done, changed := step("glm-b contexte=131072 vision=oui")
	if !done || !changed {
		t.Fatalf("fin : done=%v changed=%v", done, changed)
	}
	var m map[string]any
	b, _ := os.ReadFile(filepath.Join(root, "models", "remote", "glm-b", "model.toml"))
	if !strings.Contains(string(b), `api_key = "sk-secret-a"`) || !strings.Contains(string(b), "context = 131072") || !strings.Contains(string(b), "vision = true") || !strings.Contains(string(b), `model = "glm-5"`) {
		t.Fatalf("model.toml : %s %v", b, m)
	}
	for _, r := range replies {
		if strings.Contains(r, "sk-secret-a") {
			t.Fatalf("clé héritée exposée : %q", r)
		}
	}
}

func TestWizardLocalDownloadsAndMounts(t *testing.T) { // CAL-52, CAL-22
	h := &fakeHF{}
	srv := httptest.NewServer(h)
	defer srv.Close()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "config"), 0o755)
	hold := 0
	w := NewWizard(WizardDeps{Config: wizardConfig(t, root), HF: &hf.Client{Base: srv.URL, HTTP: srv.Client()},
		Machine: func() Machine {
			return Machine{VRAMMB: 6144, RAMMB: 32768, Margin: 6144, Context: 16384, Slots: 1, GPU: true}
		},
		Hold: func() func() { hold++; return func() { hold-- } }})
	r, choices, _, _, _ := w.Step("/add-model local qwen 4b")
	if len(choices) == 0 || !strings.Contains(r, "org/Qwen-4B-GGUF") {
		t.Fatalf("recherche : %q %v", r, choices)
	}
	r, choices, _, _, _ = w.Step("1")
	if !strings.Contains(r, "q-Q4_K_M.gguf") || len(choices) != 2 {
		t.Fatalf("inventaire : %q %v", r, choices)
	}
	r, _, _, _, _ = w.Step("1")
	if !strings.Contains(r, "qwen-4b") {
		t.Fatalf("id proposé : %q", r)
	}
	if _, _, _, done, _ := w.Step("ok"); done {
		t.Fatal("terminé avant la fin du téléchargement")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		busy, status, mounted := w.Status()
		if !busy {
			if !mounted || !strings.Contains(status, "« qwen-4b »") {
				t.Fatalf("fin : %q mounted=%v", status, mounted)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("téléchargement bloqué : %q", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, _, mounted := w.Status(); mounted {
		t.Fatal("montage signalé deux fois")
	}
	b, _ := os.ReadFile(filepath.Join(root, "models", "local", "text", "qwen-4b", "model.toml"))
	if !strings.Contains(string(b), `filename = "q-Q4_K_M.gguf"`) || !strings.Contains(string(b), `mmproj_filename = "a-mmproj.gguf"`) || hold != 0 {
		t.Fatalf("model.toml : %s (garde %d)", b, hold)
	}
}

// CAL-23 : /add-model relancé sur un téléchargement resté en plan (même dépôt, même
// quant, même id) le reprend au lieu de refuser l'id ; dossier d'un autre quant : refus ;
// téléchargement déjà en cours dans ce dossier : refus.
func TestWizardResumesInterrupted(t *testing.T) {
	srv := httptest.NewServer(&fakeHF{})
	defer srv.Close()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "config"), 0o755)
	w := NewWizard(WizardDeps{Config: wizardConfig(t, root), HF: &hf.Client{Base: srv.URL, HTTP: srv.Client()},
		Machine: func() Machine {
			return Machine{VRAMMB: 6144, RAMMB: 32768, Margin: 6144, Context: 16384, Slots: 1, GPU: true}
		}})
	w.Step("/add-model local qwen 4b")
	w.Step("1")
	w.Step("1")
	dir := filepath.Join(root, "models", "local", "text", "qwen-4b")
	WriteModelTOML(dir, "org/Qwen-4B-GGUF", "q-Q8_0.gguf", 1, "")
	if r, _, _, _, _ := w.Step("ok"); !strings.Contains(r, "existe déjà") {
		t.Fatalf("dossier d'un autre quant : %q", r)
	}
	WriteModelTOML(dir, w.repo, w.pick.Filename, w.pick.SizeMB, w.mmproj)
	downloading.Store(dir, true)
	if r, _, _, _, _ := w.Step("ok"); !strings.Contains(r, "déjà en cours") {
		t.Fatalf("téléchargement en cours ailleurs : %q", r)
	}
	downloading.Delete(dir)
	if r, _, _, _, _ := w.Step("ok"); !strings.Contains(r, "Téléchargement de q-Q4_K_M.gguf") {
		t.Fatalf("reprise : %q", r)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		busy, status, mounted := w.Status()
		if !busy {
			if !mounted {
				t.Fatalf("fin : %q", status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("téléchargement bloqué : %q", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, ok := downloading.Load(dir); ok {
		t.Fatal("dossier resté marqué en cours")
	}
}

// fakeHF : recherche, inventaire, fichiers.
type fakeHF struct{}

func (fakeHF) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/models":
		fmt.Fprint(w, `[{"id":"org/Qwen-4B-GGUF","downloads":10}]`)
	case r.URL.Path == "/api/models/org/Qwen-4B-GGUF":
		fmt.Fprint(w, `{"siblings":[{"rfilename":"q-Q4_K_M.gguf","size":2000},{"rfilename":"z-mmproj.gguf","size":500},{"rfilename":"a-mmproj.gguf","size":900},{"rfilename":"q-Q8_0.gguf","size":4000}]}`)
	case strings.Contains(r.URL.Path, "/resolve/main/"):
		w.Write([]byte("pas un vrai gguf"))
	default:
		http.NotFound(w, r)
	}
}
