package calib

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// tinyGGUF écrit un en-tête dense mistral3 sans tenseur.
func tinyGGUF(t *testing.T, path string, layers uint32) {
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { le(uint64(len(s))); b.WriteString(s) }
	b.WriteString("GGUF")
	le(uint32(3))
	le(uint64(0))
	le(uint64(3))
	str("general.architecture")
	le(uint32(8))
	str("mistral3")
	str("mistral3.block_count")
	le(uint32(4))
	le(layers)
	str("mistral3.context_length")
	le(uint32(4))
	le(uint32(262144))
	os.WriteFile(path, b.Bytes(), 0o644)
}

type fakeSonde struct {
	fakeProbe
	first, back int
}

func (f *fakeSonde) Isolation() (int, int, error) { return f.first, f.back, nil }
func (f *fakeSonde) VerifyCache(ctx int) (CacheCheck, error) {
	r := true
	return CacheCheck{721, 6, 0, 1, &r}, nil
}

func TestRunAndApply(t *testing.T) { // CAL-31, CAL-44, CAL-45, CAL-50
	root := t.TempDir()
	dir := filepath.Join(root, "models", "local", "text", "m")
	os.MkdirAll(dir, 0o755)
	tinyGGUF(t, filepath.Join(dir, "m.gguf"), 26)
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte("# commentaire\nrepo = \"r\"\nfilename = \"m.gguf\"\nn_layers = 26\nsize_mb = 1\ncontext = 16384\n"), 0o644)
	m := config.Local{ID: "m", Dir: dir, Filename: "m.gguf", NLayers: 26, SizeMB: 1, Context: 16384}
	o := Options{Root: root, Model: m, Server: config.Server{Context: 8192, NParallel: 1, HeadroomMB: 640},
		HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 6144, FreeMB: 6000, Threads: 12}, RAMTotalMB: 32768,
		Source: "/rebench", Sonde: func(config.Local) Sonde { return &fakeSonde{fakeProbe{tg: golden()}, 721, 700} }}
	out := Run(o)
	if out.Err != "" || out.Precheck != "incertain" || out.Calib.Context != 262144 || out.Isolation == nil || !*out.Isolation {
		t.Fatalf("calibration : %+v", out)
	}
	text := strings.Join(out.Verdict, "\n")
	// Placement et batchs résolus jusqu'ici par l'exécutant : épinglés (CAL-50).
	if !strings.Contains(text, "contexte 16384 → 262144 (amélioration)") || !strings.Contains(text, "cache_isolation") || len(out.Changes) != 4 ||
		!strings.Contains(text, "placement gpu_total écrit dans model.toml") {
		t.Fatalf("verdict :\n%s", text)
	}
	if out.Archive == "" {
		t.Fatal("archive absente")
	}
	before, _ := os.ReadFile(filepath.Join(dir, "model.toml"))
	if !bytes.Contains(before, []byte("context = 16384")) {
		t.Fatal("rien ne doit être écrit avant la confirmation")
	}
	for range 2 {
		if err := Apply(o, out); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := os.ReadFile(filepath.Join(dir, "model.toml"))
	s := string(after)
	if !strings.Contains(s, "context = 262144") || strings.Count(s, "# context calibré") != 1 || strings.Count(s, "# cache_isolation sondé") != 1 ||
		!strings.Contains(s, "cache_isolation = true") || !strings.HasPrefix(s, "# commentaire\n") || !strings.Contains(s, "n_gpu_layers = 999") || !strings.Contains(s, "ubatch = 512") {
		t.Fatalf("model.toml :\n%s", s)
	}
	arch, _ := os.ReadFile(out.Archive)
	if !strings.Contains(string(arch), `"application"`) || !strings.Contains(string(arch), `"source": "/rebench"`) {
		t.Fatalf("archive :\n%s", arch)
	}

	// Précontrôle : 40 Go sur 6 Go de VRAM et 16 Go de RAM.
	o.RAMTotalMB, o.WeightsMB = 16384, 40960
	called := false
	o.Sonde = func(config.Local) Sonde { called = true; return &fakeSonde{} }
	out = Run(o)
	if out.Precheck != "impossible" || called || !strings.Contains(out.Err, "démarrage impossible") || out.Archive == "" {
		t.Fatalf("précontrôle : %+v", out)
	}
	arch, _ = os.ReadFile(out.Archive)
	if !strings.Contains(string(arch), `"etape": "précontrôle"`) {
		t.Fatalf("archive d'échec : %s", arch)
	}
}

func TestUnknowns(t *testing.T) { // CAL-27
	dir := t.TempDir()
	tinyGGUF(t, filepath.Join(dir, "a-00001-of-00002.gguf"), 4)
	u := Unknowns(filepath.Join(dir, "a-00001-of-00002.gguf"), "")
	if !strings.Contains(strings.Join(u, ","), "catalogue partiel") {
		t.Fatalf("inconnues : %v", u)
	}
}
