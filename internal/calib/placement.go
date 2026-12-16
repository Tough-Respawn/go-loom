package calib

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// Comparaison des placements (CAL-35) et règle de décision (CAL-36).
const (
	marginPct     = 5.0  // gain de génération minimal pour quitter la base
	ppTiebreakPct = 10.0 // à génération équivalente, gain de prefill qui départage
	probeCtx      = 8192 // présélection : contexte et profondeur
	probeDepth    = 4096
	placementReps = 2
	maxReps       = 4 // plafond des tours d'affinage
	finalistPct   = 15.0
	maxFinalists  = 3
)

// Placement : où vivent couches denses et experts, avec le couple de batchs et les
// threads de la configuration complète comparée (CAL-34, CAL-35).
type Placement struct {
	Label   string `json:"label"` // cpu, gpu_total, gpu_partiel, experts_cpu, experts_partiel
	NGL     int    `json:"ngl"`
	NCPUMoE int    `json:"n_cpu_moe,omitempty"`
	UBatch  int    `json:"ubatch,omitempty"`
	Batch   int    `json:"batch,omitempty"`
	Threads int    `json:"threads,omitempty"`
	Current bool   `json:"actuel,omitempty"`
	Fit     string `json:"faisabilite,omitempty"`
}

// Key porte les paramètres (deux partiels ne se confondent pas) et le couple de batchs,
// jamais les threads.
func (p Placement) Key() string {
	k := p.place()
	if p.UBatch != 0 {
		k += fmt.Sprintf("@ub%d@b%d", p.UBatch, p.Batch)
	}
	return k
}

func (p Placement) place() string {
	switch p.Label {
	case "gpu_partiel":
		return fmt.Sprintf("gpu_partiel_ngl%d", p.NGL)
	case "experts_partiel":
		return fmt.Sprintf("experts_partiel_n%d", p.NCPUMoE)
	}
	return p.Label
}

// Describe : libellé lisible.
func (p Placement) Describe() string {
	s := map[string]string{"cpu": "CPU seul (ngl 0)", "gpu_total": "tout sur GPU (ngl 999)",
		"experts_cpu": "denses sur GPU, experts sur CPU (--cpu-moe)"}[p.Label]
	switch p.Label {
	case "gpu_partiel":
		s = fmt.Sprintf("offload partiel (ngl %d)", p.NGL)
	case "experts_partiel":
		s = fmt.Sprintf("denses sur GPU, experts de %d couches sur CPU", p.NCPUMoE)
	}
	if p.UBatch != 0 {
		s += fmt.Sprintf(", ub %d/b %d", p.UBatch, p.Batch)
	}
	if p.Threads != 0 {
		s += fmt.Sprintf(", %d threads", p.Threads)
	}
	if p.Current {
		s += ", configuration actuelle"
	}
	return s
}

// model rend la configuration du modèle qui sert ce placement.
func (p Placement) model(m config.Local) config.Local {
	m.CPUMoE, m.NCPUMoE, m.NGPULayers = false, nil, nil
	switch p.Label {
	case "experts_cpu":
		m.CPUMoE = true
	case "experts_partiel":
		n := p.NCPUMoE
		m.NCPUMoE = &n
	default:
		n := p.NGL
		m.NGPULayers = &n
	}
	if p.UBatch != 0 {
		m.UBatch, m.Batch = p.UBatch, p.Batch
	}
	if p.Threads != 0 {
		m.Threads = p.Threads
	}
	return m
}

// fields : clés du model.toml posées ou retirées (CAL-44 : tout GPU 999, CPU 0).
func (p Placement) fields() []config.Field {
	f := func(k string, v any) config.Field { return config.Field{Key: k, Value: v} }
	switch p.Label {
	case "experts_cpu":
		return []config.Field{f("cpu_moe", true), f("n_cpu_moe", nil), f("n_gpu_layers", nil)}
	case "experts_partiel":
		return []config.Field{f("n_cpu_moe", p.NCPUMoE), f("cpu_moe", nil), f("n_gpu_layers", nil)}
	}
	return []config.Field{f("n_gpu_layers", p.NGL), f("cpu_moe", nil), f("n_cpu_moe", nil)}
}

// pinned : le model.toml pose déjà exactement les flags de ce placement (CAL-50).
func (p Placement) pinned(m config.Local) bool {
	switch p.Label {
	case "experts_cpu":
		return m.CPUMoE && m.NCPUMoE == nil && m.NGPULayers == nil
	case "experts_partiel":
		return m.NCPUMoE != nil && *m.NCPUMoE == p.NCPUMoE && !m.CPUMoE && m.NGPULayers == nil
	}
	return m.NGPULayers != nil && *m.NGPULayers == p.NGL && !m.CPUMoE && m.NCPUMoE == nil
}

// fromFlags : le placement que décrivent des flags llama-server (nCPUMoE < 0 = absent) ;
// au-delà du nombre de couches, llama.cpp offloade tout, sortie comprise.
func fromFlags(ngl int, cpuMoE bool, nCPUMoE, layers int) Placement {
	switch {
	case nCPUMoE >= 0:
		return Placement{Label: "experts_partiel", NGL: 999, NCPUMoE: nCPUMoE}
	case cpuMoE:
		return Placement{Label: "experts_cpu", NGL: 999}
	case ngl <= 0:
		return Placement{Label: "cpu"}
	case ngl >= 999 || layers > 0 && ngl > layers:
		return Placement{Label: "gpu_total", NGL: 999}
	}
	return Placement{Label: "gpu_partiel", NGL: ngl}
}

