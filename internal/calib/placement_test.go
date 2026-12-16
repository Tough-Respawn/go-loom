package calib

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// TestCheckpointsPerSlot : l'estimation mémoire compte les checkpoints que llama-server
// gardera vraiment : model.toml, sinon [server] ctx_checkpoints, sinon 32 (llama.cpp).
func TestCheckpointsPerSlot(t *testing.T) {
	n8, n0 := 8, 0
	for _, c := range []struct {
		m, s *int
		want int
	}{{nil, &n8, 8}, {&n0, &n8, 0}, {nil, nil, 32}} {
		if got := checkpointsPerSlot(config.Local{CtxCheckpoints: c.m}, config.Server{CtxCheckpoints: c.s}); got != c.want {
			t.Fatalf("model %v, server %v : %d, attendu %d", c.m, c.s, got, c.want)
		}
	}
}

// bench : débits figés par clé de configuration (repli sur la clé sans threads, puis sur
// le placement seul) ; une suite de tg est rejouée appel après appel.
type bench struct {
	tg    map[string][]float64
	pp    map[string]float64
	fail  map[string]bool
	calls []string
	seen  map[string]int
}

func (b *bench) lookup(k string) string {
	if _, ok := b.tg[k]; ok {
		return k
	}
	if s, _, _ := strings.Cut(k, "#"); b.tg[s] != nil {
		return s
	}
	s, _, _ := strings.Cut(k, "@")
	return s
}

func (b *bench) measure(p Placement, ctx, depth int) (Point, error) {
	k := p.Key()
	if p.Threads != 0 {
		k += fmt.Sprintf("#t%d", p.Threads)
	}
	b.calls = append(b.calls, fmt.Sprintf("%s %d/%d", k, ctx, depth))
	if b.fail[k] || b.fail[b.lookup(k)] {
		return Point{}, errors.New("health timeout")
	}
	if b.seen == nil {
		b.seen = map[string]int{}
	}
	l := b.lookup(k)
	seq := b.tg[l]
	b.seen[l]++
	pp := b.pp[l]
	if pp == 0 {
		pp = 100
	}
	return Point{Ctx: ctx, TG: seq[(b.seen[l]-1)%len(seq)], PP: pp}, nil
}

var couples = [][2]int{{512, 2048}, {2048, 4096}}

func agg(tg, disp, pp float64) Agg { return Agg{TG: tg, DispPct: disp, PP: pp, N: 2} }

