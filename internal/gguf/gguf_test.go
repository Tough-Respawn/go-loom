package gguf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// kv est une paire de l'en-tête : typ = type GGUF, val = valeur Go (tableau : []any
// d'éléments de type elem).
type kv struct {
	key  string
	typ  uint32
	elem uint32
	val  any
}

type tensor struct {
	name  string
	dims  []uint64
	typ   uint32
	bytes uint64
}

// build écrit un GGUF v3 : en-tête, catalogue, données nulles (tailles par offsets).
func build(kvs []kv, tensors []tensor) []byte {
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { le(uint64(len(s))); b.WriteString(s) }
	var val func(typ uint32, elem uint32, v any)
	val = func(typ, elem uint32, v any) {
		switch typ {
		case 0:
			le(uint8(v.(int)))
		case 4:
			le(uint32(v.(int)))
		case 5:
			le(int32(v.(int)))
		case 6:
			le(float32(v.(float64)))
		case 7:
			le(v.(bool))
		case 8:
			str(v.(string))
		case 9:
			arr := v.([]any)
			le(elem)
			le(uint64(len(arr)))
			for _, x := range arr {
				val(elem, 0, x)
			}
		case 10:
			le(uint64(v.(int)))
		default:
			panic(typ)
		}
	}
	b.WriteString("GGUF")
	le(uint32(3))
	le(uint64(len(tensors)))
	le(uint64(len(kvs)))
	for _, p := range kvs {
		str(p.key)
		le(p.typ)
		val(p.typ, p.elem, p.val)
	}
	var off uint64
	for _, t := range tensors {
		str(t.name)
		le(uint32(len(t.dims)))
		for _, d := range t.dims {
			le(d)
		}
		le(t.typ)
		le(off)
		off += t.bytes
	}
	for b.Len()%32 != 0 {
		b.WriteByte(0)
	}
	b.Write(make([]byte, off))
	return b.Bytes()
}

// moe : MoE qwen35moe à 2 couches, la couche 0 récurrente, une tête nextn en couche 1.
func moe() []byte {
	return build([]kv{
		{"general.architecture", 8, 0, "qwen35moe"},
		{"general.alignment", 4, 0, 32},
		{"qwen35moe.block_count", 4, 0, 2},
		{"qwen35moe.context_length", 4, 0, 262144},
		{"qwen35moe.expert_count", 4, 0, 256},
		{"qwen35moe.expert_used_count", 4, 0, 8},
		{"qwen35moe.embedding_length", 4, 0, 64},
		{"qwen35moe.attention.head_count_kv", 4, 0, 2},
		{"qwen35moe.ssm.state_size", 4, 0, 128},
		{"qwen35moe.rope.freq_base", 6, 0, 1e6},
		{"qwen35moe.attention.sliding_window_pattern", 9, 7, []any{true, false}},
		{"tokenizer.ggml.tokens", 9, 8, []any{"a", "b", "c"}},
	}, []tensor{
		{"token_embd.weight", []uint64{64, 1000}, 8, 1000},
		{"blk.0.ssm_a", []uint64{64}, 0, 100},
		{"blk.0.attn_qkv.weight", []uint64{64, 64}, 8, 200},
		{"blk.0.ffn_gate_exps.weight", []uint64{64, 64, 256}, 8, 5000},
		{"blk.1.attn_k.weight", []uint64{64, 32}, 8, 300},
		{"blk.1.attn_v.weight", []uint64{64, 32}, 8, 300},
		{"blk.1.nextn.eh_proj", []uint64{64}, 8, 50},
		{"blk.1.ffn_up_exps.weight", []uint64{64, 64, 256}, 8, 5000},
		{"output_norm.weight", []uint64{64}, 0, 40},
		{"output.weight", []uint64{64, 1000}, 142, 1010},
	})
}

