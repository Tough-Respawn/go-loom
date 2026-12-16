package calib

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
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

// TestRunLazyTable : Qwen4 UD-Q4_K_XL en réduction, l'engram seul dans la partie 2. Avec
// un binaire qui le lit sur le disque, 40 Go de fichiers dont 11 Go de table tiennent
// dans 6 Go de VRAM et 32 Go de RAM ; sans, le précontrôle les refuse.
func TestRunLazyTable(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "models", "local", "text", "q")
	os.MkdirAll(dir, 0o755)
	tinyGGUF(t, filepath.Join(dir, "q-00001-of-00002.gguf"), 26)
	writeGGUF(t, filepath.Join(dir, "q-00002-of-00002.gguf"), &gguf.File{KV: map[string]any{"split.no": int64(1)},
		Tensors: []gguf.Tensor{{Name: "per_layer_token_embd.weight", Elems: 1, Size: 11000 << 20}, {Name: "fin", Elems: 1}}})
	m := config.Local{ID: "q", Dir: dir, Filename: "q-00001-of-00002.gguf", NLayers: 26, SizeMB: 40960, Context: 16384}
	for _, loadMode := range []bool{true, false} {
		o := Options{Root: root, Model: m, Server: config.Server{Context: 8192, NParallel: 1, HeadroomMB: 640},
			HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 6144, FreeMB: 6000, Threads: 12}, RAMTotalMB: 32768,
			WeightsMB: 40960, LoadMode: loadMode, Source: "/rebench",
			Sonde: func(config.Local) Sonde { return &fakeSonde{fakeProbe{tg: golden()}, 721, 700} }}
		out := Run(o)
		arch, _ := os.ReadFile(out.Archive)
		if loadMode && (out.Precheck == "impossible" || !strings.Contains(string(arch), `"--lazy-mode"`)) {
			t.Fatalf("table lue sur le disque : précontrôle %s %s", out.Precheck, out.Err)
		}
		if !loadMode && (out.Precheck != "impossible" || strings.Contains(string(arch), `"--lazy-mode"`)) {
			t.Fatalf("table chargée en RAM : précontrôle %s", out.Precheck)
		}
	}
}

// TestRunSlopeFromHeader : mémoire unifiée, barreaux de pente au bruit près (le second
// plus bas, relevé de Qwen4-35B-A3B) : Run passe à Calibrate le KV de l'en-tête (lignes
// attn_k/attn_v, q8_0, 2 slots imposés par l'isolation), et le contexte n'est pas le
// plancher de 4096.
func TestRunSlopeFromHeader(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "models", "local", "text", "k")
	os.MkdirAll(dir, 0o755)
	writeGGUF(t, filepath.Join(dir, "k.gguf"), &gguf.File{KV: map[string]any{"general.architecture": "llama",
		"llama.block_count": int64(1), "llama.context_length": int64(262144), "llama.embedding_length": int64(64)},
		Tensors: []gguf.Tensor{{Name: "blk.0.attn_k.weight", Elems: 64 * 512, Size: 1 << 20}, {Name: "blk.0.attn_v.weight", Elems: 64 * 512, Size: 1 << 20}, {Name: "fin", Elems: 1}}})
	m := config.Local{ID: "k", Dir: dir, Filename: "k.gguf", NLayers: 1, SizeMB: 2}
	o := Options{Root: root, Model: m, Server: config.Server{Context: 8192, NParallel: 1, HeadroomMB: 640},
		HW: runtime.Hardware{GPU: true, TotalMB: 48789, FreeMB: 46000, Threads: 16}, RAMTotalMB: 56981, Source: "/rebench",
		Sonde: func(config.Local) Sonde {
			return &fakeSonde{fakeProbe{tg: golden(), mem: map[int]int{8192: 20537, 16384: 20465}}, 721, 700}
		}}
	out := Run(o)
	// 1024 lignes K+V par token x 34/32 octets (q8_0) x 2 slots = 2176 octets.
	if out.Err != "" || out.Calib.HeaderSlopeKBTok != 2.1 || out.Calib.Context != 262144 {
		t.Fatalf("pente de l'en-tête %.1f Ko/token, contexte %d, %s", out.Calib.HeaderSlopeKBTok, out.Calib.Context, out.Err)
	}
	// Débit relevé sur une phrase répétée, que la tête MTP devine : annoncé comme un maximum.
	if v := strings.Join(out.Verdict, "\n"); strings.Contains(v, "MTP") {
		t.Fatalf("verdict sans mtp_draft : %s", v)
	}
	o.Model.MTPDraft = 3
	if v := strings.Join(Run(o).Verdict, "\n"); !strings.Contains(v, "MTP") {
		t.Fatalf("verdict avec mtp_draft : %s", v)
	}
}