func TestPickPlacement(t *testing.T) { // CAL-36
	keys := []string{"base", "alt"}
	k, why := pick(map[string]Agg{"base": agg(20, 1, 124), "alt": agg(20.6, 1, 124)}, keys, Constraint{})
	if k != "base" || !strings.Contains(why, "sous la marge de 5 %") {
		t.Fatalf("sous la marge : %s %q", k, why)
	}
	k, why = pick(map[string]Agg{"base": agg(20, 1, 124), "alt": agg(21.5, 1, 124)}, keys, Constraint{})
	if k != "alt" || !strings.Contains(why, "adopté") {
		t.Fatalf("gain net : %s %q", k, why)
	}
	k, why = pick(map[string]Agg{"base": agg(20, 1, 124), "alt": agg(20.2, 1, 212)}, keys, Constraint{})
	if k != "alt" || !strings.Contains(why, "départagé au prefill") {
		t.Fatalf("prefill : %s %q", k, why)
	}
	// Gagnantes à 5 % l'une de l'autre : le prefill tranche, et le perdant est dit tel quel.
	k, why = pick(map[string]Agg{"base": agg(20, 1, 100), "a": agg(30.2, 1, 100), "b": agg(30, 1, 200)}, []string{"base", "a", "b"}, Constraint{})
	if k != "b" || !strings.Contains(why, "non retenus : a (30.2 t/s, prefill 100 t/s)") {
		t.Fatalf("départage entre gagnantes : %s %q", k, why)
	}
	// +7,5 % au-dessus de la marge, mais dans une dispersion de 10 % : indécis.
	k, why = pick(map[string]Agg{"base": agg(20, 1, 124), "alt": agg(21.5, 10, 124)}, keys, Constraint{})
	if k != "base" || !strings.Contains(why, "indécis") {
		t.Fatalf("indécis : %s %q", k, why)
	}
	// Contrainte explicite : 4000 tokens en 20 s ; la base (26,7 s) est écartée.
	c := Constraint{NewTokens: 4000, MaxS: 20}
	k, why = pick(map[string]Agg{"base": agg(20, 1, 150), "alt": agg(18, 1, 250)}, keys, c)
	if k != "alt" || !strings.Contains(why, "contrainte prefill") || !strings.Contains(why, "non mesurée ou écartée") {
		t.Fatalf("contrainte : %s %q", k, why)
	}
	k, why = pick(map[string]Agg{"base": agg(20, 1, 150), "alt": agg(18, 1, 160)}, keys, c)
	if k != "base" || !strings.Contains(why, "génération seule") {
		t.Fatalf("contrainte insatisfiable : %s %q", k, why)
	}
	// Plancher de confort : un prefill sous 80 % du meilleur est écarté.
	k, why = pick(map[string]Agg{"base": agg(20, 1, 100), "alt": agg(19, 1, 300)}, keys, Constraint{FloorRatio: 0.8})
	if k != "alt" || !strings.Contains(why, "prefill sous 80 %") {
		t.Fatalf("plancher : %s %q", k, why)
	}
	k, why = pick(map[string]Agg{"base": {Err: "health timeout"}, "alt": agg(18, 1, 100)}, keys, Constraint{})
	if k != "alt" || !strings.Contains(why, "base : health timeout") {
		t.Fatalf("base non mesurée : %s %q", k, why)
	}
}

