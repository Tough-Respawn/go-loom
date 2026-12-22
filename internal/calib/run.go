package calib

import (
	"cmp"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/kv"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// Sonde mesure un modèle : chargements, isolation du cache, vérification finale.
type Sonde interface {
	Prober
	Isolation() (first, back int, err error)
	VerifyCache(ctx int) (CacheCheck, error)
	Usage(ctx int) ([]Usage, error) // génération sur des tâches réelles (mtp.go)
}

// Options d'une calibration (installeur et /rebench).
type Options struct {
	Root       string // racine de données : var/bench y vit
	Model      config.Local
	Server     config.Server
	HW         runtime.Hardware
	LoadMode   bool
	RAMTotalMB int
	WeightsMB  int    // poids du modèle ; 0 = tailles des fichiers
	Port       int    // port de la sonde, 8131 par défaut
	Source     string // « go-loom setup » ou « /rebench »
	TimeBudget time.Duration
	Say        func(string)
	Sonde      func(config.Local) Sonde // nil = vrai llama-server
	// LlamaBench : llama-bench livré à côté du binaire du modèle (CAL-32) : passage
	// préalable en complet (installeur), placement et threads en mode rapide ; "" = non
	// utilisé (/rebench complet, ou binaire absent).
	LlamaBench  string
	BenchRunner func(bin string, args []string, total int, say func(string)) ([]benchRow, error) // nil = vrai llama-bench
	// Quick : mode rapide (quick.go), quelques minutes ; placement et threads par
	// llama-bench s'il est là, contexte calculé et vérifié à un seul barreau. false = la
	// calibration complète.
	Quick bool
}

// Change est un réglage que la mesure propose de modifier (CAL-50).
type Change struct {
	Key      string
	Old, New any
	Text     string
}

// Outcome est le résultat d'une calibration.
type Outcome struct {
	Precheck      string // faisable, incertain, impossible
	Unknowns      []string
	Bench         *BenchResult // llama-bench (installeur), nil si sauté
	Isolation     *bool
	IsolationText string
	Placement     *PlacementResult
	MTP           *MTPResult // nil : modèle sans tête MTP
	Calib         Result
	Cache         *CacheCheck
	Changes       []Change
	Verdict       []string
	Archive       string
	Err           string // échec, configuration inchangée
}

// recurrentArchs : formule de l'état récurrent vérifiée contre un journal llama.cpp.
var recurrentArchs = map[string]bool{"qwen35": true, "qwen35moe": true, "qwen3next": true}

// Unknowns liste ce qui rend une estimation mémoire incertaine (CAL-27).
func Unknowns(ggufPath, mmprojPath string) []string {
	f, err := gguf.Open(ggufPath)
	if err != nil {
		return []string{"en-tête illisible (" + err.Error() + ")"}
	}
	m, w := f.Meta(), f.Weights()
	var u []string
	add := func(cond bool, s string) {
		if cond {
			u = append(u, s)
		}
	}
	add(w == nil, "catalogue des tenseurs absent")
	add(m.SplitCount > 1 || len(hf.Parts(filepath.Base(ggufPath))) > 1, "GGUF en plusieurs parties (catalogue partiel)")
	if w != nil {
		add(m.Layers > 0 && len(w.PerLayer) != m.Layers, "nombre de couches listées différent de block_count")
		add(len(w.AttentionLayers) == 0 && len(w.RecurrentLayers) < m.Layers, "couches d'attention inconnues")
	}
	add(m.HeadCountKV == 0 && m.KeyLength == 0, "dimensions KV inconnues (forfait de 150 000 octets par token)")
	add(m.SlidingWindow > 0 && m.PatternEvery == 0 && m.PatternLayers == nil, "fenêtre glissante sans motif")
	add(m.KeyLengthMLA > 0 || m.KVLoraRank > 0, "MLA")
	add(m.SharedKVLayers > 0, "KV partagé entre couches")
	add(m.KeyLengthSWA > 0 || m.ValueLengthSWA > 0, "têtes SWA dédiées")
	add(m.HeadCountKVArray, "head_count_kv par couche")
	add(m.Recurrent && !recurrentArchs[m.Architecture], "état récurrent d'une architecture non vérifiée ("+m.Architecture+")")
	add(m.Recurrent && m.SSMStateSize == 0 && m.WKVHeadSize == 0 && m.ShortconvLCache == 0, "état récurrent sans dimensions")
	if mmprojPath != "" {
		_, err := os.Stat(mmprojPath)
		add(err != nil, "projecteur de taille inconnue")
	}
	return u
}

func fileMB(paths ...string) int {
	var n int64
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil {
			n += fi.Size()
		}
	}
	return int(n >> 20)
}

