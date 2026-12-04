package install

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/hf"
)

func files(spec ...any) []hf.File {
	var out []hf.File
	for i := 0; i < len(spec); i += 2 {
		name := spec[i].(string)
		out = append(out, hf.File{Filename: name, Parts: []string{name}, SizeMB: spec[i+1].(int),
			MMProj: strings.Contains(name, "mmproj"), Aux: strings.Contains(name, "mmproj") || strings.Contains(name, "imatrix")})
	}
	return out
}

func summary(params, femb float64, moe bool) gguf.Summary {
	return gguf.Summary{Params: uint64(params), FEmb: femb, MoE: moe}
}

func recommended(qs []Quant) []string {
	var out []string
	for _, q := range qs {
		if q.Recommended {
			out = append(out, q.Label)
		}
	}
	return out
}

func TestQuantLabel(t *testing.T) { // CAL-18
	for name, want := range map[string]string{
		"Ministral-3-3B-Instruct-2512-Q4_K_M.gguf":    "Q4_K_M",
		"Qwen3-30B-A3B-UD-IQ1_S.gguf":                 "IQ1_S",
		"BF16/Qwen3-30B-A3B-BF16-00001-of-00002.gguf": "BF16",
		"Ternary-Bonsai-2-9B-PQ2_0.gguf":              "PQ2_0",
		"gpt-oss-MXFP4_MOE.gguf":                      "MXFP4_MOE",
		"m-Q4_K_XL.gguf":                              "Q4_K_XL",
		"model.gguf":                                  "",
	} {
		if got := QuantLabel(name); got != want {
			t.Fatalf("%s : %q, attendu %q", name, got, want)
		}
	}
	sup := ParseFormats("  2  or  Q4_0    :  4.34G\n  15  or  Q4_K_M  :  4.58G\n  10  or  Q2_K    :  2.96G\n")
	if !sup["Q4_K_M"] || !sup["BF16"] || sup["PQ2_0"] {
		t.Fatalf("formats : %v", sup)
	}
	if !LabelSupported("Q4_K_XL", sup) || !LabelSupported("Q4_K", sup) || LabelSupported("PQ2_0", sup) {
		t.Fatal("libellés composés")
	}
}

func TestRecommendVRAMFirst(t *testing.T) { // CAL-19
	m := Machine{VRAMMB: 6144, RAMMB: 32768, Margin: 6144, Context: 16384, Slots: 1, GPU: true}
	dense7 := &Analysis{Summary: summary(7e9, 0.02, false), File: "m-Q4_K_M.gguf"}
	qs := Recommend("x/m-7B-GGUF", files("m-Q8_0.gguf", 7680, "m-Q4_K_M.gguf", 4506, "m-Q2_K.gguf", 2867), dense7, nil, m)
	if got := recommended(qs); len(got) != 1 || got[0] != "Q4_K_M" {
		t.Fatalf("dense 7B : %v", got)
	}
	for _, q := range qs {
		if q.Label == "Q2_K" && (!q.FullGPU || q.BPW == nil || *q.BPW >= 4) {
			t.Fatalf("Q2_K : %+v", q)
		}
	}
	dense27 := &Analysis{Summary: summary(27e9, 0.02, false)}
	qs = Recommend("x/m-27B-GGUF", files("a.gguf", 10240, "b.gguf", 7680, "c.gguf", 6144), dense27, nil, m)
	if got := recommended(qs); len(got) != 0 {
		t.Fatalf("dense 27B : %v", got)
	}
	if !strings.Contains(Inventory(qs), "aucun quant recommandé ici") {
		t.Fatalf("inventaire :\n%s", Inventory(qs))
	}
}

func TestRecommendFormatsAndMismatch(t *testing.T) { // CAL-18, CAL-19
	m := Machine{VRAMMB: 6144, RAMMB: 32768, Margin: 6144, Context: 16384, Slots: 1, GPU: true}
	sup := ParseFormats("  15  or  Q4_K_M  :  x\n")
	a := &Analysis{Summary: summary(3e9, 0.02, false)}
	qs := Recommend("x/m-3B-GGUF", files("m-PQ2_0.gguf", 900, "m-Q4_K_M.gguf", 1900, "mmproj-f16.gguf", 800), a, sup, m)
	if len(qs) != 2 || qs[0].Status != "unsupported" || qs[0].Recommended || !qs[1].Recommended {
		t.Fatalf("formats : %+v", qs)
	}
	if !strings.Contains(Inventory(qs), "format non annoncé par le moteur installé") {
		t.Fatalf("inventaire :\n%s", Inventory(qs))
	}
	drafter := &Analysis{Summary: summary(1.9e9, 0.02, false)}
	for _, q := range Recommend("x/Qwen3.8-27B-GGUF", files("m-Q4_K_M.gguf", 1200), drafter, nil, m) {
		if q.Status != "mismatch" || q.Recommended {
			t.Fatalf("taille annoncée sans rapport : %+v", q)
		}
	}
	// Sans en-tête : le plus gros qui tient en VRAM avec sa réserve.
	qs = Recommend("x/m-GGUF", files("s.gguf", 3000, "l.gguf", 4800, "f16.gguf", 7000), nil, nil, m)
	if got := recommended(qs); len(got) != 1 || qs[0].Filename != "s.gguf" || !qs[0].Recommended {
		t.Fatalf("sans en-tête : %+v", qs)
	}
}

