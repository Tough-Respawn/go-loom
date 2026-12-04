package calib

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

func TestBenchCandidates(t *testing.T) { // CAL-32
	// Dense de 8 Go sur 6 Go libres (marge 640) : pas de 99, la recommandation proportionnelle.
	ngl, k := benchNGL(true, 6000, 8192, 32, false, 640)
	if fmt.Sprint(ngl) != "[0 21]" || k != 0 {
		t.Fatalf("dense partiel : %v %d", ngl, k)
	}
	if ngl, _ = benchNGL(true, 6000, 2048, 26, false, 640); fmt.Sprint(ngl) != "[0 99]" {
		t.Fatalf("dense qui tient : %v", ngl)
	}
	if ngl, k = benchNGL(true, 6000, 20000, 40, true, 640); fmt.Sprint(ngl) != "[999]" || k != 40 {
		t.Fatalf("MoE : %v %d", ngl, k)
	}
	if ngl, _ = benchNGL(false, 0, 2048, 26, false, 640); fmt.Sprint(ngl) != "[0]" {
		t.Fatalf("sans GPU : %v", ngl)
	}
	args := strings.Join(benchArgs("m.gguf", []int{3, 6, 12}, []int{0, 21}, 0, false), " ")
	if args != "-m m.gguf -p 128 -n 16 -r 1 -t 3,6,12 -ngl 0,21 -o jsonl" {
		t.Fatalf("commande dense : %s", args)
	}
	if args = strings.Join(benchArgs("m.gguf", []int{6}, []int{999}, 40, false), " "); !strings.Contains(args, "-ngl 999 -ncmoe 40") {
		t.Fatalf("commande MoE : %s", args)
	}
	// Engram : llama-bench mesure comme llama-server tournera, table lue sur le disque.
	if args = strings.Join(benchArgs("m.gguf", []int{6}, []int{999}, 40, true), " "); !strings.Contains(args, "-lzm on") {
		t.Fatalf("commande avec engram : %s", args)
	}
}

func TestReadAndPickBench(t *testing.T) { // CAL-32 : chaque mesure au fil de l'eau
	out := "[\n" +
		`{"n_threads": 6, "n_gpu_layers": 99, "n_prompt": 128, "n_gen": 0, "avg_ts": 900.5},` + "\n" +
		"load_backend: journal au milieu du flux\n" +
		`{"n_threads": 6, "n_gpu_layers": 99, "n_prompt": 0, "n_gen": 16, "avg_ts": 40.2}` + "\n" +
		`{"n_threads": 12, "n_gpu_layers": 99, "n_prompt": 128, "n_gen": 0, "avg_ts": 950}` + "\n" +
		`{"n_threads": 12, "n_gpu_layers": 99, "n_prompt": 0, "n_gen": 16, "avg_ts": 40.2}` + "\n]\n"
	var said []string
	rows := readBench(strings.NewReader(out), 4, func(s string) { said = append(said, s) })
	if len(rows) != 4 || len(said) != 4 || said[1] != "mesure 2/4 : -t 6 -ngl 99 tg 40.2 t/s" {
		t.Fatalf("lignes : %v %q", rows, said)
	}
	// Génération égale : le prefill départage.
	if b, ok := pickBench(rows); !ok || b.Threads != 12 || b.NGL != 99 || b.TG != 40.2 || b.PP != 950 {
		t.Fatalf("meilleur : %+v", b)
	}
	if _, ok := pickBench(rows[:1]); ok {
		t.Fatal("sans génération mesurée : aucun choix")
	}
}

func TestFilterBench(t *testing.T) { // CAL-32 : un -ngl qui ne tient pas est retiré avant lancement
	fitsUpTo := func(limit int) func(int, int) (bool, string) {
		return func(g, k int) (bool, string) { return g <= limit, fmt.Sprintf("ngl %d", g) }
	}
	plan := []Placement{{Label: "gpu_partiel", NGL: 30}, {Label: "gpu_partiel", NGL: 20}}
	ngl, _, removed, note := filterBench([]int{0, 99}, 0, true, fitsUpTo(25), plan, 32)
	if fmt.Sprint(ngl) != "[0 20]" || len(removed) != 1 || removed[0].Key != "-ngl 99" || !strings.Contains(note, "-ngl 20 du plan au plancher") {
		t.Fatalf("repli GPU : %v %v %q", ngl, removed, note)
	}
	if ngl, _, _, note = filterBench([]int{0, 99}, 0, true, fitsUpTo(-1), plan, 32); len(ngl) != 0 || !strings.Contains(note, "llama-bench non lancé") {
		t.Fatalf("rien ne tient : %v %q", ngl, note)
	}
	ngl, k, _, _ := filterBench([]int{999}, 40, true, func(g, k int) (bool, string) { return k == 12, "" }, []Placement{{Label: "experts_partiel", NGL: 999, NCPUMoE: 12}}, 40)
	if fmt.Sprint(ngl) != "[999]" || k != 12 {
		t.Fatalf("repli MoE : %v %d", ngl, k)
	}
}

