package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Local est un modèle texte local : dossier <racine>/local/text/<id>/ (MOD-03).
type Local struct {
	ID, Dir           string // id = nom du dossier, jamais un champ `id` du TOML
	Repo, Filename    string
	Mmproj            string // mmproj_filename ; non vide = modèle vision (MOD-18)
	NLayers, SizeMB   int
	NGPULayers        *int // -ngl forcé (MOD-12)
	CPUMoE            bool
	NCPUMoE           *int // prioritaire sur CPUMoE (MOD-16)
	Context, Threads  int  // 0 = absent
	UBatch, Batch     int  // 0 = absent
	CacheIsolation    bool // 2 slots au moins (MOD-17)
	CheckpointMinStep int  // 0 = absent
	CtxCheckpoints    *int
	MTPDraft          int     // tokens proposés par la tête MTP du modèle ; 0 = sans
	MTPPMin           float64 // confiance sous laquelle la tête cesse de proposer ; 0 = jamais
	ServerBin         string
	Description       string
	// LazyMB : tables lisibles sur le disque à la demande (engram), lues dans les
	// en-têtes de toutes les parties par runtime.WithLazy ; jamais dans model.toml.
	LazyMB int
}

// modelTOML : champs lus d'un model.toml local ; un type incompatible est une erreur.
type modelTOML struct {
	Repo              *string `toml:"repo"`
	Filename          *string `toml:"filename"`
	NLayers           *int    `toml:"n_layers"`
	SizeMB            *int    `toml:"size_mb"`
	Mmproj            string  `toml:"mmproj_filename"`
	NGPULayers        *int    `toml:"n_gpu_layers"`
	CPUMoE            bool    `toml:"cpu_moe"`
	NCPUMoE           *int    `toml:"n_cpu_moe"`
	Context           int     `toml:"context"`
	Threads           int     `toml:"threads"`
	UBatch            int     `toml:"ubatch"`
	Batch             int     `toml:"batch"`
	CacheIsolation    bool    `toml:"cache_isolation"`
	CheckpointMinStep int     `toml:"checkpoint_min_step"`
	CtxCheckpoints    *int    `toml:"ctx_checkpoints"`
	MTPDraft          int     `toml:"mtp_draft"`
	MTPPMin           float64 `toml:"mtp_p_min"`
	ServerBin         string  `toml:"server_bin"`
	Description       string  `toml:"description"`
	Unloadable        string  `toml:"unloadable"`
}

// discoverLocals lit <racine>/local/text/<id>/model.toml, première racine gagnante.
// Un dossier cassé est ignoré avec une ligne pour stderr, jamais fatal (MOD-02).
//
// ponytail: le repli sur un bloc hérité `[[models]]` de la config (MOD-02, CFG-12)
// n'est pas porté ; à ajouter si une install go-loom en hérite un.
func discoverLocals(roots []string) (out []Local, ignored []string) {
	seen := map[string]bool{}
	for _, r := range roots {
		dir := filepath.Join(r, "local", "text")
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			id := e.Name()
			if !e.IsDir() || strings.HasPrefix(id, "_") || seen[id] {
				continue
			}
			path := filepath.Join(dir, id, "model.toml")
			var m modelTOML
			_, err := toml.DecodeFile(path, &m)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err == nil {
				err = missingField(m)
			}
			if err != nil {
				ignored = append(ignored, fmt.Sprintf("[loom] modele ignore : %s — %s illisible (%v). Complete-le ou supprime le dossier.", id, path, err))
				continue
			}
			if m.Unloadable != "" {
				ignored = append(ignored, fmt.Sprintf("[loom] modele ignore : %s — non chargeable par llama.cpp (%s). Supprime-le avec /remove-model, ou retire `unloadable` de son model.toml s'il a un `server_bin` qui le charge.", id, m.Unloadable))
				continue
			}
			seen[id] = true
			out = append(out, Local{
				ID: id, Dir: filepath.Join(dir, id), Repo: *m.Repo, Filename: *m.Filename, Mmproj: m.Mmproj,
				NLayers: *m.NLayers, SizeMB: *m.SizeMB, NGPULayers: m.NGPULayers, CPUMoE: m.CPUMoE, NCPUMoE: m.NCPUMoE,
				Context: m.Context, Threads: m.Threads, UBatch: m.UBatch, Batch: m.Batch,
				CacheIsolation: m.CacheIsolation, CheckpointMinStep: m.CheckpointMinStep, CtxCheckpoints: m.CtxCheckpoints,
				MTPDraft: m.MTPDraft, MTPPMin: m.MTPPMin, ServerBin: m.ServerBin, Description: m.Description,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, ignored
}

func missingField(m modelTOML) error {
	switch {
	case m.Repo == nil:
		return errors.New("champ obligatoire absent : repo")
	case m.Filename == nil:
		return errors.New("champ obligatoire absent : filename")
	case m.NLayers == nil:
		return errors.New("champ obligatoire absent : n_layers")
	case m.SizeMB == nil:
		return errors.New("champ obligatoire absent : size_mb")
	}
	return nil
}

// ContextWarning rend l'avertissement console de CFG-06 (texte de
// loom/web/__main__.py:314-319), ou "" si la machine est calibrée ou si tous les
// locaux ont un `context` propre.
func (c *Config) ContextWarning() string {
	if c.contextInLocal {
		return ""
	}
	var exposed []string
	for _, m := range c.Locals {
		if m.Context == 0 {
			exposed = append(exposed, m.ID)
		}
	}
	if len(exposed) == 0 {
		return ""
	}
	more := ""
	if len(exposed) > 4 {
		exposed, more = exposed[:4], "…"
	}
	return fmt.Sprintf("[loom] ⚠️  context = %d (REPLI NEUTRE de defaults.toml — cette machine n'est pas calibrée). Modèles locaux concernés : %s%s. Lance `uv run loom-setup` (étape bench) pour mesurer la vraie fenêtre.",
		c.Server.Context, strings.Join(exposed, ", "), more)
}
