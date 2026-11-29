package calib

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// Sonde mesure un modèle : chargements, isolation du cache, vérification finale.
type Sonde interface {
	Prober
	Isolation() (first, back int, err error)
	VerifyCache(ctx int) (CacheCheck, error)
}

// Options d'une calibration (installeur et /rebench).
type Options struct {
	Root       string // racine de données : var/bench y vit
	Model      config.Local
	Server     config.Server
	HW         runtime.Hardware
	LoadMode   bool
	RAMTotalMB int
	WeightsMB  int    // poids du modèle ; 0 = tailles des fichiers
	Port       int    // port de la sonde, 8131 par défaut
	Source     string // « go-loom setup » ou « /rebench »
	TimeBudget time.Duration
	Say        func(string)
	Sonde      func(config.Local) Sonde // nil = vrai llama-server
}

// Change est un réglage que la mesure propose de modifier (CAL-50).
type Change struct {
	Key      string
	Old, New any
	Text     string
}

// Outcome est le résultat d'une calibration.
type Outcome struct {
	Precheck      string // faisable, incertain, impossible
	Unknowns      []string
	Isolation     *bool
	IsolationText string
	Calib         Result
	Cache         *CacheCheck
	Changes       []Change
	Verdict       []string
	Archive       string
	Err           string // échec, configuration inchangée
}

// recurrentArchs : formule de l'état récurrent vérifiée contre un journal llama.cpp.
var recurrentArchs = map[string]bool{"qwen35": true, "qwen35moe": true, "qwen3next": true}

// Unknowns liste ce qui rend une estimation mémoire incertaine (CAL-27).
func Unknowns(ggufPath, mmprojPath string) []string {
	f, err := gguf.Open(ggufPath)
	if err != nil {
		return []string{"en-tête illisible (" + err.Error() + ")"}
	}
	m, w := f.Meta(), f.Weights()
	var u []string
	add := func(cond bool, s string) {
		if cond {
			u = append(u, s)
		}
	}
	add(w == nil, "catalogue des tenseurs absent")
	add(m.SplitCount > 1 || len(hf.Parts(filepath.Base(ggufPath))) > 1, "GGUF en plusieurs parties (catalogue partiel)")
	if w != nil {
		add(m.Layers > 0 && len(w.PerLayer) != m.Layers, "nombre de couches listées différent de block_count")
		add(len(w.AttentionLayers) == 0 && len(w.RecurrentLayers) < m.Layers, "couches d'attention inconnues")
	}
	add(m.HeadCountKV == 0 && m.KeyLength == 0, "dimensions KV inconnues (forfait de 150 000 octets par token)")
	add(m.SlidingWindow > 0 && m.PatternEvery == 0 && m.PatternLayers == nil, "fenêtre glissante sans motif")
	add(m.KeyLengthMLA > 0 || m.KVLoraRank > 0, "MLA")
	add(m.SharedKVLayers > 0, "KV partagé entre couches")
	add(m.KeyLengthSWA > 0 || m.ValueLengthSWA > 0, "têtes SWA dédiées")
	add(m.HeadCountKVArray, "head_count_kv par couche")
	add(m.Recurrent && !recurrentArchs[m.Architecture], "état récurrent d'une architecture non vérifiée ("+m.Architecture+")")
	add(m.Recurrent && m.SSMStateSize == 0 && m.WKVHeadSize == 0 && m.ShortconvLCache == 0, "état récurrent sans dimensions")
	if mmprojPath != "" {
		_, err := os.Stat(mmprojPath)
		add(err != nil, "projecteur de taille inconnue")
	}
	return u
}

func fileMB(paths ...string) int {
	var n int64
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil {
			n += fi.Size()
		}
	}
	return int(n >> 20)
}

func weightsPath(dir, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(dir, filepath.FromSlash(name))
}