func TestRunLlamaBenchFeedsProbe(t *testing.T) { // CAL-32 : point de départ de la sonde
	root := t.TempDir()
	dir := filepath.Join(root, "models", "local", "text", "m")
	os.MkdirAll(dir, 0o755)
	tinyGGUF(t, filepath.Join(dir, "m.gguf"), 26)
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte("filename = \"m.gguf\"\ncontext = 16384\n"), 0o644)
	m := config.Local{ID: "m", Dir: dir, Filename: "m.gguf", NLayers: 26, Context: 16384}
	var cmd []string
	o := Options{Root: root, Model: m, Server: config.Server{NParallel: 1, HeadroomMB: 640}, WeightsMB: 2048,
		HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 6144, FreeMB: 6000, Threads: 12}, RAMTotalMB: 32768, Source: "go-loom setup",
		LlamaBench: "llama-bench", Sonde: func(m config.Local) Sonde { return &fakeSonde{fakeProbe{tg: golden()}, 721, 6} },
		BenchRunner: func(bin string, args []string, total int, say func(string)) ([]benchRow, error) {
			cmd = args
			var rows []benchRow
			ts, gs := args[slices.Index(args, "-t")+1], args[slices.Index(args, "-ngl")+1]
			for _, ts := range strings.Split(ts, ",") {
				for _, gs := range strings.Split(gs, ",") {
					th, _ := strconv.Atoi(ts)
					g, _ := strconv.Atoi(gs)
					tg := 5.0
					if g > 0 {
						tg = 20 + float64(th)
					}
					rows = append(rows, benchRow{th, g, "pp", 500}, benchRow{th, g, "tg", tg})
				}
			}
			return rows, nil
		}}
	out := Run(o)
	if out.Err != "" || out.Bench == nil || out.Bench.NGL != 99 || !out.Bench.Decided || out.Bench.Threads != slices.Max(out.Bench.ThreadsTried) {
		t.Fatalf("llama-bench : %+v %+v", out.Bench, out)
	}
	if !slices.Contains(cmd, "0,99") {
		t.Fatalf("commande : %v", cmd)
	}
	text := strings.Join(out.Verdict, "\n")
	if out.Placement.Before != "gpu_total" || !strings.Contains(text, fmt.Sprintf("threads machine → %d (llama-bench", out.Bench.Threads)) {
		t.Fatalf("verdict :\n%s", text)
	}
	if arch, _ := os.ReadFile(out.Archive); !strings.Contains(string(arch), `"ngl_decide": true`) {
		t.Fatalf("archive : %s", arch)
	}
}

// failPlaced : toute mesure d'un placement candidat (model.toml qui pose un -ngl) lève ;
// la sonde sur les flags de l'exécutant tourne.
type failPlaced struct {
	fakeSonde
	m config.Local
}

func (f *failPlaced) Run(ctx, depth int) (Point, error) {
	if f.m.NGPULayers != nil && depth > 0 {
		return Point{}, errors.New("health timeout")
	}
	return f.fakeSonde.Run(ctx, depth)
}

// CAL-37, CAL-41 : repli après un -ngl décidé par llama-bench ; le contexte a été mesuré et
// validé sous ce -ngl, il est écrit avec lui (sinon l'exécutant repasserait en automatique).
func TestRunFallbackWritesBenchNGL(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "models", "local", "text", "m")
	os.MkdirAll(dir, 0o755)
	tinyGGUF(t, filepath.Join(dir, "m.gguf"), 26)
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte("filename = \"m.gguf\"\ncontext = 16384\n"), 0o644)
	m := config.Local{ID: "m", Dir: dir, Filename: "m.gguf", NLayers: 26, Context: 16384}
	var seen []config.Local
	o := Options{Root: root, Model: m, Server: config.Server{NParallel: 1, HeadroomMB: 640}, WeightsMB: 8192,
		HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 6144, FreeMB: 6000, Threads: 12}, RAMTotalMB: 32768, Source: "go-loom setup",
		LlamaBench: "llama-bench", Sonde: func(m config.Local) Sonde {
			seen = append(seen, m)
			return &failPlaced{fakeSonde{fakeProbe{tg: golden()}, 721, 6}, m}
		},
		BenchRunner: func(bin string, args []string, total int, say func(string)) ([]benchRow, error) {
			var rows []benchRow
			for _, gs := range strings.Split(args[slices.Index(args, "-ngl")+1], ",") {
				g, _ := strconv.Atoi(gs)
				rows = append(rows, benchRow{6, g, "pp", 500}, benchRow{6, g, "tg", 5 + float64(g)})
			}
			return rows, nil
		}}
	out := Run(o)
	if out.Err != "" || out.Bench == nil || out.Bench.NGL != 17 || !out.Bench.Decided || out.Placement.Elected != nil {
		t.Fatalf("repli : %+v %+v", out.Bench, out)
	}
	if last := seen[len(seen)-1]; last.NGPULayers != nil {
		t.Fatalf("la calibration du repli tourne sur les flags de l'exécutant : %+v", last)
	}
	if err := Apply(o, out); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "model.toml"))
	if s := string(b); !strings.Contains(s, fmt.Sprintf("context = %d", out.Calib.Context)) || !strings.Contains(s, "n_gpu_layers = 17") {
		t.Fatalf("contexte mesuré sous -ngl 17, model.toml :\n%s\nverdict :\n%s", s, strings.Join(out.Verdict, "\n"))
	}
	if text := strings.Join(out.Verdict, "\n"); !strings.Contains(text, "llama-bench") || !strings.Contains(text, "-ngl 17") {
		t.Fatalf("verdict :\n%s", text)
	}
}
