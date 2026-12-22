package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// Textes au format des model.toml générés par /add-model de Loom.
const moeTOML = `# Généré par /add-model — ajuste librement (cf. loom/models/_TEMPLATE/model.toml).
repo = "exemple/MoE-35B-A3B-GGUF"
filename = "MoE-35B-A3B-Q8_0.gguf"
size_mb = 36050
mmproj_filename = "mmproj-MoE-35B-A3B-f16.gguf"
n_layers = 41
cpu_moe = true
cache_isolation = true
context = 65536
ubatch = 2048
batch = 4096
threads = 6
`

const bonsaiTOML = `repo = "prism-ml/Ternary-Bonsai-2-9B-gguf"
filename = "Ternary-Bonsai-2-9B-Q2_0.gguf"
size_mb = 2438
mmproj_filename = "Ternary-Bonsai-2-9B-mmproj-BF16.gguf"
n_layers = 32
cache_isolation = true
context = 32768
cpu_moe = false
n_gpu_layers = 999
ubatch = 2048
batch = 4096
`

const exotiqueTOML = `repo = "exemple/Exotique-7A1B-GGUF"
filename = "Exotique-7A1B-bf16.gguf"
size_mb = 12964
n_layers = 36
cpu_moe = true
cache_isolation = true
unloadable = "llama_model_load: error loading model: unknown model architecture: 'exotique'"
`

func TestLocalModelsDiscovered(t *testing.T) {
	root := t.TempDir()
	text := filepath.Join(root, "models", "local", "text")
	writeFile(t, filepath.Join(text, "moe", "model.toml"), moeTOML)
	writeFile(t, filepath.Join(text, "bonsai", "model.toml"), bonsaiTOML)
	writeFile(t, filepath.Join(text, "exotique", "model.toml"), exotiqueTOML)
	writeFile(t, filepath.Join(text, "ko", "model.toml"), "repo = \"r\"\nfilename = \"f.gguf\"\nsize_mb = 1\n")
	writeFile(t, filepath.Join(text, "casse", "model.toml"), "repo = \n")
	writeFile(t, filepath.Join(text, "_TEMPLATE", "model.toml"), bonsaiTOML)
	writeFile(t, filepath.Join(text, "vide", "README.md"), "pas de model.toml")
	writeFile(t, filepath.Join(text, "renomme", "model.toml"), "id = \"autre\"\nrepo = \"r\"\nfilename = \"f.gguf\"\nsize_mb = 10\nn_layers = 4\ndescription = \"d\"\nserver_bin = \"C:/b/llama-server.exe\"\nn_cpu_moe = 12\nctx_checkpoints = 8\ncheckpoint_min_step = 256\nmtp_draft = 3\nmtp_p_min = 0.6\n")

	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range c.Locals {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "bonsai,moe,renomme" {
		t.Fatalf("locaux découverts : %v", ids)
	}
	joined := strings.Join(c.Ignored, "\n")
	for _, want := range []string{"[loom] modele ignore : ko", "n_layers", "[loom] modele ignore : casse", "[loom] modele ignore : exotique", "unknown model architecture"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("messages d'ignorés sans %q :\n%s", want, joined)
		}
	}
	if len(c.Ignored) != 3 {
		t.Fatalf("ignorés : %q", c.Ignored)
	}

	bonsai, moe, ren := c.Locals[0], c.Locals[1], c.Locals[2]
	if moe.Dir != filepath.Join(text, "moe") || moe.Filename != "MoE-35B-A3B-Q8_0.gguf" ||
		moe.Mmproj != "mmproj-MoE-35B-A3B-f16.gguf" || moe.NLayers != 41 || moe.SizeMB != 36050 ||
		!moe.CPUMoE || !moe.CacheIsolation || moe.Context != 65536 || moe.UBatch != 2048 ||
		moe.Batch != 4096 || moe.Threads != 6 || moe.NGPULayers != nil || moe.NCPUMoE != nil || moe.MTPDraft != 0 {
		t.Fatalf("moe : %+v", moe)
	}
	if bonsai.NGPULayers == nil || *bonsai.NGPULayers != 999 || bonsai.CPUMoE {
		t.Fatalf("bonsai : %+v", bonsai)
	}
	if ren.ID != "renomme" || ren.Description != "d" || ren.ServerBin != "C:/b/llama-server.exe" ||
		ren.NCPUMoE == nil || *ren.NCPUMoE != 12 || ren.CtxCheckpoints == nil || *ren.CtxCheckpoints != 8 ||
		ren.CheckpointMinStep != 256 || ren.MTPDraft != 3 || ren.MTPPMin != 0.6 {
		t.Fatalf("renomme : %+v", ren)
	}
	if c.DefaultModel != "bonsai" {
		t.Fatalf("modèle par défaut : %q", c.DefaultModel)
	}
}

