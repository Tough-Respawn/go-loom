package calib

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// Mode rapide : quelques minutes au lieu de quarante. Placements et threads sont
// présélectionnés par llama-bench (un chargement par placement, threads croisés dedans)
// puis départagés en usage réel (usage.go) : llama-bench seul s'est trompé de gagnant le
// 2026-12-16, la même configuration y donnait de 9,3 à 13,1 t/s selon le lancement. La sonde d'isolation
// n'est pas lancée quand l'en-tête impose déjà la réponse (mémoire récurrente) ; le
// contexte est la capacité calculée par la pente, vitesse vérifiée à un seul barreau ;
// une seule mesure finale. Les couples de batchs ne sont pas comparés : l'actuel est
// gardé. La calibration complète reste le recours pour échelonner au-delà.
const (
	quickRung = 16384 // seul barreau de vitesse
	quickCap  = 65536 // contexte accordé au plus sans échelle de vitesse au-delà du barreau
	quickReps = 1     // mesures du réglage final
	// Placement écarté sans usage réel : à plus de 30 % du meilleur de llama-bench.
	benchKeepPct = 30.0
)

// calibrateQuick : pente et capacité comme Calibrate, puis un seul barreau de vitesse au
// plus petit de quickRung et de la capacité ; contexte accordé = capacité plafonnée à
// quickCap, jamais sous le barreau vérifié. Un barreau qui casse : repli NON validé au
// plancher, comme le mode complet.
func calibrateQuick(p Prober, contextLength int, topo string, budgetMB int, headerBytesPerTok float64, say func(string)) (Result, error) {
	if say == nil {
		say = func(string) {}
	}
	t0 := time.Now()
	r, note, err := slopeCapacity(p, contextLength, topo, budgetMB, headerBytesPerTok, say)
	if err != nil {
		return r, err
	}
	c := min(quickRung, r.CapacityCtx)
	depth := int(float64(c) * depthFill)
	say(fmt.Sprintf("vitesse (mode rapide, un seul barreau) : ctx=%d, profondeur ~%d tokens…", c, depth))
	pt, err := p.Run(c, depth)
	switch {
	case err != nil:
		r.Mechanism = fmt.Sprintf("mode rapide : échec du barreau ctx=%d (%v)", c, err)
	case pt.TG == 0:
		r.Speeds = append(r.Speeds, pt)
		r.Mechanism = fmt.Sprintf("mode rapide : débit illisible à ctx=%d", c)
	default:
		r.Speeds = append(r.Speeds, pt)
		r.ValidUpTo = c
		r.Context = max(c, min(r.CapacityCtx, quickCap))
		r.Mechanism = fmt.Sprintf("mode rapide : vitesse vérifiée à ctx=%d (%s t/s à ~%d tokens)", c, num(pt.TG), depth)
		switch {
		case r.Context == c:
			r.Mechanism += fmt.Sprintf(", contexte = capacité calculée par la pente (%d)", r.CapacityCtx)
		case r.CapacityCtx > quickCap:
			r.Mechanism += fmt.Sprintf(" ; contexte %d = capacité calculée par la pente (%d) plafonnée à %d, vitesse non mesurée au-delà de %d (la calibration complète l'échelonne)", r.Context, r.CapacityCtx, quickCap, c)
		default:
			r.Mechanism += fmt.Sprintf(" ; contexte %d = capacité calculée par la pente, vitesse non mesurée au-delà de %d (la calibration complète l'échelonne)", r.Context, c)
		}
	}
	r.Mechanism += note
	r.Valid = r.ValidUpTo > 0
	if !r.Valid {
		r.Context = floorCtx
		r.Mechanism += fmt.Sprintf(" — contexte %d = repli NON validé (aucun barreau de vitesse validé)", r.Context)
	}
	r.DurationS = int(time.Since(t0).Seconds())
	return r, nil
}

// benchPlace : -ngl et -ncmoe de llama-bench qui reproduisent un placement (-ncmoe 0 :
// absent) ; experts tous sur CPU : -ncmoe du nombre de couches.
func benchPlace(p Placement, layers int) (int, int) {
	switch p.Label {
	case "experts_cpu":
		return 999, cmp.Or(layers, 999)
	case "experts_partiel":
		return 999, p.NCPUMoE
	case "cpu":
		return 0, 0
	}
	return p.NGL, 0
}

