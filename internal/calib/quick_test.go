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
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// countingSonde : une seule sonde partagée par toutes les configurations, qui compte
// les sondes d'isolation et garde chaque chargement.
type countingSonde struct {
	fakeSonde
	isolations int
	m          config.Local                        // dernière configuration demandée
	real       func(m config.Local, n int) float64 // usage réel, n-ième passage de cette configuration ; 0 = ne démarre pas
	usages     []string
	runTG      func(m config.Local) float64 // génération de Run ; nil : celle de fakeProbe
}

func (c *countingSonde) Run(ctx, depth int) (Point, error) {
	pt, err := c.fakeSonde.Run(ctx, depth)
	if c.runTG != nil && depth > 0 {
		pt.TG = c.runTG(c.m)
	}
	return pt, err
}

func (c *countingSonde) Usage(int) ([]Usage, error) {
	k := "gpu"
	if c.m.CPUMoE {
		k = "experts"
	}
	k += fmt.Sprintf("@t%d", c.m.Threads)
	if c.m.MTPDraft > 0 {
		k += "+mtp"
	}
	n := 1
	for _, u := range c.usages {
		if u == k {
			n++
		}
	}
	c.usages = append(c.usages, k)
	if tg := c.real(c.m, n); tg > 0 {
		return []Usage{{Task: "code", Tokens: 100, TG: tg}}, nil
	}
	return nil, errors.New("chargement KO")
}

func (c *countingSonde) Isolation() (int, int, error) { c.isolations++; return c.fakeSonde.Isolation() }

// quickMoE : MoE récurrent à 2 couches (experts, KV, état ssm), comme Qwen4 en réduction.
func quickMoE(t *testing.T, dir string) {
	writeGGUF(t, filepath.Join(dir, "q.gguf"), &gguf.File{KV: map[string]any{"general.architecture": "qwen35moe",
		"qwen35moe.block_count": int64(2), "qwen35moe.context_length": int64(262144), "qwen35moe.embedding_length": int64(64),
		"qwen35moe.expert_count": int64(8), "qwen35moe.expert_used_count": int64(2), "qwen35moe.ssm.state_size": int64(128)},
		Tensors: []gguf.Tensor{
			{Name: "blk.0.attn_k.weight", Elems: 64 * 512, Size: 1 << 20}, {Name: "blk.0.attn_v.weight", Elems: 64 * 512, Size: 1 << 20},
			{Name: "blk.0.ffn_up_exps.weight", Elems: 1, Size: 8 << 20}, {Name: "blk.1.ssm_a", Elems: 1, Size: 1 << 20},
			{Name: "blk.1.ffn_up_exps.weight", Elems: 1, Size: 8 << 20}, {Name: "fin", Elems: 1}}})
}

// quickOptions : le MoE récurrent installé, model.toml en experts sur CPU, mode rapide en
// mémoire unifiée (Radeon 860M, 56 Go) ; une seule sonde partagée, llama-bench simulé.
func quickOptions(t *testing.T, bench func(string, []string, int, func(string)) ([]benchRow, error)) (Options, *countingSonde) {
	root := t.TempDir()
	dir := filepath.Join(root, "models", "local", "text", "q")
	os.MkdirAll(dir, 0o755)
	quickMoE(t, dir)
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte("repo = \"r\"\nfilename = \"q.gguf\"\nsize_mb = 20\nn_layers = 2\ncpu_moe = true\n"), 0o644)
	m := config.Local{ID: "q", Dir: dir, Filename: "q.gguf", NLayers: 2, SizeMB: 20, CPUMoE: true}
	tg := golden()
	tg[probeCtx] = 14.5
	sonde := &countingSonde{fakeSonde: fakeSonde{fakeProbe{tg: tg}, 721, 6}, real: func(m config.Local, _ int) float64 {
		if m.CPUMoE {
			return 10
		}
		return 13
	}}
	return Options{Root: root, Model: m, Server: config.Server{Context: 8192, NParallel: 1, HeadroomMB: 640},
		HW: runtime.Hardware{GPU: true, TotalMB: 48789, FreeMB: 46000, Threads: 16}, RAMTotalMB: 56981, Source: "/rebench",
		Quick: true, LlamaBench: "llama-bench", Sonde: func(m config.Local) Sonde { sonde.m = m; return sonde }, BenchRunner: bench}, sonde
}

// TestRunQuickBenchFails : llama-bench qui échoue sur tous les placements (mémoire, binaire
// cassé) ne laisse pas la calibration sans placement : la sonde llama-server compare,
// comme le mode complet, et le mécanisme le dit.
func TestRunQuickBenchFails(t *testing.T) {
	o, sonde := quickOptions(t, func(string, []string, int, func(string)) ([]benchRow, error) {
		return nil, errors.New("llama-bench a échoué (exit status 1) : failed to allocate")
	})
	out := Run(o)
	pr := out.Placement
	if out.Err != "" || pr == nil || pr.Bench || pr.Elected == nil || !strings.Contains(pr.Mechanism, "llama-bench sans mesure exploitable") {
		t.Fatalf("placement : %+v (échec %q)", pr, out.Err)
	}
	if !slices.Contains(sonde.calls, [2]int{probeCtx, probeDepth}) {
		t.Fatalf("présélection par llama-server absente : %v", sonde.calls)
	}
}