// precheck estime si un démarrage tient, avant tout chargement (CAL-31).
//
// ponytail: le verdict « hors_budget » (aucun placement au plancher, comptabilité de
// la sonde de placement) n'est pas porté ; seuls impossible, incertain et faisable.
func precheck(o Options) (verdict, why string, unknowns []string) {
	m := o.Model
	model := weightsPath(m.Dir, m.Filename)
	if _, err := gguf.Open(model); err != nil {
		return "impossible", "GGUF rejeté : " + err.Error(), nil
	}
	mmproj := ""
	if m.Mmproj != "" {
		mmproj = weightsPath(m.Dir, m.Mmproj)
		if _, err := gguf.Open(mmproj); err != nil {
			return "impossible", "projecteur absent ou rejeté : " + err.Error(), nil
		}
	}
	unknowns = Unknowns(model, mmproj)
	weights := o.WeightsMB
	if weights == 0 {
		var files []string
		for _, p := range hf.Parts(m.Filename) {
			files = append(files, weightsPath(m.Dir, p))
		}
		weights = fileMB(files...)
	}
	if mmproj != "" {
		weights += fileMB(mmproj)
	}
	if o.HW.Discrete && o.RAMTotalMB > 0 && o.HW.TotalMB > 0 && weights > o.HW.TotalMB+o.RAMTotalMB {
		return "impossible", fmt.Sprintf("démarrage impossible : poids %d Mo > VRAM %d Mo + RAM %d Mo", weights, o.HW.TotalMB, o.RAMTotalMB), unknowns
	}
	if len(unknowns) > 0 {
		return "incertain", "précontrôle incertain : " + strings.Join(unknowns, ", "), unknowns
	}
	return "faisable", "", unknowns
}

func (o Options) sonde(m config.Local) Sonde {
	if o.Sonde != nil {
		return o.Sonde(m)
	}
	return &ServerProbe{Model: m, Server: o.Server, HW: o.HW, LoadMode: o.LoadMode, Port: o.Port}
}

