package install

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/hf"
)

// Alternative est un dépôt de la même famille qui a un quant recommandé sur cette
// machine (CAL-21).
type Alternative struct {
	Repo        string
	Params      float64 // paramètres retenus : Hugging Face, sinon le nom
	Active      float64 // paramètres actifs d'un MoE, 0 si dense
	Pick        Quant   // quant recommandé
	DerivedFrom string  // modèle officiel dont c'est une variante tierce, "" sinon
}

var (
	activeRe = regexp.MustCompile(`(?i)[-_]A(\d+(?:\.\d+)?)B([^A-Za-z0-9]|$)`)
	// Suffixes d'emballage d'un dépôt GGUF, sans rapport avec le modèle.
	packagingRe = regexp.MustCompile(`(?i)[-_.](gguf|i1|imatrix|mtp|ud|dev|q\d\w*)$`)
)

func repoName(repo string) string { return repo[strings.LastIndexByte(repo, '/')+1:] }

func repoOrg(repo string) string { o, _, _ := strings.Cut(repo, "/"); return o }

// FamilyStem : ce qui précède la taille dans le nom (« Qwen3.8-27B-GGUF » donne
// « Qwen3.8 »), au moins 3 caractères ; "" sinon.
func FamilyStem(repo string) string {
	name := repoName(repo)
	loc := sizeRe.FindStringIndex(name)
	if loc == nil || utf8.RuneCountInString(name[:loc[0]]) < 3 {
		return ""
	}
	return name[:loc[0]]
}

// hitSize : (paramètres, actifs) d'un résultat. Le nom fait foi quand Hugging Face a lu
// un auxiliaire (architecture absente, clip, dflash) ou annonce moins de max(0,5
// milliard, moitié du nom) : un 27B annoncé à 1,9 milliard (2026-10-17).
func hitSize(h hf.FamilyHit) (params, active float64) {
	params, named := float64(h.Params), namedParams(h.ID)
	if h.Arch == "" || h.Arch == "clip" || h.Arch == "dflash" || params < math.Max(5e8, named/2) {
		params = named
	}
	if m := activeRe.FindStringSubmatch(repoName(h.ID)); m != nil {
		v, _ := strconv.ParseFloat(m[1], 64)
		active = v * 1e9
	}
	return params, active
}

// bareName : nom du modèle sans l'emballage (« bartowski/Qwen_Qwen3-8B-GGUF » avec
// l'organisation Qwen donne « qwen3-8b »).
func bareName(repo, org string) string {
	name := strings.ToLower(repoName(repo))
	if org != "" {
		name = strings.TrimPrefix(name, strings.ToLower(org)+"_")
	}
	for loc := packagingRe.FindStringIndex(name); loc != nil; loc = packagingRe.FindStringIndex(name) {
		name = name[:loc[0]]
	}
	return name
}

// thirdPartyOrigin rend le modèle officiel dont repo est une variante publiée par un
// tiers (affinage, distillation, abliteration…), "" pour l'éditeur d'origine, une simple
// quantification ou une filiation illisible. Deux signaux : la chaîne base_model (au
// plus 4 maillons) remonte à une autre organisation ; ou le nom diffère de celui du
// modèle qu'il dit quantifier.
func thirdPartyOrigin(repo string, parentOf func(string) (relation, parent string, ok bool, err error)) string {
	rel, parent, ok, err := parentOf(repo)
	if err != nil || !ok {
		return ""
	}
	model := repo
	if rel == "quantized" || rel == "" {
		model = parent
	}
	chain, next, has := []string{model}, parent, true
	if model != repo {
		if _, next, has, err = parentOf(model); err != nil {
			return ""
		}
	}
	for has && len(chain) < 4 {
		chain = append(chain, next)
		if len(chain) < 4 {
			if _, next, has, err = parentOf(next); err != nil {
				return ""
			}
		}
	}
	root := repoOrg(chain[len(chain)-1])
	if repoOrg(repo) == root {
		return ""
	}
	official := ""
	for _, r := range chain {
		if repoOrg(r) == root {
			official = r
			break
		}
	}
	if repoOrg(model) != root || bareName(repo, repoOrg(model)) != bareName(model, "") {
		return official
	}
	return ""
}