// writeGGUF écrit l'en-tête f (entiers en uint32, chaînes) et son catalogue, tenseurs à
// la suite (tailles par offsets, sans données : le dernier tenseur vaut 0).
func writeGGUF(t *testing.T, path string, f *gguf.File) {
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { le(uint64(len(s))); b.WriteString(s) }
	b.WriteString("GGUF")
	le(uint32(3))
	le(uint64(len(f.Tensors)))
	le(uint64(len(f.KV)))
	for k, v := range f.KV {
		str(k)
		switch x := v.(type) {
		case int64:
			le(uint32(4))
			le(uint32(x))
		case string:
			le(uint32(8))
			str(x)
		}
	}
	var off uint64
	for _, tn := range f.Tensors {
		str(tn.Name)
		le(uint32(1))
		le(tn.Elems)
		le(uint32(0))
		le(off)
		off += tn.Size
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestValidateFinal(t *testing.T) { // CAL-41
	at := func(tg ...float64) func(int, int) (Point, error) {
		n := 0
		return func(ctx, depth int) (Point, error) { n++; return Point{Ctx: ctx, TG: tg[(n-1)%len(tg)], PP: 300}, nil }
	}
	f := validateFinal(at(18, 18.1), placementReps, 32768, 8192, 20, Constraint{}, false)
	if f.Coherent == nil || *f.Coherent || f.GapPct == nil || *f.GapPct > -9 || f.N != 2 || f.Ctx != 32768 || f.Depth != 8192 {
		t.Fatalf("baisse de vitesse : %+v", f)
	}
	if txt := f.Text(); !strings.Contains(txt, "ne reproduit pas") || !strings.Contains(txt, "à appliquer avec prudence") {
		t.Fatalf("texte : %s", txt)
	}
	if f = validateFinal(at(19.5), placementReps, 32768, 8192, 20, Constraint{}, false); f.Coherent == nil || !*f.Coherent {
		t.Fatalf("dans la marge : %+v", f)
	}
	if f = validateFinal(func(int, int) (Point, error) { return Point{}, errors.New("health timeout") }, placementReps, 32768, 8192, 20, Constraint{}, false); f.Err == "" {
		t.Fatalf("échec : %+v", f)
	}
	// 4000 tokens en 10 s au plus ; 300 t/s donne 13,3 s.
	c := Constraint{NewTokens: 4000, MaxS: 10}
	if f = validateFinal(at(20), placementReps, 32768, 8192, 20, c, false); !strings.Contains(f.Blocking, "13.3 s > 10 s") {
		t.Fatalf("contrainte violée : %+v", f)
	}
	if f = validateFinal(at(20), placementReps, 32768, 8192, 20, c, true); f.Blocking != "" || f.Prefill == nil || !f.Prefill.Insatisfiable || !strings.Contains(f.Text(), "insatisfiable") {
		t.Fatalf("contrainte insatisfiable : %+v", f)
	}
}

// failFinal : la mesure du réglage final (contexte calibré, profondeur de la finale) lève.
type failFinal struct {
	fakeSonde
	at [2]int
}

func (f *failFinal) Run(ctx, depth int) (Point, error) {
	if [2]int{ctx, depth} == f.at {
		return Point{}, errors.New("health timeout")
	}
	return f.fakeSonde.Run(ctx, depth)
}

func TestRunFinalFailsAndAlreadyTop(t *testing.T) { // CAL-41, CAL-50
	root := t.TempDir()
	dir := filepath.Join(root, "models", "local", "text", "m")
	os.MkdirAll(dir, 0o755)
	tinyGGUF(t, filepath.Join(dir, "m.gguf"), 26)
	toml := "filename = \"m.gguf\"\ncontext = 262144\nn_gpu_layers = 999\nubatch = 2048\nbatch = 4096\n"
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte(toml), 0o644)
	ngl := 999
	m := config.Local{ID: "m", Dir: dir, Filename: "m.gguf", NLayers: 26, Context: 262144, NGPULayers: &ngl, UBatch: 2048, Batch: 4096}
	o := Options{Root: root, Model: m, Server: config.Server{NParallel: 1, HeadroomMB: 640},
		HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 6144, Threads: 12}, RAMTotalMB: 32768, Source: "/rebench",
		Sonde: func(m config.Local) Sonde { return &fakePlacementSonde{m} }}
	out := Run(o)
	text := strings.Join(out.Verdict, "\n")
	if out.Err != "" || len(out.Changes) != 0 || !strings.Contains(text, "déjà au top") || strings.Contains(text, "non porté") {
		t.Fatalf("déjà au top :\n%s\n%+v", text, out)
	}
	// Réglage final qui lève : rien d'écrit, archive à l'étape « réglage final ».
	o.Model.Context = 16384
	o.Sonde = func(config.Local) Sonde {
		return &failFinal{fakeSonde{fakeProbe{tg: golden()}, 721, 6}, [2]int{262144, finalDepth(16384)}}
	}
	out = Run(o)
	if !strings.Contains(out.Err, "réglage final") || Apply(o, out) == nil {
		t.Fatalf("réglage final en échec : %+v", out)
	}
	if arch, _ := os.ReadFile(out.Archive); !strings.Contains(string(arch), `"etape": "réglage final"`) {
		t.Fatalf("archive : %s", arch)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "model.toml")); string(b) != toml {
		t.Fatal("model.toml modifié")
	}
}

