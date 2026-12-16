// Package calib calibre un modèle local sur la machine : topologie, budget mémoire
// déterministe, pente mémoire mesurée, échelle de vitesse, sonde d'isolation du cache,
// checkpoints effectifs, archive et verdict (CAL-28 à CAL-46, /rebench CAL-49, CAL-50).
// On n'écrit que du vérifié : chaque décision porte le mécanisme qui l'a tranchée.
package calib

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Topologies mesurées (CAL-29).
const (
	TopoMoE = "moe_hybride" // experts en RAM, attention et KV en VRAM
	TopoGPU = "gpu_dense"   // tout le modèle et le KV en VRAM
	TopoRAM = "ram"         // pas de GPU exploitable
)

const (
	osRAMMB   = 3072 // marge fixe de l'OS
	tgFloor   = 0.7  // sous 70 % de la référence : débordement ou dégradation
	depthFill = 0.85
	floorCtx  = 4096
	stepCtx   = 2048
)

// SlopeCtx : contextes des barreaux de pente, chargés à vide dans cet ordre (CAL-39).
var SlopeCtx = []int{8192, 16384}

// Topology découle du matériel et du modèle, jamais d'une hypothèse (CAL-29).
func Topology(expertCount int, gpu bool, vramTotalMB int) string {
	switch {
	case !gpu || vramTotalMB <= 0:
		return TopoRAM
	case expertCount > 0:
		return TopoMoE
	}
	return TopoGPU
}

// Budget part des totaux moins des marges fixes, jamais de la mémoire disponible du
// moment ; mémoire unifiée comptée une fois (CAL-30).
func Budget(topo string, vramTotalMB, ramTotalMB, headroomMB int, unified bool) int {
	switch {
	case topo == TopoRAM:
		return max(0, ramTotalMB-osRAMMB)
	case unified:
		return max(0, min(vramTotalMB, ramTotalMB-osRAMMB)-headroomMB)
	}
	return max(0, vramTotalMB-headroomMB)
}

// Slope : moindres carrés sur (contexte, Mio) ; pente en octets par token, base en Mio.
func Slope(points [][2]int) (bytesPerToken, baseMB float64, err error) {
	if len(points) < 2 {
		return 0, 0, errors.New("il faut au moins 2 barreaux (ctx, mem_mb)")
	}
	var n, sx, sy, sxx, sxy float64
	for _, p := range points {
		x, y := float64(p[0]), float64(p[1])
		n, sx, sy, sxx, sxy = n+1, sx+x, sy+y, sxx+x*x, sxy+x*y
	}
	d := n*sxx - sx*sx
	if d == 0 {
		return 0, 0, errors.New("barreaux au même contexte : pente incalculable")
	}
	mbPerTok := (n*sxy - sx*sy) / d
	return mbPerTok * (1 << 20), (sy - mbPerTok*sx) / n, nil
}

// Capacity : plus grand contexte dont la mémoire prédite tient dans le budget, arrondi
// au multiple de 2048 inférieur, plancher 4096, borné par la limite du modèle.
func Capacity(slopeBytes, baseMB float64, budgetMB, limit int) int {
	if slopeBytes <= 0 {
		return min(limit, floorCtx)
	}
	tokens := (float64(budgetMB) - baseMB) * (1 << 20) / slopeBytes
	return min(limit, max(floorCtx, int(math.Floor(tokens/stepCtx))*stepCtx))
}

// Point est une mesure d'un serveur neuf.
type Point struct {
	Ctx        int          `json:"ctx"`
	MemMB      int          `json:"mem_mb"`
	TG         float64      `json:"tg_ts,omitempty"`
	PP         float64      `json:"pp_ts,omitempty"`
	PromptN    int          `json:"prompt_n,omitempty"`
	PredictedN int          `json:"predicted_n,omitempty"`
	Check      *Checkpoints `json:"checkpoints,omitempty"`
}

// Prober lance un serveur au contexte ctx ; depth > 0 mesure aussi les débits.
type Prober interface {
	Run(ctx, depth int) (Point, error)
}

