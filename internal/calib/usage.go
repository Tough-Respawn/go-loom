package calib

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// Usage réel : seul juge d'un changement de réglage. Un passage varie jusqu'à 16 % d'un
// lancement à l'autre (Qwen4, experts sur CPU, 2026-12-16) : sous sureGainPct, un gain
// doit se retrouver à un second passage.
const (
	usageTokens = 128 // générés par tâche
	sureGainPct = 20.0
)

// usageCode : fichier donné aux tâches de code.
const usageCode = `package stock

import "fmt"

type Article struct {
	Ref   string
	Qty   int
	Price float64
}

type Stock struct {
	items map[string]Article
}

func New() *Stock { return &Stock{items: map[string]Article{}} }

func (s *Stock) Add(a Article) {
	old, ok := s.items[a.Ref]
	if ok {
		a.Qty += old.Qty
	}
	s.items[a.Ref] = a
}

func (s *Stock) Remove(ref string, n int) error {
	a, ok := s.items[ref]
	if !ok || a.Qty < n {
		return fmt.Errorf("stock insuffisant : %s", ref)
	}
	a.Qty -= n
	s.items[ref] = a
	return nil
}
`

// usageTasks : ce que go-loom fait vraiment. Une phrase répétée, que la tête MTP devine
// presque toujours, surestimerait le gain.
var usageTasks = []struct{ Name, Prompt string }{
	{"code", "Écris les tests Go, en table, de ce fichier. Réponds par le code seul.\n\n" + usageCode},
	{"réécriture", "Réécris ce fichier en entier en ajoutant une méthode Total qui rend la valeur du stock. Réponds par le code seul.\n\n" + usageCode},
	{"prose", "Explique en français, en plusieurs paragraphes et sans code, comment fonctionne un cache et quand il devient un problème."},
}

// Usage : génération relevée sur une tâche réelle.
type Usage struct {
	Task     string  `json:"tache"`
	Tokens   int     `json:"tokens"`
	TG       float64 `json:"tg_ts"`
	Draft    int     `json:"mtp_proposes,omitempty"`
	Accepted int     `json:"mtp_acceptes,omitempty"`
}

// usageTG : tokens générés sur temps total, toutes tâches comprises.
func usageTG(us []Usage) float64 {
	n, s := 0.0, 0.0
	for _, u := range us {
		n += float64(u.Tokens)
		s += float64(u.Tokens) / u.TG
	}
	if s == 0 {
		return 0
	}
	return math.Round(n/s*10) / 10
}

// Usage : serveur neuf au contexte ctx, warmup jetable, puis les tâches réelles par le
// point d'entrée de discussion, aux réglages de l'exécutant.
func (p *ServerProbe) Usage(ctx int) ([]Usage, error) {
	s, err := p.start(p.Model, ctx)
	if err != nil {
		return nil, err
	}
	defer p.stop(s)
	if _, err := p.completion(strings.Repeat(phrase, 40), 16, false, -1); err != nil {
		return nil, err
	}
	var out []Usage
	for _, t := range usageTasks {
		body := runtime.LocalExtra()
		body["messages"] = []map[string]string{{"role": "user", "content": t.Prompt}}
		body["max_tokens"], body["ignore_eos"], body["seed"], body["cache_prompt"] = usageTokens, true, 1, false
		body["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		var r struct {
			Timings timings `json:"timings"`
		}
		if err := p.post("/v1/chat/completions", body, &r); err != nil {
			return nil, err
		}
		if r.Timings.TG <= 0 || r.Timings.PredictedN <= 0 {
			return nil, fmt.Errorf("débit illisible (%s)", t.Name)
		}
		out = append(out, Usage{t.Name, r.Timings.PredictedN, r.Timings.TG, r.Timings.DraftN, r.Timings.Accepted})
	}
	return out, nil
}

// realRun : une configuration complète et ses passages en usage réel.
type realRun struct {
	Key    string       `json:"key,omitempty"`
	M      config.Local `json:"-"`
	Passes [][]Usage    `json:"passages,omitempty"`
	Err    string       `json:"echec,omitempty"`
}