// Run calibre le modèle tel qu'il est configuré : précontrôle, isolation, pente et
// vitesse, vérification du cache ; archive le compte rendu, réussi ou non. Rien n'est
// écrit dans la configuration : Apply le fait après confirmation (CAL-50).
//
// ponytail: la comparaison des placements, des couples de batchs et des threads
// (CAL-32, CAL-34 à CAL-37, CAL-41) n'est pas portée : la calibration mesure les
// flags actuels de l'exécutant, comme le repli de CAL-37.
func Run(o Options) Outcome {
	say := o.Say
	if say == nil {
		say = func(string) {}
	}
	if o.TimeBudget == 0 {
		o.TimeBudget = 900 * time.Second
	}
	m := o.Model
	model := weightsPath(m.Dir, m.Filename)
	bin := m.ServerBin
	if bin == "" {
		bin = o.Server.Bin
	}
	var out Outcome
	payload := map[string]any{"source": o.Source, "gguf": model, "server_bin": bin, "materiel": o.HW,
		"flags": (&ServerProbe{Model: m, Server: o.Server, HW: o.HW, LoadMode: o.LoadMode, Port: o.Port}).Args(max(m.Context, o.Server.Context))}
	if f, err := gguf.Open(model); err == nil {
		payload["profil"] = f.Meta()
	}
	finish := func(step, err string) Outcome {
		payload["etape"] = step
		if err != "" {
			out.Err = err
			payload["echec"] = map[string]any{"etape": step, "erreur": err}
		}
		payload["verdict_texte"] = strings.Join(out.Verdict, "\n")
		var aerr error
		if out.Archive, aerr = Archive(filepath.Join(o.Root, "var", "bench"), m.ID, payload, time.Now()); aerr != nil {
			say("[attention] archive du bench non écrite (" + aerr.Error() + ").")
		} else {
			say("archive : " + out.Archive)
		}
		return out
	}

	var why string
	out.Precheck, why, out.Unknowns = precheck(o)
	say("précontrôle : " + out.Precheck + " " + why)
	if out.Precheck == "impossible" {
		return finish("précontrôle", "[échec] "+why)
	}

	meta := gguf.Meta{}
	if f, err := gguf.Open(model); err == nil {
		meta = f.Meta()
	}
	say("isolation du cache : sonde A, B, A…")
	if first, back, err := o.sonde(m).Isolation(); err != nil {
		out.IsolationText = "illisible (réglage inchangé) : " + err.Error()
	} else {
		needed := IsolationNeeded(first, back, meta.Recurrent)
		out.Isolation = &needed
		out.IsolationText = IsolationText(&needed, first, back)
		m.CacheIsolation = needed
		payload["isolation"] = map[string]any{"first": first, "back": back, "needed": needed, "texte": out.IsolationText}
	}
	say("isolation : " + out.IsolationText)

	topo := Topology(meta.ExpertCount, o.HW.GPU, o.HW.TotalMB)
	budget := Budget(topo, o.HW.TotalMB, o.RAMTotalMB, o.Server.HeadroomMB, o.HW.GPU && !o.HW.Discrete)
	sonde := o.sonde(m)
	res, err := Calibrate(sonde, meta.ContextLength, topo, budget, o.TimeBudget, say)
	out.Calib = res
	payload["calibration"] = res
	if err != nil {
		return finish("calibration", err.Error())
	}
	say(fmt.Sprintf("contexte : %d (%s)", res.Context, res.Mechanism))
	if c, err := sonde.VerifyCache(res.Context); err == nil {
		out.Cache = &c
		payload["cache"] = map[string]any{"first": c.First, "back": c.Back, "annex_slot": c.AnnexSlot, "slots": c.Slots, "reused": c.Reused, "texte": c.Text()}
	} else {
		say("vérification du cache illisible : " + err.Error())
	}

	old := o.Model.Context
	if old == 0 {
		old = o.Server.Context
	}
	if res.Context != old {
		kind := "amélioration"
		if res.Context < old {
			kind = "RÉDUCTION (l'actuel déborde le budget mesuré)"
		}
		out.Changes = append(out.Changes, Change{"context", old, res.Context, fmt.Sprintf("contexte %d → %d (%s)", old, res.Context, kind)})
	}
	if out.Isolation != nil && *out.Isolation != o.Model.CacheIsolation {
		out.Changes = append(out.Changes, Change{"cache_isolation", o.Model.CacheIsolation, *out.Isolation, fmt.Sprintf("cache_isolation %v → %v (%s)", o.Model.CacheIsolation, *out.Isolation, out.IsolationText)})
	}
	for _, c := range out.Changes {
		out.Verdict = append(out.Verdict, c.Text)
	}
	if len(out.Changes) == 0 {
		missing := []string{"placement non comparé (sonde de placement non portée)"}
		if !res.Valid {
			missing = append(missing, "contexte non validé en vitesse")
		}
		if out.Cache == nil || out.Cache.Reused == nil || !*out.Cache.Reused {
			missing = append(missing, "cache non réutilisé ou illisible")
		}
		out.Verdict = append(out.Verdict, "rien à changer d'après les mesures disponibles (manque : "+strings.Join(missing, ", ")+").")
	}
	if n := len(res.Speeds); n > 0 {
		out.Verdict = append(out.Verdict, UsageVerdict(res.Speeds[0].TG, res.Speeds[0].PP)...)
	}
	payload["verdict"] = out.Changes
	return finish("calibration", "")
}

// Apply écrit dans le model.toml le contexte calibré (toujours) et l'isolation si elle
// change, chaque groupe sous un seul commentaire, puis note l'application dans
// l'archive ; effet au prochain chargement du modèle (CAL-44, CAL-50).
func Apply(o Options, out Outcome) error {
	if out.Err != "" {
		return fmt.Errorf("calibration en échec : rien à appliquer")
	}
	path := filepath.Join(o.Model.Dir, "model.toml")
	d, err := config.ReadDoc(path)
	if err != nil {
		return err
	}
	applied := map[string]any{"context": out.Calib.Context}
	d.SetGroup("context calibré par go-loom (pente mesurée) — "+out.Calib.Mechanism, "context calibré", config.Field{Key: "context", Value: out.Calib.Context})
	for _, c := range out.Changes {
		if c.Key == "cache_isolation" {
			d.SetGroup("cache_isolation sondé par le bench (A -> pollution -> A) — "+out.IsolationText, "cache_isolation sondé", config.Field{Key: "cache_isolation", Value: c.New})
			applied["cache_isolation"] = c.New
		}
	}
	if err := d.WriteFile(path); err != nil {
		return err
	}
	if out.Archive != "" && !NoteApplication(out.Archive, applied, time.Now()) {
		return fmt.Errorf("configuration appliquée, annotation de l'archive échouée")
	}
	return nil
}