func weightsPath(dir, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(dir, filepath.FromSlash(name))
}

// weightsMB : poids gardés en mémoire, toutes parties comprises, hors projecteur et hors
// table lue sur le disque (runtime.ResidentMB).
func weightsMB(o Options) int {
	m := o.Model
	m.SizeMB = o.WeightsMB
	if m.SizeMB == 0 {
		var files []string
		for _, p := range hf.Parts(m.Filename) {
			files = append(files, weightsPath(m.Dir, p))
		}
		m.SizeMB = fileMB(files...)
	}
	return runtime.ResidentMB(m, o.LoadMode)
}

// precheck estime si un démarrage tient, avant tout chargement (CAL-31).
//
// ponytail: le verdict « hors_budget » (aucun placement au plancher, comptabilité de
// la sonde de placement) n'est pas porté ; seuls impossible, incertain et faisable.
func precheck(o Options) (verdict, why string, unknowns []string) {
	m := o.Model
	model := weightsPath(m.Dir, m.Filename)
	if _, err := gguf.Open(model); err != nil {
		return "impossible", "GGUF rejeté : " + err.Error(), nil
	}
	mmproj := ""
	if m.Mmproj != "" {
		mmproj = weightsPath(m.Dir, m.Mmproj)
		if _, err := gguf.Open(mmproj); err != nil {
			return "impossible", "projecteur absent ou rejeté : " + err.Error(), nil
		}
	}
	unknowns = Unknowns(model, mmproj)
	weights := weightsMB(o)
	if mmproj != "" {
		weights += fileMB(mmproj)
	}
	if o.HW.Discrete && o.RAMTotalMB > 0 && o.HW.TotalMB > 0 && weights > o.HW.TotalMB+o.RAMTotalMB {
		return "impossible", fmt.Sprintf("démarrage impossible : poids %d Mo > VRAM %d Mo + RAM %d Mo", weights, o.HW.TotalMB, o.RAMTotalMB), unknowns
	}
	if len(unknowns) > 0 {
		return "incertain", "précontrôle incertain : " + strings.Join(unknowns, ", "), unknowns
	}
	return "faisable", "", unknowns
}

func (o Options) sonde(m config.Local) Sonde {
	if o.Sonde != nil {
		return o.Sonde(m)
	}
	return &ServerProbe{Model: m, Server: o.Server, HW: o.HW, LoadMode: o.LoadMode, Port: o.Port}
}

