package install

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
)

// TestMain : le binaire de test se relance en faux llama-server (GOLOOM_FAKE_LOAD) ou
// en faux whisper-server, rg ou ffmpeg (GOLOOM_FAKE_VERSION, rendu sur `--version`,
// `-h` ou `-version`).
func TestMain(m *testing.M) {
	if v, ok := os.LookupEnv("GOLOOM_FAKE_VERSION"); ok && len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-h" || os.Args[1] == "-version") {
		fmt.Fprintln(os.Stderr, v)
		os.Exit(0)
	}
	switch os.Getenv("GOLOOM_FAKE_LOAD") {
	case "":
		os.Exit(m.Run())
	case "ok":
		fmt.Println("0.00.010.000 I llama_model_loader: loaded meta data")
		fmt.Println("0.00.020.000 I load_tensors: loading model tensors, this can take a while...")
		time.Sleep(time.Minute) // le test doit tuer le processus
	case "err":
		fmt.Println("0.00.010.000 E gguf_init_from_file_impl: tensor 'blk.0.attn_q.weight' has invalid ggml type 142 (NONE)")
		fmt.Println("0.00.011.000 E llama_model_load: error loading model: failed to load model")
		fmt.Println("0.00.012.000 E main: exiting due to model loading error")
		os.Exit(1)
	case "mute":
		os.Exit(1)
	}
}

func TestDeriveID(t *testing.T) { // CAL-22
	for repo, want := range map[string]string{
		"unsloth/Qwen3-30B-A3B-GGUF":    "qwen3-30b-a3b",
		"org/Mon Modèle_gguf":           "mon-mod-le",
		"org/___":                       "___",
		"org/@@@":                       "modele",
		"mistralai/Ministral-3-3B.gguf": "ministral-3-3b",
	} {
		if got := DeriveID(repo); got != want {
			t.Fatalf("%s : %q, attendu %q", repo, got, want)
		}
	}
}

// ggufFile écrit un en-tête minimal : architecture, clés optionnelles, un tenseur vide.
func ggufFile(t *testing.T, path string, kv map[string]uint32) {
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { le(uint64(len(s))); b.WriteString(s) }
	b.WriteString("GGUF")
	le(uint32(3))
	le(uint64(1))
	le(uint64(1 + len(kv)))
	str("general.architecture")
	le(uint32(8))
	str("qwen35moe")
	for k, v := range kv {
		str("qwen35moe." + k)
		le(uint32(4))
		le(v)
	}
	str("output_norm.weight")
	le(uint32(1)) // une dimension
	le(uint64(4))
	le(uint32(0)) // F32
	le(uint64(0))
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWriteAndFinalizeModelTOML(t *testing.T) { // CAL-22, CAL-24
	dir := filepath.Join(t.TempDir(), "local", "text", "q")
	if err := WriteModelTOML(dir, "org/q-GGUF", "q-Q4_K_M.gguf", 2048, "mmproj.gguf"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "profile.md")); err != nil {
		t.Fatal("profile.md absent")
	}
	ggufFile(t, filepath.Join(dir, "q-Q4_K_M.gguf"), map[string]uint32{"block_count": 41, "expert_count": 256, "ssm.state_size": 128})
	meta, ok := Finalize(dir, filepath.Join(dir, "q-Q4_K_M.gguf"), Machine{})
	if !ok || meta.Layers != 41 {
		t.Fatalf("finalisation : %+v %v", meta, ok)
	}
	text, _ := os.ReadFile(filepath.Join(dir, "model.toml"))
	var m map[string]any
	if _, err := toml.Decode(string(text), &m); err != nil {
		t.Fatal(err)
	}
	if m["repo"] != "org/q-GGUF" || m["size_mb"] != int64(2048) || m["mmproj_filename"] != "mmproj.gguf" || m["n_layers"] != int64(41) ||
		m["cpu_moe"] != true || m["cache_isolation"] != true || m["context"] != nil || !strings.Contains(string(text), "placement NON mesuré") {
		t.Fatalf("model.toml :\n%s", text)
	}
	os.WriteFile(filepath.Join(dir, "x.gguf"), []byte("pas un gguf"), 0o644)
	before, _ := os.ReadFile(filepath.Join(dir, "model.toml"))
	if _, ok := Finalize(dir, filepath.Join(dir, "x.gguf"), Machine{}); ok {
		t.Fatal("GGUF illisible accepté")
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "model.toml")); !bytes.Equal(before, after) {
		t.Fatal("model.toml modifié par un GGUF illisible")
	}
}

