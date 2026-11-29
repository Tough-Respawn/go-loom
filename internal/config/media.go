package config

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Media est un modèle image ou vidéo servi par ComfyUI (MOD-39) : un dossier
// `local/{image,video}/<id>/` avec `model.toml` et `workflow.json` (export API).
type Media struct {
	ID, Kind           string // Kind : image ou video (affichage seulement)
	Label, Description string
	Dir, Workflow      string // dossier du modèle, chemin de workflow.json
	Width, Height      int
	ComfyDir           string
	ComfyPort          int
	Timeout            int // secondes
	Refiner            string
	RefineHints        string
}

// Transcription : table [transcription], créée par go-loom (CFG-19) : whisper-server de
// whisper.cpp (DEP-02) et ffmpeg pour les formats qu'il ne lit pas (OUT-39).
type Transcription struct {
	Bin, Model, FFmpeg string // Model relatif à la racine de données
	Threads            int    // 0 = la moitié des processeurs logiques
}

func transcription(t map[string]any) Transcription {
	return Transcription{
		Bin: textOr(t["bin"], "whisper-server"), Model: textOr(t["model"], "models/whisper/ggml-small-q8_0.bin"),
		FFmpeg: textOr(t["ffmpeg"], "ffmpeg"), Threads: integer(t["threads"]),
	}
}

// DefaultComfyDir : installation ComfyUI quand model.toml ne la dit pas.
func DefaultComfyDir() string {
	if runtime.GOOS == "windows" {
		return "C:/tools/ComfyUI"
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "tools", "ComfyUI")
}

func orInt(v any, def int) int {
	if n := integer(v); n != 0 {
		return n
	}
	return def
}

func orText(v any, def string) string {
	if s := text(v); s != "" {
		return s
	}
	return def
}

// DiscoverMedia scanne `local/image/*` et `local/video/*` des racines ; même id :
// la première gagne. Un dossier incomplet ou illisible est ignoré avec une ligne de
// console, jamais une erreur (`loom/runtime/image_models.py:51-93`).
func DiscoverMedia(roots []string) ([]Media, []string) {
	type cand struct{ dir, kind, id string }
	var dirs []cand
	for _, r := range roots {
		for _, kind := range []string{"image", "video"} {
			entries, _ := os.ReadDir(filepath.Join(r, "local", kind))
			for _, e := range entries {
				if e.IsDir() {
					dirs = append(dirs, cand{filepath.Join(r, "local", kind, e.Name()), kind, e.Name()})
				}
			}
		}
	}
	sort.SliceStable(dirs, func(i, j int) bool { return dirs[i].id < dirs[j].id })
	var out []Media
	var ignored []string
	seen := map[string]bool{}
	for _, d := range dirs {
		if seen[d.id] {
			continue
		}
		tomlPath, wf := filepath.Join(d.dir, "model.toml"), filepath.Join(d.dir, "workflow.json")
		if !isFile(tomlPath) || !isFile(wf) {
			ignored = append(ignored, "[loom] modèle image ignoré (fichier manquant) : "+d.id)
			continue
		}
		var m map[string]any
		if _, err := toml.DecodeFile(tomlPath, &m); err != nil {
			ignored = append(ignored, fmt.Sprintf("[loom] modèle image illisible (%s) : %v", d.id, err))
			continue
		}
		seen[d.id] = true
		out = append(out, Media{
			ID: d.id, Kind: d.kind, Label: orText(m["label"], d.id), Description: text(m["description"]),
			Dir: d.dir, Workflow: wf, Width: orInt(m["width"], 1024), Height: orInt(m["height"], 1024),
			ComfyDir: orText(m["comfy_dir"], DefaultComfyDir()), ComfyPort: orInt(m["comfy_port"], 8188),
			Timeout: orInt(m["timeout"], 600), Refiner: text(m["refiner"]), RefineHints: text(m["refine_hints"]),
		})
	}
	return out, ignored
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// MediaBase rend le dossier `local/<kind>` où créer un modèle : celui qui en héberge
// déjà, sinon le voisin d'un modèle image ou vidéo existant, sinon celui de la
// première racine (`loom/web/routes/model_admin.py:189-200`).
func MediaBase(roots []string, existing []Media, kind string) string {
	for _, m := range existing {
		if m.Kind == kind {
			return filepath.Dir(m.Dir)
		}
	}
	if len(existing) > 0 {
		return filepath.Join(filepath.Dir(filepath.Dir(existing[0].Dir)), kind)
	}
	if len(roots) == 0 {
		return filepath.Join("models", "local", kind)
	}
	return filepath.Join(roots[0], "local", kind)
}

// CheckWorkflow valide un export ComfyUI : JSON lisible exigé, `{PROMPT}` absent =
// avertissement non bloquant (`loom/web/routes/model_admin.py:216-234`).
func CheckWorkflow(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("fichier introuvable (%s)", path)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("JSON invalide : %v", err)
	}
	if !strings.Contains(string(raw), "{PROMPT}") {
		return []string{"placeholder {PROMPT} absent — le prompt du chat ne sera pas injecté"}, nil
	}
	return nil, nil
}

// AddMedia crée le dossier d'un modèle image ou vidéo sous base, écrit son model.toml
// s'il manque (réglages ComfyUI repris de tmpl), copie l'export, puis relit le
// dossier. Rend la réponse à montrer et le modèle à monter à chaud (nil si rien à
// monter) (MOD-44, `loom/web/routes/models.py:524-567`).
func AddMedia(base, kind, id, workflowPath, description string, width, height int, tmpl *Media) (string, *Media) {
	dir := filepath.Join(base, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "❌ Création impossible : " + err.Error(), nil
	}
	if !isFile(filepath.Join(dir, "model.toml")) { // reprise : ne pas écraser
		comfyDir, comfyPort, refiner := DefaultComfyDir(), 8188, ""
		if tmpl != nil {
			comfyDir, comfyPort, refiner = tmpl.ComfyDir, tmpl.ComfyPort, tmpl.Refiner
		}
		timeout := 600
		if kind == "video" {
			timeout = 3600
		}
		body := fmt.Sprintf("label = %q\nwidth = %d\nheight = %d\ncomfy_dir = %q\ncomfy_port = %d\nrefiner = %q\ntimeout = %d\ndescription = %q\n",
			id, width, height, comfyDir, comfyPort, refiner, timeout, strings.ReplaceAll(description, `"`, "'"))
		if err := os.WriteFile(filepath.Join(dir, "model.toml"), []byte(body), 0o644); err != nil {
			return "❌ Création impossible : " + err.Error(), nil
		}
	}
	if workflowPath == "" {
		return fmt.Sprintf("📁 Dossier préparé : %s\nDépose ton export ComfyUI (format API) sous le nom "+
			"workflow.json, puis relance /add-model %s avec le même id « %s » pour le monter "+
			"(sinon il sera découvert au prochain démarrage).", dir, kind, id), nil
	}
	if err := copyFile(workflowPath, filepath.Join(dir, "workflow.json")); err != nil {
		return "❌ Création impossible : " + err.Error(), nil
	}
	found, _ := DiscoverMedia([]string{filepath.Dir(filepath.Dir(base))})
	for i := range found {
		if found[i].ID == id {
			return fmt.Sprintf("✅ « %s » créé et monté — disponible dans le sélecteur. (Les poids ComfyUI "+
				"ne sont pas gérés par Loom : la recette doit référencer des checkpoints déjà présents "+
				"côté ComfyUI.)", id), &found[i]
		}
	}
	return fmt.Sprintf("❌ Recette copiée mais montage impossible — vérifie %s.", dir), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