// Run calibre le modèle tel qu'il est configuré : précontrôle, llama-bench (installeur),
// isolation, placement x batchs x threads, tête MTP si le modèle en a une, pente et
// vitesse sur le placement élu,
// réglage final, cache ; archive le compte rendu, réussi ou non. Rien n'est écrit dans
// la configuration :
// Apply le fait après confirmation (CAL-50).
func Run(o Options) Outcome {
	say := o.Say
	if say == nil {
		say = func(string) {}
	}
	if o.TimeBudget == 0 {
		o.TimeBudget = 900 * time.Second
	}
	// Engram : lu dans les en-têtes de toutes les parties, pour la sonde, llama-bench et
	// les estimations (Apply n'écrit que les changements mesurés).
	o.Model = runtime.WithLazy(o.Model)
	m := o.Model
	model := weightsPath(m.Dir, m.Filename)
	bin := m.ServerBin
	if bin == "" {
		bin = o.Server.Bin
	}
	var out Outcome
	payload := map[string]any{"source": o.Source, "gguf": model, "server_bin": bin, "materiel": o.HW,
		"flags": (&ServerProbe{Model: m, Server: o.Server, HW: o.HW, LoadMode: o.LoadMode, Port: o.Port}).Args(max(m.Context, o.Server.Context))}
	if f, err := gguf.Open(model); err == nil {
		payload["profil"] = f.Meta()
	}
	finish := func(step, err string) Outcome {
		payload["etape"] = step
		if err != "" {
			out.Err = err
			payload["echec"] = map[string]any{"etape": step, "erreur": err}
		}
		payload["verdict_texte"] = strings.Join(out.Verdict, "\n")
		var aerr error
		if out.Archive, aerr = Archive(filepath.Join(o.Root, "var", "bench"), m.ID, payload, time.Now()); aerr != nil {
			say("[attention] archive du bench non écrite (" + aerr.Error() + ").")
		} else {
			say("archive : " + out.Archive)
		}
		return out
	}

	var why string
	out.Precheck, why, out.Unknowns = precheck(o)
	say("précontrôle : " + out.Precheck + " " + why)
	if out.Precheck == "impossible" {
		return finish("précontrôle", "[échec] "+why)
	}

	meta := gguf.Meta{}
	f, _ := gguf.Open(model)
	if f != nil {
		meta = f.Meta()
	}
	if meta.NextN > 0 { // placements comparés sans la tête, jugée ensuite sur l'élu
		m.MTPDraft, m.MTPPMin = 0, 0
	}
	// Mode rapide : llama-bench mesure chaque placement candidat plus loin (comparePlacements),
	// threads compris ; pas de passage préalable.
	if o.LlamaBench != "" && !o.Quick {
		lb := o.llamaBench(m, f, out.Precheck == "incertain", say)
		out.Bench, payload["llama_bench"] = &lb, lb
		if lb.Err != "" {
			say("[attention] llama-bench : " + lb.Err + " ; point de départ de la sonde inchangé")
		} else {
			// Point de départ de la sonde, sous un model.toml qui ne fixe rien (CAL-28 :
			// la sonde lance l'exécutant tel qu'il tournera une fois l'élu appliqué).
			say(fmt.Sprintf("llama-bench : -t %d -ngl %d, génération %s t/s, prefill %s t/s", lb.Threads, lb.NGL, num(lb.TG), num(lb.PP)))
			o.Server.OverrideThreads = lb.Threads
			if lb.Decided {
				n := lb.NGL
				o.Server.OverrideNGL = &n
			}
		}
	}
	isolation := func() {
		if o.Quick && meta.Recurrent {
			// La mémoire récurrente impose 2 slots quel que soit le résultat de la sonde
			// (IsolationNeeded) : en mode rapide, elle n'est pas lancée.
			needed := true
			out.Isolation, m.CacheIsolation = &needed, true
			out.IsolationText = "mémoire récurrente (en-tête GGUF) : 2 slots imposés, sonde non lancée (mode rapide)."
			payload["isolation"] = map[string]any{"needed": true, "texte": out.IsolationText}
			return
		}
		say("isolation du cache : sonde A, B, A…")
		first, back, err := o.sonde(m).Isolation()
		if err != nil {
			out.IsolationText = "illisible (réglage inchangé) : " + err.Error()
			return
		}
		needed := IsolationNeeded(first, back, meta.Recurrent)
		out.Isolation = &needed
		out.IsolationText = IsolationText(&needed, first, back)
		m.CacheIsolation = needed
		payload["isolation"] = map[string]any{"first": first, "back": back, "needed": needed, "texte": out.IsolationText}
	}
	isolation()
	say("isolation : " + out.IsolationText)

	pr, err := comparePlacements(o, m, out.Precheck == "incertain", payload, say)
	out.Placement = &pr
	payload["placement"] = pr
	if err != nil {
		return finish("placement", err.Error())
	}
	if pr.Elected != nil {
		m = pr.Elected.model(m)
		say("placement élu : " + pr.Elected.Describe())
	} else {
		say("aucun placement validé : repli sur les flags actuels")
	}
	// Avant le contexte : la mémoire de la tête compte dans la pente mesurée.
	if meta.NextN > 0 {
		pl, _ := executant(o, m, cmp.Or(meta.Layers, m.NLayers))
		r := compareMTP(o, m, f, pl, pr.real, out.Precheck == "incertain", say)
		if r.Elected {
			m.MTPDraft, m.MTPPMin = r.Draft, r.PMin
		}
		out.MTP, payload["mtp"] = &r, r
		say("tête MTP " + r.Mechanism)
	}

	topo := Topology(meta.ExpertCount, o.HW.GPU, o.HW.TotalMB)
	budget := Budget(topo, o.HW.TotalMB, o.RAMTotalMB, o.Server.HeadroomMB, o.HW.GPU && !o.HW.Discrete)
	sonde := o.sonde(m)
	// KV de l'en-tête par token de contexte, comme la sonde le lance (-c = contexte x slots),
	// repli d'une pente mesurée sous sa résolution.
	header := 0.0
	if f != nil {
		header = float64(f.Summary().KVPerToken) * kvBPE(o.HW) * float64(kv.Slots(o.Server.NParallel, m.CacheIsolation))
	}
	var res Result
	if o.Quick {
		res, err = calibrateQuick(sonde, meta.ContextLength, topo, budget, header, say)
	} else {
		res, err = Calibrate(sonde, meta.ContextLength, topo, budget, header, o.TimeBudget, say)
	}
	// Le plafond du mode rapide borne ce qu'il propose, pas un contexte déjà plus grand
	// qui tient dans la capacité ; le réglage final le vérifie.
	if cur := o.Model.Context; o.Quick && res.Valid && cur > res.Context && cur <= res.CapacityCtx {
		res.Mechanism += fmt.Sprintf(" ; contexte actuel %d gardé : il tient dans la capacité", cur)
		res.Context = cur
	}
	out.Calib = res
	payload["calibration"] = res
	if err != nil {
		return finish("calibration", err.Error())
	}
	say(fmt.Sprintf("contexte : %d (%s)", res.Context, res.Mechanism))
	cons := Constraint{o.Server.PrefillNewTokens, o.Server.PrefillMaxS, o.Server.PrefillFloorRatio}
	sat := prefillSatisfiable(pr.Measures, cons)
	reps, ref := placementReps, pr.TG
	if o.Quick {
		reps = quickReps
	}
	if pr.Bench || m.MTPDraft > 0 {
		ref = 0 // llama-bench à contexte vide, ou placement mesuré sans la tête MTP : pas une référence
	}
	s := "s"
	if reps == 1 {
		s = ""
	}
	say(fmt.Sprintf("réglage final : %d mesure%s au contexte calibré %d…", reps, s, res.Context))
	fin := validateFinal(sonde.Run, reps, res.Context, cmp.Or(pr.DepthFinal, probeDepth), ref, cons, sat != nil && !*sat)
	payload["final"] = fin
	switch {
	case fin.Err != "":
		return finish("réglage final", "[échec] réglage final non validé ("+fin.Err+") : réglages NON écrits, configuration actuelle conservée")
	case fin.Blocking != "":
		return finish("réglage final", "[échec] "+fin.Text()+" : "+fin.Blocking+" ; réglages NON écrits, configuration actuelle conservée")
	}
	say(fin.Text())
	if c, err := sonde.VerifyCache(res.Context); err == nil {
		out.Cache = &c
		payload["cache"] = map[string]any{"first": c.First, "back": c.Back, "annex_slot": c.AnnexSlot, "slots": c.Slots, "reused": c.Reused, "texte": c.Text()}
	} else {
		say("vérification du cache illisible : " + err.Error())
	}

	old := o.Model.Context
	if old == 0 {
		old = o.Server.Context
	}
	if res.Context != old {
		kind := "amélioration"
		if res.Context < old {
			kind = "RÉDUCTION (l'actuel déborde le budget mesuré)"
		}
		out.Changes = append(out.Changes, Change{"context", old, res.Context, fmt.Sprintf("contexte %d → %d (%s)", old, res.Context, kind)})
	}
	if out.Isolation != nil && *out.Isolation != o.Model.CacheIsolation {
		out.Changes = append(out.Changes, Change{"cache_isolation", o.Model.CacheIsolation, *out.Isolation, fmt.Sprintf("cache_isolation %v → %v (%s)", o.Model.CacheIsolation, *out.Isolation, out.IsolationText)})
	}
	out.Changes = append(out.Changes, placementChanges(o.Model, pr)...)
	// Repli sous le -ngl de llama-bench (le model.toml ne pose aucun placement) : contexte
	// et réglage final ont été mesurés sous ce -ngl, il est écrit avec eux (CAL-37, CAL-41).
	if lb := out.Bench; pr.Elected == nil && lb != nil && lb.Err == "" && lb.Decided &&
		o.Model.NGPULayers == nil && !o.Model.CPUMoE && o.Model.NCPUMoE == nil {
		pl := fromFlags(lb.NGL, false, -1, cmp.Or(meta.Layers, o.Model.NLayers))
		out.Changes = append(out.Changes, Change{"placement", pr.Before, pl,
			fmt.Sprintf("placement %s écrit dans model.toml (-ngl %d de llama-bench, sous lequel contexte et réglage final ont été mesurés)", pl.place(), lb.NGL)})
	}
	// Threads de llama-bench : la sonde a tourné avec eux ; écrits si le placement ne les a
	// pas comparés et que le model.toml n'en fixe pas (CAL-32, CAL-44).
	if lb := out.Bench; lb != nil && lb.Err == "" && len(lb.ThreadsTried) > 1 && o.Model.Threads == 0 &&
		!slices.ContainsFunc(out.Changes, func(c Change) bool { return c.Key == "threads" }) {
		out.Changes = append(out.Changes, Change{"threads", 0, lb.Threads,
			fmt.Sprintf("threads machine → %d (llama-bench : meilleure génération parmi -t %s)", lb.Threads, joinInts(lb.ThreadsTried))})
	}
	if out.MTP != nil && (m.MTPDraft != o.Model.MTPDraft || m.MTPPMin != o.Model.MTPPMin) {
		out.Changes = append(out.Changes, Change{"mtp", o.Model.MTPDraft, m.MTPDraft, fmt.Sprintf("mtp_draft %d → %d", o.Model.MTPDraft, m.MTPDraft)})
	}
	for _, c := range out.Changes {
		out.Verdict = append(out.Verdict, c.Text)
	}
	if out.MTP != nil {
		out.Verdict = append(out.Verdict, "tête MTP "+out.MTP.Mechanism+".")
	}
	if pr.Elected != nil {
		out.Verdict = append(out.Verdict, "sonde de placement : "+pr.Mechanism+".")
	} else {
		out.Verdict = append(out.Verdict, "sonde de placement : aucun placement validé ("+pr.Mechanism+") : flags actuels conservés.")
	}
	out.Verdict = append(out.Verdict, fin.Text()+".")
	if len(out.Changes) == 0 {
		// « Déjà au top » exige des preuves complètes ; sinon le verdict dit ce qui manque.
		var missing []string
		if !res.Valid {
			missing = append(missing, "contexte non validé en vitesse")
		}
		if !pr.Compared {
			missing = append(missing, "placement non comparé")
		}
		switch {
		case out.Cache == nil || out.Cache.Reused == nil:
			missing = append(missing, "cache non vérifié")
		case !*out.Cache.Reused:
			missing = append(missing, "cache NON réutilisé")
		}
		if fin.Coherent != nil && !*fin.Coherent {
			missing = append(missing, "génération du réglage final incohérente avec la mesure de placement")
		}
		if fin.Prefill != nil && !fin.Prefill.Respected {
			missing = append(missing, "contrainte prefill non respectée par le réglage final")
		}
		if len(missing) == 0 {
			out.Verdict = append(out.Verdict, fmt.Sprintf("déjà au top : contexte actuel %d = mesuré %d (%s). Rien à changer.", old, res.Context, res.Mechanism))
		} else {
			out.Verdict = append(out.Verdict, "rien à changer d'après les mesures disponibles (manque : "+strings.Join(missing, ", ")+").")
		}
	}
	if n := len(res.Speeds); n > 0 {
		tg := res.Speeds[0].TG
		if m.MTPDraft > 0 {
			out.Verdict = append(out.Verdict, "les autres débits sont relevés avec la tête MTP sur une phrase répétée, qu'elle devine presque toujours : un maximum.")
			if out.MTP != nil && out.MTP.WithTG > 0 {
				tg = min(tg, out.MTP.WithTG)
			}
		}
		out.Verdict = append(out.Verdict, UsageVerdict(tg, res.Speeds[0].PP)...)
	}
	payload["verdict"] = out.Changes
	return finish("calibration", "")
}