// executant : placement et threads tels que l'exécutant les résout, lus dans sa ligne
// de commande (CAL-28, CAL-34 : configuration actuelle résolue comme l'exécutant).
func executant(o Options, m config.Local, layers int) (Placement, int) {
	a := runtime.Args(m, o.Server, o.HW, o.LoadMode, "")
	ngl, ncm, threads, cpuMoE := 0, -1, 0, false
	for i, s := range a {
		n := 0
		if i+1 < len(a) {
			n, _ = strconv.Atoi(a[i+1])
		}
		switch s {
		case "-ngl":
			ngl = n
		case "-t":
			threads = n
		case "--n-cpu-moe":
			ncm = n
		case "--cpu-moe":
			cpuMoE = true
		}
	}
	p := fromFlags(ngl, cpuMoE, ncm, layers)
	p.Current = true
	return p, threads
}

// batchCouples : le couple (ubatch, batch) de l'exécutant d'abord (défauts serveur
// 512/2048), puis l'autre de (512, 2048) et (2048, 4096).
func batchCouples(ub, b int) [][2]int {
	if ub == 0 {
		ub, b = 512, 2048
	}
	if b == 0 {
		b = max(ub, 2048)
	}
	out := [][2]int{{ub, b}}
	for _, c := range [][2]int{{512, 2048}, {2048, 4096}} {
		if c != out[0] && len(out) < 2 {
			out = append(out, c)
		}
	}
	return out
}

// threadCandidates : {physiques/2, physiques, logiques}, triés, sans doublon ;
// physiques inconnus (0) : les logiques (CAL-32, CAL-35).
func threadCandidates(logical, physical int) []int {
	if physical <= 0 {
		physical = logical
	}
	cands := []int{max(1, physical/2), physical, logical}
	slices.Sort(cands)
	return slices.Compact(cands)
}

// threadOptions : l'actuel d'abord, puis deux au plus des candidats.
func threadOptions(cur, logical, physical int) []int {
	out := []int{cur}
	for _, c := range threadCandidates(logical, physical) {
		if c != cur && len(out) < 3 {
			out = append(out, c)
		}
	}
	return out
}

// usefulContext : `context` du modèle, sinon `[server] context`, sinon 8192, borné par la
// limite du modèle, jamais sous 4096 (CAL-34).
func usefulContext(model, server, limit int) int {
	ctx := cmp.Or(model, server, probeCtx)
	if limit > 0 {
		ctx = min(ctx, limit)
	}
	return max(floorCtx, ctx)
}

// kvBPE : octets par élément du cache KV de l'exécutant, q8_0 sous profil GPU, f16 sinon.
func kvBPE(hw runtime.Hardware) float64 {
	if hw.GPU {
		return 34.0 / 32
	}
	return 2
}

// checkpointsPerSlot : `ctx_checkpoints` du modèle, sinon de [server], sinon les 32 de
// llama.cpp (CAL-31) : ceux que llama-server gardera.
func checkpointsPerSlot(m config.Local, s config.Server) int {
	if n := cmp.Or(m.CtxCheckpoints, s.CtxCheckpoints); n != nil {
		return max(0, *n)
	}
	return 32
}

// finalDepth : profondeur de la finale, moitié du contexte, bornée à [256, 16384].
func finalDepth(ctx int) int { return max(256, min(16384, ctx/2)) }

// kvMB : cache KV au contexte ctx par slot, à bpe octets par élément, couches à fenêtre
// bornées à la fenêtre ; dimensions inconnues : forfait de 150 000 octets par token
// (CAL-27). Sert la faisabilité par proportion, sans catalogue.
func kvMB(s gguf.Summary, ctx, slots int, bpe float64) int {
	if s.KVPerToken == 0 && s.KVSWAPerToken == 0 {
		return int(150000 * float64(ctx) * float64(slots) / (1 << 20))
	}
	w := s.SWAWindow
	if w == 0 {
		w = ctx
	}
	return int(float64(s.KVPerToken*ctx+s.KVSWAPerToken*min(ctx, w)) * bpe * float64(slots) / (1 << 20))
}

// Skip : ce qui n'est pas mesuré, avec sa raison chiffrée.
type Skip struct {
	Key    string `json:"key"`
	Reason string `json:"raison"`
}

func skippedText(s []Skip) string {
	var b strings.Builder
	for _, x := range s {
		b.WriteString(" ; " + x.Key + " : " + x.Reason)
	}
	return b.String()
}

// planIn : ce que la faisabilité mémoire sait du modèle et de la machine.
type planIn struct {
	MoE              bool
	Layers           int
	SizeMB, KVMB     int     // KVMB : contexte côté device (KV et état récurrent vivant)
	HostExtraMB      int     // checkpoints d'état récurrent, gardés en RAM
	ExpertShare      float64 // part des experts dans les poids (catalogue), 0 = inconnue
	Lay              *layout // ventilation couche par couche ; nil = proportion du fichier
	GPU, UMA         bool
	DeviceMB, HostMB int // budgets (CAL-30)
	MmprojMB         int // chargé en RAM (--no-mmproj-offload)
	Current          *Placement
}