// Result est la calibration du contexte, avec sa trace.
type Result struct {
	Context    int     `json:"context"`
	Valid      bool    `json:"valide"`
	Mode       string  `json:"mode"`
	Mechanism  string  `json:"mecanisme"`
	SlopeKBTok float64 `json:"slope_kb_tok"`
	// HeaderSlopeKBTok : pente du KV de l'en-tête, prise quand la mesurée est nulle ou
	// négative (sous la résolution de la mesure) ; 0 = pente mesurée retenue.
	HeaderSlopeKBTok float64  `json:"pente_entete_kb_tok,omitempty"`
	BaseMB           int      `json:"base_mb"`
	BudgetMB         int      `json:"budget_mb"`
	CapacityCtx      int      `json:"capacity_ctx"`
	Rungs            []Point  `json:"rungs"`
	Speeds           []Point  `json:"vitesses"`
	ValidUpTo        int      `json:"valide_jusqua"`
	DurationS        int      `json:"duree_s"`
	Log              []string `json:"-"`
}

// Calibrate : pente mesurée, capacité, échelle de vitesse, décision tracée (CAL-39,
// CAL-40). Un barreau de pente qui échoue arrête la calibration ; un barreau de
// vitesse qui casse n'est qu'un motif d'arrêt. headerBytesPerTok : KV de l'en-tête par
// token de contexte (tous slots), repli d'une pente mesurée nulle ou négative ; 0 = inconnu.
func Calibrate(p Prober, contextLength int, topo string, budgetMB int, headerBytesPerTok float64, timeBudget time.Duration, say func(string)) (Result, error) {
	if say == nil {
		say = func(string) {}
	}
	t0 := time.Now()
	r, note, err := slopeCapacity(p, contextLength, topo, budgetMB, headerBytesPerTok, say)
	if err != nil {
		return r, err
	}
	var ladder []int
	for _, c := range []int{16384, 32768, 65536, 131072, 262144} {
		if c <= r.CapacityCtx {
			ladder = append(ladder, c)
		}
	}
	if len(ladder) == 0 && r.CapacityCtx >= floorCtx {
		ladder = []int{r.CapacityCtx}
	}
	r.Mechanism = "capacité (pente mesurée)"
	var ref float64
	broke := false
	for _, c := range ladder {
		if time.Since(t0) >= timeBudget {
			r.Mechanism = fmt.Sprintf("budget temps (%ds) — vitesse validée jusqu'à %d", int(timeBudget.Seconds()), r.ValidUpTo)
			broke = true
			break
		}
		depth := int(float64(c) * depthFill)
		say(fmt.Sprintf("vitesse : ctx=%d, profondeur ~%d tokens…", c, depth))
		pt, err := p.Run(c, depth)
		if err != nil {
			r.Mechanism = fmt.Sprintf("échec du barreau ctx=%d (%v) — dernier barreau sain conservé", c, err)
			broke = true
			break
		}
		r.Speeds = append(r.Speeds, pt)
		if pt.TG == 0 {
			r.Mechanism = fmt.Sprintf("débit illisible à ctx=%d — dernier barreau sain conservé", c)
			broke = true
			break
		}
		if ref == 0 {
			ref = pt.TG
		}
		if pt.TG < ref*tgFloor {
			r.Mechanism = fmt.Sprintf("vitesse : décode %g t/s < 70 %% de la référence %g t/s à ctx=%d (spill/dégradation) — barreau précédent conservé", pt.TG, ref, c)
			broke = true
			break
		}
		r.ValidUpTo = c
	}
	if !broke {
		switch {
		case r.ValidUpTo == r.CapacityCtx:
			r.Mechanism = "capacité (pente mesurée), vitesse validée à chaque barreau"
		case r.ValidUpTo > 0:
			r.Mechanism = fmt.Sprintf("limite du modèle ou capacité atteinte — vitesse validée jusqu'à %d", r.ValidUpTo)
		}
	}
	r.Mechanism += note
	r.Valid = r.ValidUpTo > 0
	r.Context = max(floorCtx, r.ValidUpTo)
	if !r.Valid {
		r.Context = max(floorCtx, min(r.CapacityCtx, floorCtx))
		r.Mechanism += fmt.Sprintf(" — contexte %d = repli NON validé (aucun barreau de vitesse validé)", r.Context)
	}
	r.DurationS = int(time.Since(t0).Seconds())
	return r, nil
}