func TestComparePlacements(t *testing.T) { // CAL-35
	base := Placement{Label: "gpu_partiel", NGL: 20, Current: true}
	total := Placement{Label: "gpu_total", NGL: 999}
	low := Placement{Label: "gpu_partiel", NGL: 10}
	b := &bench{tg: map[string][]float64{
		"gpu_partiel_ngl20@ub512@b2048": {20}, "gpu_total@ub512@b2048": {18}, "gpu_partiel_ngl10@ub512@b2048": {10},
		"gpu_partiel_ngl20@ub2048@b4096": {19}, "gpu_total@ub2048@b4096": {17.5},
	}}
	r := compare(compareIn{Cands: []Placement{base, total, low}, Useful: 32768, Couples: couples, Budget: time.Hour, Measure: b.measure})
	want := []string{
		"gpu_partiel_ngl20@ub512@b2048 8192/4096", "gpu_total@ub512@b2048 8192/4096", "gpu_partiel_ngl10@ub512@b2048 8192/4096",
		"gpu_partiel_ngl20@ub512@b2048 8192/4096", "gpu_total@ub512@b2048 8192/4096", "gpu_partiel_ngl10@ub512@b2048 8192/4096",
		"gpu_partiel_ngl20@ub512@b2048 32768/16384", "gpu_total@ub512@b2048 32768/16384", "gpu_partiel_ngl20@ub2048@b4096 32768/16384", "gpu_total@ub2048@b4096 32768/16384",
		"gpu_partiel_ngl20@ub512@b2048 32768/16384", "gpu_total@ub512@b2048 32768/16384", "gpu_partiel_ngl20@ub2048@b4096 32768/16384", "gpu_total@ub2048@b4096 32768/16384",
	}
	if strings.Join(b.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("mesures :\n%s", strings.Join(b.calls, "\n"))
	}
	if fmt.Sprint(r.Finalists) != "[gpu_partiel_ngl20@ub512@b2048 gpu_total@ub512@b2048]" || r.Elected == nil || r.Elected.Key() != "gpu_partiel_ngl20@ub512@b2048" || !r.Compared {
		t.Fatalf("finale : %+v", r)
	}
	if r.CtxFinal != 32768 || r.DepthFinal != 16384 || len(r.Measures) != 4 || r.Measures["gpu_total@ub2048@b4096"].N != 2 {
		t.Fatalf("finale au contexte utile : %+v", r)
	}

	// Un candidat qui casse est écarté et nommé ; le meilleur alternatif est repêché.
	b = &bench{tg: map[string][]float64{"gpu_partiel_ngl20": {20}, "gpu_partiel_ngl10": {10}}, fail: map[string]bool{"gpu_total": true}}
	r = compare(compareIn{Cands: []Placement{base, total, low}, Useful: 8192, Couples: couples, Budget: time.Hour, Measure: b.measure})
	if r.Elected == nil || r.Elected.Label != "gpu_partiel" || !strings.Contains(r.Mechanism, "gpu_total@ub512@b2048 : health timeout") ||
		fmt.Sprint(r.Finalists) != "[gpu_partiel_ngl20@ub512@b2048 gpu_partiel_ngl10@ub512@b2048]" || r.CtxFinal != 8192 || r.DepthFinal != 4096 {
		t.Fatalf("candidat cassé : %+v", r)
	}

	// Budget temps épuisé (0 : toujours dépassé) : les threads ne sont pas réglés, mais la
	// finale est toujours mesurée au contexte utile ; jamais d'élu sur la seule présélection.
	b = &bench{tg: map[string][]float64{"gpu_partiel_ngl20": {20}, "gpu_total": {30}}}
	r = compare(compareIn{Cands: []Placement{base, total}, Useful: 32768, Couples: couples, Threads: []int{6, 12}, Budget: 0, Measure: b.measure})
	if r.Elected == nil || r.Elected.Label != "gpu_total" || r.CtxFinal != 32768 || !strings.Contains(strings.Join(b.calls, "\n"), "gpu_total@ub512@b2048 32768/16384") ||
		!strings.Contains(r.Threads["gpu_partiel_ngl20"].Skipped, "budget temps") || strings.Contains(r.Mechanism, "décision sur la présélection") {
		t.Fatalf("budget : %v %+v", b.calls, r)
	}
	// Finale toute en échec au contexte utile : aucun élu (repli de CAL-37), même si la
	// présélection à 8192 avait mesuré.
	b = &bench{tg: map[string][]float64{"gpu_partiel_ngl20": {20}, "gpu_total": {30}}, fail: map[string]bool{}}
	measure := func(p Placement, ctx, depth int) (Point, error) {
		if ctx != probeCtx {
			return Point{}, errors.New("health timeout")
		}
		return b.measure(p, ctx, depth)
	}
	r = compare(compareIn{Cands: []Placement{base, total}, Useful: 32768, Couples: couples, Budget: time.Hour, Measure: measure})
	if r.Elected != nil || !strings.Contains(r.Mechanism, "contexte utile") {
		t.Fatalf("finale en échec : %+v", r)
	}
}

func TestCompareRefineAndSingle(t *testing.T) { // CAL-35
	// Seul candidat : ses deux couples de batchs sont comparés ; classement dans la
	// dispersion : tours d'affinage jusqu'à 4 répétitions.
	total := Placement{Label: "gpu_total", NGL: 999, Current: true}
	b := &bench{tg: map[string][]float64{"gpu_total@ub512@b2048": {20, 22}, "gpu_total@ub2048@b4096": {21, 21.5}}}
	r := compare(compareIn{Cands: []Placement{total}, Useful: 16384, Couples: couples, Budget: time.Hour, Measure: b.measure})
	if len(b.calls) != 8 || r.Measures["gpu_total@ub512@b2048"].N != 4 || r.Elected == nil || r.Elected.Key() != "gpu_total@ub512@b2048" ||
		!strings.Contains(r.Mechanism, "seuls les batchs comparés") || !strings.Contains(r.Mechanism, "indécis") {
		t.Fatalf("affinage : %v %+v", b.calls, r)
	}
	b = &bench{fail: map[string]bool{"gpu_total": true}}
	r = compare(compareIn{Cands: []Placement{total}, Useful: 16384, Couples: couples, Budget: time.Hour, Measure: b.measure})
	if r.Elected != nil || !strings.Contains(r.Mechanism, "validation en ÉCHEC") {
		t.Fatalf("validation en échec : %+v", r)
	}
}