func (r *realRun) tg() float64 { return usageTG(slices.Concat(r.Passes...)) }

// pass : n-ième passage de r en usage réel au contexte ctx, s'il n'est pas déjà fait.
func (o Options) pass(r *realRun, n, ctx int, say func(string)) {
	if r.Err != "" || len(r.Passes) >= n {
		return
	}
	say(fmt.Sprintf("usage réel (code, réécriture, prose) à ctx %d, passage %d : %s…", ctx, n, r.Key))
	us, err := o.sonde(r.M).Usage(ctx)
	if err != nil { // une ligne : le texte finit dans un commentaire du model.toml
		r.Err = strings.Join(strings.Fields(err.Error()), " ")
		return
	}
	r.Passes = append(r.Passes, us)
}

// challenge : chal remplace-t-il champ ? Un gain positif mais sous sureGainPct est
// remesuré. Il faut minGain % au total, et que le pire passage de chal batte le meilleur
// de champ : au moindre doute, champ reste. Un champ qui ne tourne pas perd contre tout
// chal qui tourne.
func (o Options) challenge(champ, chal *realRun, minGain float64, ctx int, say func(string)) (won bool, gain float64) {
	for n := 1; n == 1 || n == 2 && gain > 0 && gain < sureGainPct; n++ {
		o.pass(champ, n, ctx, say)
		o.pass(chal, n, ctx, say)
		if champ.Err != "" || chal.Err != "" {
			return champ.Err != "" && chal.Err == "", 0
		}
		gain = math.Round((chal.tg()/champ.tg()-1)*1000) / 10
	}
	worst, best := math.Inf(1), 0.0
	for _, p := range chal.Passes {
		worst = min(worst, usageTG(p))
	}
	for _, p := range champ.Passes {
		best = max(best, usageTG(p))
	}
	return gain >= minGain && worst > best, gain
}

// playoff : finalistes départagés en usage réel, chacun en configuration complète, tête
// MTP du model.toml comprise ; finals[0] est la base. Un passage chacun, puis le meilleur
// des autres doit battre la base (challenge), gardée au moindre doute. Écrit l'élu dans r
// et rend le récit ; false : rien n'a tourné.
func (o Options) playoff(r *PlacementResult, m config.Local, finals []Placement, useful int, say func(string)) (string, bool) {
	m.MTPDraft, m.MTPPMin = o.Model.MTPDraft, o.Model.MTPPMin
	ctx := min(quickRung, useful)
	chal := 0
	for i, p := range finals {
		run := &realRun{Key: p.Key(), M: p.model(m)}
		if p.Threads != 0 {
			run.Key += fmt.Sprintf("@t%d", p.Threads)
		}
		r.Usage = append(r.Usage, run)
		o.pass(run, 1, ctx, say)
		if i > 0 && run.Err == "" && (chal == 0 || run.tg() > r.Usage[chal].tg()) {
			chal = i
		}
	}
	base, best, story := r.Usage[0], 0, finals[0].Key()+" gardé"
	if chal > 0 {
		c := r.Usage[chal]
		won, gain := o.challenge(base, c, marginPct, ctx, say)
		verdict := "non retenu"
		if won {
			best, verdict = chal, "adopté"
		}
		story = c.Key + " " + verdict
		if base.Err == "" && c.Err == "" {
			s := ""
			if len(c.Passes) > 1 {
				s = "s"
			}
			story += fmt.Sprintf(" : %s t/s contre %s pour %s (%+.0f %%, %d passage%s)", num(c.tg()), num(base.tg()), base.Key, gain, len(c.Passes), s)
			if won {
				r.GainPct = &gain
			}
		}
	}
	for i, x := range r.Usage {
		switch {
		case x.Err != "":
			story += " ; " + x.Key + " ne tourne pas (" + x.Err + ")"
		case i > 0 && i != chal:
			story += " ; " + x.Key + " " + num(x.tg()) + " t/s"
		}
	}
	if r.Usage[best].Err != "" {
		return story, false
	}
	e := finals[best]
	r.Elected, r.real = &e, r.Usage[best]
	if best == 0 {
		r.GainPct = nil
	}
	return "usage réel : " + story, true
}
