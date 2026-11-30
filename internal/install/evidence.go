package install

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/hf"
)

// Evaluation : une campagne d'évaluation publiée pour un fichier exact, un moteur, une
// machine et un harnais (CAL-20, EVL-16) ; clés JSON de Loom.
type Evaluation struct {
	Passed        int            `json:"passed"`
	Total         int            `json:"total"`
	SuccessRate   float64        `json:"success_rate"`
	LowerBound    float64        `json:"lower_bound"`
	MedianSeconds float64        `json:"median_seconds"`
	Cases         []string       `json:"cases"`
	Repo          string         `json:"repo"`
	Filename      string         `json:"filename"`
	SHA256        string         `json:"sha256"`
	Environment   string         `json:"environment"`
	Settings      map[string]any `json:"settings"`
	Source        string         `json:"source,omitempty"`
	CreatedAt     string         `json:"created_at"`
}

// EvalRun : une répétition d'un cas.
type EvalRun struct {
	Passed    bool
	Error     bool
	DurationS float64
}

// SummarizeRuns : au moins 3 répétitions par cas, même nombre pour chaque cas ; taux de
// réussite, borne basse de Wilson (z = 1,96), durée médiane.
func SummarizeRuns(results map[string][]EvalRun) (Evaluation, error) {
	var e Evaluation
	n := -1
	var durations []float64
	for c, rs := range results {
		if len(rs) < 3 {
			return e, errors.New("au moins trois répétitions par cas sont nécessaires")
		}
		if n >= 0 && len(rs) != n {
			return e, errors.New("même nombre de répétitions pour chaque cas")
		}
		n = len(rs)
		e.Cases = append(e.Cases, c)
		for _, r := range rs {
			e.Total++
			if r.Passed && !r.Error {
				e.Passed++
			}
			durations = append(durations, r.DurationS)
		}
	}
	if e.Total == 0 {
		return e, errors.New("au moins trois répétitions par cas sont nécessaires")
	}
	sort.Strings(e.Cases)
	p, t, z := float64(e.Passed)/float64(e.Total), float64(e.Total), 1.96
	e.SuccessRate = p
	e.LowerBound = (p + z*z/(2*t) - z*math.Sqrt(p*(1-p)/t+z*z/(4*t*t))) / (1 + z*z/t)
	slices.Sort(durations)
	mid := len(durations) / 2
	e.MedianSeconds = durations[mid]
	if len(durations)%2 == 0 {
		e.MedianSeconds = (durations[mid-1] + durations[mid]) / 2
	}
	return e, nil
}

// PublishEvaluation écrit la campagne dans store, un fichier par campagne nommé par son
// empreinte, jamais écrasé.
func PublishEvaluation(store string, e Evaluation, now time.Time) (string, error) {
	e.CreatedAt = now.UTC().Format(time.RFC3339Nano)
	b, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(store, 0o755); err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	path := filepath.Join(store, hex.EncodeToString(sum[:])+".json")
	fh, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	_, err = fh.Write(b)
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	return path, err
}

