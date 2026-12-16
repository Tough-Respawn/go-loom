package runtime

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
)

func ptr(n int) *int { return &n }

func server() config.Server {
	return config.Server{Port: 18091, Context: 8192, NParallel: 1, Bin: "llama-server", LogVerbosity: 0, HeadroomMB: 640}
}

func model() config.Local {
	return config.Local{ID: "m", Dir: "D:/models/m", Filename: "m.gguf", NLayers: 40, SizeMB: 10000}
}

var gpu = Hardware{GPU: true, Backend: "CUDA", Name: "RTX", FreeMB: 6000, TotalMB: 6144, Count: 1, Discrete: true, Threads: 16}
var cpuOnly = Hardware{Threads: 16}

// value rend l'argument qui suit flag, "" s'il est absent.
func value(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func has(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

func TestArgsModelOverridesMachine(t *testing.T) { // MOD-03
	m := model()
	m.Context, m.Threads, m.UBatch, m.Batch = 32768, 6, 2048, 4096
	s := server()
	s.OverrideThreads = 12
	a := Args(m, s, gpu, true, "R")
	if value(a, "-c") != "32768" || value(a, "-t") != "6" || value(a, "-ub") != "2048" || value(a, "-b") != "4096" {
		t.Fatalf("argv : %v", a)
	}
}

func TestArgsBaseLine(t *testing.T) { // MOD-14, MOD-17
	m := model()
	m.Context, m.CacheIsolation = 16384, true
	a := Args(m, server(), cpuOnly, false, "R")
	want := []string{"llama-server", "-m", filepath.Join("D:/models/m", "m.gguf"), "--host", "127.0.0.1", "--port", "18091",
		"-c", "32768", "--parallel", "2", "-ngl", "0", "-t", "16", "--jinja"}
	if strings.Join(a[:len(want)], " ") != strings.Join(want, " ") {
		t.Fatalf("début de l'argv :\n%v\nattendu :\n%v", a, want)
	}
	if value(a, "--slot-save-path") != "R/var/cache/slots" {
		t.Fatalf("--slot-save-path : %v", a)
	}
	// Chemin absolu : gardé tel quel, comme la jointure pathlib de Loom.
	abs := filepath.Join(t.TempDir(), "ailleurs.gguf")
	m.Filename, m.Mmproj = abs, abs
	if a := Args(m, server(), cpuOnly, false, "R"); value(a, "-m") != abs || value(a, "--mmproj") != abs {
		t.Fatalf("GGUF absolu : %v", a)
	}
	m.ServerBin = "C:/fork/llama-server.exe"
	if a := Args(m, server(), cpuOnly, false, "R"); a[0] != "C:/fork/llama-server.exe" {
		t.Fatalf("server_bin : %v", a)
	}
}

func TestArgsGPULayers(t *testing.T) { // MOD-12, CFG-08
	s := server()
	s.HeadroomMB = 1000
	if a := Args(model(), s, gpu, true, "R"); value(a, "-ngl") != "20" {
		t.Fatalf("reco : %v", a)
	}
	moe := model()
	moe.CPUMoE, moe.NGPULayers = true, ptr(10)
	if a := Args(moe, s, gpu, true, "R"); value(a, "-ngl") != "999" || !has(a, "--cpu-moe") {
		t.Fatalf("MoE : %v", a)
	}
	forced := model()
	forced.NGPULayers = ptr(20)
	s.OverrideNGL = ptr(10)
	if a := Args(forced, s, gpu, true, "R"); value(a, "-ngl") != "20" {
		t.Fatalf("model.toml contre override : %v", a)
	}
	if a := Args(model(), s, gpu, true, "R"); value(a, "-ngl") != "10" {
		t.Fatalf("override : %v", a)
	}
	s.OverrideNGL = ptr(0)
	if a := Args(model(), s, gpu, true, "R"); value(a, "-ngl") != "0" {
		t.Fatalf("override 0 : %v", a)
	}
	if a := Args(moe, s, gpu, true, "R"); value(a, "-ngl") != "999" {
		t.Fatalf("MoE malgré override 0 : %v", a)
	}
	if a := Args(model(), server(), cpuOnly, false, "R"); value(a, "-ngl") != "0" {
		t.Fatalf("sans GPU : %v", a)
	}
	small := model()
	small.SizeMB = 4000
	if a := Args(small, server(), gpu, true, "R"); value(a, "-ngl") != "999" {
		t.Fatalf("modèle qui tient : %v", a)
	}
	// Arrondi au pair comme round() de Python : 10 couches × 500 / 2000 = 2,5 -> 2.
	half := model()
	half.NLayers, half.SizeMB = 10, 2000
	s = server()
	s.HeadroomMB = 5500
	if a := Args(half, s, gpu, true, "R"); value(a, "-ngl") != "2" {
		t.Fatalf("arrondi : %v", a)
	}
}

func TestArgsThreads(t *testing.T) { // MOD-13
	if a := Args(model(), server(), gpu, true, "R"); value(a, "-t") != "8" {
		t.Fatalf("GPU : %v", a)
	}
	if a := Args(model(), server(), cpuOnly, false, "R"); value(a, "-t") != "16" {
		t.Fatalf("CPU : %v", a)
	}
}

func TestArgsGPUProfileAndMmap(t *testing.T) { // MOD-15, MOD-11
	a := Args(model(), server(), gpu, true, "R")
	for _, f := range []string{"-fa", "-ctk", "-ctv", "--prio"} {
		if !has(a, f) {
			t.Fatalf("profil GPU sans %s : %v", f, a)
		}
	}
	if value(a, "-b") != "2048" || value(a, "-ub") != "512" || value(a, "-ctk") != "q8_0" || value(a, "--prio") != "2" {
		t.Fatalf("profil GPU : %v", a)
	}
	if value(a, "--load-mode") != "none" || has(a, "--no-mmap") {
		t.Fatalf("--load-mode : %v", a)
	}
	if a := Args(model(), server(), gpu, false, "R"); !has(a, "--no-mmap") || has(a, "--load-mode") {
		t.Fatalf("--no-mmap : %v", a)
	}
	vulkan := Hardware{GPU: true, Backend: "Vulkan", FreeMB: 6000, TotalMB: 8192, Count: 1, Threads: 16}
	small := model()
	small.NLayers, small.SizeMB = 32, 4000
	a = Args(small, server(), vulkan, true, "R")
	if value(a, "-ngl") != "999" || has(a, "--no-mmap") || has(a, "--load-mode") {
		t.Fatalf("mémoire unifiée : %v", a)
	}
	if a := Args(model(), server(), cpuOnly, true, "R"); has(a, "-fa") || has(a, "-b") || has(a, "-ub") || has(a, "--load-mode") {
		t.Fatalf("sans GPU : %v", a)
	}
}

func TestArgsBatchPrecedence(t *testing.T) { // CFG-03, MOD-15
	s := server()
	s.UBatch = 1024
	b := model()
	b.UBatch = 2048
	if a := Args(model(), s, gpu, true, "R"); value(a, "-ub") != "1024" {
		t.Fatalf("a : %v", a)
	}
	if a := Args(b, s, gpu, true, "R"); value(a, "-ub") != "2048" {
		t.Fatalf("b : %v", a)
	}
	if a := Args(b, server(), cpuOnly, false, "R"); value(a, "-ub") != "2048" || has(a, "-b") {
		t.Fatalf("batchs explicites hors profil GPU : %v", a)
	}
}

func TestArgsMoEVisionCheckpointsLogs(t *testing.T) { // MOD-16, MOD-18, MOD-17, MOD-19, CFG-07
	m := model()
	m.CPUMoE, m.NCPUMoE, m.Mmproj, m.CtxCheckpoints, m.CheckpointMinStep = true, ptr(12), "mmproj.gguf", ptr(8), 256
	a := Args(m, server(), gpu, true, "R")
	if value(a, "--n-cpu-moe") != "12" || has(a, "--cpu-moe") {
		t.Fatalf("MoE partiel : %v", a)
	}
	if value(a, "--mmproj") != filepath.Join("D:/models/m", "mmproj.gguf") || !has(a, "--no-mmproj-offload") {
		t.Fatalf("vision : %v", a)
	}
	if value(a, "--ctx-checkpoints") != "8" || value(a, "--checkpoint-min-step") != "256" {
		t.Fatalf("checkpoints : %v", a)
	}
	if has(a, "--log-file") || has(a, "-lv") {
		t.Fatalf("log_verbosity 0 : %v", a)
	}
	s := server()
	s.LogVerbosity, s.CheckpointMinStep = 4, 128
	m.ID, m.CheckpointMinStep = "a b/c", 0
	a = Args(m, s, gpu, true, "R")
	if value(a, "--log-file") != "R/var/logs/llama/a_b_c.log" || value(a, "-lv") != "4" || value(a, "--checkpoint-min-step") != "128" {
		t.Fatalf("journal : %v", a)
	}
	// [server] ctx_checkpoints sert de défaut ; le model.toml le surcharge, 0 compris.
	s.CtxCheckpoints, m.CtxCheckpoints = ptr(8), nil
	if a = Args(m, s, gpu, true, "R"); value(a, "--ctx-checkpoints") != "8" {
		t.Fatalf("défaut [server] : %v", a)
	}
	m.CtxCheckpoints = ptr(0)
	if a = Args(m, s, gpu, true, "R"); value(a, "--ctx-checkpoints") != "0" {
		t.Fatalf("model.toml prioritaire : %v", a)
	}
	s.CtxCheckpoints, m.CtxCheckpoints = nil, nil
	if a = Args(m, s, gpu, true, "R"); has(a, "--ctx-checkpoints") {
		t.Fatalf("absent partout : défaut de llama.cpp : %v", a)
	}
}

// TestArgsMTP : décodage spéculatif par la tête MTP, sur demande du model.toml seulement.
func TestArgsMTP(t *testing.T) {
	m := model()
	if a := Args(m, server(), gpu, true, "R"); has(a, "--spec-type") {
		t.Fatalf("sans mtp_draft : %v", a)
	}
	m.MTPDraft = 3
	a := Args(m, server(), gpu, true, "R")
	if value(a, "--spec-type") != "draft-mtp" || value(a, "--spec-draft-n-max") != "3" || has(a, "--spec-draft-p-min") {
		t.Fatalf("mtp_draft seul : %v", a)
	}
	m.MTPPMin = 0.6
	if a = Args(m, server(), gpu, true, "R"); value(a, "--spec-draft-p-min") != "0.6" {
		t.Fatalf("mtp_p_min : %v", a)
	}
}

// ggufTensors écrit un en-tête GGUF v3 sans clé ; tenseur i à l'offset offs[i], tailles
// par écart d'offsets (rien n'est écrit derrière : le dernier vaut 0).
func ggufTensors(t *testing.T, path string, names []string, offs []uint64) {
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { le(uint64(len(s))); b.WriteString(s) }
	b.WriteString("GGUF")
	le(uint32(3))
	le(uint64(len(names)))
	le(uint64(0))
	for i, n := range names {
		str(n)
		le(uint32(1))
		le(uint64(1))
		le(uint32(0))
		le(offs[i])
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestWithLazyReadsAllParts : l'engram de Qwen4 est rangé seul dans la dernière partie.
func TestWithLazyReadsAllParts(t *testing.T) {
	dir := t.TempDir()
	ggufTensors(t, filepath.Join(dir, "Q4", "m-00001-of-00002.gguf"), []string{"token_embd.weight", "output.weight"}, []uint64{0, 300 << 20})
	ggufTensors(t, filepath.Join(dir, "Q4", "m-00002-of-00002.gguf"), []string{"per_layer_token_embd.weight", "fin"}, []uint64{0, 11000 << 20})
	m := config.Local{ID: "q", Dir: dir, Filename: "Q4/m-00001-of-00002.gguf", NLayers: 40, SizeMB: 34560}
	if got := WithLazy(m).LazyMB; got != 11000 {
		t.Fatalf("LazyMB : %d", got)
	}
	m.Filename = "absent.gguf"
	if got := WithLazy(m).LazyMB; got != 0 {
		t.Fatalf("fichier absent : %d", got)
	}
}

// TestArgsLazyTable : table plus grosse que le seuil d'auto de llama.cpp (4 Gio) lue sur
// le disque à la demande, quel que soit le device (llama.cpp résout auto en off sur un
// iGPU, faute de mmap) ; jamais sur le device, donc hors budget VRAM.
func TestArgsLazyTable(t *testing.T) {
	m := model()
	m.SizeMB, m.LazyMB = 16000, 11000
	uma := Hardware{GPU: true, Backend: "Vulkan", FreeMB: 46350, TotalMB: 46350, Count: 1, Threads: 16}
	for _, hw := range []Hardware{uma, gpu, cpuOnly} {
		if a := Args(m, server(), hw, true, "R"); value(a, "--lazy-mode") != "on" {
			t.Fatalf("%s : %v", hw.Backend, a)
		}
	}
	if a := Args(m, server(), uma, false, "R"); has(a, "--lazy-mode") {
		t.Fatalf("binaire sans --load-mode ni --lazy-mode : %v", a)
	}
	small := m
	small.LazyMB = 3000
	if a := Args(small, server(), uma, true, "R"); has(a, "--lazy-mode") {
		t.Fatalf("sous le seuil : %v", a)
	}
	// 16000 - 11000 = 5000 Mo sur le device <= 6000 - 640 : tout offloadé.
	for _, lm := range []bool{true, false} {
		if a := Args(m, server(), gpu, lm, "R"); value(a, "-ngl") != "999" {
			t.Fatalf("-ngl (load-mode %v) : %v", lm, a)
		}
	}
	if ResidentMB(m, true) != 5000 || ResidentMB(m, false) != 16000 || ResidentMB(small, true) != 16000 {
		t.Fatalf("ResidentMB : %d %d %d", ResidentMB(m, true), ResidentMB(m, false), ResidentMB(small, true))
	}
}

func TestParseDevices(t *testing.T) { // MOD-11
	hw := parseDevices("Available devices:\n  CUDA0: NVIDIA GeForce RTX 2060 (6143 MiB, 5113 MiB free)\n")
	if !hw.GPU || hw.Backend != "CUDA" || hw.Name != "NVIDIA GeForce RTX 2060" || hw.TotalMB != 6143 || hw.FreeMB != 5113 || hw.Count != 1 {
		t.Fatalf("CUDA : %+v", hw)
	}
	hw = parseDevices("Vulkan0: Radeon 860M (8192 MiB, 6000 MiB free)\nVulkan1: Autre (4096 MiB, 4000 MiB free)\n")
	if hw.Backend != "Vulkan" || hw.Name != "Radeon 860M" || hw.Count != 2 || hw.FreeMB != 6000 {
		t.Fatalf("Vulkan : %+v", hw)
	}
	if hw := parseDevices("Available devices:\n"); hw.GPU {
		t.Fatalf("CPU seul : %+v", hw)
	}
	if name, free, total, ok := parseNvidiaSMI("NVIDIA GeForce RTX 2060, 5013, 6144\n"); !ok || name != "NVIDIA GeForce RTX 2060" || free != 5013 || total != 6144 {
		t.Fatalf("nvidia-smi : %q %d %d %v", name, free, total, ok)
	}
}