// PrefillCheck : la contrainte explicite de prefill vérifiée sur le réglage final.
type PrefillCheck struct {
	NewTokens     int      `json:"new_tokens"`
	MaxS          float64  `json:"max_seconds"`
	Seconds       *float64 `json:"secondes"` // nil : prefill illisible
	Respected     bool     `json:"respectee"`
	Insatisfiable bool     `json:"insatisfiable,omitempty"` // aucun candidat ne la tenait
}

func (p PrefillCheck) text() string {
	if p.Seconds == nil {
		return fmt.Sprintf("%d tokens, prefill illisible (limite %g s)", p.NewTokens, p.MaxS)
	}
	sign := ">"
	if p.Respected {
		sign = "<="
	}
	return fmt.Sprintf("%d tokens en %.1f s %s %g s", p.NewTokens, *p.Seconds, sign, p.MaxS)
}

// Final : le réglage complet validé au contexte calibré (CAL-41).
type Final struct {
	Ctx   int `json:"ctx"`
	Depth int `json:"depth"`
	Agg
	RefTG    float64       `json:"reference_tg,omitempty"`
	GapPct   *float64      `json:"ecart_pct,omitempty"`
	Coherent *bool         `json:"coherent"` // nil : pas de référence
	Prefill  *PrefillCheck `json:"prefill_contrainte,omitempty"`
	Blocking string        `json:"bloquant,omitempty"`
}

