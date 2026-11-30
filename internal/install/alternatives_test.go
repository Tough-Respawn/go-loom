package install

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

func TestFamilyStemAndHitSize(t *testing.T) { // CAL-21
	for in, want := range map[string]string{"x/Qwen3.8-27B-GGUF": "Qwen3.8", "org/ab-7B": "", "org/sans-taille-GGUF": "", "": ""} {
		if got := FamilyStem(in); got != want {
			t.Fatalf("%q : %q, attendu %q", in, got, want)
		}
	}
	// Hugging Face a lu un auxiliaire : le nom fait foi.
	if p, a := hitSize(hf.FamilyHit{ID: "x/Qwen3.8-27B-GGUF", Params: 1_900_000_000, Arch: "qwen3"}); p != 27e9 || a != 0 {
		t.Fatalf("taille sous la moitié du nom : %g %g", p, a)
	}
	if p, _ := hitSize(hf.FamilyHit{ID: "x/Qwen3.8-27B-GGUF", Params: 27_300_000_000, Arch: "clip"}); p != 27e9 {
		t.Fatalf("architecture clip : %g", p)
	}
	if p, a := hitSize(hf.FamilyHit{ID: "x/Qwen3.6-35B-A3B-GGUF", Params: 34_700_000_000, Arch: "qwen3moe"}); p != 34.7e9 || a != 3e9 {
		t.Fatalf("MoE : %g %g", p, a)
	}
}

func TestThirdPartyOrigin(t *testing.T) { // CAL-21
	parents := map[string][2]string{
		"unsloth/Qwen3-8B-GGUF":                    {"quantized", "Qwen/Qwen3-8B"},
		"Qwen/Qwen3-8B-GGUF":                       {"quantized", "Qwen/Qwen3-8B"},
		"bartowski/Qwen_Qwen3-8B-abliterated-GGUF": {"quantized", "Qwen/Qwen3-8B"},
		"Empero/Qwen3.8-35B-A3B-GGUF":              {"quantized", "Empero/Qwen3.8-35B-A3B"},
		"Empero/Qwen3.8-35B-A3B":                   {"finetune", "Qwen/Qwen3.6-35B-A3B"},
	}
	parentOf := func(repo string) (string, string, bool, error) {
		if repo == "panne/x" {
			return "", "", false, errors.New("HTTP 500")
		}
		p, ok := parents[repo]
		return p[0], p[1], ok, nil
	}
	for repo, want := range map[string]string{
		"unsloth/Qwen3-8B-GGUF":                    "", // simple quantification par un tiers
		"Qwen/Qwen3-8B-GGUF":                       "", // éditeur d'origine
		"bartowski/Qwen_Qwen3-8B-abliterated-GGUF": "Qwen/Qwen3-8B",
		"Empero/Qwen3.8-35B-A3B-GGUF":              "Qwen/Qwen3.6-35B-A3B",
		"sans/filiation":                           "",
		"panne/x":                                  "", // filiation illisible : rien n'est affirmé
	} {
		if got := thirdPartyOrigin(repo, parentOf); got != want {
			t.Fatalf("%s : %q, attendu %q", repo, got, want)
		}
	}
}

// familyHF : un dense 70B, ses cousins de famille et leurs fichiers ; bad compte les
// dépôts lus qui n'auraient pas dû être évalués.
type familyHF struct{ bad *atomic.Int32 }

