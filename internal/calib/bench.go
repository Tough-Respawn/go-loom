package calib

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// Charge de llama-bench : classer les combinaisons, pas publier des chiffres (CAL-32).
const (
	benchPrompt  = 128
	benchGen     = 16
	benchCells   = 256 // cellules de KV f16 d'un test (-p 128 / -n 16 arrondis à 256)
	benchTimeout = 1200 * time.Second
)

// BenchResult : le meilleur couple (threads, -ngl) mesuré par llama-bench, point de
// départ de la sonde (CAL-32).
type BenchResult struct {
	Threads      int     `json:"threads,omitempty"`
	NGL          int     `json:"ngl"`
	NCMoE        int     `json:"ncmoe,omitempty"`
	TG           float64 `json:"tg_ts,omitempty"`
	PP           float64 `json:"pp_ts,omitempty"`
	ThreadsTried []int   `json:"threads_candidats"`
	NGLTried     []int   `json:"ngl_candidats"`
	Removed      []Skip  `json:"retires,omitempty"`
	Note         string  `json:"note,omitempty"`
	Decided      bool    `json:"ngl_decide"` // -ngl choisi par la mesure : dense, un candidat GPU mesuré
	DurationS    int     `json:"duree_s"`
	Err          string  `json:"echec,omitempty"`
}

type benchRow struct {
	Threads, NGL int
	Kind         string // pp, tg
	TS           float64
}

// FindLlamaBench : llama-bench livré à côté du binaire llama-server, "" s'il manque.
func FindLlamaBench(serverBin string) string {
	dir := filepath.Dir(filepath.FromSlash(serverBin))
	for _, n := range []string{"llama-bench.exe", "llama-bench"} {
		if fi, err := os.Stat(filepath.Join(dir, n)); err == nil && !fi.IsDir() {
			return filepath.Join(dir, n)
		}
	}
	return ""
}

// benchNGL : -ngl candidats et -ncmoe. Sans GPU [0] ; MoE [999] experts des n_layers
// couches en RAM (la configuration du serveur) ; dense 0, 99 si les poids tiennent dans
// la VRAM libre moins la marge, et la recommandation proportionnelle si partielle.
func benchNGL(gpu bool, freeMB, sizeMB, layers int, moe bool, headroomMB int) ([]int, int) {
	switch {
	case !gpu:
		return []int{0}, 0
	case moe:
		return []int{999}, layers
	}
	out := []int{0}
	budget := freeMB - headroomMB
	if budget > 0 && sizeMB <= budget {
		out = append(out, 99)
	} else if budget > 0 && sizeMB > 0 {
		if reco := int(math.RoundToEven(float64(layers) * float64(budget) / float64(sizeMB))); reco > 0 && reco < layers {
			out = append(out, reco)
		}
	}
	return out, 0
}

func joinInts(v []int) string {
	s := make([]string, len(v))
	for i, x := range v {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, ",")
}

// benchArgs : une seule invocation, llama-bench croise les listes ; lazy : table lue
// sur le disque, comme llama-server la lira (runtime.LazyOn).
func benchArgs(model string, threads, ngl []int, ncmoe int, lazy bool) []string {
	a := []string{"-m", model, "-p", strconv.Itoa(benchPrompt), "-n", strconv.Itoa(benchGen), "-r", "1", "-t", joinInts(threads), "-ngl", joinInts(ngl)}
	if ncmoe > 0 {
		a = append(a, "-ncmoe", strconv.Itoa(ncmoe))
	}
	if lazy {
		a = append(a, "-lzm", "on")
	}
	return append(a, "-o", "jsonl")
}