// TestRunQuick : mode rapide sur un MoE récurrent en mémoire unifiée. Placement et threads
// viennent de llama-bench (une invocation par placement candidat, threads croisés, même
// règle de décision que la sonde) ; pas de sonde d'isolation (mémoire récurrente : 2 slots
// imposés) ; llama-server ne sert qu'à la pente, au seul barreau de vitesse et à une
// mesure finale au contexte accordé.
func TestRunQuick(t *testing.T) {
	var invocations [][]string
	o, sonde := quickOptions(t, func(bin string, args []string, total int, say func(string)) ([]benchRow, error) {
		invocations = append(invocations, args)
		experts := slices.Contains(args, "-ncmoe")
		var rows []benchRow
		for _, ts := range strings.Split(args[slices.Index(args, "-t")+1], ",") {
			th, _ := strconv.Atoi(ts)
			tg := 12.7 // tout sur GPU : les threads ne comptent pas
			if experts {
				tg = 9 + float64(th)/16 // experts sur CPU : plus de threads, un peu mieux
			}
			rows = append(rows, benchRow{th, 999, "pp", 200}, benchRow{th, 999, "tg", tg})
		}
		return rows, nil
	})
	out := Run(o)
	if out.Err != "" {
		t.Fatalf("échec : %s", out.Err)
	}
	if len(invocations) != 2 || !slices.Contains(invocations[0], "-ncmoe") || slices.Contains(invocations[1], "-ncmoe") {
		t.Fatalf("llama-bench : une invocation par placement, l'actuel (experts sur CPU) d'abord : %v", invocations)
	}
	if sonde.isolations != 0 || out.Isolation == nil || !*out.Isolation || !strings.Contains(out.IsolationText, "récurrente") {
		t.Fatalf("isolation : %d sonde(s), %v %q", sonde.isolations, out.Isolation, out.IsolationText)
	}
	// Pente (2 chargements à vide), un barreau de vitesse, une mesure finale ; rien d'autre.
	want := [][2]int{{8192, 0}, {16384, 0}, {16384, 13926}, {65536, 4096}}
	if !slices.Equal(sonde.calls, want) {
		t.Fatalf("chargements de llama-server : %v, attendus %v", sonde.calls, want)
	}
	if e := out.Placement.Elected; e == nil || e.Label != "gpu_total" || !strings.Contains(out.Placement.Mechanism, "llama-bench") {
		t.Fatalf("placement : %+v", out.Placement)
	}
	if out.Calib.Context != 65536 || !strings.Contains(out.Calib.Mechanism, "rapide") {
		t.Fatalf("contexte : %d %q", out.Calib.Context, out.Calib.Mechanism)
	}
	text := strings.Join(out.Verdict, "\n")
	if !strings.Contains(text, "placement experts_cpu → gpu_total") || !strings.Contains(text, "contexte 8192 → 65536") {
		t.Fatalf("verdict :\n%s", text)
	}
}

