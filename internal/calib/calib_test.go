package calib

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTopologyAndBudget(t *testing.T) { // CAL-29, CAL-30
	if Topology(256, true, 6144) != TopoMoE || Topology(0, true, 6144) != TopoGPU || Topology(256, true, 0) != TopoRAM || Topology(0, false, 6144) != TopoRAM {
		t.Fatal("topologie")
	}
	if b := Budget(TopoMoE, 6144, 65536, 640, false); b != 5504 {
		t.Fatalf("moe_hybride : %d", b)
	}
	if b := Budget(TopoRAM, 6144, 65536, 640, false); b != 62464 {
		t.Fatalf("ram : %d", b)
	}
	if b := Budget(TopoGPU, 8192, 16384, 640, true); b != 8192-640 {
		t.Fatalf("mémoire unifiée : %d", b)
	}
}

func TestSlopeAndCapacity(t *testing.T) { // CAL-39
	slope, base, err := Slope([][2]int{{24576, 3268}, {32768, 3307}, {49152, 3451}, {65536, 3637}})
	if err != nil || slope/1024 < 8 || slope/1024 > 13 || base < 2800 || base > 3200 {
		t.Fatalf("pente %.0f o/token, base %.0f Mo, %v", slope, base, err)
	}
	if c := Capacity(slope, base, 6144-640, 32768); c != 32768 {
		t.Fatalf("bornée par la limite : %d", c)
	}
	if c := Capacity(slope, base, 1000, 262144); c != 4096 {
		t.Fatalf("plancher : %d", c)
	}
	if c := Capacity(0, base, 100000, 262144); c != 4096 {
		t.Fatalf("pente nulle : %d", c)
	}
	if _, _, err := Slope([][2]int{{8192, 1}, {8192, 2}}); err == nil {
		t.Fatal("contextes identiques acceptés")
	}
}

// fakeProbe : mémoire linéaire (ou mem), génération par barreau, erreur à un barreau donné.
type fakeProbe struct {
	tg    map[int]float64
	fail  int
	mem   map[int]int
	calls [][2]int
}

func (f *fakeProbe) Run(ctx, depth int) (Point, error) {
	f.calls = append(f.calls, [2]int{ctx, depth})
	if ctx == f.fail && depth > 0 {
		return Point{}, errors.New("HTTP 400")
	}
	p := Point{Ctx: ctx, MemMB: 3000 + int(float64(ctx)*9574/(1<<20))}
	if v, ok := f.mem[ctx]; ok {
		p.MemMB = v
	}
	if depth > 0 {
		p.TG, p.PP = f.tg[ctx], 300
	}
	return p, nil
}

func golden() map[int]float64 {
	return map[int]float64{16384: 14.4, 32768: 13.5, 65536: 12.5, 131072: 11.8, 262144: 11.0}
}