// planInput : faisabilité au contexte ctx par slot : KV à bpe octets par élément et état
// récurrent vivant côté device, `checkpoints` instantanés de cet état par slot côté hôte,
// projecteur en RAM (CAL-34). f nil : en-tête illisible, proportion seule.
func (o Options) planInput(f *gguf.File, m config.Local, ctx, slots int, bpe float64, checkpoints int, cur *Placement) planIn {
	var meta gguf.Meta
	var sum gguf.Summary
	nRec := 0
	if f != nil {
		meta, sum = f.Meta(), f.Summary()
		if w := f.Weights(); w != nil {
			nRec = len(w.RecurrentLayers)
		} else if iv := meta.FullAttentionInterval; iv > 0 {
			nRec = meta.Layers - meta.Layers/iv
		}
	}
	layers := cmp.Or(meta.Layers, m.NLayers)
	rec := float64(recurrentStateBytes(meta, nRec))
	gpu := o.HW.GPU && o.HW.TotalMB > 0
	host := math.MaxInt32 // RAM inconnue : côté hôte non vérifié
	if o.RAMTotalMB > 0 {
		host = max(0, o.RAMTotalMB-osRAMMB)
	}
	mmproj := 0
	if m.Mmproj != "" {
		mmproj = fileMB(weightsPath(m.Dir, m.Mmproj))
	}
	in := planIn{MoE: meta.ExpertCount > 0, Layers: layers, SizeMB: weightsMB(o),
		KVMB: kvMB(sum, ctx, slots, bpe) + int(rec*float64(slots)/(1<<20)), HostExtraMB: int(rec * float64(checkpoints*slots) / (1 << 20)),
		ExpertShare: sum.FExp, Lay: newLayout(f, ctx, slots, bpe, m.MTPDraft > 0), GPU: gpu, UMA: gpu && !o.HW.Discrete,
		DeviceMB: Budget(TopoGPU, o.HW.TotalMB, o.RAMTotalMB, o.Server.HeadroomMB, gpu && !o.HW.Discrete), HostMB: host, MmprojMB: mmproj, Current: cur}
	if in.Lay != nil {
		in.KVMB = in.Lay.ctxMB()
		in.Lay.lazy = runtime.LazyOn(m, o.LoadMode)
	}
	return in
}

type plan struct {
	Cands   []Placement `json:"candidats"`
	Skipped []Skip      `json:"non_explores"`
}

// fits : le placement contre les deux plafonds, device (poids offloadés + KV et état
// vivant de leurs couches) et hôte (poids CPU + contexte des couches CPU + checkpoints +
// projecteur) ; mémoire unifiée : la somme bornée par la RAM. Catalogue des tenseurs
// s'il existe (couche par couche), sinon proportion de la taille du fichier, marquée `~`.
func (in planIn) fits(p Placement) (bool, string) {
	if in.Lay != nil {
		d, h := in.Lay.split(p)
		return in.judge(p, int(d/(1<<20)), int(h/(1<<20))+in.HostExtraMB+in.MmprojMB, "catalogue : ")
	}
	size, kv, layers := float64(in.SizeMB), float64(in.KVMB), float64(max(1, in.Layers))
	frac := 1.0 // part des couches, donc du KV, sur le device
	switch p.Label {
	case "cpu":
		frac = 0
	case "gpu_partiel":
		frac = math.Min(1, float64(p.NGL)/layers)
	}
	devW, hostW := size*frac, size*(1-frac)
	switch {
	case p.Label == "experts_cpu" && in.ExpertShare > 0:
		devW, hostW = size*(1-in.ExpertShare), size*in.ExpertShare
	case p.Label == "experts_cpu": // denses inconnus : supposés tenir, l'hôte majore par le fichier
		devW, hostW = 0, size
	case p.Label == "experts_partiel":
		share := in.ExpertShare
		if share == 0 {
			share = 1
		}
		hostW = size * share * float64(p.NCPUMoE) / layers
		devW = size - hostW
	}
	return in.judge(p, int(devW+kv*frac), int(hostW+kv*(1-frac))+in.HostExtraMB+in.MmprojMB, "~")
}

// judge : device et hôte contre leurs plafonds, avec la trace chiffrée.
func (in planIn) judge(p Placement, dev, host int, mark string) (bool, string) {
	if p.Label == "cpu" {
		return host <= in.HostMB, fmt.Sprintf("%s%d Mo hôte (poids + KV) pour %d Mo de RAM", mark, host, in.HostMB)
	}
	ok := dev <= in.DeviceMB && host <= in.HostMB
	if in.UMA {
		ok = dev <= in.DeviceMB && dev+host <= in.HostMB
	}
	return ok, fmt.Sprintf("%s%d Mo device (poids + KV) pour %d Mo, %d Mo hôte pour %d Mo de RAM", mark, dev, in.DeviceMB, host, in.HostMB)
}

// planPlacements : candidats faisables au contexte utile, configuration actuelle en base
// si elle tient ; ce qui est écarté est tracé (CAL-34).
func planPlacements(in planIn) plan {
	var pl plan
	add := func(p Placement, prefix string) bool {
		ok, why := in.fits(p)
		if ok {
			p.Fit = prefix + why
			pl.Cands = append(pl.Cands, p)
		} else {
			pl.Skipped = append(pl.Skipped, Skip{p.Key(), "non exploré : ne tient pas, " + why})
		}
		return ok
	}
	if !in.GPU {
		add(Placement{Label: "cpu"}, "sans GPU exploitable : ")
		return pl.withCurrent(in)
	}
	l := in.Layers
	if in.MoE {
		add(Placement{Label: "experts_cpu", NGL: 999}, "")
		if add(Placement{Label: "gpu_total", NGL: 999}, "") {
			pl.Skipped = append(pl.Skipped, Skip{"experts_partiel", "non exploré : tout-GPU tient, un partiel ne rendrait que de la mémoire"})
		} else {
			for n := 1; n < l; n++ { // N minimal qui tient, puis N prudent
				if ok, _ := in.fits(Placement{Label: "experts_partiel", NGL: 999, NCPUMoE: n}); ok {
					add(Placement{Label: "experts_partiel", NGL: 999, NCPUMoE: n}, "estimé : ")
					if np := min(l-1, n+max(1, int(math.Ceil(float64(l)*0.15)))); np > n {
						add(Placement{Label: "experts_partiel", NGL: 999, NCPUMoE: np}, "estimé : ")
					}
					break
				}
			}
		}
	} else if !add(Placement{Label: "gpu_total", NGL: 999}, "") {
		for k := l; k > 0; k-- { // -ngl maximal qui tient, puis prudent
			if ok, _ := in.fits(Placement{Label: "gpu_partiel", NGL: k}); ok {
				add(Placement{Label: "gpu_partiel", NGL: k}, "estimé : ")
				if kp := k - max(1, int(math.Ceil(float64(l)*0.1))); kp > 0 {
					add(Placement{Label: "gpu_partiel", NGL: kp}, "estimé : ")
				}
				break
			}
		}
	}
	if len(pl.Cands) == 0 {
		add(Placement{Label: "cpu"}, "rien ne tient sur le device, CPU seul : ")
	}
	if slices.ContainsFunc(pl.Cands, func(p Placement) bool { return p.Label != "cpu" }) {
		pl.Skipped = append(pl.Skipped, Skip{"cpu", "non exploré : déprioritisé, GPU disponible ; CPU seul n'est pas démontré dominé, hors budget de mesure"})
	}
	return pl.withCurrent(in)
}

