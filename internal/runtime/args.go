// Package runtime gère l'unique llama-server local lancé par go-loom (MOD-09 à
// MOD-24) : profil machine, ligne de commande, démarrage, bascule, arrêt.
package runtime

import (
	"cmp"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/hf"
)

// Hardware est le profil machine vu par le binaire llama-server (MOD-11).
type Hardware struct {
	GPU             bool
	Backend, Name   string // premier device listé
	FreeMB, TotalMB int
	Count           int  // devices listés
	Discrete        bool // VRAM discrète (backend CUDA ou nvidia-smi présent)
	Threads         int  // processeurs logiques
}

// LocalExtra rend l'extra_body d'une requête vers un modèle local (AGT-01, MOD-33) ;
// `chat_template_kwargs` et `id_slot` s'y ajoutent selon l'appel.
func LocalExtra() map[string]any {
	return map[string]any{"repeat_penalty": 1.1, "repeat_last_n": 64}
}

// Args construit l'argv de llama-server pour un modèle local (MOD-12 à MOD-19).
// loadMode : le binaire comprend `--load-mode` (sonde --help, MOD-15). root : racine
// de données, sous laquelle vivent var/cache/slots et var/logs/llama (CFG-05).
func Args(m config.Local, s config.Server, hw Hardware, loadMode bool, root string) []string {
	bin := m.ServerBin
	if bin == "" {
		bin = s.Bin
	}
	slots := max(1, s.NParallel)
	if m.CacheIsolation {
		slots = max(slots, 2)
	}
	ctx := or(m.Context, s.Context)
	a := []string{bin, "-m", weights(m.Dir, m.Filename), "--host", "127.0.0.1", "--port", itoa(s.Port),
		// `context` est par slot, llama-server attend le total.
		"-c", itoa(ctx * slots), "--parallel", itoa(slots),
		"-ngl", itoa(gpuLayers(m, s, hw)), "-t", itoa(threads(m, s, hw)),
		// Requis pour que les templates llama.cpp produisent des tool_calls.
		"--jinja"}
	if m.NCPUMoE != nil {
		a = append(a, "--n-cpu-moe", itoa(*m.NCPUMoE))
	} else if m.CPUMoE {
		a = append(a, "--cpu-moe")
	}
	ub, b := or(m.UBatch, s.UBatch), or(m.Batch, s.Batch)
	if hw.GPU {
		a = append(a, "-fa", "on", "-b", itoa(or(b, 2048)), "-ub", itoa(or(ub, 512)), "-ctk", "q8_0", "-ctv", "q8_0", "--prio", "2")
		// Sans mmap : poids CPU en mémoire épinglée (prefill +17 à 89 %), mais la
		// mémoire unifiée s'épuise. llama.cpp a remplacé --no-mmap le 2026-09-09.
		if hw.Discrete {
			if loadMode {
				a = append(a, "--load-mode", "none")
			} else {
				a = append(a, "--no-mmap")
			}
		}
	} else {
		if b != 0 {
			a = append(a, "-b", itoa(b))
		}
		if ub != 0 {
			a = append(a, "-ub", itoa(ub))
		}
	}
	if LazyOn(m, loadMode) {
		a = append(a, "--lazy-mode", "on")
	}
	if m.Mmproj != "" {
		a = append(a, "--mmproj", weights(m.Dir, m.Mmproj), "--no-mmproj-offload")
	}
	a = append(a, "--slot-save-path", slotsDir(root))
	if n := or(m.CheckpointMinStep, s.CheckpointMinStep); n != 0 {
		a = append(a, "--checkpoint-min-step", itoa(n))
	}
	if n := cmp.Or(m.CtxCheckpoints, s.CtxCheckpoints); n != nil {
		a = append(a, "--ctx-checkpoints", itoa(*n))
	}
	// Décodage spéculatif par la tête MTP du modèle : elle propose, le modèle vérifie.
	// Réglé au lancement : le serveur ignore `speculative.*` par requête (b12977).
	if m.MTPDraft > 0 {
		a = append(a, "--spec-type", "draft-mtp", "--spec-draft-n-max", itoa(m.MTPDraft))
		if m.MTPPMin > 0 {
			a = append(a, "--spec-draft-p-min", strconv.FormatFloat(m.MTPPMin, 'g', -1, 64))
		}
	}
	if s.LogVerbosity != 0 {
		a = append(a, "--log-file", logFile(root, m.ID), "-lv", itoa(s.LogVerbosity))
	}
	return a
}