// TestCalibrateSlopeBelowResolution : KV minuscule (qwen4exp : 10 couches d'attention, 2
// têtes KV) mesuré en mémoire unifiée, le second barreau sort plus bas que le premier
// (relevé de Qwen4-35B-A3B, 2026-12-04). La pente négative est du bruit, pas un contexte
// qui ne tient pas : la capacité vient du KV de l'en-tête, pas du plancher de 4096.
func TestCalibrateSlopeBelowResolution(t *testing.T) {
	noisy := map[int]int{8192: 20537, 16384: 20465}
	r, err := Calibrate(&fakeProbe{tg: golden(), mem: noisy}, 1048576, TopoMoE, 48149, 22272, 900*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.SlopeKBTok >= 0 || r.HeaderSlopeKBTok != 21.8 || r.CapacityCtx < 262144 {
		t.Fatalf("pente %.1f Ko/token, en-tête %.1f, capacité %d", r.SlopeKBTok, r.HeaderSlopeKBTok, r.CapacityCtx)
	}
	if r.Context != 262144 || !r.Valid || !strings.Contains(r.Mechanism, "en-tête") {
		t.Fatalf("contexte %d, valide %v : %q", r.Context, r.Valid, r.Mechanism)
	}
	// Sans KV connu dans l'en-tête : plancher, comme avant.
	r, _ = Calibrate(&fakeProbe{tg: golden(), mem: noisy}, 1048576, TopoMoE, 48149, 0, 900*time.Second, nil)
	if r.CapacityCtx != 4096 || r.HeaderSlopeKBTok != 0 {
		t.Fatalf("sans en-tête : capacité %d, en-tête %.1f", r.CapacityCtx, r.HeaderSlopeKBTok)
	}
	// Pente mesurée positive : l'en-tête n'intervient pas.
	r, _ = Calibrate(&fakeProbe{tg: golden()}, 262144, TopoMoE, 5504, 22272, 900*time.Second, nil)
	if r.HeaderSlopeKBTok != 0 || strings.Contains(r.Mechanism, "en-tête") {
		t.Fatalf("pente mesurée remplacée : %.1f %q", r.HeaderSlopeKBTok, r.Mechanism)
	}
}

// TestCalibrateQuick : mode rapide, un seul barreau de vitesse (16384, rempli à 85 %) ; le
// contexte vient de la capacité mémoire, plafonné à 65536, et le compte rendu le dit.
func TestCalibrateQuick(t *testing.T) {
	speeds := func(p *fakeProbe) (out [][2]int) {
		for _, c := range p.calls {
			if c[1] > 0 {
				out = append(out, c)
			}
		}
		return out
	}
	p := &fakeProbe{tg: golden()}
	r, err := calibrateQuick(p, 262144, TopoMoE, 48149, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s := speeds(p); len(s) != 1 || s[0] != [2]int{16384, 13926} {
		t.Fatalf("barreaux de vitesse : %v", s)
	}
	if r.Context != 65536 || r.ValidUpTo != 16384 || !r.Valid || !strings.Contains(r.Mechanism, "rapide") || !strings.Contains(r.Mechanism, "16384") {
		t.Fatalf("contexte %d, validé jusqu'à %d : %q", r.Context, r.ValidUpTo, r.Mechanism)
	}
	// Capacité sous le barreau : la vitesse se vérifie au contexte accordé lui-même.
	tg := golden()
	tg[12288] = 14
	p = &fakeProbe{tg: tg}
	r, _ = calibrateQuick(p, 262144, TopoMoE, 3112, 0, nil)
	if s := speeds(p); r.Context != 12288 || r.ValidUpTo != 12288 || len(s) != 1 || s[0][0] != 12288 {
		t.Fatalf("capacité %d : contexte %d, barreaux %v", r.CapacityCtx, r.Context, s)
	}
	// Barreau qui casse : repli NON validé au plancher, comme le mode complet.
	r, _ = calibrateQuick(&fakeProbe{tg: golden(), fail: 16384}, 262144, TopoMoE, 48149, 0, nil)
	if r.Context != 4096 || r.Valid || !strings.Contains(r.Mechanism, "échec du barreau") {
		t.Fatalf("barreau cassé : %d %v %q", r.Context, r.Valid, r.Mechanism)
	}
}

func TestCalibrateSpeedLadder(t *testing.T) { // CAL-40
	p := &fakeProbe{tg: golden()}
	r, err := Calibrate(p, 262144, TopoMoE, 6144-640, 0, 900*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.calls[0] != [2]int{8192, 0} || p.calls[1] != [2]int{16384, 0} {
		t.Fatalf("barreaux de pente : %v", p.calls[:2])
	}
	if r.Context != 262144 || r.ValidUpTo != 262144 || !r.Valid {
		t.Fatalf("échelle complète : %+v", r)
	}
	tg := golden()
	tg[131072] = 8.0
	r, _ = Calibrate(&fakeProbe{tg: tg}, 262144, TopoMoE, 5504, 0, 900*time.Second, nil)
	if r.Context != 65536 || !strings.Contains(r.Mechanism, "vitesse") || !strings.Contains(r.Mechanism, "spill") {
		t.Fatalf("débordement : %d %q", r.Context, r.Mechanism)
	}
	r, _ = Calibrate(&fakeProbe{tg: golden(), fail: 65536}, 262144, TopoMoE, 5504, 0, 900*time.Second, nil)
	if r.Context != 32768 || !strings.Contains(r.Mechanism, "échec du barreau") {
		t.Fatalf("échec : %d %q", r.Context, r.Mechanism)
	}
	r, _ = Calibrate(&fakeProbe{tg: golden()}, 262144, TopoMoE, 5504, 0, 0, nil)
	if r.Context != 4096 || r.Valid || !strings.Contains(r.Mechanism, "budget temps") || !strings.Contains(r.Mechanism, "repli NON validé") {
		t.Fatalf("budget temps nul : %d %q", r.Context, r.Mechanism)
	}
}

func TestParseCheckpoints(t *testing.T) { // CAL-43
	log := strings.Join([]string{
		"srv  load: context checkpoints enabled, max = 32, min spacing = 64",
		"slot update_slots: id  0 | task 1 | created context checkpoint 1 of 32 (pos_min = 0, pos_max = 99, size = 149.626 MiB)",
		"slot update_slots: id  0 | task 1 | created context checkpoint 2 of 32 (pos_min = 0, pos_max = 199, size = 149.626 MiB)",
		"slot update_slots: id  0 | task 2 | clearing prompt with 300 tokens",
	}, "\n")
	c := ParseCheckpoints(log)
	if c.Effective == nil || *c.Effective != 0 || c.Peak != 2 || c.Created != 2 || c.Resets != 1 || c.Cap != 32 || c.SizeMB != 149.6 || c.MinSpacing != 64 {
		t.Fatalf("checkpoints : %+v", c)
	}
	if c := ParseCheckpoints(""); c.Effective != nil || !strings.Contains(c.Source, "non mesuré") {
		t.Fatalf("journal vide : %+v", c)
	}
}

func TestIsolationVerdicts(t *testing.T) { // CAL-33, CAL-42
	if IsolationNeeded(721, 6, false) || !IsolationNeeded(721, 700, false) || !IsolationNeeded(721, 6, true) || IsolationNeeded(0, 0, false) {
		t.Fatal("verdict d'isolation")
	}
	yes := true
	if !strings.Contains(IsolationText(&yes, 721, 6), "mémoire est récurrente") {
		t.Fatalf("libellé : %s", IsolationText(&yes, 721, 6))
	}
	if r := CacheReused(721, 6); r == nil || !*r {
		t.Fatal("cache réutilisé")
	}
	if CacheReused(0, 6) != nil {
		t.Fatal("mesure illisible")
	}
}

func TestUsageVerdict(t *testing.T) { // CAL-46
	v := strings.Join(UsageVerdict(5, 20), "\n")
	if !strings.Contains(v, "ce sera lent") || !strings.Contains(v, "~3 min avant le premier mot") || !strings.Contains(v, "lecture confortable") {
		t.Fatalf("verdict :\n%s", v)
	}
	if len(UsageVerdict(20, 400)) != 0 {
		t.Fatal("machine rapide : aucun verdict")
	}
}

func TestArchive(t *testing.T) { // CAL-45
	root := t.TempDir()
	now := time.Date(2026, 11, 29, 14, 30, 5, 0, time.Local)
	p1, err := Archive(root, "mon modèle", map[string]any{"etape": "calibration", "gguf": `C:\m\a.gguf`}, now)
	if err != nil {
		t.Fatal(err)
	}
	p2, _ := Archive(root, "mon modèle", map[string]any{"echec": map[string]any{"etape": "précontrôle"}}, now)
	if filepath.Base(p1) != "20261129-143005.json" || filepath.Base(p2) != "20261129-143005-2.json" || filepath.Base(filepath.Dir(p1)) != "mon-mod-le" {
		t.Fatalf("chemins : %s %s", p1, p2)
	}
	b, _ := os.ReadFile(p2)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil || m["version"] != 1.0 || m["model_id"] != "mon modèle" || m["date"] != "2026-11-29T14:30:05" {
		t.Fatalf("archive : %s", b)
	}
	if _, ok := m["placement"]; !ok || m["placement"] != nil || m["echec"].(map[string]any)["etape"] != "précontrôle" {
		t.Fatalf("schéma commun : %s", b)
	}
	if !strings.Contains(string(b), "précontrôle") || !strings.Contains(string(b), "\n  \"") {
		t.Fatalf("UTF-8 non échappé, indentation 2 : %s", b)
	}
	if !NoteApplication(p1, map[string]any{"context": 32768}, now) {
		t.Fatal("annotation")
	}
	b, _ = os.ReadFile(p1)
	if !strings.Contains(string(b), `"application"`) || !strings.Contains(string(b), `C:/m/a.gguf`) {
		t.Fatalf("application et chemins POSIX : %s", b)
	}
	if NoteApplication(filepath.Join(root, "absent.json"), nil, now) {
		t.Fatal("annotation d'une archive absente")
	}
}
