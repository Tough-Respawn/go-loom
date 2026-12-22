package e2e

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	loomrt "github.com/Tough-Respawn/go-loom/internal/runtime"
)

// syncBuffer collecte stderr du binaire pendant qu'il tourne.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Modèles locaux seuls (MOD-02, CFG-06, MOD-34, MOD-36) : le binaire démarre sans
// distant, ignore le dossier cassé, prévient du contexte de repli, et une requête au
// local part vers 127.0.0.1:<[server] port>/v1 avec le plafond et l'extra_body locaux.
func TestBinaryServesLocalModels(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"bonjour"}})
	defer fake.Close()
	u, _ := url.Parse(fake.URL)
	root, web, bin := t.TempDir(), freePort(t), buildBinary(t)
	// [server] bin : un fichier existant, sinon la machine est « à installer » (CAL-01) ;
	// le faux serveur occupe le port, donc rien n'est lancé.
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\nmax_tokens = 4096\n[server]\nport = %s\nbin = %q\n", web, u.Port(), filepath.ToSlash(bin)))
	writeFile(t, filepath.Join(root, "models", "local", "text", "ok", "model.toml"),
		"repo = \"org/ok\"\nfilename = \"ok.gguf\"\nn_layers = 4\nsize_mb = 1\n")
	writeFile(t, filepath.Join(root, "models", "local", "text", "ko", "model.toml"),
		"repo = \"org/ko\"\nfilename = \"ko.gguf\"\nsize_mb = 1\n")

	cmd := exec.Command(bin)
	cmd.Dir = root
	stdout, _ := cmd.StdoutPipe()
	var stderr syncBuffer
	cmd.Stderr = &stderr
	child, err := loomrt.Spawn(cmd, nil) // meurt avec le test, même tué à son délai
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Stop() })
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	var before []string
	base := ""
	for base == "" {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("binaire arrêté ; stdout %q ; stderr %s", before, stderr.String())
			}
			if strings.HasPrefix(l, "[loom-chat] http://127.0.0.1:") {
				base = strings.Fields(l)[1]
			} else {
				before = append(before, l)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("le binaire n'a pas affiché son URL en 15 s")
		}
	}
	warn := strings.Join(before, "\n")
	if !strings.Contains(warn, "REPLI NEUTRE") || !strings.Contains(warn, "16384") || !strings.Contains(warn, "ok") {
		t.Fatalf("avertissement de contexte absent : %q", before)
	}
	if !strings.Contains(stderr.String(), "[loom] modele ignore : ko") {
		t.Fatalf("stderr sans le modèle ignoré : %s", stderr.String())
	}

	resp, err := http.PostForm(base+"chat", url.Values{"message": {"salut"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(raw), "bonjour") {
		t.Fatalf("flux : %s", raw)
	}
	reqs := turnRequests(fake)
	if len(reqs) != 1 {
		t.Fatalf("%d requêtes reçues", len(reqs))
	}
	b := reqs[0].Body
	system := b["messages"].([]any)[0].(map[string]any)["content"].(string)
	if b["model"] != "ok" || b["max_tokens"] != 4096.0 || b["repeat_penalty"] != 1.1 || b["repeat_last_n"] != 64.0 ||
		reqs[0].Header.Get("Authorization") != "Bearer loom-local" || !strings.Contains(system, "GOLDEN RULES") {
		t.Fatalf("requête locale : %v (Authorization %q)", b, reqs[0].Header.Get("Authorization"))
	}
}
