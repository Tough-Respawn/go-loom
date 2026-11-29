package calib

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// TestRealCalibration : vraie calibration (GOLOOM_REAL_LLAMA, GOLOOM_REAL_GGUF, port
// GOLOOM_REAL_PORT ou 18091), puis application dans un model.toml temporaire.
func TestRealCalibration(t *testing.T) {
	bin, gguf := os.Getenv("GOLOOM_REAL_LLAMA"), os.Getenv("GOLOOM_REAL_GGUF")
	if bin == "" || gguf == "" {
		t.Skip("GOLOOM_REAL_LLAMA et GOLOOM_REAL_GGUF non posés")
	}
	port := 18091
	if p, err := strconv.Atoi(os.Getenv("GOLOOM_REAL_PORT")); err == nil {
		port = p
	}
	root := t.TempDir()
	tmp := filepath.Join(root, "tmp")
	os.MkdirAll(tmp, 0o755)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	dir := filepath.Join(root, "models", "local", "text", "ministral")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte(fmt.Sprintf("# essai\nrepo = \"mistralai/Ministral-3-3B-Instruct-2512-GGUF\"\nfilename = %q\nn_layers = 26\nsize_mb = 2048\n", filepath.ToSlash(gguf))), 0o644)
	os.WriteFile(filepath.Join(root, "config.toml"), nil, 0o644)
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	m := config.Local{ID: "ministral", Dir: dir, Filename: gguf, NLayers: 26, SizeMB: 2048, Repo: "mistralai/Ministral-3-3B-Instruct-2512-GGUF"}
	srv := cfg.Server
	srv.Bin = bin
	hw := runtime.Detect(bin)
	o := Options{Root: root, Model: m, Server: srv, HW: hw, LoadMode: runtime.LoadMode(bin), RAMTotalMB: runtime.RAMTotalMB(),
		Port: port, Source: "go-loom setup", TimeBudget: 600 * time.Second,
		Say: func(s string) { t.Logf("%s %s", time.Now().Format("15:04:05"), s) }}
	t.Logf("matériel %+v, RAM %d Mo", hw, o.RAMTotalMB)
	out := Run(o)
	if out.Err != "" {
		t.Fatalf("échec : %s", out.Err)
	}
	for _, p := range out.Calib.Rungs {
		t.Logf("pente : ctx %d -> %d Mo", p.Ctx, p.MemMB)
	}
	for _, p := range out.Calib.Speeds {
		t.Logf("vitesse : ctx %d -> tg %.1f t/s, pp %.1f t/s, prompt_n %d", p.Ctx, p.TG, p.PP, p.PromptN)
	}
	t.Logf("contexte %d, pente %.1f Ko/token, base %d Mo, capacité %d, budget %d ; %s", out.Calib.Context, out.Calib.SlopeKBTok, out.Calib.BaseMB, out.Calib.CapacityCtx, out.Calib.BudgetMB, out.Calib.Mechanism)
	t.Logf("isolation : %s ; cache : %+v", out.IsolationText, out.Cache)
	t.Logf("verdict :\n%s", strings.Join(out.Verdict, "\n"))
	if out.Calib.Rungs[0].Ctx != 8192 || out.Calib.Rungs[1].Ctx != 16384 || out.Calib.SlopeKBTok <= 0 {
		t.Fatalf("barreaux de pente : %+v", out.Calib.Rungs)
	}
	if err := Apply(o, out); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "model.toml"))
	t.Logf("model.toml après application :\n%s", b)
	if left, _ := filepath.Glob(filepath.Join(tmp, "loom-sonde-*.log")); len(left) != 0 {
		t.Fatalf("journaux de sonde restés : %v", left)
	}
	tl, _ := exec.Command("tasklist", "/FI", "IMAGENAME eq llama-server.exe", "/NH").Output()
	if strings.Contains(string(tl), "llama-server.exe") {
		t.Fatalf("llama-server encore en vie :\n%s", tl)
	}
}