// benchCompare : chaque placement candidat mesuré par une invocation de llama-bench
// (couple de batchs actuel), threads croisés dans la même invocation sauf tout-GPU (pas de
// calcul CPU attendu) ; puis la configuration actuelle et les meilleurs départagés en
// usage réel (playoff). false : aucune mesure exploitable, à l'appelant de mesurer autrement.
func (o Options) benchCompare(in compareIn, m config.Local, layers int) (PlacementResult, bool) {
	say := in.Say
	if say == nil {
		say = func(string) {}
	}
	run := o.BenchRunner
	if run == nil {
		run = runBench
	}
	if len(in.Threads) == 0 {
		return PlacementResult{}, false
	}
	cur := in.Couples[0]
	model, lazy := weightsPath(m.Dir, m.Filename), runtime.LazyOn(m, o.LoadMode)
	r := PlacementResult{Baseline: withCouple(in.Cands[0], cur).Key(), Couples: [][2]int{cur}, Skipped: in.Skipped,
		Threads: map[string]ThreadsResult{}, Measures: map[string]Agg{}, Bench: true}
	var cfgs []Placement
	var keys, thNotes []string
	for _, p := range in.Cands {
		p = withCouple(p, cur)
		pk := p.place()
		threads := in.Threads
		if p.Label == "gpu_total" {
			threads = in.Threads[:1]
		}
		ngl, ncmoe := benchPlace(p, layers)
		say(fmt.Sprintf("llama-bench : placement %s (%s), -t %s…", pk, p.Describe(), joinInts(threads)))
		rows, err := run(o.LlamaBench, benchArgs(model, threads, []int{ngl}, ncmoe, lazy), len(threads)*2, say)
		cfgs, keys = append(cfgs, p), append(keys, p.Key())
		if err != nil {
			r.Measures[p.Key()] = Agg{Err: err.Error()}
			thNotes = append(thNotes, pk+" : llama-bench en échec")
			continue
		}
		by := map[int]*Point{}
		for _, row := range rows {
			if by[row.Threads] == nil {
				by[row.Threads] = &Point{}
			}
			if row.Kind == "tg" {
				by[row.Threads].TG = row.TS
			} else {
				by[row.Threads].PP = row.TS
			}
		}
		mes := map[string]Agg{}
		var order []string
		for _, t := range threads {
			k := "t" + strconv.Itoa(t)
			order = append(order, k)
			if pt := by[t]; pt != nil {
				mes[k] = aggregate([]Point{*pt})
			}
		}
		k, why := pick(mes, order, in.Constraint)
		t, _ := strconv.Atoi(k[1:])
		p.Threads = t
		cfgs[len(cfgs)-1] = p
		r.Measures[p.Key()] = mes[k]
		if mes[k].TG <= 0 {
			r.Measures[p.Key()] = Agg{Err: "aucune mesure de génération exploitable"}
		}
		th := ThreadsResult{Placement: pk, Threads: t, Baseline: threads[0], Measures: mes, Compared: nValid(mes) >= 2, Mechanism: "llama-bench : " + why}
		if len(threads) == 1 {
			th.Mechanism, th.Skipped = "", "non exploré : "+pk+" sans calcul CPU attendu"
		}
		r.Threads[pk] = th
		thNotes = append(thNotes, fmt.Sprintf("%s -> t%d", pk, t))
	}
	r.Finalists = keys
	if nValid(r.Measures) == 0 {
		return r, false
	}
	// Finalistes : la base telle qu'elle tourne, avec les threads de llama-bench s'ils
	// diffèrent, puis les autres placements, meilleurs d'abord.
	valid, notes := eligible(r.Measures, keys, in.Constraint)
	best := 0.0
	for _, k := range valid {
		best = max(best, r.Measures[k].TG)
	}
	var finals, others []Placement
	for i, p := range cfgs {
		a := r.Measures[keys[i]]
		switch {
		case i == 0 && (a.TG <= 0 || slices.Contains(valid, keys[0])):
			base := p
			base.Threads = in.Threads[0]
			if finals = append(finals, base); a.TG > 0 && p.Threads != base.Threads {
				finals = append(finals, p)
			}
		case !slices.Contains(valid, keys[i]):
		case a.TG < best*(1-benchKeepPct/100):
			notes = append(notes, fmt.Sprintf("%s écarté : %s t/s, à plus de %g %% du meilleur", keys[i], num(a.TG), benchKeepPct))
		default:
			others = append(others, p)
		}
	}
	slices.SortStableFunc(others, func(a, b Placement) int { return cmp.Compare(r.Measures[b.Key()].TG, r.Measures[a.Key()].TG) })
	finals = append(finals, others[:min(len(others), maxFinalists-1)]...)
	var bench []string
	for _, k := range keys {
		bench = append(bench, fmt.Sprintf("%s %s t/s", k, num(r.Measures[k].TG)))
	}
	why := finals[0].Key() + " : seul finaliste"
	r.Elected = &finals[0]
	if len(finals) > 1 {
		var ok bool
		if why, ok = o.playoff(&r, m, finals, in.Useful, say); !ok {
			return r, false
		}
	}
	e := r.Elected
	r.TG, r.PP = r.Measures[e.Key()].TG, r.Measures[e.Key()].PP
	if th := r.Threads[e.place()]; th.Compared && th.Threads != e.Threads {
		th.Threads, th.Mechanism = e.Threads, fmt.Sprintf("t%d gardé : t%d de llama-bench non confirmé en usage réel", e.Threads, th.Threads)
		r.Threads[e.place()] = th
	}
	r.Compared = nValid(r.Measures) >= 2
	if len(notes) > 0 {
		why += " ; " + strings.Join(notes, " ; ")
	}
	r.Mechanism = fmt.Sprintf("mode rapide, %s ; présélection llama-bench (prompt %d, génération %d tokens, contexte vide) : %s ; threads : %s%s",
		why, benchPrompt, benchGen, strings.Join(bench, ", "), strings.Join(thNotes, ", "), skippedText(in.Skipped))
	return r, true
}