func TestReadLocalMoE(t *testing.T) { // CAL-26
	path := filepath.Join(t.TempDir(), "m.gguf")
	os.WriteFile(path, moe(), 0o644)
	f, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m := f.Meta()
	if m.Architecture != "qwen35moe" || m.Layers != 2 || m.ContextLength != 262144 || m.ExpertCount != 256 ||
		m.ExpertUsed != 8 || m.EmbeddingLength != 64 || m.HeadCountKV != 2 || !m.Recurrent || m.SSMStateSize != 128 {
		t.Fatalf("méta : %+v", m)
	}
	if len(m.PatternLayers) != 2 || !m.PatternLayers[0] || m.PatternLayers[1] {
		t.Fatalf("motif de fenêtre : %+v", m.PatternLayers)
	}
	if _, ok := f.KV["tokenizer.ggml.tokens"]; !ok || f.KV["tokenizer.ggml.tokens"] != nil {
		t.Fatalf("tableau du tokenizer : présent et non gardé attendu, %v", f.KV["tokenizer.ggml.tokens"])
	}
	w := f.Weights()
	if w.Total != 13000 || w.Families["experts"] != 10000 || w.Families["recurrent"] != 300 ||
		w.Families["attention"] != 600 || w.Families["embeddings"] != 1000 || w.Families["output"] != 1050 || w.Families["autres"] != 50 {
		t.Fatalf("familles : %+v", w)
	}
	if fmt.Sprint(w.AttentionLayers) != "[]" || fmt.Sprint(w.RecurrentLayers) != "[0]" || fmt.Sprint(w.NextNLayers) != "[1]" ||
		fmt.Sprint(w.PerLayer) != "[5300 5650]" || fmt.Sprint(w.ExpertsPerLayer) != "[5000 5000]" || w.TiedOutput {
		t.Fatalf("couches : %+v", w)
	}

	s := f.Summary()
	if !s.MoE || s.Params == 0 || s.FExp <= 0 || s.FExp >= 1 || s.FEmb != 1000.0/13000 || !s.Recurrent ||
		fmt.Sprint(s.UnknownTypes) != "[142]" || s.KVPerToken != 64 {
		t.Fatalf("résumé : %+v", s)
	}
}

// CAL-17 : une couche à `head_count_kv` nul (récurrente) n'a pas de cache KV, même si
// elle porte des tenseurs attn_k et attn_v.
func TestSummarySkipsLayersWithoutKV(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.gguf")
	os.WriteFile(path, build([]kv{
		{"general.architecture", 8, 0, "hybride"},
		{"hybride.embedding_length", 4, 0, 64},
		{"hybride.attention.head_count_kv", 9, 4, []any{0, 1}},
	}, []tensor{
		{"blk.0.attn_k.weight", []uint64{64, 9000}, 8, 300},
		{"blk.0.attn_v.weight", []uint64{64, 9000}, 8, 300},
		{"blk.1.attn_k.weight", []uint64{64, 32}, 8, 300},
		{"blk.1.attn_v.weight", []uint64{64, 32}, 8, 300},
	}), 0o644)
	f, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if s := f.Summary(); s.KVPerToken != 64 {
		t.Fatalf("KV par token : %d, 64 attendu (couche 1 seule)", s.KVPerToken)
	}
}

// TestLazyTable : la table par couche (engram de qwen4exp) a sa propre famille et se
// compte sur toutes les parties, là où Unsloth la range (dernière partie seule).
func TestLazyTable(t *testing.T) {
	dir := t.TempDir()
	part1 := filepath.Join(dir, "m-00001-of-00002.gguf")
	part2 := filepath.Join(dir, "m-00002-of-00002.gguf")
	os.WriteFile(part1, moe(), 0o644)
	os.WriteFile(part2, build([]kv{{"split.no", 4, 0, 1}, {"split.count", 4, 0, 2}}, []tensor{
		{"per_layer_token_embd.weight", []uint64{256, 1000}, 20, 7000},
	}), 0o644)
	f, err := Open(part2)
	if err != nil {
		t.Fatal(err)
	}
	if w := f.Weights(); w.Families["lazy"] != 7000 || w.Families["autres"] != 0 {
		t.Fatalf("familles de la partie 2 : %+v", w.Families)
	}
	if f.Lazy() != 7000 {
		t.Fatalf("Lazy : %d", f.Lazy())
	}
	if g, _ := Open(part1); g.Lazy() != 0 || g.Weights().Families["lazy"] != 0 {
		t.Fatalf("partie 1 sans table : %d", g.Lazy())
	}
	if n := LazyBytes(part1, part2, filepath.Join(dir, "absente.gguf")); n != 7000 {
		t.Fatalf("LazyBytes : %d", n)
	}
	if !LazyTensor("per_layer_token_embd.weight") || LazyTensor("per_layer_token_embd.scale") || LazyTensor("token_embd.weight") {
		t.Fatal("LazyTensor")
	}
}