// Alternatives propose jusqu'à trois dépôts de la même famille (puis de celle du modèle
// de base déclaré) qui ont un quant recommandé par recommend. Au plus 8 dépôts distincts
// évalués : un par (base, taille arrondie, actifs), deux si de la même taille que le
// modèle analysé ; moins de 0,5 milliard exclu. Ordre : paramètres décroissants, une
// heuristique de capacité, pas un classement de qualité (CAL-21).
//
// ponytail: sans évaluation locale (CAL-20 non portée), seul le nombre de paramètres
// ordonne les candidats.
func Alternatives(ctx context.Context, c *hf.Client, repo string, a *Analysis, recommend func(repo string, files []hf.File) []Quant) []Alternative {
	stem := FamilyStem(repo)
	if stem == "" {
		return nil
	}
	hits, _ := c.SearchFamily(ctx, stem)
	for _, h := range hits {
		if h.ID == repo {
			if bs := FamilyStem(h.Base); bs != "" && bs != stem {
				more, _ := c.SearchFamily(ctx, bs)
				hits = append(hits, more...)
			}
			break
		}
	}
	type key struct {
		base         string
		size, active float64
	}
	counts, seen := map[key]int{}, map[string]bool{repo: true}
	var cands []Alternative
	for _, h := range hits {
		p, act := hitSize(h)
		if seen[h.ID] || p < 5e8 {
			continue
		}
		same := a != nil && math.Abs(p-float64(a.Params)) <= 0.05*float64(a.Params) && (act > 0) == a.MoE
		base := h.Base
		if base == "" {
			base = FamilyStem(h.ID)
		}
		k, limit := key{base, math.Round(p / 1e9), act}, 1
		if same {
			limit = 2
		}
		if counts[k] >= limit {
			continue
		}
		counts[k]++
		seen[h.ID] = true
		cands = append(cands, Alternative{Repo: h.ID, Params: p, Active: act})
		if len(cands) == 8 {
			break
		}
	}
	var wg sync.WaitGroup
	for i := range cands {
		wg.Add(1)
		go func() {
			defer wg.Done()
			files, err := c.Files(ctx, cands[i].Repo)
			if err != nil {
				return // un dépôt illisible n'est juste pas proposé
			}
			for _, q := range recommend(cands[i].Repo, files) {
				if q.Recommended {
					cands[i].Pick = q
				}
			}
		}()
	}
	wg.Wait()
	var out []Alternative
	for _, cd := range cands {
		if cd.Pick.Recommended {
			out = append(out, cd)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Params > out[j].Params })
	out = out[:min(3, len(out))]
	// Filiation lue en parallèle, une seule fois par dépôt.
	type lineage struct {
		rel, parent string
		ok          bool
		err         error
	}
	var mu sync.Mutex
	cache := map[string]lineage{}
	parentOf := func(r string) (string, string, bool, error) {
		mu.Lock()
		l, hit := cache[r]
		mu.Unlock()
		if !hit {
			l.rel, l.parent, l.ok, l.err = c.BaseModel(ctx, r)
			mu.Lock()
			cache[r] = l
			mu.Unlock()
		}
		return l.rel, l.parent, l.ok, l.err
	}
	for i := range out {
		wg.Add(1)
		go func() { defer wg.Done(); out[i].DerivedFrom = thirdPartyOrigin(out[i].Repo, parentOf) }()
	}
	wg.Wait()
	return out
}

// placement : « tout en VRAM », ou la part lue en RAM et la vitesse estimée.
func placement(q Quant) string {
	switch {
	case q.FullGPU:
		return "tout en VRAM"
	case q.RAMShare == nil || q.TPS == nil:
		return "placement à vérifier"
	}
	return fmt.Sprintf("~%d %% lu en RAM, ~%.1f t/s estimés", max(1, int(math.Round(*q.RAMShare*100))), *q.TPS)
}

// AlternativesText : une ligne par alternative, choisie par sa lettre ; "" sans
// alternative.
func AlternativesText(alts []Alternative) string {
	if len(alts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Autres candidats à comparer sur cette machine (réponds par la lettre pour voir leurs quants) :\n")
	for i, a := range alts {
		kind := fmt.Sprintf("dense %.1fB", a.Params/1e9)
		if a.Active > 0 {
			kind = fmt.Sprintf("MoE %.1fB (%gB actifs)", a.Params/1e9, a.Active/1e9)
		}
		label := a.Pick.Label
		if label == "" {
			label = a.Pick.Filename
		}
		fmt.Fprintf(&b, "%c. %s : %s, %s %.1f Go, %s", 'a'+i, a.Repo, kind, label, float64(a.Pick.SizeMB)/1024, placement(a.Pick))
		if a.DerivedFrom != "" {
			b.WriteString(", dérivé tiers de " + a.DerivedFrom)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// letterIndex : rang d'une réponse d'une seule lettre (a = 0), -1 sinon.
func letterIndex(msg string) int {
	if s := strings.ToLower(strings.TrimSpace(msg)); len(s) == 1 && s[0] >= 'a' && s[0] <= 'z' {
		return int(s[0] - 'a')
	}
	return -1
}