// TestRecommendLazyTable : mémoire unifiée de 55,6 Go, Qwen4 en deux parties dont la
// dernière n'est que l'engram. Le moteur qui le lit sur le disque ne garde en RAM que le
// reste : le Q6 (49,8 Go de fichiers, 29 Go résidents) tient alors.
func TestRecommendLazyTable(t *testing.T) {
	fs := files("UD-Q4_K_XL/m-UD-Q4_K_XL-00001-of-00002.gguf", 34560, "UD-Q6_K_XL/m-UD-Q6_K_XL-00001-of-00002.gguf", 49800, "mmproj-BF16.gguf", 900)
	for i := range 2 {
		fs[i].Parts = append(fs[i].Parts, strings.Replace(fs[i].Filename, "00001-of", "00002-of", 1))
	}
	a := &Analysis{Summary: summary(56e9, 0, true), Split: true, LazyMB: map[string]int{fs[0].Filename: 10987, fs[1].Filename: 20750}}
	m := Machine{RAMMB: 55600, Margin: 6144, Context: 16384, Slots: 1, GPU: true, Lazy: true}
	qs := Recommend("u/Qwen4-35B-A3B-GGUF", fs, a, nil, m)
	if !qs[1].Fits || qs[0].LazyMB != 10987 || fmt.Sprint(recommended(qs)) != "[Q6_K_XL]" {
		t.Fatalf("engram sur le disque : %+v", qs)
	}
	if inv := Inventory(qs); !strings.Contains(inv, "33.8 Go (2 parties), dont 10.7 Go lus sur le disque") {
		t.Fatalf("inventaire :\n%s", inv)
	}
	m.Lazy = false // moteur sans --lazy-mode : la table est chargée en RAM
	qs = Recommend("u/Qwen4-35B-A3B-GGUF", fs, a, nil, m)
	if qs[1].Fits || qs[0].LazyMB != 0 || fmt.Sprint(recommended(qs)) != "[Q4_K_XL]" {
		t.Fatalf("engram en RAM : %+v", qs)
	}
}

// ggufBytes : en-tête GGUF v3 sans clé, tenseur i de elems[i] éléments à l'offset
// offs[i] (tailles par écart d'offsets, aucune donnée derrière).
func ggufBytes(names []string, elems, offs []uint64) []byte {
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
		le(elems[i])
		le(uint32(0))
		le(offs[i])
	}
	return b.Bytes()
}

// TestAnalyzeReadsLazyFromLastParts : une requête par quant découpé, sur sa dernière
// partie (là où Unsloth range l'engram), sans relire les premières.
func TestAnalyzeReadsLazyFromLastParts(t *testing.T) {
	split := func(dir string, sizeMB int) hf.File {
		p := []string{dir + "/m-" + dir + "-00001-of-00002.gguf", dir + "/m-" + dir + "-00002-of-00002.gguf"}
		return hf.File{Filename: p[0], Parts: p, SizeMB: sizeMB}
	}
	q4, q6 := split("UD-Q4_K_XL", 34560), split("UD-Q6_K_XL", 49800)
	body := map[string][]byte{
		q4.Parts[0]: ggufBytes([]string{"blk.0.ffn_up_exps.weight"}, []uint64{3e10}, []uint64{0}),
		q6.Parts[0]: ggufBytes([]string{"blk.0.ffn_up_exps.weight"}, []uint64{3e10}, []uint64{0}),
		q4.Parts[1]: ggufBytes([]string{"per_layer_token_embd.weight", "fin"}, []uint64{2e10, 1}, []uint64{0, 10987 << 20}),
		q6.Parts[1]: ggufBytes([]string{"per_layer_token_embd.weight", "fin"}, []uint64{2e10, 1}, []uint64{0, 20750 << 20}),
	}
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/u/Qwen4-35B-A3B-GGUF/resolve/main/")
		mu.Lock()
		asked = append(asked, name)
		mu.Unlock()
		raw, ok := body[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var a, b int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b)
		b = min(b, len(raw)-1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(raw)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(raw[a : b+1])
	}))
	defer srv.Close()
	a := Analyze(t.Context(), &hf.Client{Base: srv.URL, HTTP: srv.Client()}, "u/Qwen4-35B-A3B-GGUF", []hf.File{q4, q6}, nil)
	if a == nil || a.LazyMB[q4.Filename] != 10987 || a.LazyMB[q6.Filename] != 20750 {
		t.Fatalf("analyse : %+v", a)
	}
	slices.Sort(asked)
	if want := []string{q4.Parts[1], q6.Parts[0], q6.Parts[1]}; !slices.Equal(asked, want) {
		t.Fatalf("requêtes : %v, attendu %v", asked, want)
	}
}

func TestRecommendMoEBySpeed(t *testing.T) { // CAL-19
	m := Machine{VRAMMB: 6144, RAMMB: 65536, Margin: 6144, Context: 16384, Slots: 1, GPU: true}
	s := summary(35e9, 0.014, true)
	s.FExp, s.ExpertCount, s.ExpertUsed = 0.93, 256, 8
	a := &Analysis{Summary: s}
	qs := Recommend("x/m-35B-A3B-GGUF", files("m-Q4_K_M.gguf", 20000, "m-Q8_0.gguf", 36000, "m-BF16.gguf", 67000), a, nil, m)
	got := recommended(qs)
	if len(got) != 1 {
		t.Fatalf("MoE : %v", got)
	}
	for _, q := range qs {
		if q.TPS == nil || q.RAMShare == nil || *q.RAMShare <= 0 {
			t.Fatalf("estimation absente : %+v", q)
		}
		if q.Recommended && *q.TPS < 8 {
			t.Fatalf("recommandé sous 8 t/s : %+v", q)
		}
	}
}