// TestRealFiles : en-têtes de vrais GGUF (GOLOOM_REAL_GGUFS, chemins séparés par `;`).
func TestRealFiles(t *testing.T) {
	paths := os.Getenv("GOLOOM_REAL_GGUFS")
	if paths == "" {
		t.Skip("GOLOOM_REAL_GGUFS non posé")
	}
	for _, p := range strings.Split(paths, ";") {
		f, err := Open(p)
		if err != nil {
			t.Fatalf("%s : %v", p, err)
		}
		w := f.Weights()
		t.Logf("%s\n  méta %+v\n  résumé %+v\n  total %d Mo, couches KV %v, récurrentes %d, nextn %v", filepath.Base(p), f.Meta(), f.Summary(), w.Total>>20, w.AttentionLayers, len(w.RecurrentLayers), w.NextNLayers)
	}
}

func TestRejectsCorruptHeaders(t *testing.T) { // CAL-26
	var huge bytes.Buffer
	huge.WriteString("GGUF")
	binary.Write(&huge, binary.LittleEndian, uint32(3))
	binary.Write(&huge, binary.LittleEndian, uint64(0))
	binary.Write(&huge, binary.LittleEndian, uint64(1))
	binary.Write(&huge, binary.LittleEndian, uint64(1)<<62) // longueur de clé
	cases := map[string][]byte{
		"magie":     []byte("GGML\x03\x00\x00\x00"),
		"version":   append([]byte("GGUF"), 1, 0, 0, 0),
		"chaîne":    huge.Bytes(),
		"tronqué":   moe()[:200],
		"alignment": build([]kv{{"general.alignment", 4, 0, 48}}, nil),
	}
	for name, raw := range cases {
		_, err := Read(bytes.NewReader(raw), int64(len(raw)))
		if err == nil || errors.Is(err, ErrUnknownType) {
			t.Fatalf("%s : %v", name, err)
		}
		if name == "chaîne" && !strings.Contains(err.Error(), "en-tête corrompu") {
			t.Fatalf("chaîne 2^62 : %v", err)
		}
	}
	bad := build([]kv{{"x", 4, 0, 1}}, nil)
	binary.LittleEndian.PutUint32(bad[24+8+1:], 99) // type de la valeur de "x"
	if _, err := Read(bytes.NewReader(bad), int64(len(bad))); !errors.Is(err, ErrUnknownType) {
		t.Fatalf("type 99 : %v", err)
	}
}

func TestReadRemoteByRanges(t *testing.T) { // CAL-17
	raw := moe()
	var served atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a, b int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b)
		if b >= len(raw) {
			b = len(raw) - 1
		}
		w.Header().Set("Content-Range", "bytes "+strconv.Itoa(a)+"-"+strconv.Itoa(b)+"/"+strconv.Itoa(len(raw)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(raw[a : b+1])
		served.Add(int64(b + 1 - a))
	}))
	defer srv.Close()
	f, err := ReadURL(t.Context(), http.DefaultClient, srv.URL+"/m.gguf")
	if err != nil {
		t.Fatal(err)
	}
	if s := f.Summary(); !s.MoE || s.FEmb != 1000.0/13000 {
		t.Fatalf("résumé distant : %+v", s)
	}
	if served.Load() != int64(len(raw)) { // un seul bloc de 4 Mio couvre ce petit fichier
		t.Fatalf("octets servis : %d", served.Load())
	}
}

// TestReadRemoteSmallHeaderIsCheap : la partie qui ne porte que l'engram (en-tête de
// quelques centaines d'octets devant 11 Go) se lit sans tirer 4 Mio.
func TestReadRemoteSmallHeaderIsCheap(t *testing.T) {
	raw := build([]kv{{"split.no", 4, 0, 1}}, []tensor{{"per_layer_token_embd.weight", []uint64{256, 1000}, 20, 3 << 20}})
	var served atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a, b int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b)
		b = min(b, len(raw)-1)
		w.Header().Set("Content-Range", "bytes "+strconv.Itoa(a)+"-"+strconv.Itoa(b)+"/"+strconv.Itoa(len(raw)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(raw[a : b+1])
		served.Add(int64(b + 1 - a))
	}))
	defer srv.Close()
	f, err := ReadURL(t.Context(), http.DefaultClient, srv.URL+"/m-00002-of-00002.gguf")
	if err != nil {
		t.Fatal(err)
	}
	if f.Lazy() != 3<<20 {
		t.Fatalf("Lazy distant : %d", f.Lazy())
	}
	if served.Load() > 256<<10 {
		t.Fatalf("octets servis pour un en-tête minuscule : %d", served.Load())
	}
}