// CAL-24 : le contexte écrit à l'ajout est le plus grand qui tient à côté des poids.
// Cache : 16384 éléments par token, soit 1088, 544 et 272 Mo ; marge 1024 Mo.
func TestContextFor(t *testing.T) {
	gpu := Machine{VRAMMB: 6144, RAMMB: 65536, Margin: 6144, Slots: 1, GPU: true}
	file := func(weightsMB uint64, limit int64, more ...gguf.Tensor) *gguf.File {
		return &gguf.File{KV: map[string]any{"general.architecture": "a", "a.embedding_length": int64(64), "a.context_length": limit, "a.expert_count": int64(8)},
			Tensors: append([]gguf.Tensor{{Name: "blk.0.attn_k.weight", Elems: 64 * 8192}, {Name: "blk.0.attn_v.weight", Elems: 64 * 8192},
				{Name: "blk.0.ffn_up.weight", Size: weightsMB << 20}}, more...)}
	}
	for _, c := range []struct {
		name string
		f    *gguf.File
		path string
		m    Machine
		want int
	}{
		{"large", file(3000, 262144), "m.gguf", gpu, 65536},
		{"moyen", file(4200, 262144), "m.gguf", gpu, 32768},
		{"serré", file(4700, 262144), "m.gguf", gpu, 16384},
		{"rien ne tient", file(5200, 262144), "m.gguf", gpu, 0},
		{"limite du modèle", file(3000, 8192), "m.gguf", gpu, 8192},
		{"experts et embeddings hors carte", file(3000, 262144, gguf.Tensor{Name: "blk.0.ffn_up_exps.weight", Size: 40000 << 20},
			gguf.Tensor{Name: "token_embd.weight", Size: 2000 << 20}, gguf.Tensor{Name: "output.weight"}), "m.gguf", gpu, 65536},
		{"sans carte", file(3000, 262144), "m.gguf", Machine{RAMMB: 16384, Margin: 6144, Slots: 1}, 65536},
		{"machine inconnue", file(3000, 262144), "m.gguf", Machine{}, 0},
		{"partie absente", file(3000, 262144), filepath.Join(t.TempDir(), "m-00001-of-00002.gguf"), gpu, 0},
		{"sans tenseur", &gguf.File{}, "m.gguf", gpu, 0},
	} {
		if got := contextFor(c.f, c.path, c.m); got != c.want {
			t.Errorf("%s : %d, attendu %d", c.name, got, c.want)
		}
	}
}

func TestProbeLoadable(t *testing.T) { // CAL-25
	self, _ := os.Executable()
	gguf := filepath.Join(t.TempDir(), "m.gguf")
	t.Setenv("GOLOOM_FAKE_LOAD", "ok")
	start := time.Now()
	if ok, cause := ProbeLoadable(self, gguf, 30*time.Second); ok == nil || !*ok || cause != "" || time.Since(start) > 20*time.Second {
		t.Fatalf("chargeable : %v %q", ok, cause)
	}
	t.Setenv("GOLOOM_FAKE_LOAD", "err")
	if ok, cause := ProbeLoadable(self, gguf, 30*time.Second); ok == nil || *ok || cause != "gguf_init_from_file_impl: tensor 'blk.0.attn_q.weight' has invalid ggml type 142 (NONE)" {
		t.Fatalf("refusé : %v %q", ok, cause)
	}
	t.Setenv("GOLOOM_FAKE_LOAD", "mute")
	if ok, cause := ProbeLoadable(self, gguf, 30*time.Second); ok != nil || cause == "" {
		t.Fatalf("muet : %v %q", ok, cause)
	}
	if ok, _ := ProbeLoadable(filepath.Join(t.TempDir(), "absent.exe"), gguf, time.Second); ok != nil {
		t.Fatal("binaire absent : non concluant attendu")
	}
}

func TestInstallJobRefusedModelIsMarked(t *testing.T) { // CAL-22, CAL-25
	self, _ := os.Executable()
	root := t.TempDir()
	dir := filepath.Join(root, "local", "text", "pq")
	WriteModelTOML(dir, "org/pq", "pq.gguf", 1, "")
	var fetched []string
	held, maxHeld := 0, 0
	j := &Job{ID: "pq", Repo: "org/pq", Dir: dir, Files: []string{"pq.gguf"}, TotalMB: 1, ServerBin: self,
		Fetch: func(ctx context.Context, repo, name, d string) error {
			fetched = append(fetched, name)
			maxHeld = max(maxHeld, held)
			ggufFile(t, filepath.Join(d, name), map[string]uint32{"block_count": 4, "nextn_predict_layers": 1})
			return nil
		},
		Hold: func() func() { held++; return func() { held-- } },
	}
	t.Setenv("GOLOOM_FAKE_LOAD", "err")
	j.Run(context.Background())
	if !j.Done() || j.Mounted || maxHeld != 1 || held != 0 || strings.Join(fetched, ",") != "pq.gguf" {
		t.Fatalf("job : %+v, garde max %d, garde fin %d", j, maxHeld, held)
	}
	if !strings.Contains(j.Message, "invalid ggml type 142") || !strings.Contains(j.Message, "/remove-model") {
		t.Fatalf("message : %s", j.Message)
	}
	cfg, _ := config.Load(t.TempDir())
	_ = cfg
	var m map[string]any
	toml.DecodeFile(filepath.Join(dir, "model.toml"), &m)
	if !strings.Contains(fmt.Sprint(m["unloadable"]), "invalid ggml type 142") {
		t.Fatalf("model.toml : %v", m)
	}

	ok := filepath.Join(root, "local", "text", "ok")
	WriteModelTOML(ok, "org/ok", "ok.gguf", 1, "")
	t.Setenv("GOLOOM_FAKE_LOAD", "ok")
	j = &Job{ID: "ok", Repo: "org/ok", Dir: ok, Files: []string{"ok.gguf"}, TotalMB: 1, ServerBin: self,
		Fetch: func(ctx context.Context, repo, name, d string) error {
			ggufFile(t, filepath.Join(d, name), map[string]uint32{"block_count": 4, "nextn_predict_layers": 1})
			return nil
		},
		Machine: func() Machine { return Machine{VRAMMB: 100000, Slots: 1, GPU: true} }}
	j.Run(context.Background())
	if !j.Mounted || !strings.Contains(j.Message, "« ok » installé (4 couches, tête MTP -> /rebench mesure si elle accélère la génération)") {
		t.Fatalf("installé : %+v", j)
	}
	j = &Job{ID: "ko", Dir: ok, Files: []string{"x.gguf"}, Fetch: func(context.Context, string, string, string) error { return errors.New("réseau coupé") }}
	j.Run(context.Background())
	if j.Mounted || !strings.Contains(j.Message, "Échec du téléchargement de « ko »") {
		t.Fatalf("échec : %+v", j)
	}
}