func TestCompareThreads(t *testing.T) { // CAL-35 : threads réglés avant la finale
	base := Placement{Label: "gpu_partiel", NGL: 20, Current: true}
	total := Placement{Label: "gpu_total", NGL: 999}
	b := &bench{tg: map[string][]float64{
		"gpu_partiel_ngl20": {20}, "gpu_total": {19},
		"gpu_partiel_ngl20@ub512@b2048#t6": {20}, "gpu_partiel_ngl20@ub512@b2048#t3": {15}, "gpu_partiel_ngl20@ub512@b2048#t12": {23},
		"gpu_partiel_ngl20@ub2048@b4096#t12": {22},
	}}
	r := compare(compareIn{Cands: []Placement{base, total}, Useful: 16384, Couples: couples, Threads: []int{6, 3, 12}, Budget: time.Hour, Measure: b.measure})
	th := r.Threads["gpu_partiel_ngl20"]
	if th.Threads != 12 || !th.Compared || !strings.Contains(r.Threads["gpu_total"].Skipped, "sans calcul CPU") {
		t.Fatalf("threads : %+v", r.Threads)
	}
	if r.Elected == nil || r.Elected.Threads != 12 || r.Elected.Label != "gpu_partiel" || !strings.Contains(r.Mechanism, "gpu_partiel_ngl20 -> t12") {
		t.Fatalf("élu : %+v", r)
	}
	for _, c := range b.calls {
		if strings.HasPrefix(c, "gpu_partiel_ngl20@ub512@b2048#t3") && !strings.HasSuffix(c, " 16384/8192") {
			t.Fatalf("threads mesurés hors du contexte de la finale : %s", c)
		}
	}
}

func TestPlanPlacements(t *testing.T) { // CAL-34 (faisabilité par proportion)
	cur := Placement{Label: "experts_cpu", NGL: 999, Current: true}
	p := planPlacements(planIn{MoE: true, Layers: 40, SizeMB: 20000, KVMB: 1000, ExpertShare: 0.8, GPU: true, DeviceMB: 16400, HostMB: 60000, Current: &cur})
	var keys []string
	for _, c := range p.Cands {
		keys = append(keys, c.Key())
	}
	if fmt.Sprint(keys) != "[experts_cpu experts_partiel_n12 experts_partiel_n18]" || !p.Cands[0].Current {
		t.Fatalf("candidats MoE : %v", keys)
	}
	skipped := fmt.Sprint(p.Skipped)
	if !strings.Contains(skipped, "cpu non exploré : déprioritisé") || !strings.Contains(skipped, "gpu_total") {
		t.Fatalf("non explorés : %s", skipped)
	}
	// Dense qui tient : tout GPU ; la configuration actuelle (partielle) est la base.
	cur = Placement{Label: "gpu_partiel", NGL: 20, Current: true}
	p = planPlacements(planIn{Layers: 26, SizeMB: 2000, KVMB: 500, GPU: true, DeviceMB: 5504, HostMB: 29000, Current: &cur})
	if len(p.Cands) != 2 || p.Cands[0].Key() != "gpu_partiel_ngl20" || !p.Cands[0].Current || p.Cands[1].Key() != "gpu_total" {
		t.Fatalf("dense : %+v", p.Cands)
	}
	// Dense trop gros : partiel maximal et prudent ; sans GPU : CPU seul.
	p = planPlacements(planIn{Layers: 40, SizeMB: 8000, KVMB: 0, GPU: true, DeviceMB: 4000, HostMB: 29000})
	if len(p.Cands) != 2 || p.Cands[0].Key() != "gpu_partiel_ngl20" || p.Cands[1].Key() != "gpu_partiel_ngl16" {
		t.Fatalf("dense partiel : %+v", p.Cands)
	}
	p = planPlacements(planIn{Layers: 40, SizeMB: 8000, HostMB: 29000})
	if len(p.Cands) != 1 || p.Cands[0].Key() != "cpu" {
		t.Fatalf("sans GPU : %+v", p.Cands)
	}
	if p = planPlacements(planIn{Layers: 40, SizeMB: 80000, HostMB: 29000}); len(p.Cands) != 0 || !strings.Contains(fmt.Sprint(p.Skipped), "ne tient pas") {
		t.Fatalf("rien ne tient : %+v", p)
	}
}

