// Package install porte l'installation guidée : recommandation de quant, écriture et
// finalisation du model.toml, test de chargement, catalogue de démarrage et installeur
// console (04-installation-calibration.md).
package install

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/hf"
)

// Hypothèses de placement et de vitesse (loom/runtime/model_install.py) ; /rebench
// mesure ensuite le vrai réglage.
const (
	vramOverheadMB = 1024 // contexte CUDA et tampons de calcul
	reserveCtx     = 16384
	kvUnknownMB    = 512
	minTPS         = 8.0
	targetTPS      = 12.0
	decentBPW      = 4.0
	ramGBps        = 18.0
	vramGBps       = 250.0
	gpuKVBytes     = 34.0 / 32 // q8_0 par élément
)

var (
	ternary       = map[string]bool{"Q2_0": true, "TQ1_0": true, "TQ2_0": true}
	fullPrecision = map[string]bool{"F32": true, "F16": true, "BF16": true, "F64": true}
)

// Analysis : proportions lues dans l'en-tête d'un quant du dépôt (CAL-17).
type Analysis struct {
	gguf.Summary
	File  string // fichier lu
	Split bool   // fichier en plusieurs parties : bpw inconnu
	// LazyMB : table lisible sur le disque (engram) par quant, lue dans la dernière
	// partie de chaque quant découpé et dans l'en-tête lu ; absent = inconnu, compté en RAM.
	LazyMB map[string]int
}

// Machine : ce que la recommandation sait de la machine (CAL-19).
type Machine struct {
	VRAMMB  int  // VRAM totale si discrète, 0 en mémoire unifiée ou sans GPU
	RAMMB   int  // RAM totale, jamais la disponible
	Margin  int  // marge système, 6144 Mo
	Context int  // max(16384, [server] context)
	Slots   int  // [server] n_parallel
	GPU     bool // profil GPU : KV en q8_0
	Lazy    bool // le moteur lit les grosses tables sur le disque (runtime.LazyOn)
	// Évaluations publiées (CAL-20) : dossier var/model-evaluations, empreinte de
	// l'environnement, plafond de sortie ; dossier ou empreinte vides : estimation seule.
	Evaluations, Env string
	MaxTokens        int
}

// Quant est un fichier du dépôt annoté.
type Quant struct {
	hf.File
	Label       string
	Fits        bool   // taille résidente <= VRAM + RAM - marge ; le choix reste libre
	LazyMB      int    // table lue sur le disque, hors taille résidente
	Recommended bool   // un seul par dépôt
	FullGPU     bool   // tient entier en VRAM avec sa réserve
	Status      string // ok, unsupported, degraded, mismatch
	RAMShare    *float64
	BPW         *float64
	TPS         *float64    // estimation, jamais une mesure
	Quality     *Evaluation // évaluation publiée valable, nil sinon (CAL-20)
	Evaluated   bool        // recommandé par l'évaluation, pas par l'estimation
}

