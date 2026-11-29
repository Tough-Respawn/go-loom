package e2e

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// WEB-21 et MOD-41 sur le binaire réel : un modèle image découvert sur disque, un faux
// ComfyUI qui rend un PNG pour tout prompt_id.
func TestBinaryGeneratesImageWithFakeComfy(t *testing.T) {
	var mu sync.Mutex
	var graphs []string
	comfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/system_stats":
			fmt.Fprint(w, `{}`)
		case r.URL.Path == "/prompt":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			graphs = append(graphs, string(b))
			mu.Unlock()
			fmt.Fprint(w, `{"prompt_id":"p1"}`)
		case strings.HasPrefix(r.URL.Path, "/history/"):
			fmt.Fprint(w, `{"p1":{"status":{"status_str":"success"},"outputs":{"9":{"images":[{"filename":"loom_00001_.png","subfolder":"","type":"output"}]}}}}`)
		case r.URL.Path == "/view":
			w.Write([]byte("\x89PNG\r\n\x1a\nfaux"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer comfy.Close()
	_, comfyPort, _ := net.SplitHostPort(strings.TrimPrefix(comfy.URL, "http://"))

	fake := fakellm.Start(fakellm.Reply{Text: []string{"jamais appelé"}})
	defer fake.Close()
	root := t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf("[chat]\nweb_port = %d\n", port))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"), fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))
	img := filepath.Join(root, "models", "local", "image", "sdxl")
	writeFile(t, filepath.Join(img, "model.toml"), fmt.Sprintf("comfy_dir = %q\ncomfy_port = %s\ntimeout = 30\n", filepath.ToSlash(t.TempDir()), comfyPort))
	writeFile(t, filepath.Join(img, "workflow.json"), `{"6":{"inputs":{"text":"{PROMPT}"}},"3":{"inputs":{"seed":"{SEED}"}}}`)

	base := start(t, buildBinary(t), root)
	resp, err := http.PostForm(base+"session/new", url.Values{"model": {"sdxl"}})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("session/new : %v %v", err, resp)
	}
	resp.Body.Close()
	sse := chat(t, base, "un chat")
	m := regexp.MustCompile(`/genimg/([0-9a-f]{12})/(loom_\d+\.png)`).FindStringSubmatch(sse)
	if m == nil || !strings.HasSuffix(strings.TrimSpace(sse), `data: {"type":"status","label":""}`) {
		t.Fatalf("flux : %s", sse)
	}
	if _, err := os.Stat(filepath.Join(root, "var", "sessions", m[1], "generated", m[2])); err != nil {
		t.Fatalf("fichier généré : %v", err)
	}
	media, err := http.Get(base + "genimg/" + m[1] + "/" + m[2])
	if err != nil || media.StatusCode != 200 {
		t.Fatalf("GET média : %v %v", err, media)
	}
	media.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(graphs) != 1 || !strings.Contains(graphs[0], `"un chat"`) || strings.Contains(graphs[0], "{SEED}") {
		t.Fatalf("graphe : %v", graphs)
	}
	if len(fake.Requests()) != 0 {
		t.Fatal("le modèle texte ne doit rien recevoir")
	}
}