func TestRunFallbackDoomed(t *testing.T) { // CAL-37
	root := t.TempDir()
	dir := filepath.Join(root, "models", "local", "text", "m")
	os.MkdirAll(dir, 0o755)
	writeGGUF(t, filepath.Join(dir, "m.gguf"), catalogFile(4, false, 0))
	toml := "filename = \"m.gguf\"\ncontext = 4096\nn_gpu_layers = 999\n"
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte(toml), 0o644)
	ngl := 999
	m := config.Local{ID: "m", Dir: dir, Filename: "m.gguf", Context: 4096, NGPULayers: &ngl}
	// Tout GPU : 450 Mo de poids + KV q8_0 de 8,5 Mio à 4096 tient dans 470 Mo, pas à 16384 (34 Mio).
	tg := golden()
	tg[4096] = 15
	probe := &fakeSonde{fakeProbe{tg: tg, fail: probeCtx}, 721, 6}
	o := Options{Root: root, Model: m, Server: config.Server{NParallel: 1}, HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 470, Threads: 12},
		RAMTotalMB: 32768, Source: "/rebench", Sonde: func(config.Local) Sonde { return probe }}
	out := Run(o)
	if out.Precheck != "faisable" || !strings.Contains(out.Err, "aucun placement validé") || !strings.Contains(out.Err, "ne tient pas aux chargements de pente") ||
		!strings.Contains(out.Err, "16384 x 1 slot") || !strings.Contains(out.Err, "HTTP 400") {
		t.Fatalf("repli condamné : %+v", out)
	}
	for _, c := range probe.calls {
		if c[1] == 0 && c[0] == 16384 {
			t.Fatal("un barreau de pente condamné a été chargé")
		}
	}
	if arch, _ := os.ReadFile(out.Archive); !strings.Contains(string(arch), `"etape": "placement"`) {
		t.Fatalf("archive : %s", arch)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "model.toml")); string(b) != toml || Apply(o, out) == nil {
		t.Fatal("rien ne doit être écrit")
	}
	// Le même repli tient à 16384 : la calibration continue sur les flags actuels.
	o.HW.TotalMB = 600
	probe.calls = nil
	if out = Run(o); out.Err != "" || out.Placement.Elected != nil || out.Calib.Context == 0 {
		t.Fatalf("repli accepté : %+v", out)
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
