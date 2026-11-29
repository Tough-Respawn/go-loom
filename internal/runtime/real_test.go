package runtime

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/llm"
)

// processAlive : le PID tourne encore.
func processAlive(pid int) bool {
	if goruntime.GOOS == "windows" {
		out, _ := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH").Output()
		return strings.Contains(string(out), strconv.Itoa(pid))
	}
	_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	return err == nil
}

// complete envoie une vraie complétion au serveur local.
func complete(t *testing.T, m *Manager, model string) (string, error) {
	t.Helper()
	c := &llm.Client{BaseURL: m.URL(), APIKey: "loom-local", ReadTimeout: 120 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := c.Stream(ctx, llm.Request{Model: model, MaxTokens: 24, Extra: LocalExtra(), Messages: []map[string]any{
		{"role": "system", "content": "Réponds en un seul mot."},
		{"role": "user", "content": "Quelle est la capitale de la France ?"},
	}}, nil)
	return res.Text, err
}

// TestRealLlamaServer : vrai llama-server et vrai GGUF, opt-in (GOLOOM_REAL_LLAMA,
// GOLOOM_REAL_GGUF, port GOLOOM_REAL_PORT ou 18091). Démarrage, santé, complétion,
// bascule vers un second id, arrêt, puis mort forcée du parent : aucun orphelin.
func TestRealLlamaServer(t *testing.T) {
	bin, gguf := os.Getenv("GOLOOM_REAL_LLAMA"), os.Getenv("GOLOOM_REAL_GGUF")
	if bin == "" || gguf == "" {
		t.Skip("GOLOOM_REAL_LLAMA et GOLOOM_REAL_GGUF non posés")
	}
	port := 18091
	if p, err := strconv.Atoi(os.Getenv("GOLOOM_REAL_PORT")); err == nil {
		port = p
	}
	root := t.TempDir()
	write := func(path, content string) {
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"ministral-a", "ministral-b"} {
		write(filepath.Join(root, "models", "local", "text", id, "model.toml"), fmt.Sprintf(
			"repo = \"mistralai/Ministral-3-3B-Instruct-2512-GGUF\"\nfilename = %q\nn_layers = 26\nsize_mb = 2048\ncontext = 4096\n", filepath.ToSlash(gguf)))
	}
	write(filepath.Join(root, "config", "local.toml"), fmt.Sprintf("[server]\nport = %d\nbin = %q\n", port, filepath.ToSlash(bin)))
	cfg, err := config.Load(root)
	if err != nil || len(cfg.Locals) != 2 {
		t.Fatalf("config : %v %+v", err, cfg)
	}
	m := New(root, cfg.Server, cfg.Locals)
	defer m.Stop()
	notice := func(s string) { t.Logf("notice : %s", s) }

	t0 := time.Now()
	if err := m.Ensure(context.Background(), "ministral-a", notice); err != nil {
		t.Fatal(err)
	}
	t.Logf("ministral-a prêt en %s ; état %+v", time.Since(t0).Round(time.Millisecond), m.State())
	log, _ := os.ReadFile(filepath.Join(root, "var", "logs", "serve.log"))
	head := strings.SplitN(string(log), "\n", 3)
	t.Logf("serve.log :\n%s\n%s", head[0], head[1])
	pidA := m.cur.child.Cmd.Process.Pid
	if st := m.State(); !st.Ready || !st.Managed || st.Model != "ministral-a" {
		t.Fatalf("état : %+v", st)
	}
	text, err := complete(t, m, "ministral-a")
	if err != nil || strings.TrimSpace(text) == "" {
		t.Fatalf("complétion a : %q %v", text, err)
	}
	t.Logf("complétion a : %q", text)

	t0 = time.Now()
	if err := m.Ensure(context.Background(), "ministral-b", notice); err != nil {
		t.Fatal(err)
	}
	pidB := m.cur.child.Cmd.Process.Pid
	t.Logf("bascule vers ministral-b en %s ; PID %d -> %d", time.Since(t0).Round(time.Millisecond), pidA, pidB)
	if processAlive(pidA) || pidA == pidB {
		t.Fatalf("l'ancien llama-server (PID %d) tourne encore", pidA)
	}
	if text, err = complete(t, m, "ministral-b"); err != nil || strings.TrimSpace(text) == "" {
		t.Fatalf("complétion b : %q %v", text, err)
	}
	t.Logf("complétion b : %q", text)
	text, err = complete(t, m, "id-inexistant")
	t.Logf("requête pour un autre id au llama-server direct : texte %q, erreur %v", text, err)

	if !m.Stop() {
		t.Fatal("Stop doit rendre true")
	}
	if processAlive(pidB) {
		t.Fatalf("llama-server (PID %d) tourne encore après Stop", pidB)
	}
	if st := m.State(); st.Reachable || st.Managed {
		t.Fatalf("état après Stop : %+v", st)
	}

	// Parent tué de force (TerminateProcess, comme taskkill /F) : le Job Object tue l'enfant.
	self, _ := os.Executable()
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), "GOLOOM_FAKE_PARENT=1", "FAKE_ROOT="+t.TempDir(), "FAKE_PORT="+strconv.Itoa(port), "FAKE_BIN="+bin, "FAKE_GGUF="+gguf)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	fields := strings.Fields(line)
	if len(fields) != 2 || fields[0] != "prêt" {
		cmd.Process.Kill()
		t.Fatalf("parent : %q", line)
	}
	pid, _ := strconv.Atoi(fields[1])
	if !processAlive(pid) {
		t.Fatalf("llama-server du parent (PID %d) absent", pid)
	}
	cmd.Process.Kill()
	cmd.Wait()
	t0 = time.Now()
	for processAlive(pid) {
		if time.Since(t0) > 5*time.Second {
			t.Fatalf("llama-server orphelin (PID %d) 5 s après la mort forcée du parent", pid)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("parent tué : llama-server (PID %d) disparu en %s", pid, time.Since(t0).Round(time.Millisecond))
}