// validateFinal : `reps` mesures au contexte calibré, à la profondeur de la finale.
// Cohérent si l'écart à la génération qui a fait élire le placement est >= -max(5 %,
// dispersion) ; refTG 0 : pas de référence comparable, pas de contrôle ; contrainte de
// prefill violée alors qu'un candidat la tenait : bloquant ; échec d'une mesure : Err,
// rien ne doit être écrit.
func validateFinal(measure func(ctx, depth int) (Point, error), reps, ctx, depth int, refTG float64, c Constraint, insatisfiable bool) Final {
	f := Final{Ctx: ctx, Depth: depth}
	var samples []Point
	for range reps {
		pt, err := measure(ctx, depth)
		if err != nil {
			f.Err = err.Error()
			return f
		}
		samples = append(samples, pt)
	}
	f.Agg = aggregate(samples)
	if f.Err != "" {
		return f
	}
	if refTG > 0 {
		gap := math.Round((f.TG/refTG-1)*1000) / 10
		ok := gap >= -max(marginPct, f.DispPct)
		f.RefTG, f.GapPct, f.Coherent = refTG, &gap, &ok
	}
	if c.NewTokens > 0 && c.MaxS > 0 {
		p := &PrefillCheck{NewTokens: c.NewTokens, MaxS: c.MaxS}
		if f.PP > 0 {
			s := float64(c.NewTokens) / f.PP
			p.Seconds, p.Respected = &s, s <= c.MaxS
		}
		p.Insatisfiable = !p.Respected && insatisfiable
		f.Prefill = p
		if !p.Respected && !insatisfiable {
			f.Blocking = "contrainte prefill non respectée : " + p.text()
		}
	}
	return f
}