// slopeCapacity : barreaux de pente chargés à vide (CAL-39), moindres carrés, capacité
// dans le budget. Rend la note du mécanisme quand la pente vient de l'en-tête.
func slopeCapacity(p Prober, contextLength int, topo string, budgetMB int, headerBytesPerTok float64, say func(string)) (Result, string, error) {
	limit := contextLength
	if limit <= 0 {
		limit = 32768
	}
	r := Result{Mode: topo, BudgetMB: budgetMB}
	var pts [][2]int
	for _, c := range SlopeCtx {
		say(fmt.Sprintf("pente : chargement à ctx=%d…", c))
		pt, err := p.Run(c, 0)
		if err != nil {
			return r, "", err
		}
		pts = append(pts, [2]int{pt.Ctx, pt.MemMB})
		r.Rungs = append(r.Rungs, pt)
	}
	slope, base, err := Slope(pts)
	if err != nil {
		return r, "", err
	}
	r.SlopeKBTok = math.Round(slope/1024*10) / 10
	// Pente nulle ou négative : le contexte coûte moins que le bruit de la mesure (KV
	// minuscule, mémoire unifiée), pas « rien ne tient » ; le KV de l'en-tête la remplace,
	// base recalée sur les barreaux. Sans en-tête : plancher (Capacity).
	note := ""
	if slope <= 0 && headerBytesPerTok > 0 {
		var sx, sy float64
		for _, p := range pts {
			sx, sy = sx+float64(p[0]), sy+float64(p[1])
		}
		n := float64(len(pts))
		slope, base = headerBytesPerTok, (sy-headerBytesPerTok/(1<<20)*sx)/n
		r.HeaderSlopeKBTok = math.Round(headerBytesPerTok/1024*10) / 10
		note = fmt.Sprintf(" ; pente mesurée %.1f Ko/token, sous la résolution de la mesure : capacité calculée avec le KV de l'en-tête (%.1f Ko/token)", r.SlopeKBTok, r.HeaderSlopeKBTok)
	}
	r.BaseMB = int(math.Round(base))
	r.CapacityCtx = Capacity(slope, base, budgetMB, limit)
	return r, note, nil
}

// Checkpoints : checkpoints d'état récurrent reconstitués depuis le journal du serveur,
// slot par slot (CAL-43). Effective nil = non mesuré.
type Checkpoints struct {
	Effective  *int           `json:"effectifs,omitempty"`
	Peak       int            `json:"pic,omitempty"`
	PerSlot    map[string]int `json:"par_slot,omitempty"`
	MaxPerSlot int            `json:"max_par_slot,omitempty"`
	Cap        int            `json:"plafond,omitempty"`
	Created    int            `json:"crees,omitempty"`
	Erased     int            `json:"supprimes,omitempty"`
	Resets     int            `json:"reinitialisations,omitempty"`
	SizeMB     float64        `json:"taille_mb,omitempty"`
	MinSpacing int            `json:"min_spacing,omitempty"`
	Uncertain  string         `json:"incertain,omitempty"`
	Source     string         `json:"source"`
}

var (
	cpCreated  = regexp.MustCompile(`id\s+(\d+)\s*\|.*?created context checkpoint (\d+) of (\d+) \(.*?size = ([\d.]+) MiB\)`)
	cpEnabled  = regexp.MustCompile(`context checkpoints enabled, max = (\d+), min spacing = (\d+)`)
	cpSlot     = regexp.MustCompile(`id\s+(\d+)\s*\|`)
	cpMinusOne = regexp.MustCompile(`erased invalidated context checkpoint|erasing (?:old )?context checkpoint|superseding context checkpoint`)
	cpZero     = regexp.MustCompile(`clearing prompt with|clearing cache for lora change`)
	cpRestored = regexp.MustCompile(`restored (\d+) context checkpoint\(s\) from`)
	cpCache    = regexp.MustCompile(`found better prompt with`)
)