// readBench lit la sortie jsonl au fil de l'eau ; les lignes de journal sont ignorées.
func readBench(r io.Reader, total int, say func(string)) []benchRow {
	var rows []benchRow
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var j struct {
			Threads int     `json:"n_threads"`
			NGL     int     `json:"n_gpu_layers"`
			Prompt  int     `json:"n_prompt"`
			TS      float64 `json:"avg_ts"`
		}
		if json.Unmarshal([]byte(strings.TrimRight(strings.TrimSpace(sc.Text()), ",")), &j) != nil {
			continue
		}
		row := benchRow{j.Threads, j.NGL, "tg", j.TS}
		if j.Prompt > 0 {
			row.Kind = "pp"
		}
		rows = append(rows, row)
		say(fmt.Sprintf("mesure %d/%d : -t %d -ngl %d %s %.1f t/s", len(rows), total, row.Threads, row.NGL, row.Kind, row.TS))
	}
	return rows
}

// runBench lance llama-bench (timeout 1200 s), progression à chaque ligne.
func runBench(bin string, args []string, total int, say func(string)) ([]benchRow, error) {
	ctx, cancel := context.WithTimeout(context.Background(), benchTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.FromSlash(bin), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	rows := readBench(out, total, say)
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("llama-bench a dépassé %d s : abandonné", int(benchTimeout.Seconds()))
		}
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return nil, fmt.Errorf("llama-bench a échoué (%v) : %s", err, strings.Join(lines[max(0, len(lines)-3):], " | "))
	}
	return rows, nil
}

// pickBench : la génération tranche, le prefill départage.
func pickBench(rows []benchRow) (BenchResult, bool) {
	type combo struct{ tg, pp float64 }
	by := map[[2]int]*combo{}
	var order [][2]int
	for _, r := range rows {
		k := [2]int{r.Threads, r.NGL}
		if by[k] == nil {
			by[k] = &combo{}
			order = append(order, k)
		}
		if r.Kind == "tg" {
			by[k].tg = r.TS
		} else {
			by[k].pp = r.TS
		}
	}
	var best BenchResult
	for _, k := range order {
		c := by[k]
		if c.tg > 0 && (c.tg > best.TG || c.tg == best.TG && c.pp > best.PP) {
			best = BenchResult{Threads: k[0], NGL: k[1], TG: c.tg, PP: c.pp}
		}
	}
	return best, best.TG > 0
}

// filterBench retire les -ngl qui ne tiennent pas (un seul fait échouer toute
// l'invocation). Seul -ngl 0 reste alors que la liste avait du GPU : le premier candidat
// GPU du plan au plancher qui tient est ajouté ; rien ne tient : le premier du plan qui
// tient, sinon liste vide (llama-bench non lancé).
func filterBench(ngl []int, ncmoe int, gpu bool, judge func(ngl, ncmoe int) (bool, string), floor []Placement, layers int) ([]int, int, []Skip, string) {
	var kept []int
	var removed []Skip
	for _, g := range ngl {
		if ok, why := judge(g, ncmoe); ok {
			kept = append(kept, g)
		} else {
			removed = append(removed, Skip{fmt.Sprintf("-ngl %d", g), "ne tient pas : " + why})
		}
	}
	flags := func(p Placement) (int, int) {
		switch p.Label {
		case "experts_cpu":
			return p.NGL, layers
		case "experts_partiel":
			return p.NGL, p.NCPUMoE
		}
		return p.NGL, 0
	}
	if gpu && slices.Equal(kept, []int{0}) && slices.ContainsFunc(ngl, func(g int) bool { return g != 0 }) {
		for _, p := range floor {
			if g, k := flags(p); g > 0 && k == ncmoe {
				if ok, _ := judge(g, k); ok {
					return append(kept, g), ncmoe, removed, fmt.Sprintf("aucun -ngl > 0 candidat ne tient : -ngl %d du plan au plancher ajouté, comparé à -ngl 0", g)
				}
			}
		}
	}
	if len(kept) > 0 {
		return kept, ncmoe, removed, ""
	}
	for _, p := range append(slices.Clone(floor), Placement{Label: "cpu"}) {
		g, k := flags(p)
		if ok, _ := judge(g, k); ok {
			return []int{g}, k, removed, fmt.Sprintf("aucun -ngl candidat ne tient : repli sur -ngl %d du plan au plancher", g)
		}
	}
	return nil, 0, removed, "aucune configuration de llama-bench ne tient (device et RAM) : llama-bench non lancé"
}

