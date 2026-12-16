package calib

import (
	"fmt"
	"math"
	"strings"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/kv"
)

// Tête MTP : réglage essayé et gain exigé. 3 tokens proposés, seuil 0,6 : le meilleur
// réglage relevé sur Qwen4-35B (README, décembre 2026).
const (
	mtpDraft   = 3
	mtpPMin    = 0.6
	mtpGainPct = 10.0 // sous ce gain de génération, la tête ne vaut pas sa mémoire ni son prefill
)

// MTPResult : génération sans et avec la tête MTP en usage réel, et la décision.
type MTPResult struct {
	Draft     int      `json:"mtp_draft"`
	PMin      float64  `json:"mtp_p_min"`
	Elected   bool     `json:"retenu"`
	WithoutTG float64  `json:"sans_ts,omitempty"`
	WithTG    float64  `json:"avec_ts,omitempty"`
	GainPct   float64  `json:"gain_pct,omitempty"`
	Without   *realRun `json:"sans,omitempty"`
	With      *realRun `json:"avec,omitempty"`
	Mechanism string   `json:"mecanisme"`
}

// compareMTP : la tête MTP du modèle vaut-elle le coup sur cette machine ? Jugée sur le
// placement élu pl, au réglage du model.toml s'il en pose un. Absente, elle doit
// rapporter mtpGainPct ; déjà active, elle reste sauf si elle ralentit. known : le
// placement élu déjà mesuré dans l'état actuel (playoff), nil sinon. Tête absente et
// estimation mémoire sûre dépassée : rien n'est lancé.
func compareMTP(o Options, m config.Local, f *gguf.File, pl Placement, known *realRun, incertain bool, say func(string)) MTPResult {
	on := o.Model.MTPDraft > 0
	r := MTPResult{Draft: mtpDraft, PMin: mtpPMin}
	if on {
		r.Draft, r.PMin = o.Model.MTPDraft, o.Model.MTPPMin
	}
	off, with := &realRun{Key: "sans tête MTP", M: m}, &realRun{Key: "avec tête MTP", M: m}
	off.M.MTPDraft, off.M.MTPPMin = 0, 0
	with.M.MTPDraft, with.M.MTPPMin = r.Draft, r.PMin
	champ, chal, gain := off, with, mtpGainPct
	if on {
		champ, chal, gain = with, off, 0
	}
	if known != nil {
		champ.Passes = known.Passes
	}
	limit := 0
	if f != nil {
		limit = f.Meta().ContextLength
	}
	useful := usefulContext(m.Context, o.Server.Context, limit)
	if !on && !incertain {
		slots := kv.Slots(o.Server.NParallel, m.CacheIsolation)
		if ok, why := o.planInput(f, with.M, useful, slots, kvBPE(o.HW), checkpointsPerSlot(m, o.Server), nil).fits(pl); !ok {
			r.Mechanism = "non retenue, non mesurée : ne tient pas en mémoire au contexte utile, " + why
			return r
		}
	}
	won, _ := o.challenge(champ, chal, gain, min(quickRung, useful), say)
	r.Without, r.With = off, with
	switch {
	case off.Err != "":
		r.Elected, r.Mechanism = on, "non comparée, réglage inchangé (échec sans elle : "+off.Err+")"
		return r
	case with.Err != "":
		r.Mechanism = "non retenue, échec avec elle : " + with.Err
		return r
	}
	r.Elected = won != on
	r.WithoutTG, r.WithTG = off.tg(), with.tg()
	r.GainPct = math.Round((r.WithTG/r.WithoutTG-1)*1000) / 10
	verdict := "retenue"
	switch {
	case on && r.Elected:
		verdict = "conservée"
	case on:
		verdict = "retirée, plus lente avec elle"
	case !r.Elected && r.GainPct < mtpGainPct:
		verdict = fmt.Sprintf("non retenue, sous les %g %% exigés", mtpGainPct)
	case !r.Elected:
		verdict = "non retenue, gain non confirmé d'un passage à l'autre"
	}
	var tasks []string
	for i, u := range with.Passes[0] {
		one := func(q *realRun) float64 {
			var us []Usage
			for _, p := range q.Passes {
				us = append(us, p[i])
			}
			return usageTG(us)
		}
		tasks = append(tasks, fmt.Sprintf("%s %+.0f %%", u.Task, (one(with)/one(off)-1)*100))
	}
	r.Mechanism = fmt.Sprintf("%s : génération %s → %s t/s en usage réel (%+.0f %% ; %s)", verdict, num(r.WithoutTG), num(r.WithTG), r.GainPct, strings.Join(tasks, ", "))
	return r
}