// ParseCheckpoints suit créations, suppressions et remises à zéro par slot ; le plafond
// configuré n'est jamais présenté comme le nombre créé.
func ParseCheckpoints(log string) Checkpoints {
	var c Checkpoints
	slots := map[string]int{}
	seen := false
	atoi := func(s string) int { n, _ := strconv.Atoi(s); return n }
	for _, line := range strings.Split(log, "\n") {
		if cpCache.MatchString(line) {
			c.Uncertain = "prompt rechargé depuis le cache de prompts RAM : compte du slot inconnu jusqu'à la prochaine création"
			continue
		}
		ms := cpSlot.FindStringSubmatch(line)
		if ms == nil {
			continue
		}
		slot := strconv.Itoa(atoi(ms[1]))
		if m := cpCreated.FindStringSubmatch(line); m != nil {
			slots[slot] = atoi(m[2])
			c.Cap = atoi(m[3])
			size, _ := strconv.ParseFloat(m[4], 64)
			c.SizeMB = math.Round(size*10) / 10
			c.Created++
		} else if cpMinusOne.MatchString(line) {
			slots[slot] = max(0, slots[slot]-1)
			c.Erased++
		} else if cpZero.MatchString(line) {
			if _, ok := slots[slot]; !ok && !seen {
				continue // remise à zéro d'un slot jamais vu : neutre
			}
			slots[slot] = 0
			c.Resets++
		} else if m := cpRestored.FindStringSubmatch(line); m != nil {
			slots[slot] = atoi(m[1])
		} else {
			continue
		}
		seen = true
		sum := 0
		for _, v := range slots {
			sum += v
		}
		c.Peak = max(c.Peak, sum)
	}
	en := cpEnabled.FindStringSubmatch(log)
	if en != nil {
		c.MinSpacing = atoi(en[2])
		if c.Cap == 0 {
			c.Cap = atoi(en[1])
		}
	}
	switch {
	case seen && len(slots) > 0:
		sum := 0
		for _, v := range slots {
			sum += v
			c.MaxPerSlot = max(c.MaxPerSlot, v)
		}
		c.Effective, c.PerSlot = &sum, slots
		c.Source = "journal serveur (créations, suppressions et remises à zéro suivies par slot)"
	case en != nil:
		zero := 0
		c.Effective = &zero
		c.Source = "journal serveur : checkpoints activés, aucun créé pendant la mesure"
	case strings.TrimSpace(log) == "":
		c.Source = "non mesuré : journal serveur vide"
	default:
		c.Source = "non mesuré : aucune ligne de checkpoint dans le journal serveur (modèle sans état récurrent, ou journal muet)"
	}
	return c
}

// IsolationNeeded : le cache n'a pas survécu à la pollution du slot (retour >= 50 % du
// premier passage) ; mémoire récurrente : toujours ; mesure illisible : non (CAL-33).
func IsolationNeeded(first, back int, recurrent bool) bool {
	if recurrent {
		return true
	}
	return first > 0 && float64(back) >= 0.5*float64(first)
}

// IsolationText : libellé honnête du verdict.
func IsolationText(needed *bool, first, back int) string {
	if needed == nil {
		return "illisible (réglage inchangé)."
	}
	retour := fmt.Sprintf("retour %d/%d tokens retraités", back, first)
	switch {
	case !*needed:
		return "cache survit à la pollution (" + retour + ") -> 1 slot suffit."
	case first > 0 && float64(back) < 0.5*float64(first):
		return "cache survit ici à la pollution (" + retour + ") mais la mémoire est récurrente : 2 slots imposés (le repli du cache RAM casse dès que le préfixe bouge)."
	}
	return "cache PERDU après pollution du slot (" + retour + ") -> 2 slots pour ce modèle."
}

// CacheReused : retour sous 50 % du premier passage ; nil si illisible (CAL-42).
func CacheReused(first, back int) *bool {
	if first <= 0 {
		return nil
	}
	v := float64(back) < 0.5*float64(first)
	return &v
}

func duration(s float64) string {
	if s >= 90 {
		return fmt.Sprintf("%d min", int(math.Round(s/60)))
	}
	return fmt.Sprintf("%d s", int(s))
}