// withCurrent : la configuration actuelle devient le candidat 0 si elle tient ; sinon
// elle n'est pas comparée, et c'est dit.
func (pl plan) withCurrent(in planIn) plan {
	cur := in.Current
	if cur == nil {
		return pl
	}
	drop := func(k string) {
		pl.Skipped = slices.DeleteFunc(pl.Skipped, func(s Skip) bool { return s.Key == k || strings.HasPrefix(k, s.Key) })
	}
	for i, c := range pl.Cands {
		if c.Key() == cur.Key() {
			c.Current = true
			pl.Cands = append([]Placement{c}, append(pl.Cands[:i:i], pl.Cands[i+1:]...)...)
			drop(c.Key())
			return pl
		}
	}
	ok, why := in.fits(*cur)
	if !ok {
		drop(cur.Key())
		pl.Skipped = append(pl.Skipped, Skip{cur.Key(), "configuration actuelle non comparée : ne tient pas d'après l'estimation, " + why})
		return pl
	}
	c := *cur
	c.Current, c.Fit = true, "configuration actuelle, "+why
	pl.Cands = append([]Placement{c}, pl.Cands...)
	drop(c.Key())
	return pl
}

// Agg : mesure d'une configuration, moyennes et dispersion de la génération (étendue
// relative à la moyenne, en %) ; un débit sans son bruit ne se compare pas.
type Agg struct {
	TG      float64 `json:"tg_ts,omitempty"`
	PP      float64 `json:"pp_ts,omitempty"`
	MemMB   int     `json:"mem_mb,omitempty"`
	N       int     `json:"n,omitempty"`
	DispPct float64 `json:"tg_disp_pct,omitempty"`
	Samples []Point `json:"echantillons,omitempty"`
	Err     string  `json:"echec,omitempty"`
}

func aggregate(s []Point) Agg {
	var tg, pp []float64
	mem := 0
	for _, p := range s {
		if p.TG > 0 {
			tg = append(tg, p.TG)
		}
		if p.PP > 0 {
			pp = append(pp, p.PP)
		}
		mem = max(mem, p.MemMB)
	}
	if len(tg) == 0 {
		return Agg{Err: "débit illisible", Samples: s}
	}
	mean := func(v []float64) float64 {
		t := 0.0
		for _, x := range v {
			t += x
		}
		return t / float64(len(v))
	}
	m := mean(tg)
	a := Agg{TG: math.Round(m*100) / 100, MemMB: mem, N: len(tg), Samples: s,
		DispPct: math.Round((slices.Max(tg)-slices.Min(tg))/m*1000) / 10}
	if len(pp) > 0 {
		a.PP = math.Round(mean(pp)*100) / 100
	}
	return a
}

// uncertain : le meilleur et ceux dont l'écart avec lui tient dans la plus grande des
// deux dispersions ; vide = classement net.
func uncertain(mes map[string]Agg, order []string) []string {
	var valid []string
	for _, k := range order {
		if mes[k].TG > 0 {
			valid = append(valid, k)
		}
	}
	sort.SliceStable(valid, func(i, j int) bool { return mes[valid[i]].TG > mes[valid[j]].TG })
	var flous []string
	for _, k := range valid[min(1, len(valid)):] {
		b, a := mes[valid[0]], mes[k]
		if (b.TG/a.TG-1)*100 <= max(b.DispPct, a.DispPct) {
			flous = append(flous, k)
		}
	}
	if len(flous) == 0 {
		return nil
	}
	return append([]string{valid[0]}, flous...)
}

type measurer struct {
	measure  func(Placement, int, int) (Point, error)
	say      func(string)
	deadline time.Time
}

// rounds : `reps` tours alternés (A B A B, pas A A B B) à (ctx, depth), puis un tour de
// plus pour le seul tandem indécis, 4 répétitions au plus, dans le budget. Un candidat
// qui casse est écarté et nommé, jamais fatal.
func (c *measurer) rounds(cfgs []Placement, key func(Placement) string, ctx, depth, reps int) (map[string]Agg, []string) {
	by := map[string]Placement{}
	var order []string
	for _, p := range cfgs {
		by[key(p)] = p
		order = append(order, key(p))
	}
	out, samples, dead := map[string]Agg{}, map[string][]Point{}, map[string]bool{}
	tour := func(keys []string, n int) {
		for _, k := range keys {
			if dead[k] {
				continue
			}
			c.say(fmt.Sprintf("placement %s (%s) : mesure %d à ctx %d…", k, by[k].Describe(), n, ctx))
			pt, err := c.measure(by[k], ctx, depth)
			if err != nil {
				dead[k], out[k] = true, Agg{Err: err.Error()}
				continue
			}
			samples[k] = append(samples[k], pt)
		}
	}
	update := func(keys []string) {
		for _, k := range keys {
			if !dead[k] {
				out[k] = aggregate(samples[k])
			}
		}
	}
	n := 0
	for ; n < reps; n++ {
		tour(order, n+1)
	}
	update(order)
	for n < maxReps && time.Now().Before(c.deadline) {
		flous := slices.DeleteFunc(uncertain(out, order), func(k string) bool { return dead[k] })
		if len(flous) < 2 {
			break
		}
		n++
		tour(flous, n)
		update(flous)
	}
	return out, order
}

