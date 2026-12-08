package calib

import (
	"errors"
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
	sonde := &countingSonde{fakeSonde: fakeSonde{fakeProbe{tg: tg}, 721, 6}}
	return Options{Root: root, Model: m, Server: config.Server{Context: 8192, NParallel: 1, HeadroomMB: 640},
		HW: runtime.Hardware{GPU: true, TotalMB: 48789, FreeMB: 46000, Threads: 16}, RAMTotalMB: 56981, Source: "/rebench",
		Quick: true, LlamaBench: "llama-bench", Sonde: func(config.Local) Sonde { return sonde }, BenchRunner: bench}, sonde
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
