package install

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runs(passed, n int) []EvalRun {
	out := make([]EvalRun, n)
	for i := range out {
		out[i] = EvalRun{Passed: i < passed, DurationS: float64(10 + i)}
	}
	return out
}

func TestSummarizeRuns(t *testing.T) { // CAL-20 : borne basse de Wilson, z = 1,96
	e, err := SummarizeRuns(map[string][]EvalRun{"a": runs(3, 3), "b": runs(2, 3)})
	if err != nil || e.Passed != 5 || e.Total != 6 || math.Abs(e.LowerBound-0.4365) > 0.001 || e.MedianSeconds != 11 || strings.Join(e.Cases, ",") != "a,b" {
		t.Fatalf("résumé : %+v %v", e, err)
	}
	if _, err := SummarizeRuns(map[string][]EvalRun{"a": runs(2, 2)}); err == nil {
		t.Fatal("moins de 3 répétitions acceptées")
	}
	if _, err := SummarizeRuns(map[string][]EvalRun{"a": runs(3, 3), "b": runs(3, 4)}); err == nil {
		t.Fatal("répétitions inégales acceptées")
	}
}

func TestEnvironmentKey(t *testing.T) { // CAL-20 : moteur, machine et harnais
	dir := t.TempDir()
	bin, harness := filepath.Join(dir, "llama-server.exe"), filepath.Join(dir, "go-loom.exe")
	os.WriteFile(bin, []byte("moteur"), 0o644)
	os.WriteFile(harness, []byte("prompts v1"), 0o644)
	k1 := environmentKey(bin, harness)
	os.WriteFile(harness, []byte("prompts v2"), 0o644) // un prompt change : binaire reconstruit
	if k2 := environmentKey(bin, harness); k1 == "" || k1 == k2 {
		t.Fatalf("empreintes : %q %q", k1, k2)
	}
	if environmentKey(filepath.Join(dir, "absent"), harness) != "" {
		t.Fatal("moteur illisible : pas d'empreinte")
	}
}

func TestRecommendEvaluated(t *testing.T) { // CAL-20
	store := t.TempDir()
	fs := files("m-Q4_K_M.gguf", 4506, "m-Q2_K.gguf", 2867)
	fs[0].SHA256, fs[1].SHA256 = "aaa", "bbb"
	m := Machine{VRAMMB: 6144, RAMMB: 32768, Margin: 6144, Context: 16384, Slots: 1, GPU: true, Evaluations: store, Env: "env1", MaxTokens: 8192}
	dense7 := &Analysis{Summary: summary(7e9, 0.02, false), File: "m-Q4_K_M.gguf"}
	settings := map[string]any{"context": 16384, "slots": 1, "thinking": false, "max_tokens": 8192}
	// La meilleure évaluation sur le plus petit quant, mêmes cas.
	for _, p := range []struct {
		file, sha string
		passed    int
	}{{"m-Q4_K_M.gguf", "aaa", 4}, {"m-Q2_K.gguf", "bbb", 6}} {
		e, _ := SummarizeRuns(map[string][]EvalRun{"a": runs(min(3, p.passed), 3), "b": runs(max(0, p.passed-3), 3)})
		e.Repo, e.Filename, e.SHA256, e.Environment, e.Settings = "x/m-7B-GGUF", p.file, p.sha, "env1", settings
		if _, err := PublishEvaluation(store, e, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	qs := Recommend("x/m-7B-GGUF", fs, dense7, nil, m)
	if got := recommended(qs); len(got) != 1 || got[0] != "Q2_K" || !qs[1].Evaluated {
		t.Fatalf("évalué : %v", got)
	}
	if inv := Inventory(qs); !strings.Contains(inv, "m-Q2_K.gguf") || !strings.Contains(inv, "<- recommandé, évalué dans go-loom") || !strings.Contains(inv, "tâches 6/6") {
		t.Fatalf("inventaire :\n%s", inv)
	}
	// Harnais changé (empreinte différente) : l'estimation reprend la main.
	m.Env = "env2"
	if got := recommended(Recommend("x/m-7B-GGUF", fs, dense7, nil, m)); len(got) != 1 || got[0] != "Q4_K_M" {
		t.Fatalf("estimation : %v", got)
	}
	// Réglages différents (plafond de sortie) : évaluations ignorées aussi.
	m.Env, m.MaxTokens = "env1", 4096
	if got := recommended(Recommend("x/m-7B-GGUF", fs, dense7, nil, m)); len(got) != 1 || got[0] != "Q4_K_M" {
		t.Fatalf("autres réglages : %v", got)
	}
}

func TestRankEvaluated(t *testing.T) { // CAL-20 : non évalué n'est pas un zéro
	q := func(lb, med float64, cases string) *Evaluation {
		return &Evaluation{LowerBound: lb, MedianSeconds: med, Cases: strings.Split(cases, ",")}
	}
	alts := []Alternative{{Repo: "big", Params: 30e9}, {Repo: "fast", Params: 8e9, Quality: q(0.6, 20, "a,b")}, {Repo: "good", Params: 4e9, Quality: q(0.6, 15, "a,b")}}
	rankAlternatives(alts)
	if alts[0].Repo != "good" || alts[1].Repo != "fast" || alts[2].Repo != "big" {
		t.Fatalf("classement : %v", alts)
	}
	// Cas différents : rien de comparable, les paramètres décident.
	alts = []Alternative{{Repo: "small", Params: 4e9, Quality: q(0.9, 10, "a")}, {Repo: "big", Params: 30e9, Quality: q(0.1, 10, "b")}}
	rankAlternatives(alts)
	if alts[0].Repo != "big" {
		t.Fatalf("suites différentes : %v", alts)
	}
}