// Text : la mesure du réglage final et ses contrôles, chacun pour ce qu'il est.
func (f Final) Text() string {
	s := fmt.Sprintf("réglage final (ctx %d, profondeur %d) : génération %s t/s, prefill %s t/s", f.Ctx, f.Depth, num(f.TG), num(f.PP))
	switch {
	case f.Coherent != nil && *f.Coherent:
		s += fmt.Sprintf(" ; cohérent avec la mesure de placement (%+.1f %%)", *f.GapPct)
	case f.Coherent != nil:
		s += fmt.Sprintf(" ; ne reproduit pas la mesure de placement (%+.1f %% contre %s t/s) : à appliquer avec prudence", *f.GapPct, num(f.RefTG))
	}
	if p := f.Prefill; p != nil {
		switch {
		case p.Respected:
			s += " ; contrainte prefill respectée (" + p.text() + ")"
		case p.Insatisfiable:
			s += " ; contrainte prefill NON respectée (" + p.text() + "), insatisfiable sur cette machine : aucun candidat ne la tenait"
		default:
			s += " ; contrainte prefill NON respectée (" + p.text() + ")"
		}
	}
	return s
}

// prefillSatisfiable : un candidat mesuré tenait-il la contrainte ? nil sans contrainte
// ou sans prefill mesuré.
func prefillSatisfiable(mes map[string]Agg, c Constraint) *bool {
	if c.NewTokens <= 0 || c.MaxS <= 0 {
		return nil
	}
	var out *bool
	for _, a := range mes {
		if a.PP > 0 {
			ok := float64(c.NewTokens)/a.PP <= c.MaxS
			if out == nil || ok {
				out = &ok
			}
		}
	}
	return out
}