// WithLazy : m avec LazyMB lu dans les en-têtes de toutes ses parties (Unsloth range
// l'engram de Qwen4 seul dans la dernière) ; partie absente ou illisible : 0.
func WithLazy(m config.Local) config.Local {
	var paths []string
	for _, p := range hf.Parts(m.Filename) {
		paths = append(paths, weights(m.Dir, p))
	}
	m.LazyMB = int(gguf.LazyBytes(paths...) >> 20)
	return m
}

// LazyOn : la table dépasse le seuil d'auto de llama.cpp et le binaire sait la lire
// sur le disque. `--lazy-mode` (2026-08-27) est antérieur à `--load-mode` (2026-09-09) :
// la sonde de --load-mode vaut pour les deux. Forcé à on : sans mmap (iGPU, profil
// discret en --load-mode none), llama.cpp résout auto en off et charge la table en RAM.
func LazyOn(m config.Local, loadMode bool) bool {
	return loadMode && m.LazyMB > gguf.LazyMinBytes>>20
}

// ResidentMB : poids gardés en mémoire (RAM et VRAM) par llama-server, table lue sur
// le disque exclue.
func ResidentMB(m config.Local, loadMode bool) int {
	if LazyOn(m, loadMode) {
		return m.SizeMB - m.LazyMB
	}
	return m.SizeMB
}

// gpuLayers suit la précédence unique de MOD-12.
func gpuLayers(m config.Local, s config.Server, hw Hardware) int {
	switch {
	case m.CPUMoE || m.NCPUMoE != nil:
		return 999 // couches denses sur GPU, experts en RAM
	case m.NGPULayers != nil:
		return *m.NGPULayers
	case s.OverrideNGL != nil:
		return *s.OverrideNGL
	case !hw.GPU:
		return 0
	}
	budget := hw.FreeMB - s.HeadroomMB
	// La table d'entrée (engram) reste côté CPU, lue sur le disque ou non
	// (src/llama-model.cpp : « always keep it on the CPU ») : hors budget device.
	size := max(1, m.SizeMB-m.LazyMB)
	switch {
	case budget <= 0:
		return 0
	case budget >= size:
		// -ngl n_layers laisserait la couche de sortie sur CPU ; 999 laisse llama.cpp borner.
		return 999
	}
	// Arrondi au pair, comme round() de Python dans Loom.
	return int(math.RoundToEven(float64(m.NLayers) * float64(budget) / float64(size)))
}

// threads : model.toml, sinon [override], sinon la moitié des logiques avec GPU (MOD-13).
func threads(m config.Local, s config.Server, hw Hardware) int {
	if t := or(m.Threads, s.OverrideThreads); t != 0 {
		return t
	}
	if hw.GPU {
		return max(1, hw.Threads/2)
	}
	return hw.Threads
}

// weights : fichier du modèle relatif à son dossier ; un chemin absolu est gardé.
func weights(dir, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(dir, name)
}

func slotsDir(root string) string {
	return filepath.ToSlash(filepath.Join(root, "var", "cache", "slots"))
}

// logFile : var/logs/llama/<id>.log, hors [A-Za-z0-9-_.] remplacé par _ (MOD-19).
func logFile(root, id string) string {
	safe := strings.Map(func(r rune) rune {
		if r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.", r)) {
			return r
		}
		return '_'
	}, id)
	return filepath.ToSlash(filepath.Join(root, "var", "logs", "llama", safe+".log"))
}

func or(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}

func itoa(n int) string { return strconv.Itoa(n) }
