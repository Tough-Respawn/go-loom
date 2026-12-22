package install

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/kv"
)

var (
	idSuffixRe = regexp.MustCompile(`(?i)[-_.]gguf$`)
	idCharsRe  = regexp.MustCompile(`[^a-z0-9._-]+`)
)

// DeriveID propose l'id d'un modèle depuis son dépôt : dernier segment en minuscules,
// suffixe `-gguf` retiré, caractères hors `[a-z0-9._-]` remplacés par `-` (CAL-22).
func DeriveID(repo string) string {
	name := strings.ToLower(repo[strings.LastIndexByte(repo, '/')+1:])
	name = idSuffixRe.ReplaceAllString(name, "")
	name = strings.Trim(idCharsRe.ReplaceAllString(name, "-"), "-.")
	if name == "" {
		return "modele"
	}
	return name
}

// WriteModelTOML écrit le model.toml minimal AVANT le téléchargement (une coupure se
// reprend au premier lancement) et un profile.md vide (CAL-22).
// modelDoc : model.toml minimal d'avant téléchargement (CAL-22).
func modelDoc(repo, filename string, sizeMB int, mmproj string) *config.Doc {
	d := config.ParseDoc("# Généré par /add-model — ajuste librement (schéma : MOD-03 de la spec).")
	d.Set("repo", repo)
	d.Set("filename", filename)
	d.Set("size_mb", sizeMB)
	if mmproj != "" {
		d.Set("mmproj_filename", mmproj)
	}
	return d
}

func WriteModelTOML(dir, repo, filename string, sizeMB int, mmproj string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := modelDoc(repo, filename, sizeMB, mmproj).WriteFile(filepath.Join(dir, "model.toml")); err != nil {
		return err
	}
	stub := filepath.Join(dir, "profile.md")
	if _, err := os.Stat(stub); err != nil {
		return os.WriteFile(stub, nil, 0o644)
	}
	return nil
}

// Finalize complète le model.toml depuis l'en-tête du GGUF téléchargé : n_layers,
// cpu_moe pour un MoE (défaut sûr, non mesuré), cache_isolation pour une mémoire
// récurrente, context calculé pour la machine. GGUF illisible : model.toml inchangé (CAL-24).
func Finalize(dir, ggufPath string, m Machine) (gguf.Meta, bool) {
	f, err := gguf.Open(ggufPath)
	if err != nil {
		return gguf.Meta{}, false
	}
	meta := f.Meta()
	path := filepath.Join(dir, "model.toml")
	d, err := config.ReadDoc(path)
	if err != nil {
		return meta, false
	}
	if meta.Layers > 0 {
		d.Set("n_layers", meta.Layers)
	}
	if meta.ExpertCount > 0 && !d.Has("cpu_moe") {
		// Sûr mais non mesuré : la sonde de placement peut l'inverser (Ornith
		// 2026-10-09 : tout-GPU +19 % de génération).
		d.Add([]string{"placement NON mesuré : experts en RAM par défaut (sûr)", "— /rebench compare avec tout-GPU et écrit l'élu."}, "cpu_moe", true)
	}
	if meta.Recurrent && !d.Has("cache_isolation") {
		d.Add([]string{"Mémoire récurrente (en-tête GGUF) : appels annexes", "sur le slot 1, la conversation garde le slot 0."}, "cache_isolation", true)
	}
	if ctx := contextFor(f, ggufPath, m); ctx > 0 && !d.Has("context") {
		d.Add([]string{"context calculé depuis l'en-tête, non mesuré : /rebench l'affine."}, "context", ctx)
	}
	return meta, d.WriteFile(path) == nil
}