// TestRunQuickNeverDegrades : llama-bench ne fait que présélectionner ; la configuration
// actuelle n'est remplacée que par une autre qui la bat en usage réel, sans doute possible.
func TestRunQuickNeverDegrades(t *testing.T) {
	for _, c := range []struct {
		name         string
		experts, gpu float64 // llama-bench à 4 threads
		t8           float64 // llama-bench, experts sur CPU à 8 threads
		real         func(m config.Local, n int) float64
		gpuNow       bool // configuration actuelle : tout sur GPU (sinon experts sur CPU)
		mtp          int  // mtp_draft du model.toml
		elected      string
		threads      int
		usages       string
	}{
		{"2026-12-16 : llama-bench se trompe", 13.1, 11.7, 8, func(m config.Local, _ int) float64 { return pick2(m.CPUMoE, 13.4, 15.9) },
			true, 3, "gpu_total", 4, "gpu@t4+mtp experts@t4+mtp"},
		{"gain net", 10, 11.7, 8, func(m config.Local, _ int) float64 { return pick2(m.CPUMoE, 10, 13) },
			false, 0, "gpu_total", 4, "experts@t4 gpu@t4"},
		{"gain moyen confirmé", 10, 11.7, 8, func(m config.Local, _ int) float64 { return pick2(m.CPUMoE, 10, 11.5) },
			false, 0, "gpu_total", 4, "experts@t4 gpu@t4 experts@t4 gpu@t4"},
		{"gain d'un seul passage", 10, 11.7, 8, func(m config.Local, n int) float64 { return pick2(m.CPUMoE, 10, pick2(n == 1, 11.8, 9.9)) },
			false, 0, "experts_cpu", 4, "experts@t4 gpu@t4 experts@t4 gpu@t4"},
		{"l'actuelle ne démarre plus", 10, 9, 8, func(m config.Local, _ int) float64 { return pick2(m.CPUMoE, 0, 9) },
			false, 0, "gpu_total", 4, "experts@t4 gpu@t4"},
		{"trois finalistes : un passage chacun", 10, 11.7, 13, func(m config.Local, _ int) float64 { return pick2(m.CPUMoE, pick2(m.Threads == 8, 10, 8.2), 11.4) },
			false, 0, "gpu_total", 4, "experts@t4 experts@t8 gpu@t4"},
		{"loin derrière : pas lancé", 10, 5, 8, func(config.Local, int) float64 { return 10 },
			false, 0, "experts_cpu", 4, ""},
		{"threads de llama-bench non confirmés", 10, 5, 13, func(m config.Local, _ int) float64 { return pick2(m.Threads == 8, 8, 10) },
			false, 0, "experts_cpu", 4, "experts@t4 experts@t8"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, sonde := quickOptions(t, func(_ string, args []string, _ int, _ func(string)) ([]benchRow, error) {
				var rows []benchRow
				for _, ts := range strings.Split(args[slices.Index(args, "-t")+1], ",") {
					th, _ := strconv.Atoi(ts)
					tg := c.gpu
					if slices.Contains(args, "-ncmoe") {
						tg = map[int]float64{4: c.experts, 8: c.t8}[th]
					}
					rows = append(rows, benchRow{th, 999, "pp", 200}, benchRow{th, 999, "tg", max(tg, 1)})
				}
				return rows, nil
			})
			sonde.real = c.real
			o.Model.Threads, o.Model.MTPDraft, o.HW.Threads = 4, c.mtp, 8
			if c.gpuNow {
				n := 999
				o.Model.CPUMoE, o.Model.NGPULayers = false, &n
			}
			out := Run(o)
			if out.Err != "" {
				t.Fatal(out.Err)
			}
			e := out.Placement.Elected
			if e == nil || e.Label != c.elected || e.Threads != c.threads {
				t.Fatalf("élu %+v : %s", e, out.Placement.Mechanism)
			}
			if got := strings.Join(sonde.usages, " "); got != c.usages {
				t.Fatalf("usage réel : %q, attendu %q", got, c.usages)
			}
			changed := slices.ContainsFunc(out.Changes, func(x Change) bool { return x.Key == "placement" || x.Key == "threads" })
			if changed != (c.elected == "gpu_total") != c.gpuNow {
				t.Fatalf("changements : %+v", out.Changes)
			}
		})
	}
}

func pick2(c bool, a, b float64) float64 {
	if c {
		return a
	}
	return b
}

// TestRunFullChecksPlacementWithMTP : le mode complet compare les placements sans la tête
// MTP ; celui qu'il élit doit aussi battre la configuration actuelle, tête comprise.
func TestRunFullChecksPlacementWithMTP(t *testing.T) {
	for _, gpu := range []float64{15.9, 10} { // usage réel du tout-GPU actuel ; experts sur CPU : 13,4
		o, sonde := quickOptions(t, nil)
		n := 999
		o.Quick, o.LlamaBench = false, ""
		o.Model.CPUMoE, o.Model.NGPULayers, o.Model.MTPDraft = false, &n, 3
		sonde.runTG = func(m config.Local) float64 { return pick2(m.CPUMoE, 14, 11) }
		sonde.real = func(m config.Local, _ int) float64 { return pick2(m.CPUMoE, 13.4, gpu) }
		// Tête MTP annoncée par l'en-tête : sans elle, o.Model.MTPDraft reste dans la comparaison.
		f, _ := gguf.Open(filepath.Join(o.Model.Dir, "q.gguf"))
		f.KV["qwen35moe.nextn_predict_layers"] = int64(1)
		writeGGUF(t, filepath.Join(o.Model.Dir, "q.gguf"), f)
		out := Run(o)
		want := "gpu_total"
		if gpu < 13.4 {
			want = "experts_cpu"
		}
		if out.Err != "" || out.Placement.Elected == nil || out.Placement.Elected.Label != want || !strings.Contains(out.Placement.Mechanism, "usage réel") {
			t.Fatalf("tout-GPU à %g : élu %+v, %s %s", gpu, out.Placement.Elected, out.Placement.Mechanism, out.Err)
		}
	}
}

// TestRunQuickKeepsLargerContext : le plafond du mode rapide ne réduit pas un contexte
// plus grand qui tient dans la capacité mesurée.
func TestRunQuickKeepsLargerContext(t *testing.T) {
	o, _ := quickOptions(t, func(string, []string, int, func(string)) ([]benchRow, error) {
		return []benchRow{{4, 999, "pp", 200}, {4, 999, "tg", 10}}, nil
	})
	o.Model.Context = 131072
	out := Run(o)
	if out.Err != "" || out.Calib.CapacityCtx < 131072 || out.Calib.Context != 131072 || !strings.Contains(out.Calib.Mechanism, "contexte actuel") {
		t.Fatalf("contexte %d (capacité %d) : %s %s", out.Calib.Context, out.Calib.CapacityCtx, out.Calib.Mechanism, out.Err)
	}
}