// UsageVerdict traduit les vitesses mesurées en verdict franc quand ce sera lent :
// génération sous 8 t/s, ou prefill de 4000 tokens au-delà de 120 s (CAL-46).
func UsageVerdict(tg, pp float64) []string {
	if tg <= 0 || pp <= 0 {
		return nil
	}
	warm := 4000 / pp
	slowRead, slowWarm := tg < 8, warm > 120
	if !slowRead && !slowWarm {
		return nil
	}
	lines := []string{"  [attention] Verdict d'usage (mesuré, pas supposé) : ce sera lent."}
	if slowWarm {
		lines = append(lines, fmt.Sprintf("    · prefill %.1f t/s → un prompt de 4 000 tokens met ~%s avant le premier mot d'une session ;", pp, duration(warm)))
	}
	if slowRead {
		lines = append(lines, fmt.Sprintf("    · génération %.1f t/s → sous la vitesse de lecture confortable (~8 t/s).", tg))
	}
	return append(lines,
		"    Précos : un quant plus léger (ex. Q4_K_M) ou un modèle plus petit ira nettement plus vite sur ce poste ;",
		"    garde ce modèle pour les échanges courts / le hors-ligne, et un modèle distant pour les gros chantiers.")
}

// schema : clés communes de l'archive d'un bench (CAL-45).
var schema = []string{"source", "etape", "gguf", "server_bin", "build", "materiel", "flags", "profil", "contexte_utile",
	"kv_estime_mb", "llama_bench", "isolation", "plan", "placement", "placement_avant", "mtp", "calibration", "ubatch",
	"final", "cache", "ecrit", "verdict_texte", "verdict", "echec"}

var safeID = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// posix remplace les `\` des chaînes par `/` (chemins en séparateurs POSIX).
func posix(v any) any {
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(x, `\`, "/")
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = posix(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = posix(e)
		}
		return out
	}
	return v
}

// marshal : JSON indenté de 2, UTF-8 non échappé, clés communes dans l'ordre.
func marshal(data map[string]any, order []string) ([]byte, error) {
	var keys []string
	seen := map[string]bool{}
	for _, k := range order {
		if _, ok := data[k]; ok {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	var rest []string
	for k := range data {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	keys = append(keys, rest...)
	var b strings.Builder
	b.WriteString("{\n")
	for i, k := range keys {
		kb, _ := json.Marshal(k)
		vb, err := json.MarshalIndent(data[k], "  ", "  ")
		if err != nil {
			return nil, err
		}
		b.WriteString("  " + string(kb) + ": " + unescape(string(vb)))
		if i < len(keys)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("}\n")
	return []byte(b.String()), nil
}

// unescape rend lisibles les < > & que json.Marshal échappe.
func unescape(s string) string {
	return strings.NewReplacer(`<`, "<", `>`, ">", `&`, "&").Replace(s)
}

// Archive écrit le compte rendu d'un bench dans <root>/<id>/<AAAAMMJJ-HHMMSS>.json, sans
// jamais écraser (suffixe -2, -3 à la même seconde) ; toutes les clés communes sont
// présentes, nulles si absentes (CAL-45).
func Archive(root, modelID string, payload map[string]any, now time.Time) (string, error) {
	id := safeID.ReplaceAllString(modelID, "-")
	if id == "" {
		id = "modele"
	}
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	data := map[string]any{"version": 1, "date": now.Format("2006-01-02T15:04:05"), "model_id": modelID}
	for _, k := range schema {
		data[k] = nil
	}
	for k, v := range payload {
		data[k] = posix(v)
	}
	b, err := marshal(data, append([]string{"version", "date", "model_id"}, schema...))
	if err != nil {
		return "", err
	}
	stamp := now.Format("20060102-150405")
	for n := 1; ; n++ {
		path := filepath.Join(dir, stamp+".json")
		if n > 1 {
			path = filepath.Join(dir, fmt.Sprintf("%s-%d.json", stamp, n))
		}
		fh, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = fh.Write(b)
		if cerr := fh.Close(); err == nil {
			err = cerr
		}
		return path, err
	}
}

// NoteApplication ajoute la clé `application` (date et réglages appliqués) ; false si
// l'archive est absente ou illisible : l'appelant doit le dire (CAL-45).
func NoteApplication(path string, applied map[string]any, now time.Time) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var data map[string]any
	if json.Unmarshal(b, &data) != nil {
		return false
	}
	app := map[string]any{"date": now.Format("2006-01-02T15:04:05")}
	for k, v := range applied {
		app[k] = posix(v)
	}
	data["application"] = app
	out, err := marshal(data, append([]string{"version", "date", "model_id"}, schema...))
	if err != nil {
		return false
	}
	return os.WriteFile(path, out, 0o644) == nil
}