// placementChanges : placement, batchs et threads élus qui diffèrent du model.toml
// (CAL-50) ; rien si aucun placement n'a été validé.
func placementChanges(m config.Local, pr PlacementResult) []Change {
	e := pr.Elected
	if e == nil {
		return nil
	}
	var out []Change
	if pl := (Placement{Label: e.Label, NGL: e.NGL, NCPUMoE: e.NCPUMoE}); !pl.pinned(m) {
		text := fmt.Sprintf("placement %s → %s", pr.Before, pl.place())
		if pr.Before == pl.place() {
			text = fmt.Sprintf("placement %s écrit dans model.toml (jusqu'ici résolu par l'exécutant)", pl.place())
		}
		if pr.GainPct != nil {
			text += fmt.Sprintf(" (%+.0f %% de génération)", *pr.GainPct)
		}
		out = append(out, Change{"placement", pr.Before, pl, text})
	}
	if e.UBatch != m.UBatch || e.Batch != m.Batch {
		old := "défaut"
		if m.UBatch != 0 || m.Batch != 0 {
			old = fmt.Sprintf("%d/%d", m.UBatch, m.Batch)
		}
		out = append(out, Change{"batchs", [2]int{m.UBatch, m.Batch}, [2]int{e.UBatch, e.Batch}, fmt.Sprintf("ubatch/batch %s → %d/%d", old, e.UBatch, e.Batch)})
	}
	if th := pr.Threads[e.place()]; e.Threads != 0 && th.Compared && e.Threads != m.Threads {
		old := "machine"
		if m.Threads != 0 {
			old = fmt.Sprint(m.Threads)
		}
		out = append(out, Change{"threads", m.Threads, e.Threads, fmt.Sprintf("threads %s → %d (%s)", old, e.Threads, th.Mechanism)})
	}
	return out
}