// Constraint : contraintes de prefill de `[placement]` (CAL-36) ; 0 = absente.
type Constraint struct {
	NewTokens  int     // prefill_new_tokens…
	MaxS       float64 // …en prefill_max_s au plus
	FloorRatio float64 // prefill_floor_ratio : plancher relatif au meilleur prefill
}

func num(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// eligible : clés mesurées qui respectent les contraintes de prefill, et ce qui est écarté.
func eligible(mes map[string]Agg, keys []string, c Constraint) (valid, notes []string) {
	for _, k := range keys {
		a, ok := mes[k]
		switch {
		case !ok:
		case a.TG > 0:
			valid = append(valid, k)
		default:
			notes = append(notes, k+" : "+cmp.Or(a.Err, "sans mesure"))
		}
	}
	without := func(bad map[string]bool) {
		valid = slices.DeleteFunc(valid, func(k string) bool { return bad[k] })
	}
	if c.NewTokens > 0 && c.MaxS > 0 && len(valid) > 0 {
		bad, why := map[string]bool{}, []string{}
		for _, k := range valid {
			s := math.Inf(1)
			if pp := mes[k].PP; pp > 0 {
				s = float64(c.NewTokens) / pp
			}
			if s > c.MaxS {
				bad[k] = true
				why = append(why, fmt.Sprintf("%s écarté : contrainte prefill (%d tokens en %.1f s > %g s)", k, c.NewTokens, s, c.MaxS))
			}
		}
		switch {
		case len(bad) > 0 && len(bad) < len(valid):
			notes = append(notes, why...)
			without(bad)
		case len(bad) > 0:
			notes = append(notes, fmt.Sprintf("aucun candidat ne satisfait la contrainte prefill (%d tokens en %g s) : décision à la génération seule", c.NewTokens, c.MaxS))
		}
	}
	if c.FloorRatio > 0 && len(valid) > 0 {
		best := 0.0
		for _, k := range valid {
			best = max(best, mes[k].PP)
		}
		bad := map[string]bool{}
		for _, k := range valid {
			if mes[k].PP < best*c.FloorRatio {
				bad[k] = true
			}
		}
		if len(bad) > 0 && len(bad) < len(valid) {
			for _, k := range valid {
				if bad[k] {
					notes = append(notes, fmt.Sprintf("%s écarté : prefill sous %.0f %% du meilleur (plancher relatif = choix de confort, peut sacrifier de la génération)", k, c.FloorRatio*100))
				}
			}
			without(bad)
		}
	}
	return valid, notes
}

// pick : la génération tranche ; la base (keys[0]) n'est quittée que si une alternative
// la bat de plus de 5 % hors de leur dispersion ; à génération équivalente, le prefill
// départage. Rend la clé retenue et le mécanisme en clair (CAL-36).
func pick(mes map[string]Agg, keys []string, c Constraint) (string, string) {
	valid, notes := eligible(mes, keys, c)
	suffix := ""
	if len(notes) > 0 {
		suffix = " ; " + strings.Join(notes, " ; ")
	}
	base := keys[0]
	if len(valid) == 0 {
		return base, fmt.Sprintf("aucune mesure exploitable, %s conservé%s", base, suffix)
	}
	if !slices.Contains(valid, base) {
		best := valid[0]
		for _, k := range valid[1:] {
			if a, b := mes[k], mes[best]; a.TG > b.TG || a.TG == b.TG && a.PP > b.PP {
				best = k
			}
		}
		return best, fmt.Sprintf("%s retenu (base %s non mesurée ou écartée)%s", best, base, suffix)
	}
	b := mes[base]
	gain := func(k string) float64 { return (mes[k].TG/b.TG - 1) * 100 }
	disp := func(k string) float64 { return max(b.DispPct, mes[k].DispPct) }
	var winners, undecided []string
	for _, k := range valid {
		switch {
		case k == base || mes[k].TG <= b.TG*(1+marginPct/100):
		case gain(k) <= disp(k): // un gain dans la dispersion mesurée n'est pas un gain
			undecided = append(undecided, k)
		default:
			winners = append(winners, k)
		}
	}
	if len(winners) == 0 {
		if len(valid) == 1 {
			return base, base + " : seul candidat mesuré" + suffix
		}
		// Équivalence jugée sur la seule marge : une forte dispersion n'élargit pas la
		// perte de génération acceptable.
		kpp := ""
		for _, k := range valid {
			if k != base && math.Abs(gain(k)) <= marginPct && (kpp == "" || mes[k].PP > mes[kpp].PP) {
				kpp = k
			}
		}
		if kpp != "" && b.PP > 0 && mes[kpp].PP > b.PP*(1+ppTiebreakPct/100) {
			a := mes[kpp]
			return kpp, fmt.Sprintf("%s adopté : génération équivalente à %s (%s contre %s, %+.0f %%), départagé au prefill : %s t/s contre %s (%+.0f %%, au-dessus de %g %%)%s",
				kpp, base, num(a.TG), num(b.TG), gain(kpp), num(a.PP), num(b.PP), (a.PP/b.PP-1)*100, ppTiebreakPct, suffix)
		}
		best := ""
		for _, k := range valid {
			if k != base && (best == "" || mes[k].TG > mes[best].TG) {
				best = k
			}
		}
		if slices.Contains(undecided, best) || math.Abs(gain(best)) <= disp(best) {
			return base, fmt.Sprintf("%s conservé, indécis : %s à %+.0f %% de tg (%s contre %s), écart dans la dispersion mesurée (%.0f %%)%s",
				base, best, gain(best), num(mes[best].TG), num(b.TG), disp(best), suffix)
		}
		return base, fmt.Sprintf("%s conservé : %s mesuré à %+.0f %% de tg (%s contre %s), sous la marge de %g %%%s",
			base, best, gain(best), num(mes[best].TG), num(b.TG), marginPct, suffix)
	}
	for _, k := range undecided {
		suffix += fmt.Sprintf(" ; %s : %+.0f %% mais dispersion mesurée %.0f %%, indécis", k, gain(k), disp(k))
	}
	bestTG := 0.0
	for _, k := range winners {
		bestTG = max(bestTG, mes[k].TG)
	}
	key := ""
	for _, k := range winners { // gagnantes à 5 % l'une de l'autre : le meilleur prefill
		if a := mes[k]; a.TG >= bestTG*(1-marginPct/100) && (key == "" || a.PP > mes[key].PP || a.PP == mes[key].PP && a.TG > mes[key].TG) {
			key = k
		}
	}
	var losers []string
	for _, k := range valid {
		if k != key && k != base {
			losers = append(losers, fmt.Sprintf("%s (%s t/s, prefill %s t/s)", k, num(mes[k].TG), num(mes[k].PP)))
		}
	}
	lt := ""
	if len(losers) > 0 { // un perdant peut avoir la même génération et perdre au prefill
		lt = " ; non retenus : " + strings.Join(losers, ", ")
	}
	return key, fmt.Sprintf("%s adopté : génération %s t/s contre %s (%s), %+.0f %%, au-dessus de la marge de %g %%%s%s",
		key, num(mes[key].TG), num(b.TG), base, gain(key), marginPct, lt, suffix)
}

// ThreadsResult : réglage des threads d'un finaliste avant la finale.
type ThreadsResult struct {
	Placement string         `json:"placement"`
	Threads   int            `json:"threads,omitempty"`
	Baseline  int            `json:"baseline,omitempty"`
	Measures  map[string]Agg `json:"mesures,omitempty"`
	Compared  bool           `json:"compare,omitempty"`
	Mechanism string         `json:"mecanisme,omitempty"`
	Skipped   string         `json:"non_explore,omitempty"`
}

// PlacementResult : la comparaison et sa décision, tracées (CAL-35, CAL-36).
type PlacementResult struct {
	Elected    *Placement               `json:"elu"` // nil : rien de mesurable, flags actuels
	Before     string                   `json:"avant"`
	Baseline   string                   `json:"baseline"`
	TG         float64                  `json:"tg_ts,omitempty"`
	PP         float64                  `json:"pp_ts,omitempty"`
	GainPct    *float64                 `json:"gain_pct,omitempty"`
	Measures   map[string]Agg           `json:"mesures"`
	Presel     map[string]Agg           `json:"preselection"`
	Finalists  []string                 `json:"finalistes"`
	Threads    map[string]ThreadsResult `json:"threads_finalistes,omitempty"`
	CtxFinal   int                      `json:"ctx_final"`
	DepthFinal int                      `json:"depth_final"`
	Couples    [][2]int                 `json:"couples"`
	Skipped    []Skip                   `json:"non_explores"`
	Compared   bool                     `json:"compare"`
	Mechanism  string                   `json:"mecanisme"`
	// Bench : mesuré par llama-bench (mode rapide), contexte vide : sa génération n'est pas
	// une référence pour le réglage final, mesuré par llama-server en profondeur.
	Bench bool `json:"llama_bench,omitempty"`
	// Usage : finalistes jugés en usage réel (usage.go), la base d'abord ; real : l'élu.
	Usage []*realRun `json:"usage_reel,omitempty"`
	real  *realRun
}

type compareIn struct {
	Cands      []Placement // la base en premier
	Skipped    []Skip
	Useful     int      // contexte utile
	Couples    [][2]int // couple actuel d'abord
	Threads    []int    // actuel d'abord ; vide = threads non réglés
	Constraint Constraint
	Budget     time.Duration
	Measure    func(Placement, int, int) (Point, error)
	Say        func(string)
}

func withCouple(p Placement, c [2]int) Placement {
	p.UBatch, p.Batch = c[0], c[1]
	return p
}

func nValid(mes map[string]Agg) int {
	n := 0
	for _, a := range mes {
		if a.TG > 0 {
			n++
		}
	}
	return n
}

// compare mesure les candidats par le vrai serveur : présélection à 8192 tokens
// (profondeur 4096, 2 tours alternés, couple actuel), puis finale des meilleurs au
// contexte utile, croisée avec les couples de batchs, threads réglés sur chaque
// finaliste qui calcule sur CPU ; au-delà du budget, décision sur l'acquis (CAL-35).
func compare(in compareIn) PlacementResult {
	say := in.Say
	if say == nil {
		say = func(string) {}
	}
	c := &measurer{measure: in.Measure, say: say, deadline: time.Now().Add(in.Budget)}
	ctxF, depthF := probeCtx, probeDepth
	if in.Useful > probeCtx {
		ctxF, depthF = in.Useful, finalDepth(in.Useful)
	}
	cur := in.Couples[0]
	r := PlacementResult{Baseline: withCouple(in.Cands[0], cur).Key(), CtxFinal: ctxF, DepthFinal: depthF, Couples: in.Couples,
		Skipped: in.Skipped, Threads: map[string]ThreadsResult{}}
	skipped := skippedText(in.Skipped)
	configs := func(ps []Placement) []Placement { // couple par couple, base en premier
		var out []Placement
		for i, cp := range in.Couples {
			for _, p := range ps {
				q := withCouple(p, cp)
				q.Current = p.Current && i == 0
				out = append(out, q)
			}
		}
		return out
	}
	keys := func(ps []Placement) []string {
		var out []string
		for _, p := range ps {
			out = append(out, p.Key())
		}
		return out
	}
	decide := func(mes map[string]Agg, cfgs []Placement, prefix, notes string) PlacementResult {
		ks := keys(cfgs)
		k, why := pick(mes, ks, in.Constraint)
		e := cfgs[slices.Index(ks, k)]
		r.Elected, r.TG, r.PP, r.Measures = &e, mes[k].TG, mes[k].PP, mes
		if b := mes[ks[0]]; k != ks[0] && b.TG > 0 {
			g := math.Round((mes[k].TG/b.TG-1)*1000) / 10
			r.GainPct = &g
		}
		r.Compared = nValid(mes) >= 2
		r.Mechanism = prefix + why + notes + skipped
		return r
	}
	if len(in.Cands) == 1 { // rien à comparer entre placements, mais les batchs se mesurent
		cfgs := configs(in.Cands)
		mes, _ := c.rounds(cfgs, Placement.Key, ctxF, depthF, placementReps)
		r.Presel, r.Finalists = mes, keys(cfgs)
		if nValid(mes) == 0 {
			r.Measures = mes
			r.Mechanism = fmt.Sprintf("%s : seul candidat faisable, validation en ÉCHEC (%s)%s", in.Cands[0].place(), mes[cfgs[0].Key()].Err, skipped)
			return r
		}
		return decide(mes, cfgs, in.Cands[0].place()+" : seul placement faisable, seuls les batchs comparés : ", "")
	}
	presel := make([]Placement, len(in.Cands))
	for i, p := range in.Cands {
		presel[i] = withCouple(p, cur)
	}
	phase1, _ := c.rounds(presel, Placement.Key, probeCtx, probeDepth, placementReps)
	r.Presel = phase1
	var failed []string
	for _, p := range presel {
		if a := phase1[p.Key()]; a.TG <= 0 {
			failed = append(failed, p.Key()+" : "+a.Err)
		}
	}
	if nValid(phase1) == 0 {
		r.Measures = phase1
		r.Mechanism = "toutes les mesures en échec : " + strings.Join(failed, " ; ") + skipped
		return r
	}
	notes := ""
	if len(failed) > 0 {
		notes = " ; écartés en présélection : " + strings.Join(failed, " ; ")
	}
	// Finalistes : la base, les candidats à 15 % du meilleur, 3 au plus, 2 au moins.
	bestTG := 0.0
	var others []Placement
	for _, p := range presel {
		bestTG = max(bestTG, phase1[p.Key()].TG)
		if p.Key() != presel[0].Key() && phase1[p.Key()].TG > 0 {
			others = append(others, p)
		}
	}
	sort.SliceStable(others, func(i, j int) bool { return phase1[others[i].Key()].TG > phase1[others[j].Key()].TG })
	var finalists []Placement
	if phase1[presel[0].Key()].TG > 0 {
		finalists = append(finalists, presel[0])
	}
	for _, p := range others {
		if len(finalists) < maxFinalists && phase1[p.Key()].TG >= bestTG*(1-finalistPct/100) {
			finalists = append(finalists, p)
		}
	}
	for _, p := range others { // le meilleur alternatif repêché
		if len(finalists) < 2 && !slices.Contains(finalists, p) {
			finalists = append(finalists, p)
		}
	}
	r.Finalists = keys(finalists)
	// Threads de chaque finaliste qui calcule sur CPU, réglés avant la finale (couple
	// actuel, contexte et profondeur de la finale, même règle de décision).
	var thNotes []string
	for i, p := range finalists {
		if len(in.Threads) == 0 {
			break
		}
		pk := p.place()
		switch {
		case p.Label == "gpu_total":
			r.Threads[pk] = ThreadsResult{Placement: pk, Skipped: "non exploré : " + pk + " sans calcul CPU attendu"}
		case !time.Now().Before(c.deadline):
			r.Threads[pk] = ThreadsResult{Placement: pk, Skipped: "non exploré : budget temps épuisé avant " + pk}
		default:
			say(fmt.Sprintf("threads de %s avant la finale (à ctx %d)…", pk, ctxF))
			var opts []Placement
			for j, t := range in.Threads {
				q := p
				q.Threads, q.Current = t, p.Current && j == 0
				opts = append(opts, q)
			}
			mes, order := c.rounds(opts, func(q Placement) string { return "t" + strconv.Itoa(q.Threads) }, ctxF, depthF, placementReps)
			if nValid(mes) == 0 {
				r.Threads[pk] = ThreadsResult{Placement: pk, Measures: mes, Skipped: "sonde de threads illisible sur " + pk + " : threads actuels conservés"}
				break
			}
			k, why := pick(mes, order, in.Constraint)
			t, _ := strconv.Atoi(k[1:])
			r.Threads[pk] = ThreadsResult{Placement: pk, Threads: t, Baseline: in.Threads[0], Measures: mes, Compared: nValid(mes) >= 2, Mechanism: why}
			finalists[i].Threads = t
		}
		if th := r.Threads[pk]; th.Threads != 0 {
			thNotes = append(thNotes, fmt.Sprintf("%s -> t%d", pk, th.Threads))
		} else {
			thNotes = append(thNotes, pk+" : "+th.Skipped)
		}
	}
	if len(thNotes) > 0 {
		notes += " ; threads réglés avant la finale : " + strings.Join(thNotes, ", ")
	}
	// La finale garde son propre budget : ses tours de base sont toujours mesurés au
	// contexte utile, même budget épuisé (seuls l'affinage et les threads s'y arrêtent) ;
	// rien n'est élu sur une présélection prise à un autre contexte.
	if !time.Now().Before(c.deadline) {
		notes += fmt.Sprintf(" ; budget temps (%g s) épuisé : finale sans affinage", in.Budget.Seconds())
	}
	cfgs := configs(finalists)
	mes, _ := c.rounds(cfgs, Placement.Key, ctxF, depthF, placementReps)
	if nValid(mes) == 0 {
		r.Measures = mes
		r.Mechanism = fmt.Sprintf("aucun finaliste mesuré au contexte utile %d : rien d'élu sur la présélection à %d%s%s", ctxF, probeCtx, notes, skipped)
		return r
	}
	return decide(mes, cfgs, "", notes)
}

// comparePlacements : candidats au contexte utile (CAL-34), puis comparaison et décision
// (CAL-35, CAL-36) avec les flags exacts de l'exécutant ; erreur : aucun candidat ne
// tient alors que l'estimation est complète (arrêt explicite).
func comparePlacements(o Options, m config.Local, incertain bool, payload map[string]any, say func(string)) (PlacementResult, error) {
	f, _ := gguf.Open(weightsPath(m.Dir, m.Filename))
	var meta gguf.Meta
	if f != nil {
		meta = f.Meta()
	}
	layers := cmp.Or(meta.Layers, m.NLayers)
	slots := max(1, o.Server.NParallel)
	if m.CacheIsolation {
		slots = max(slots, 2)
	}
	useful := usefulContext(m.Context, o.Server.Context, meta.ContextLength)
	cur, threads := executant(o, m, layers)
	in := o.planInput(f, m, useful, slots, kvBPE(o.HW), checkpointsPerSlot(m, o.Server), &cur)
	pl := planPlacements(in)
	payload["contexte_utile"], payload["kv_estime_mb"], payload["placement_avant"], payload["plan"] = useful, in.KVMB, cur.Key(), pl
	if len(pl.Cands) == 0 {
		why := fmt.Sprintf("le contexte utile %d (%d slot(s)) ne tient avec aucun placement (KV et état vivant estimés %d Mo, checkpoints %d Mo)%s",
			useful, slots, in.KVMB, in.HostExtraMB, skippedText(pl.Skipped))
		if !incertain {
			var levers []string
			if useful > floorCtx {
				levers = append(levers, "un context plus bas")
			}
			if in.HostExtraMB > 0 {
				levers = append(levers, "un ctx_checkpoints plus bas")
			}
			if slots > 1 {
				levers = append(levers, "moins de slots")
			}
			if len(levers) > 0 {
				why += " ; leviers : " + strings.Join(levers, ", ")
			}
			return PlacementResult{Before: cur.Key(), Skipped: pl.Skipped, Mechanism: why}, errors.New("[échec] " + why)
		}
		say("placement : " + why + " ; estimation incertaine, la configuration actuelle est mesurée quand même")
		cur.Fit = "estimation incertaine : le serveur tranche"
		pl.Cands = []Placement{cur}
	}
	var th []int
	if o.HW.Threads > 0 {
		th = threadOptions(threads, o.HW.Threads, physicalCores())
	}
	ci := compareIn{Cands: pl.Cands, Skipped: pl.Skipped, Useful: useful,
		Couples: batchCouples(cmp.Or(m.UBatch, o.Server.UBatch), cmp.Or(m.Batch, o.Server.Batch)), Threads: th,
		Constraint: Constraint{o.Server.PrefillNewTokens, o.Server.PrefillMaxS, o.Server.PrefillFloorRatio}, Budget: o.TimeBudget, Say: say,
		Measure: func(p Placement, ctx, depth int) (Point, error) { return o.sonde(p.model(m)).Run(ctx, depth) }}
	// Mode rapide : llama-bench, un chargement par placement ; sans mesure exploitable (ou
	// sans llama-bench), la sonde llama-server compare comme le mode complet.
	var r PlacementResult
	benched, note := false, ""
	if o.Quick && o.LlamaBench != "" {
		bi := ci
		if len(bi.Threads) == 0 {
			bi.Threads = []int{max(1, threads)}
		}
		if r, benched = o.benchCompare(bi, m, layers); !benched {
			note = "llama-bench sans mesure exploitable, placements comparés par llama-server : "
			say("[attention] " + note)
		}
	}
	if !benched {
		r = compare(ci)
		r.Mechanism = note + r.Mechanism
		// Comparés sans la tête MTP alors que la configuration actuelle tourne avec : un
		// changement de placement doit aussi la battre telle qu'elle est.
		if base := pl.Cands[0]; o.Model.MTPDraft > 0 && m.MTPDraft == 0 && r.Elected != nil && r.Elected.place() != base.place() {
			base = withCouple(base, ci.Couples[0])
			base.Threads = threads
			if why, ok := o.playoff(&r, m, []Placement{base, *r.Elected}, useful, say); ok {
				r.Mechanism += " ; " + why
			}
		}
	}
	r.Before = cur.Key()
	if r.Elected == nil && incertain {
		payload["repli_calibration"] = map[string]any{"raison": "métadonnées incomplètes : rien n'est conclu"}
	}
	if r.Elected == nil && !incertain {
		// Repli sur les flags actuels : jugé au plus grand barreau de pente, chargement nu
		// (sans checkpoint), projecteur en RAM ; condamné, rien n'est lancé (CAL-37).
		ctx := slices.Max(SlopeCtx)
		ok, why := o.planInput(f, m, ctx, slots, kvBPE(o.HW), 0, nil).fits(cur)
		payload["repli_calibration"] = map[string]any{"tient": ok, "ctx": ctx, "slots": slots, "raison": why}
		if !ok {
			s := ""
			if slots > 1 {
				s = "s"
			}
			return r, fmt.Errorf("[échec] aucun placement validé (%s) et le repli sur la configuration actuelle ne tient pas aux chargements de pente de la calibration (%d x %d slot%s) d'après l'estimation : %s",
				r.Mechanism, ctx, slots, s, why)
		}
	}
	return r, nil
}