// contextFor : plus grand contexte par slot (65536, 32768, 16384) dont le cache tient à
// côté des poids, borné par la limite du modèle (CAL-24). 0 si rien ne tient ou si la
// machine est inconnue : [server] context s'applique.
//
// ponytail: un dense plus gros que la VRAM garde le repli (ses couches remplissent déjà
// la carte) ; répartir son cache couche par couche si le repli bride un tel modèle.
func contextFor(f *gguf.File, path string, m Machine) int {
	meta := f.Meta()
	for _, p := range hf.Parts(path)[1:] { // un GGUF découpé répartit ses tenseurs
		part, err := gguf.Open(p)
		if err != nil {
			return 0
		}
		f.Tensors = append(f.Tensors, part.Tensors...)
	}
	w := f.Weights()
	if w == nil {
		return 0
	}
	s := f.Summary()
	bytes := w.Total - w.Families["lazy"] // jamais sur la carte
	free, cache := m.RAMMB-m.Margin, 2.0
	if m.VRAMMB > 0 {
		free = m.VRAMMB
		if s.MoE { // cpu_moe : experts en RAM
			bytes -= w.Families["experts"]
		}
		if !w.TiedOutput {
			bytes -= w.Families["embeddings"]
		}
	}
	if m.GPU {
		cache = gpuKVBytes
	}
	free -= int(bytes >> 20)
	slots := kv.Slots(m.Slots, meta.Recurrent)
	for _, ctx := range []int{65536, 32768, 16384} {
		if meta.ContextLength > 0 {
			ctx = min(ctx, meta.ContextLength)
		}
		if reserveMB(&Analysis{Summary: s}, ctx, slots, cache, 0) <= float64(free) {
			return ctx
		}
	}
	return 0
}

// MarkUnloadable ajoute `unloadable` (première ligne de la cause, 300 caractères) :
// la découverte ignore le modèle au démarrage (CAL-25).
func MarkUnloadable(dir, cause string) error {
	first, _, _ := strings.Cut(strings.TrimSpace(cause), "\n")
	if first == "" {
		first = "refusé"
	}
	if r := []rune(first); len(r) > 300 {
		first = string(r[:300])
	}
	path := filepath.Join(dir, "model.toml")
	d, err := config.ReadDoc(path)
	if err != nil {
		return err
	}
	d.Add([]string{"Refusé par le llama-server installé : ignoré au démarrage. À retirer si", "un `server_bin` (ex. build du fork) le charge."}, "unloadable", first)
	return d.WriteFile(path)
}

var (
	probeErrRe   = regexp.MustCompile(`^\S+ E |exiting due to model loading error`)
	probeStampRe = regexp.MustCompile(`^\S+ E\s+`)
)

// ProbeLoadable : le llama-server configuré sait-il ouvrir ce GGUF ? Arrêt dès que
// l'en-tête est validé (`load_tensors: loading model tensors`, avant les poids) ou
// refusé. true = lisible ; false = refusé (cause sans horodatage) ; nil = non
// concluant (binaire absent, délai, arrêt muet) (CAL-25).
func ProbeLoadable(bin, ggufPath string, timeout time.Duration) (*bool, string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err.Error()
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err.Error()
	}
	cmd := exec.Command(filepath.FromSlash(bin), "-m", ggufPath, "--port", strconv.Itoa(port), "-c", "512", "-ngl", "0", "-lv", "4")
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		w.Close()
		r.Close()
		return nil, fmt.Sprintf("llama-server non lancé (%v)", err)
	}
	w.Close()
	var timedOut atomic.Bool
	timer := time.AfterFunc(timeout, func() { timedOut.Store(true); cmd.Process.Kill() })
	defer func() {
		timer.Stop()
		cmd.Process.Kill()
		cmd.Wait()
		r.Close()
	}()
	var errs []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.Contains(line, "load_tensors: loading model tensors") {
			t := true
			return &t, ""
		}
		if probeErrRe.MatchString(line) {
			errs = append(errs, probeStampRe.ReplaceAllString(line, ""))
			if strings.Contains(line, "exiting") || len(errs) >= 3 {
				break
			}
		}
	}
	if len(errs) > 0 {
		f := false
		return &f, errs[0]
	}
	if timedOut.Load() {
		return nil, "test de chargement trop long, non concluant"
	}
	return nil, "llama-server s'est arrêté sans diagnostic"
}

