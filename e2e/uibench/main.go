// Commande uibench : banc manuel de l'interface (08-interface.md). Elle lance le faux
// serveur modèle, prépare une racine de données temporaire et démarre le vrai binaire
// go-loom dessus ; le navigateur (Playwright) pilote ensuite l'URL affichée.
//
//	go build -o go-loom.exe ./cmd/go-loom
//	go run ./e2e/uibench -bin ./go-loom.exe -port 18765
//
// Script du faux modèle : réflexion puis list_dir, réponse Markdown (titre, gras, code,
// formules, HTML piégé), titre inféré, puis une réponse courte par requête. Un message
// qui contient « lent » attend 8 s avant la réponse (Stop, ligne d'activité, notes).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

func main() {
	bin := flag.String("bin", "", "binaire go-loom à lancer")
	port := flag.Int("port", 18765, "port web de go-loom")
	flag.Parse()
	if *bin == "" {
		fmt.Fprintln(os.Stderr, "uibench : -bin requis")
		os.Exit(2)
	}
	abs, _ := filepath.Abs(*bin)

	fake := fakellm.Start(
		fakellm.Reply{Reasoning: []string{"Je regarde ", "le contenu ", "du dossier."},
			Calls: []fakellm.Call{{ID: "c1", Name: "list_dir", Args: []string{`{"path":`, `"."}`}}}},
		fakellm.Reply{Text: []string{"# Inventaire\n", "Le dossier contient **rapport.txt**.\n\n",
			"```python\nprint(1)\n```\n\n", "Formule : $$x^2$$ et $5€$.\n\n", "<img src=x onerror=alert(1)>"}},
		fakellm.Reply{Text: []string{"Inventaire du dossier"}},
	)
	defer fake.Close()
	fake.Next = func(n int) fakellm.Reply {
		return fakellm.Reply{Text: []string{"Réponse ", fmt.Sprint(n), " avec du **gras**."},
			Usage: &fakellm.Usage{Prompt: 7500, Completion: 20, Total: 7520}}
	}
	target, _ := url.Parse(strings.TrimSuffix(fake.URL, "/v1"))
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	slow := &http.Server{Addr: "127.0.0.1:0", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		slowed := lastUser(body, "lent")
		fmt.Fprintf(os.Stderr, "[uibench] requête modèle %d octets, lente=%v\n", len(body), slowed)
		if slowed {
			select {
			case <-time.After(8 * time.Second):
			case <-r.Context().Done():
				return
			}
		}
		proxy.ServeHTTP(w, r)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	go slow.Serve(ln)

	root, _ := os.MkdirTemp("", "uibench-")
	work := filepath.Join(root, "projet")
	write(filepath.Join(work, "rapport.txt"), "x")
	write(filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\n", *port, filepath.ToSlash(work)))
	write(filepath.Join(root, "models", "remote", "fake", "model.toml"), fmt.Sprintf(
		"base_url = \"http://%s/v1\"\nmodel = \"fake-model\"\ncontext = 10000\n", ln.Addr()))

	cmd := exec.Command(abs)
	cmd.Dir = root
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		panic(err)
	}
	fmt.Println("[uibench] racine", root)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() { cmd.Wait(); sig <- os.Interrupt }()
	<-sig
	cmd.Process.Kill()
}

// lastUser dit si le dernier message utilisateur de la requête contient mot.
func lastUser(body []byte, mot string) bool {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		switch req.Messages[i].Role {
		case "user":
			return strings.Contains(fmt.Sprint(req.Messages[i].Content), mot)
		case "tool", "assistant":
			return false
		}
	}
	return false
}

func write(path, content string) {
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		panic(err)
	}
}
