package install

import (
	"strings"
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