func (f familyHF) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sib := func(files ...string) string {
		var parts []string
		for i := 0; i < len(files); i += 2 {
			parts = append(parts, fmt.Sprintf(`{"rfilename":%q,"size":%s}`, files[i], files[i+1]))
		}
		return `"siblings":[` + strings.Join(parts, ",") + `]`
	}
	switch r.URL.Path {
	case "/api/models":
		if r.URL.Query().Get("search") != "Llama-3.3" {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, `[
			{"id":"meta/Llama-3.3-70B-GGUF","gguf":{"total":70000000000,"architecture":"llama"},"tags":["base_model:meta/Llama-3.3-70B"]},
			{"id":"a/Llama-3.3-8B-GGUF","gguf":{"total":8000000000,"architecture":"llama"}},
			{"id":"a/Llama-3.3-8B-GGUF","gguf":{"total":8000000000,"architecture":"llama"}},
			{"id":"d/Llama-3.3-8B-Q-GGUF","gguf":{"total":8000000000,"architecture":"llama"}},
			{"id":"c/Llama-3.3-0.3B-GGUF","gguf":{"total":300000000,"architecture":"llama"}},
			{"id":"b/Llama-3.3-3B-GGUF","gguf":{"total":3000000000,"architecture":"llama"}}]`)
	case "/api/models/meta/Llama-3.3-70B-GGUF":
		fmt.Fprint(w, `{`+sib("l-Q4_K_M.gguf", "41943040000", "l-Q2_K.gguf", "27262976000")+`}`)
	case "/api/models/a/Llama-3.3-8B-GGUF":
		fmt.Fprint(w, `{`+sib("a-Q4_K_M.gguf", "4718592000", "a-Q8_0.gguf", "8388608000")+`,"tags":["base_model:quantized:meta/Llama-3.3-8B"]}`)
	case "/api/models/b/Llama-3.3-3B-GGUF":
		fmt.Fprint(w, `{`+sib("b-Q4_K_M.gguf", "2097152000", "b-Q8_0.gguf", "3355443200")+`,"tags":["base_model:finetune:meta/Llama-3.3-3B"]}`)
	case "/api/models/d/Llama-3.3-8B-Q-GGUF", "/api/models/c/Llama-3.3-0.3B-GGUF":
		f.bad.Add(1)
		http.NotFound(w, r)
	case "/api/models/meta/Llama-3.3-8B", "/api/models/meta/Llama-3.3-3B":
		fmt.Fprint(w, `{"tags":[]}`)
	default:
		http.NotFound(w, r) // en-têtes GGUF illisibles : recommandation sur la taille
	}
}

// CAL-21, installeur console : mêmes alternatives, « a » ouvre l'inventaire du premier.
func TestSetupProposesFamilyAlternatives(t *testing.T) {
	srv := httptest.NewServer(familyHF{&atomic.Int32{}})
	defer srv.Close()
	s, out := setupFor(t, t.TempDir(), false, "a\n")
	s.HF = &hf.Client{Base: srv.URL, HTTP: srv.Client()}
	s.defaults()
	s.installRepo("meta/Llama-3.3-70B-GGUF", runtime.Hardware{GPU: true, Discrete: true, TotalMB: 6144}, &config.Config{ModelsRoots: []string{t.TempDir()}})
	for _, want := range []string{"    a. a/Llama-3.3-8B-GGUF : dense 8.0B, Q4_K_M 4.4 Go, tout en VRAM\n", "  Quants de a/Llama-3.3-8B-GGUF :"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("sans %q :\n%s", want, out)
		}
	}
}

// CAL-21 : dense 70B sur machine 6 Go, alternatives listées par lettre, « a » ouvre
// l'inventaire du premier.
func TestWizardProposesFamilyAlternatives(t *testing.T) {
	bad := &atomic.Int32{}
	srv := httptest.NewServer(familyHF{bad})
	defer srv.Close()
	w := NewWizard(WizardDeps{Config: wizardConfig(t, t.TempDir()), HF: &hf.Client{Base: srv.URL, HTTP: srv.Client()},
		Machine: func() Machine {
			return Machine{VRAMMB: 6144, RAMMB: 32768, Margin: 6144, Context: 16384, Slots: 1, GPU: true}
		}})
	r, choices, _, _, _ := w.Step("/add-model local meta/Llama-3.3-70B-GGUF")
	for _, want := range []string{
		"aucun quant recommandé ici",
		"a. a/Llama-3.3-8B-GGUF : dense 8.0B, Q4_K_M 4.4 Go, tout en VRAM\n",
		"b. b/Llama-3.3-3B-GGUF : dense 3.0B, Q8_0 3.1 Go, tout en VRAM, dérivé tiers de meta/Llama-3.3-3B\n",
	} {
		if !strings.Contains(r, want) {
			t.Fatalf("sans %q :\n%s", want, r)
		}
	}
	if strings.Contains(r, "c. ") || strings.Join(choices, ",") != "1,2,a,b" || bad.Load() != 0 {
		t.Fatalf("choix : %v, dépôts exclus lus : %d\n%s", choices, bad.Load(), r)
	}
	if r, _, _, _, _ = w.Step("a"); !strings.Contains(r, "Quants de a/Llama-3.3-8B-GGUF :") || !strings.Contains(r, "a-Q4_K_M.gguf : 4.4 Go, entier en VRAM  <- recommandé") {
		t.Fatalf("lettre a :\n%s", r)
	}
}