// stampMarkers : débuts exacts des commentaires de groupe écrits par go-loom, par Loom
// et par l'installation ; seuls ceux-là sont remplacés, jamais un commentaire humain.
var stampMarkers = map[string][]string{
	"context":         {"context calculé depuis l'en-tête, non mesuré", "context calibré par go-loom (pente mesurée)", "context calibré par loom-setup (pente mesurée)"},
	"cache_isolation": {"cache_isolation sondé par le bench (A -> pollution -> A)", "Mémoire récurrente (en-tête GGUF) : appels annexes", "sur le slot 1, la conversation garde le slot 0."},
	"placement":       {"placement élu par la sonde", "placement NON mesuré : experts en RAM par défaut (sûr)", "— /rebench compare avec tout-GPU et écrit l'élu."},
	"batchs":          {"ubatch/batch élus par la sonde"},
	"threads":         {"threads élus par la sonde"},
	"mtp":             {"tête MTP mesurée par go-loom"},
}

// Apply écrit dans le model.toml le contexte calibré (toujours), puis isolation,
// placement, batchs, threads et tête MTP s'ils changent, chaque groupe sous un seul commentaire,
// et note l'application dans l'archive ; effet au prochain chargement (CAL-44, CAL-50).
func Apply(o Options, out Outcome) error {
	if out.Err != "" {
		return fmt.Errorf("calibration en échec : rien à appliquer")
	}
	path := filepath.Join(o.Model.Dir, "model.toml")
	d, err := config.ReadDoc(path)
	if err != nil {
		return err
	}
	applied := map[string]any{"context": out.Calib.Context}
	d.SetGroup("context calibré par go-loom (pente mesurée) — "+out.Calib.Mechanism, stampMarkers["context"], config.Field{Key: "context", Value: out.Calib.Context})
	for _, c := range out.Changes {
		switch c.Key {
		case "cache_isolation":
			d.SetGroup("cache_isolation sondé par le bench (A -> pollution -> A) — "+out.IsolationText, stampMarkers["cache_isolation"], config.Field{Key: "cache_isolation", Value: c.New})
			applied["cache_isolation"] = c.New
		case "placement":
			p := c.New.(Placement)
			d.SetGroup("placement élu par la sonde (go-loom) : "+p.Describe(), stampMarkers["placement"], p.fields()...)
			applied["placement"] = p.place()
		case "batchs":
			v := c.New.([2]int)
			d.SetGroup(fmt.Sprintf("ubatch/batch élus par la sonde (go-loom) : %d/%d", v[0], v[1]), stampMarkers["batchs"],
				config.Field{Key: "ubatch", Value: v[0]}, config.Field{Key: "batch", Value: v[1]})
			applied["ubatch"], applied["batch"] = v[0], v[1]
		case "threads":
			d.SetGroup(fmt.Sprintf("threads élus par la sonde (go-loom) : %d", c.New), stampMarkers["threads"], config.Field{Key: "threads", Value: c.New})
			applied["threads"] = c.New
		case "mtp":
			var pmin any // tête non retenue : seuil retiré
			if out.MTP.Elected {
				pmin = out.MTP.PMin
			}
			d.SetGroup("tête MTP mesurée par go-loom : "+out.MTP.Mechanism, stampMarkers["mtp"], config.Field{Key: "mtp_draft", Value: c.New}, config.Field{Key: "mtp_p_min", Value: pmin})
			applied["mtp_draft"] = c.New
		}
	}
	if err := d.WriteFile(path); err != nil {
		return err
	}
	if out.Archive != "" && !NoteApplication(out.Archive, applied, time.Now()) {
		return fmt.Errorf("configuration appliquée, annotation de l'archive échouée")
	}
	return nil
}
