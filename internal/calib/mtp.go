package calib

import (
	"cmp"
	"fmt"
	"math"
	"strings"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/kv"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// Tête MTP : réglage essayé et gain exigé. 3 tokens proposés, seuil 0,6 : le meilleur
// réglage relevé sur Qwen4-35B (README, décembre 2026).
const (
	mtpDraft    = 3
	mtpPMin     = 0.6
	mtpGainPct  = 10.0 // sous ce gain de génération, la tête ne vaut pas sa mémoire ni son prefill
	usageTokens = 128  // générés par tâche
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

// MTPResult : génération sans puis avec la tête MTP sur des tâches réelles, et la décision.
type MTPResult struct {
	Draft        int     `json:"mtp_draft"`
	PMin         float64 `json:"mtp_p_min"`
	Elected      bool    `json:"retenu"`
	WithoutTG    float64 `json:"sans_ts,omitempty"`
	WithTG       float64 `json:"avec_ts,omitempty"`
	GainPct      float64 `json:"gain_pct,omitempty"`
	WithoutTasks []Usage `json:"sans,omitempty"`
	WithTasks    []Usage `json:"avec,omitempty"`
	Mechanism    string  `json:"mecanisme"`
}

// compareMTP : la tête MTP du modèle vaut-elle le coup sur cette machine ? Mesurée sur le
// placement élu pl, au réglage du model.toml s'il en pose un, retenue à partir de
// mtpGainPct de génération. Estimation mémoire sûre et dépassée : rien n'est lancé.
//
// ponytail: un seul aller par configuration ; une machine chargée peut fausser un gain
// proche du seuil, alterner sans/avec/sans/avec si ça se voit.
func compareMTP(o Options, m config.Local, f *gguf.File, pl Placement, incertain bool, say func(string)) MTPResult {
	on := o.Model.MTPDraft > 0
	r := MTPResult{Draft: mtpDraft, PMin: mtpPMin}
	if on {
		r.Draft, r.PMin = o.Model.MTPDraft, o.Model.MTPPMin
	}
	without, with := m, m
	without.MTPDraft, without.MTPPMin = 0, 0
	with.MTPDraft, with.MTPPMin = r.Draft, r.PMin
	limit := 0
	if f != nil {
		limit = f.Meta().ContextLength
	}
	useful := usefulContext(m.Context, o.Server.Context, limit)
	if !incertain {
		slots := kv.Slots(o.Server.NParallel, m.CacheIsolation)
		if ok, why := o.planInput(f, with, useful, slots, kvBPE(o.HW), checkpointsPerSlot(m, o.Server), nil).fits(pl); !ok {
			r.Mechanism = "non retenue, non mesurée : ne tient pas en mémoire au contexte utile, " + why
			return r
		}
	}
	ctx := min(quickRung, useful)
	// Une ligne : le mécanisme finit dans un commentaire du model.toml.
	line := func(err error) string { return strings.Join(strings.Fields(err.Error()), " ") }
	say(fmt.Sprintf("tête MTP : génération sans elle, sur du code et de la prose, à ctx %d…", ctx))
	var err error
	if r.WithoutTasks, err = o.sonde(without).Usage(ctx); err != nil {
		r.Elected, r.Mechanism = on, "non comparée, réglage inchangé (mesure sans elle en échec : "+line(err)+")"
		return r
	}
	say("tête MTP : les mêmes tâches avec elle…")
	if r.WithTasks, err = o.sonde(with).Usage(ctx); err != nil {
		r.Mechanism = "non retenue, échec avec elle : " + line(err)
		return r
	}
	r.WithoutTG, r.WithTG = usageTG(r.WithoutTasks), usageTG(r.WithTasks)
	r.GainPct = math.Round((r.WithTG/cmp.Or(r.WithoutTG, r.WithTG)-1)*1000) / 10
	r.Elected = r.GainPct >= mtpGainPct
	var tasks []string
	for i, u := range r.WithTasks {
		tasks = append(tasks, fmt.Sprintf("%s %+.0f %%", u.Task, (u.TG/r.WithoutTasks[i].TG-1)*100))
	}
	verdict := fmt.Sprintf("non retenue, sous les %g %% exigés", mtpGainPct)
	if r.Elected {
		verdict = "retenue"
	}
	r.Mechanism = fmt.Sprintf("%s : génération %s → %s t/s en usage réel (%+.0f %% ; %s)", verdict, num(r.WithoutTG), num(r.WithTG), r.GainPct, strings.Join(tasks, ", "))
	return r
}