// llamaBench : threads et offload dense mesurés par llama-bench (installeur seulement,
// CAL-32). Un échec n'arrête pas la calibration : placement, pente et vitesse
// n'utilisent que llama-server.
func (o Options) llamaBench(m config.Local, f *gguf.File, incertain bool, say func(string)) BenchResult {
	var meta gguf.Meta
	if f != nil {
		meta = f.Meta()
	}
	layers := cmp.Or(meta.Layers, m.NLayers)
	r := BenchResult{ThreadsTried: threadCandidates(cmp.Or(o.HW.Threads, goruntime.NumCPU()), physicalCores())}
	orig, ncmoe := benchNGL(o.HW.GPU, o.HW.FreeMB, weightsMB(o), layers, meta.ExpertCount > 0, o.Server.HeadroomMB)
	ngl := orig
	if incertain {
		r.Note = "métadonnées incomplètes : liste inchangée"
	} else {
		bare := m
		bare.Mmproj = "" // llama-bench ne charge jamais le projecteur
		in := o.planInput(f, bare, benchCells, 1, 2, 0, nil)
		if o.HW.GPU && (o.HW.TotalMB <= 0 || o.HW.Count > 1) {
			in.GPU, in.DeviceMB = true, math.MaxInt32 // capacité inconnue ou plusieurs GPU : device non vérifié
			r.Note = "capacité VRAM inconnue ou plusieurs GPU : côté device non vérifié, RAM vérifiée"
		}
		judge := func(g, k int) (bool, string) {
			if !o.HW.GPU {
				g = 0 // sans device, llama.cpp n'offloade rien
			}
			ncm := -1
			if k > 0 {
				ncm = k
			}
			return in.fits(fromFlags(g, false, ncm, layers))
		}
		floor := planPlacements(o.planInput(f, m, floorCtx, max(1, o.Server.NParallel), kvBPE(o.HW), checkpointsPerSlot(m, o.Server), nil))
		var note string
		ngl, ncmoe, r.Removed, note = filterBench(orig, ncmoe, o.HW.GPU, judge, floor.Cands, layers)
		if note != "" {
			r.Note = strings.TrimPrefix(r.Note+" ; "+note, " ; ")
		}
	}
	r.NGLTried, r.NCMoE = ngl, ncmoe
	for _, s := range r.Removed {
		say("[attention] llama-bench : " + s.Key + " retiré, " + s.Reason)
	}
	if len(ngl) == 0 {
		r.Err = r.Note
		return r
	}
	t0 := time.Now()
	total := len(r.ThreadsTried) * len(ngl) * 2
	say(fmt.Sprintf("llama-bench : %d combinaisons (-t %s, -ngl %s)…", total/2, joinInts(r.ThreadsTried), joinInts(ngl)))
	run := o.BenchRunner
	if run == nil {
		run = runBench
	}
	rows, err := run(o.LlamaBench, benchArgs(weightsPath(m.Dir, m.Filename), r.ThreadsTried, ngl, ncmoe, runtime.LazyOn(m, o.LoadMode)), total, say)
	r.DurationS = int(time.Since(t0).Seconds())
	if err != nil {
		r.Err = err.Error()
		return r
	}
	best, ok := pickBench(rows)
	if !ok {
		r.Err = "aucune mesure de génération exploitable"
		return r
	}
	r.Threads, r.NGL, r.TG, r.PP = best.Threads, best.NGL, best.TG, best.PP
	r.Decided = len(orig) > 1 && meta.ExpertCount == 0 && o.HW.GPU && slices.ContainsFunc(ngl, func(g int) bool { return g > 0 })
	return r
}
