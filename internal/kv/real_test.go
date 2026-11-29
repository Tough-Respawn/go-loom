package kv

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Preuve sur un vrai llama-server, sans GPU (CTX-22, CTX-24) : sauvegarde du slot 0,
// redémarrage du serveur, reprise à chaud, puis le même préfixe n'est pas recalculé.
// Lancé seulement si LOOM_REAL_LLAMA_BIN et LOOM_REAL_LLAMA_MODEL sont posées ;
// port LOOM_REAL_LLAMA_PORT (défaut 18092).
func TestRealLlamaServerSaveRestore(t *testing.T) {
	bin, model := os.Getenv("LOOM_REAL_LLAMA_BIN"), os.Getenv("LOOM_REAL_LLAMA_MODEL")
	if bin == "" || model == "" {
		t.Skip("LOOM_REAL_LLAMA_BIN et LOOM_REAL_LLAMA_MODEL absentes")
	}
	port := os.Getenv("LOOM_REAL_LLAMA_PORT")
	if port == "" {
		port = "18092"
	}
	root := "http://127.0.0.1:" + port
	slots := t.TempDir()
	start := func() func() {
		cmd := exec.Command(bin, "-m", model, "--host", "127.0.0.1", "--port", port, "-c", "4096", "--parallel", "1",
			"-ngl", "0", "--jinja", "--slot-save-path", slots)
		cmd.Env = append(os.Environ(), "CUDA_VISIBLE_DEVICES=-1") // aucun GPU
		logf, _ := os.Create(filepath.Join(t.TempDir(), "llama.log"))
		cmd.Stdout, cmd.Stderr = logf, logf
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop := func() { cmd.Process.Kill(); cmd.Wait(); logf.Close() }
		for deadline := time.Now().Add(180 * time.Second); ; time.Sleep(500 * time.Millisecond) {
			if resp, err := http.Get(root + "/health"); err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return stop
				}
			}
			if time.Now().After(deadline) {
				stop()
				b, _ := os.ReadFile(logf.Name())
				t.Fatalf("llama-server pas prêt en 180 s :\n%s", b)
			}
		}
	}
	prefix := []map[string]any{
		{"role": "system", "content": "Tu es un assistant concis. " + strings.Repeat("Règle : réponds en français, sans détour. ", 60)},
		{"role": "user", "content": "Donne un mot qui rime avec chat."},
	}
	chat := func(msgs []map[string]any) map[string]any {
		body, _ := json.Marshal(map[string]any{"messages": msgs, "max_tokens": 4, "id_slot": 0, "temperature": 0, "stream": false})
		resp, err := http.Post(root+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		timings, _ := out["timings"].(map[string]any)
		if resp.StatusCode != http.StatusOK || timings == nil {
			t.Fatalf("chat : %d %v", resp.StatusCode, out)
		}
		return timings
	}
	ctx := context.Background()
	var lines []string
	c := &Cache{Root: root, Dir: slots, HotResume: true, Log: func(e string, kv ...any) {
		b, _ := json.Marshal(kv)
		lines = append(lines, e+" "+string(b))
	}}

	stop := start()
	first := chat(prefix)
	t.Logf("premier tour : prompt_n=%v cache_n=%v", first["prompt_n"], first["cache_n"])
	if st := c.slotState(ctx, "lfm"); st != "chaud" {
		t.Fatalf("slot 0 après un tour : %s", st)
	}
	if !c.Save(ctx, "lfm", "turnend.kv", "s1") {
		t.Fatalf("save refusé : %v", lines)
	}
	if info, err := os.Stat(filepath.Join(slots, "turnend.kv")); err != nil || info.Size() == 0 {
		t.Fatalf("fichier de slot : %v", err)
	}
	stop()

	stop = start() // serveur relancé : slot vide
	defer stop()
	if st := c.slotState(ctx, "lfm"); st != "froid" {
		t.Fatalf("slot 0 après redémarrage : %s", st)
	}
	if !c.HotResumeTry(ctx, "lfm", "s1") {
		t.Fatalf("reprise à chaud refusée : %v", lines)
	}
	again := chat(prefix)
	t.Logf("après reprise : prompt_n=%v cache_n=%v", again["prompt_n"], again["cache_n"])
	for _, l := range lines {
		t.Log(l)
	}
	if cached, _ := again["cache_n"].(float64); cached < first["prompt_n"].(float64)/2 {
		t.Fatalf("préfixe recalculé malgré la restauration : cache_n=%v pour prompt_n initial %v", again["cache_n"], first["prompt_n"])
	}
}