func fileSHA(path string) string {
	fh, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer fh.Close()
	h := sha256.New()
	if _, err := io.Copy(h, fh); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// environmentKey : empreinte du moteur, de la machine (nom, plateforme, processeur) et du
// harnais (l'exécutable de go-loom porte agent, outils et prompts embarqués) ; "" si le
// moteur est illisible.
func environmentKey(serverBin, harness string) string {
	engine := fileSHA(filepath.FromSlash(serverBin))
	if engine == "" {
		return ""
	}
	host, _ := os.Hostname()
	h := sha256.New()
	io.WriteString(h, engine+host+goruntime.GOOS+"/"+goruntime.GOARCH+os.Getenv("PROCESSOR_IDENTIFIER")+fileSHA(harness))
	return hex.EncodeToString(h.Sum(nil))
}

// EnvironmentKey : empreinte de cette machine pour le moteur serverBin et ce go-loom.
func EnvironmentKey(serverBin string) string {
	exe, _ := os.Executable()
	return environmentKey(serverBin, exe)
}

// sameSettings : chaque réglage demandé a la même valeur (comparée en JSON : 16384 lu
// comme flottant vaut l'entier 16384).
func sameSettings(got, want map[string]any) bool {
	for k, v := range want {
		a, _ := json.Marshal(got[k])
		b, _ := json.Marshal(v)
		if string(a) != string(b) {
			return false
		}
	}
	return true
}

// lookupEvaluation : la campagne la plus récente valable pour ce fichier exact : même
// dépôt, nom, sha256 et environnement, 0 à 90 jours, au moins 3 répétitions, mêmes
// réglages ; nil sinon.
func lookupEvaluation(store, repo string, f hf.File, env string, settings map[string]any, now time.Time) *Evaluation {
	if store == "" || env == "" || f.SHA256 == "" {
		return nil
	}
	paths, _ := filepath.Glob(filepath.Join(store, "*.json"))
	var best *Evaluation
	for _, p := range paths {
		b, err := os.ReadFile(p)
		var e Evaluation
		if err != nil || json.Unmarshal(b, &e) != nil {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, e.CreatedAt)
		age := now.Sub(at)
		if err != nil || age < 0 || age >= 91*24*time.Hour || e.Repo != repo || e.Filename != f.Filename || e.SHA256 != f.SHA256 ||
			e.Environment != env || e.Total < 3 || !sameSettings(e.Settings, settings) {
			continue
		}
		if best == nil || e.CreatedAt > best.CreatedAt {
			best = &e
		}
	}
	return best
}

// comparable : les candidats évalués l'ont tous été sur les mêmes cas.
func comparable(qs []*Evaluation) bool {
	var suite []string
	n := 0
	for _, q := range qs {
		if q == nil {
			continue
		}
		if n > 0 && !slices.Equal(q.Cases, suite) {
			return false
		}
		suite, n = q.Cases, n+1
	}
	return n > 0
}

// rankLess : évalué d'abord, borne basse décroissante, médiane croissante, puis paramètres
// décroissants ; un candidat non évalué n'est pas un zéro, il passe juste après.
func rankLess(a, b *Evaluation, pa, pb float64, cmpQ bool) bool {
	if cmpQ {
		switch {
		case (a != nil) != (b != nil):
			return a != nil
		case a != nil && a.LowerBound != b.LowerBound:
			return a.LowerBound > b.LowerBound
		case a != nil && a.MedianSeconds != b.MedianSeconds:
			return a.MedianSeconds < b.MedianSeconds
		}
	}
	return pa > pb
}

// rankAlternatives ordonne les alternatives par preuve, puis par taille (CAL-20, CAL-21).
func rankAlternatives(alts []Alternative) {
	qs := make([]*Evaluation, len(alts))
	for i, a := range alts {
		qs[i] = a.Quality
	}
	c := comparable(qs)
	sort.SliceStable(alts, func(i, j int) bool {
		return rankLess(alts[i].Quality, alts[j].Quality, alts[i].Params, alts[j].Params, c)
	})
}

// applyEvidence : les évaluations valables priment sur l'estimation parmi les quants
// éligibles (tiennent, statut ok, entiers en VRAM ou recommandés) évalués sur les mêmes
// cas ; le meilleur devient le seul recommandé, « évalué ».
func applyEvidence(repo string, out []Quant, m Machine, slots int) {
	if m.Evaluations == "" || m.Env == "" {
		return
	}
	settings := map[string]any{"context": m.Context, "slots": slots, "thinking": false, "max_tokens": m.MaxTokens}
	now := time.Now()
	var measured []*Quant
	for i := range out {
		q := &out[i]
		q.Quality = lookupEvaluation(m.Evaluations, repo, q.File, m.Env, settings, now)
		if q.Quality != nil && q.Fits && q.Status == "ok" && (q.FullGPU || q.Recommended) {
			measured = append(measured, q)
		}
	}
	qs := make([]*Evaluation, len(measured))
	for i, q := range measured {
		qs[i] = q.Quality
	}
	if !comparable(qs) {
		return
	}
	sort.SliceStable(measured, func(i, j int) bool { return rankLess(measured[i].Quality, measured[j].Quality, 0, 0, true) })
	for i := range out {
		out[i].Recommended = false
	}
	measured[0].Recommended, measured[0].Evaluated = true, true
}