func TestLocalFirstRootWins(t *testing.T) {
	root, r1, r2 := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"),
		"[storage]\nmodels_root = ['"+filepath.ToSlash(r1)+"', '"+filepath.ToSlash(r2)+"']\n")
	base := "repo = \"r\"\nfilename = \"f.gguf\"\nsize_mb = 1\nn_layers = 1\n"
	writeFile(t, filepath.Join(r1, "local", "text", "m", "model.toml"), base+"description = \"un\"\n")
	writeFile(t, filepath.Join(r2, "local", "text", "m", "model.toml"), base+"description = \"deux\"\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Locals) != 1 || c.Locals[0].Description != "un" {
		t.Fatalf("première racine : %+v", c.Locals)
	}
	if len(c.ModelsRoots) != 2 || c.ModelsRoots[0] != r1 {
		t.Fatalf("racines : %v", c.ModelsRoots)
	}
}

func TestServerDefaultsAndOverrides(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := c.Server
	if s.Port != 8080 || s.Context != 16384 || s.NParallel != 1 || s.LogVerbosity != 4 || s.HeadroomMB != 640 ||
		s.Bin != "llama-server" || s.StartTimeout != 600 || s.UBatch != 0 || s.OverrideNGL != nil || s.OverrideThreads != 0 {
		t.Fatalf("défauts [server] : %+v", s)
	}
	if !s.UpdateCheck || len(s.TrackPRs) != 0 || s.RebuildHint != "" { // CFG-07
		t.Fatalf("veille llama.cpp : %+v", s)
	}
	// 8 checkpoints d'état récurrent par slot au lieu des 32 de llama.cpp : rejeu exact
	// d'une session réelle de Qwen4-35B-A3B (63 Mio le checkpoint), 3,2 Go de RAM rendus.
	if s.CtxCheckpoints == nil || *s.CtxCheckpoints != 8 {
		t.Fatalf("[server] ctx_checkpoints : %v", s.CtxCheckpoints)
	}
	if c.MaxTokens != 8192 {
		t.Fatalf("[chat] max_tokens : %d", c.MaxTokens)
	}

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"),
		"[server]\nport = 18091\nubatch = 1024\nbatch = 4096\ncheckpoint_min_step = 128\nctx_checkpoints = 0\nbin = \"C:/l/llama-server.exe\"\nupdate_check = false\ntrack_prs = [26004]\n[override]\nn_gpu_layers = 0\nthreads = 12\n[chat]\nmax_tokens = 4096\n")
	c, err = Load(root)
	if err != nil {
		t.Fatal(err)
	}
	s = c.Server
	if s.CtxCheckpoints == nil || *s.CtxCheckpoints != 0 { // 0 = checkpoints coupés, pas « absent »
		t.Fatalf("ctx_checkpoints surchargé : %v", s.CtxCheckpoints)
	}
	if s.Port != 18091 || c.ServerPort != 18091 || s.UBatch != 1024 || s.Batch != 4096 || s.CheckpointMinStep != 128 ||
		s.Bin != "C:/l/llama-server.exe" || s.UpdateCheck || len(s.TrackPRs) != 1 || s.TrackPRs[0] != 26004 || s.OverrideNGL == nil || *s.OverrideNGL != 0 || s.OverrideThreads != 12 || c.MaxTokens != 4096 {
		t.Fatalf("surcharges : %+v", s)
	}
}

func TestDefaultModelFallsBackToFirstRemote(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[chat]\ndefault_model = \"inconnu\"\n")
	writeFile(t, filepath.Join(root, "models", "remote", "zz", "model.toml"), "base_url = \"http://h/v1\"\nmodel = \"m\"\n")
	writeFile(t, filepath.Join(root, "models", "remote", "aa", "model.toml"), "base_url = \"http://h/v1\"\nmodel = \"m\"\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.DefaultModel != "aa" {
		t.Fatalf("défaut sans local : %q", c.DefaultModel)
	}
}

func TestContextWarning(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "models", "local", "text", "nu", "model.toml"), "repo = \"r\"\nfilename = \"f.gguf\"\nsize_mb = 1\nn_layers = 1\n")
	writeFile(t, filepath.Join(root, "models", "local", "text", "calibre", "model.toml"), "repo = \"r\"\nfilename = \"f.gguf\"\nsize_mb = 1\nn_layers = 1\ncontext = 4096\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	w := c.ContextWarning()
	if !strings.Contains(w, "REPLI NEUTRE") || !strings.Contains(w, "16384") || !strings.Contains(w, "nu") || strings.Contains(w, "calibre") {
		t.Fatalf("avertissement : %q", w)
	}

	writeFile(t, filepath.Join(root, "config", "local.toml"), "[server]\ncontext = 16384\n")
	if c, _ = Load(root); c.ContextWarning() != "" {
		t.Fatalf("contexte calibré : %q", c.ContextWarning())
	}
}