var labelRe = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])((?:UD-)?(?:I?Q\d+(?:_[A-Z0-9]+)*|P?T?Q\d+_\d+|MXFP4(?:_MOE)?|NVFP4|BF16|F16|F32))(?:[^A-Z0-9]|$)`)

// QuantLabel lit le format dans le nom de fichier : dernier motif, préfixe `UD-` retiré.
func QuantLabel(filename string) string {
	name := filename[strings.LastIndexByte(filename, '/')+1:]
	name = strings.TrimSuffix(name, ".gguf")
	if loc := regexp.MustCompile(`-\d{5}-of-\d{5}$`).FindStringIndex(name); loc != nil {
		name = name[:loc[0]]
	}
	last := ""
	for p := 0; p < len(name); {
		m := labelRe.FindStringSubmatchIndex(name[p:])
		if m == nil {
			break
		}
		last = name[p+m[2] : p+m[3]]
		p += m[3] // le séparateur qui suit peut ouvrir le motif suivant
	}
	return strings.TrimPrefix(strings.ToUpper(last), "UD-")
}

var (
	formatRe = regexp.MustCompile(`(?m)^\s*\d+\s+or\s+([A-Z0-9_]+)\s*:`)
	suffixRe = regexp.MustCompile(`_(XXL|XL|L|M|S)$`)
)

// ParseFormats lit les formats de `llama-quantize --help`, plus la pleine précision.
func ParseFormats(help string) map[string]bool {
	out := map[string]bool{}
	for _, m := range formatRe.FindAllStringSubmatch(help, -1) {
		out[m[1]] = true
	}
	if len(out) == 0 {
		return nil
	}
	for f := range fullPrecision {
		out[f] = true
	}
	return out
}

// SupportedFormats interroge le llama-quantize voisin de llama-server (20 s) ; nil si
// introuvable : pas de filtre (CAL-18).
func SupportedFormats(serverBin string) map[string]bool {
	if serverBin == "" {
		return nil
	}
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(filepath.FromSlash(serverBin)), "llama-quantize*"))
	for _, exe := range matches {
		if ext := filepath.Ext(exe); ext != "" && ext != ".exe" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		out, _ := exec.CommandContext(ctx, exe, "--help").CombinedOutput()
		cancel()
		return ParseFormats(string(out))
	}
	return nil
}

// LabelSupported : un libellé composé est supporté si sa base l'est.
func LabelSupported(label string, sup map[string]bool) bool {
	if sup[label] {
		return true
	}
	base := suffixRe.ReplaceAllString(label, "")
	for name := range sup {
		if suffixRe.ReplaceAllString(name, "") == base {
			return true
		}
	}
	return false
}

// Analyze lit l'en-tête d'un seul quant du dépôt : non découpé de préférence, au
// format supporté, puis le plus gros. nil si la lecture échoue ou s'il ne s'agit pas
// d'un modèle (moins de 100 millions de paramètres) : recommandation sur la taille.
func Analyze(ctx context.Context, c *hf.Client, repo string, files []hf.File, sup map[string]bool) *Analysis {
	pick, ok := analysisFile(files, sup)
	if !ok {
		return nil
	}
	base := c.Base
	if base == "" {
		base = "https://huggingface.co"
	}
	httpc := c.HTTP
	if httpc == nil {
		httpc = &http.Client{Timeout: 60 * time.Second}
	}
	prefix := strings.TrimRight(base, "/") + "/" + repo + "/resolve/main/"
	h, err := gguf.ReadURL(ctx, httpc, prefix+pick.Filename)
	if err != nil {
		return nil
	}
	s := h.Summary()
	if s.Params < 100_000_000 {
		return nil
	}
	a := &Analysis{Summary: s, File: pick.Filename, Split: len(pick.Parts) > 1, LazyMB: lazyTables(ctx, httpc, prefix, files)}
	if n := h.Lazy(); n > 0 {
		a.LazyMB[pick.Filename] += int(n >> 20)
	}
	return a
}

// lazyTables : table lisible sur le disque de chaque quant découpé, lue dans l'en-tête
// de sa dernière partie (Unsloth y range l'engram seul : une requête de 256 Kio). Une
// table rangée ailleurs, ou un en-tête illisible, reste comptée en RAM : l'erreur prudente.
func lazyTables(ctx context.Context, c *http.Client, prefix string, files []hf.File) map[string]int {
	out := map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for _, f := range files {
		if f.Aux || len(f.Parts) < 2 {
			continue
		}
		wg.Add(1)
		go func(f hf.File) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			h, err := gguf.ReadURL(ctx, c, prefix+f.Parts[len(f.Parts)-1])
			if err != nil {
				return
			}
			if n := h.Lazy(); n > 0 {
				mu.Lock()
				out[f.Filename] = int(n >> 20)
				mu.Unlock()
			}
		}(f)
	}
	wg.Wait()
	return out
}

func analysisFile(files []hf.File, sup map[string]bool) (hf.File, bool) {
	var cands []hf.File
	for _, f := range files {
		if !f.Aux {
			cands = append(cands, f)
		}
	}
	if len(cands) == 0 {
		return hf.File{}, false
	}
	score := func(f hf.File) (bool, bool, int) {
		l := QuantLabel(f.Filename)
		ok := sup == nil || l == "" || LabelSupported(l, sup)
		return len(f.Parts) > 1, !ok, -f.SizeMB
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a1, a2, a3 := score(cands[i])
		b1, b2, b3 := score(cands[j])
		if a1 != b1 {
			return !a1
		}
		if a2 != b2 {
			return !a2
		}
		return a3 < b3
	})
	return cands[0], true
}

// reserveMB : VRAM hors poids = tampons + KV au contexte de travail (fenêtre bornée) +
// état récurrent (256 Mo par slot s'il est inconnu) + extra (CAL-19).
func reserveMB(a *Analysis, ctx, slots int, cacheBytes float64, extra int) float64 {
	var full, swa, window int
	recurrent := false
	if a != nil {
		full, swa, window, recurrent = a.KVPerToken, a.KVSWAPerToken, a.SWAWindow, a.Recurrent
	}
	slots = max(1, slots)
	var kv float64
	if full == 0 && swa == 0 {
		kv = kvUnknownMB * math.Max(1, float64(ctx)/reserveCtx) * float64(slots)
	} else {
		if window == 0 {
			window = ctx
		}
		elems := float64(full*ctx + swa*min(ctx, window))
		kv = elems * cacheBytes * float64(slots) / (1 << 20)
	}
	rec := 0.0
	if recurrent {
		rec = 256 * float64(slots)
	}
	return vramOverheadMB + kv + rec + float64(extra)
}

// reads : Mo lus par token (RAM, VRAM) ; ce qui déborde est lu en RAM, un MoE qui ne
// tient pas garde ses experts en RAM et n'en relit que les actifs.
func reads(size float64, a *Analysis, gpuMB float64) (float64, float64) {
	exp := size * a.FExp
	common := size - exp - size*a.FEmb
	active := exp * float64(a.ExpertUsed) / float64(max(1, a.ExpertCount))
	if size*(1-a.FEmb) <= gpuMB {
		return 0, common + active
	}
	vram := math.Min(common, gpuMB)
	return common - vram + active, vram
}

var sizeRe = regexp.MustCompile(`[-_.][Ee]?(\d+(?:\.\d+)?)[Bb]([^A-Za-z0-9]|$)`)

// namedParams : taille annoncée par le nom du dépôt (« -27B », « -E4B »), 0 sinon.
func namedParams(repo string) float64 {
	m := sizeRe.FindStringSubmatch(repo[strings.LastIndexByte(repo, '/')+1:])
	if m == nil {
		return 0
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	return v * 1e9
}

// Recommend annote les quants d'un dépôt et en recommande un seul : ce qui tient entier
// en VRAM gagne, sinon la vitesse estimée tranche (CAL-18, CAL-19) ; une évaluation
// publiée sur cette machine prime (CAL-20). sup nil = pas de filtre de format ; a nil =
// sans en-tête, taille seule.
func Recommend(repo string, files []hf.File, a *Analysis, sup map[string]bool, m Machine) []Quant {
	aux := 0
	var models []hf.File
	for _, f := range files {
		if f.MMProj && (aux == 0 || f.SizeMB < aux) {
			aux = f.SizeMB
		}
		if !f.Aux {
			models = append(models, f)
		}
	}
	ram := max(0, m.RAMMB-aux) // projecteur en RAM (--no-mmproj-offload)
	slots := max(1, m.Slots)
	if a != nil && a.Recurrent {
		slots = max(slots, 2)
	}
	cacheBytes := 2.0
	if m.GPU {
		cacheBytes = gpuKVBytes
	}
	budget := max(0, m.VRAMMB+ram-m.Margin)
	out := make([]Quant, len(models))
	for i, f := range models {
		q := Quant{File: f, Label: QuantLabel(f.Filename), Status: "ok"}
		// Engram : seuil d'auto de llama.cpp, comme runtime.LazyOn.
		if t := a.lazy(f.Filename); m.Lazy && t > gguf.LazyMinBytes>>20 {
			q.LazyMB = t
		}
		q.Fits = q.resident() <= budget
		if (sup != nil && q.Label != "" && !LabelSupported(q.Label, sup)) || (a != nil && a.File == f.Filename && len(a.UnknownTypes) > 0) {
			q.Status = "unsupported"
		}
		out[i] = q
	}
	var pick *Quant
	if a != nil && m.VRAMMB > 0 {
		gpuMB := math.Max(0, float64(m.VRAMMB)-reserveMB(a, m.Context, slots, cacheBytes, 0))
		var usable, whole, decent, fast []*Quant
		for i := range out {
			q := &out[i]
			size := float64(q.resident())
			q.FullGPU = size*(1-a.FEmb) <= gpuMB
			r, v := reads(size, a, gpuMB)
			share := 0.0
			if r+v > 0 {
				share = r / (r + v)
			}
			q.RAMShare = &share
			if r > 0 {
				tps := 1 / (r/1024/ramGBps + v/1024/vramGBps)
				q.TPS = &tps
			}
			if a.Params > 0 && !a.Split {
				bpw := float64(q.SizeMB) * (1 << 20) * 8 / float64(a.Params)
				q.BPW = &bpw
			}
			if q.Status == "ok" && ((q.BPW != nil && *q.BPW < 2 && !ternary[q.Label]) || strings.HasPrefix(q.Label, "IQ1") || strings.HasPrefix(q.Label, "Q1_")) {
				q.Status = "degraded"
			}
			if q.Fits && q.Status == "ok" {
				usable = append(usable, q)
			}
		}
		for _, q := range usable {
			if q.FullGPU {
				whole = append(whole, q)
				if q.BPW == nil || *q.BPW >= decentBPW {
					decent = append(decent, q)
				}
			}
		}
		if a.MoE {
			for _, limit := range []float64{targetTPS, minTPS} {
				for _, q := range usable {
					if q.TPS == nil || *q.TPS >= limit {
						fast = append(fast, q)
					}
				}
				if len(fast) > 0 {
					break
				}
			}
		} else {
			fast = whole // un dense qui ne tient pas en VRAM ne tourne pas
		}
		if len(decent) == 0 {
			decent = fast
		}
		pick = biggest(decent)
	} else {
		// Mémoire unifiée ou sans en-tête : aucune vitesse estimable.
		reserve := reserveMB(nil, m.Context, slots, cacheBytes, 0)
		var inVRAM, quants, eligible []*Quant
		for i := range out {
			q := &out[i]
			if !q.Fits || q.Status != "ok" {
				continue
			}
			eligible = append(eligible, q)
			if float64(q.resident())+reserve <= float64(m.VRAMMB) {
				inVRAM = append(inVRAM, q)
				q.FullGPU = true
			}
			if !fullPrecision[q.Label] {
				quants = append(quants, q)
			}
		}
		switch {
		case m.VRAMMB > 0:
			pick = biggest(inVRAM)
		case len(quants) > 0:
			pick = biggest(quants)
		default:
			pick = biggest(eligible)
		}
	}
	if pick != nil {
		pick.Recommended = true
	}
	if expected := namedParams(repo); a != nil && !a.Split && expected > 0 && float64(a.Params) < expected/2 {
		for i := range out {
			out[i].Recommended, out[i].Status = false, "mismatch"
		}
	}
	applyEvidence(repo, out, m, slots)
	return out
}

// lazy : table lisible sur le disque du quant, 0 si inconnue (a nil compris).
func (a *Analysis) lazy(filename string) int {
	if a == nil {
		return 0
	}
	return a.LazyMB[filename]
}

// resident : ce que le quant garde en mémoire, table lue sur le disque exclue.
func (q Quant) resident() int { return q.SizeMB - q.LazyMB }

func biggest(qs []*Quant) *Quant {
	var best *Quant
	for _, q := range qs {
		if best == nil || q.SizeMB > best.SizeMB {
			best = q
		}
	}
	return best
}

// Inventory rend la liste des quants telle que l'affichent l'installeur et /add-model.
func Inventory(qs []Quant) string {
	var b strings.Builder
	any := false
	for i, q := range qs {
		fmt.Fprintf(&b, "%d. %s : %.1f Go", i+1, q.Filename, float64(q.SizeMB)/1024)
		if len(q.Parts) > 1 {
			fmt.Fprintf(&b, " (%d parties)", len(q.Parts))
		}
		if q.LazyMB > 0 {
			fmt.Fprintf(&b, ", dont %.1f Go lus sur le disque", float64(q.LazyMB)/1024)
		}
		switch q.Status {
		case "unsupported":
			b.WriteString(", format non annoncé par le moteur installé")
		case "degraded":
			b.WriteString(", trop dégradé (moins de 2 bits par poids)")
		case "mismatch":
			b.WriteString(", en-tête sans rapport avec la taille annoncée")
		}
		if !q.Fits {
			b.WriteString(", ne tiendra pas")
		} else if q.FullGPU {
			b.WriteString(", entier en VRAM")
		} else if q.RAMShare != nil {
			fmt.Fprintf(&b, ", %d %% lus en RAM", int(math.Round(*q.RAMShare*100)))
		}
		if q.TPS != nil {
			fmt.Fprintf(&b, ", ~%.0f t/s estimés", *q.TPS)
		}
		if q.Recommended {
			b.WriteString("  <- recommandé")
			if q.Evaluated {
				b.WriteString(", évalué dans go-loom")
			}
			any = true
		}
		if e := q.Quality; e != nil {
			fmt.Fprintf(&b, " · tâches %d/%d, médiane %.1f s", e.Passed, e.Total, e.MedianSeconds)
		}
		b.WriteByte('\n')
	}
	if !any {
		b.WriteString("aucun quant recommandé ici : ce dépôt ne convient pas à cette machine.\n")
	}
	return b.String()
}