// Job télécharge les fichiers d'un modèle (parties et projecteur), puis finalise son
// model.toml et teste son chargement. La progression se lit sur le disque, ce qui
// survit à un onglet fermé (CAL-22, CAL-25).
type Job struct {
	ID, Repo, Dir string
	Files         []string // toutes les parties puis le projecteur
	TotalMB       int
	ServerBin     string
	Fetch         func(ctx context.Context, repo, name, dir string) error
	// Hold tient le garde-éveil pendant le téléchargement et rend sa libération
	// (exigence go-loom de CAL-22) ; nil = rien.
	Hold func() (release func())
	// Machine sert au contexte calculé à la finalisation ; nil = non calculé.
	Machine func() Machine

	Message string // message de fin, pour le panneau d'ajout seulement
	Mounted bool   // installé (ou test non concluant) : à monter au sélecteur
	done    atomic.Bool
}

// Done : téléchargement et finalisation terminés.
func (j *Job) Done() bool { return j.done.Load() }

// ProgressMB : Mo présents sous le dossier du modèle.
func (j *Job) ProgressMB() int { return hf.ProgressMB(j.Dir) }

// Run exécute le job jusqu'au bout (l'appelant le lance en goroutine).
func (j *Job) Run(ctx context.Context) {
	defer j.done.Store(true)
	var err error
	func() {
		if j.Hold != nil {
			defer j.Hold()()
		}
		for _, name := range j.Files {
			if err = j.Fetch(ctx, j.Repo, name, j.Dir); err != nil {
				return
			}
		}
	}()
	if err != nil {
		j.Message = fmt.Sprintf("Échec du téléchargement de « %s » :\n%v\nRelance /add-model avec le même dépôt, le même quant et le même id : le téléchargement reprend où il s'est arrêté. Ou pose le fichier à la main.", j.ID, err)
		return
	}
	model := weightsPath(j.Dir, j.Files[0])
	var m Machine
	if j.Machine != nil {
		m = j.Machine()
	}
	meta, _ := Finalize(j.Dir, model, m)
	var loadable *bool
	cause := "binaire llama-server introuvable"
	if j.ServerBin != "" {
		loadable, cause = ProbeLoadable(j.ServerBin, model, 120*time.Second)
	}
	if loadable != nil && !*loadable {
		MarkUnloadable(j.Dir, cause)
		j.Message = fmt.Sprintf("« %s » est téléchargé, mais le llama.cpp installé ne sait pas le charger :\n%s\nIl n'est pas ajouté au sélecteur (marqué non chargeable). C'est en général un format de quantification récent ou propre à un fork : choisis un autre quant, ou un build de llama.cpp qui le supporte. Pour libérer la place : /remove-model (%.1f Go).", j.ID, cause, dirGB(j.Dir))
		return
	}
	var extras []string
	if meta.Layers > 0 {
		extras = append(extras, fmt.Sprintf("%d couches", meta.Layers))
	}
	if meta.ExpertCount > 0 {
		extras = append(extras, "MoE détecté -> cpu_moe = true")
	}
	if meta.NextN > 0 {
		extras = append(extras, "tête MTP -> /rebench mesure si elle accélère la génération")
	}
	det := ""
	if len(extras) > 0 {
		det = " (" + strings.Join(extras, ", ") + ")"
	}
	j.Message = fmt.Sprintf("Modèle « %s » installé%s — disponible dans le sélecteur.", j.ID, det)
	if loadable == nil {
		j.Message += "\n(test de chargement non concluant : " + cause + ")"
	}
	j.Mounted = true
}

// weightsPath : fichier de poids relatif au dossier du modèle ; un chemin absolu est
// gardé (jointure pathlib de Loom, MOD-20).
func weightsPath(dir, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(dir, filepath.FromSlash(name))
}

func dirGB(dir string) float64 {
	var n int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return float64(n) / (1 << 30)
}