// fakePlacementSonde : débits selon le placement de la configuration reçue.
type fakePlacementSonde struct{ m config.Local }

func (f *fakePlacementSonde) Run(ctx, depth int) (Point, error) {
	p := Point{Ctx: ctx, MemMB: 3000 + ctx/1024}
	if depth > 0 {
		p.TG, p.PP = 20, 500
		if f.m.NGPULayers != nil && *f.m.NGPULayers == 999 {
			p.TG = 30
		}
		if f.m.UBatch == 2048 {
			p.PP = 800
		}
	}
	return p, nil
}
func (f *fakePlacementSonde) Isolation() (int, int, error) { return 721, 6, nil }
func (f *fakePlacementSonde) Usage(int) ([]Usage, error)   { return nil, errors.New("inattendu") }
func (f *fakePlacementSonde) VerifyCache(int) (CacheCheck, error) {
	r := true
	return CacheCheck{721, 6, 0, 1, &r}, nil
}

func TestRunElectsAndAppliesPlacement(t *testing.T) { // CAL-35, CAL-36, CAL-44, CAL-50
	root := t.TempDir()
	dir := filepath.Join(root, "models", "local", "text", "m")
	os.MkdirAll(dir, 0o755)
	tinyGGUF(t, filepath.Join(dir, "m.gguf"), 26)
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte("filename = \"m.gguf\"\nn_layers = 26\nsize_mb = 1\ncontext = 16384\n# placement à revoir\nn_gpu_layers = 20  # ne pas toucher\n"), 0o644)
	ngl := 20
	m := config.Local{ID: "m", Dir: dir, Filename: "m.gguf", NLayers: 26, SizeMB: 1, Context: 16384, NGPULayers: &ngl}
	var seen []config.Local
	o := Options{Root: root, Model: m, Server: config.Server{Context: 8192, NParallel: 1, HeadroomMB: 640},
		HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 6144, FreeMB: 6000, Threads: 12}, RAMTotalMB: 32768, Source: "/rebench",
		Sonde: func(m config.Local) Sonde { seen = append(seen, m); return &fakePlacementSonde{m} }}
	out := Run(o)
	if out.Err != "" || out.Placement == nil || out.Placement.Elected == nil {
		t.Fatalf("calibration : %+v", out)
	}
	if k := out.Placement.Elected.Key(); k != "gpu_total@ub2048@b4096" {
		t.Fatalf("élu : %s (%s)", k, out.Placement.Mechanism)
	}
	last := seen[len(seen)-1]
	if last.NGPULayers == nil || *last.NGPULayers != 999 || last.UBatch != 2048 || last.Batch != 4096 {
		t.Fatalf("la pente et la vitesse doivent tourner sur le placement élu : %+v", last)
	}
	text := strings.Join(out.Verdict, "\n")
	if !strings.Contains(text, "placement gpu_partiel_ngl20 → gpu_total") || !strings.Contains(text, "ubatch/batch") || !strings.Contains(text, "sonde de placement") {
		t.Fatalf("verdict :\n%s", text)
	}
	for range 2 {
		if err := Apply(o, out); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "model.toml"))
	s := string(b)
	if !strings.Contains(s, "n_gpu_layers = 999  # ne pas toucher") || !strings.Contains(s, "# placement à revoir\n") || !strings.Contains(s, "ubatch = 2048") || !strings.Contains(s, "batch = 4096") ||
		strings.Count(s, "# placement élu par la sonde") != 1 || strings.Count(s, "# ubatch/batch élus") != 1 || strings.Contains(s, "cpu_moe") {
		t.Fatalf("model.toml :\n%s", s)
	}
	arch, _ := os.ReadFile(out.Archive)
	if !strings.Contains(string(arch), `"finalistes"`) || !strings.Contains(string(arch), `"placement_avant": "gpu_partiel_ngl20"`) {
		t.Fatalf("archive :\n%s", arch)
	}
}
