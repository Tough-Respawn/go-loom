package calltrace

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// CTX-31 : copie intégrale de chaque requête modèle, sans `stream`, avec `purpose`.
func TestDumpRequests(t *testing.T) {
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = string(b)
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "dump")
	t.Setenv("LOOM_DUMP_REQUESTS", dir)
	c := &http.Client{Transport: FromEnv(http.DefaultTransport)}
	body := `{"model":"m","stream":true,"messages":[{"role":"system","content":"S"},{"role":"user","content":"é"}]}`
	req, _ := http.NewRequestWithContext(WithPurpose(context.Background(), "turn"), http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if seen != body {
		t.Fatalf("corps altéré : %q", seen)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || !regexp.MustCompile(`^\d{8}T\d{6}_\d{3}_turn\.json$`).MatchString(entries[0].Name()) {
		t.Fatalf("fichiers : %v", entries)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	var dump map[string]any
	json.Unmarshal(raw, &dump)
	ms := dump["messages"].([]any)
	if dump["purpose"] != "turn" || ms[0].(map[string]any)["role"] != "system" || dump["stream"] != nil || !strings.Contains(string(raw), "é") {
		t.Fatalf("copie : %s", raw)
	}

	// Sans la variable : aucun fichier ; autre route : jamais copiée.
	t.Setenv("LOOM_DUMP_REQUESTS", "")
	if FromEnv(http.DefaultTransport) != http.DefaultTransport {
		t.Fatal("transport enveloppé sans LOOM_DUMP_REQUESTS")
	}
	d := &Dump{Dir: dir, Base: http.DefaultTransport}
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	resp, _ = (&http.Client{Transport: d}).Do(req)
	resp.Body.Close()
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatal("route hors chat copiée")
	}
	if Purpose(context.Background()) != "turn" {
		t.Fatal("rôle par défaut")
	}
}
