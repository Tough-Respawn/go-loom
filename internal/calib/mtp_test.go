package calib

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// mtpSonde : tout-GPU qui tourne ; génération de base 10 t/s sur les tâches réelles, et
// celle que donne la tête MTP (0 : le serveur refuse de démarrer avec elle).
type mtpSonde struct {
	fakeSonde
	m    config.Local
	with float64
	log  *[]string
}

func (s *mtpSonde) note(what string) {
	if s.m.MTPDraft > 0 {
		what += "+mtp"
	}
	*s.log = append(*s.log, what)
}

func (s *mtpSonde) Run(ctx, depth int) (Point, error) {
	s.note("run")
	return s.fakeSonde.Run(ctx, depth)
}

func (s *mtpSonde) Usage(int) ([]Usage, error) {
	s.note("usage")
	if s.m.MTPDraft == 0 {
		return []Usage{{Task: "code", Tokens: 100, TG: 10}, {Task: "prose", Tokens: 100, TG: 10}}, nil
	}
	if s.with == 0 {
		return nil, errors.New("chargement KO (llama-server sorti, code 1)")
	}
	return []Usage{{Task: "code", Tokens: 100, TG: s.with}, {Task: "prose", Tokens: 100, TG: s.with}}, nil
}

// TestRunMTP : la calibration mesure la tête MTP d'un modèle qui en a une, sur des tâches
// réelles, et n'écrit l'option que si elle rapporte assez.
func TestRunMTP(t *testing.T) {
	for _, c := range []struct {
		name    string
		toml    string // réglages MTP déjà dans le model.toml
		head    int64
		with    float64
		ramMB   int
		draft   any // mtp_draft écrit après Apply ; nil = absent
		pmin    any
		verdict string
		usages  int
	}{
		{"gain net", "", 1, 12.8, 32768, int64(3), 0.6, "10 → 12.8 t/s", 2},
		{"gain trop faible", "", 1, 10.5, 32768, nil, nil, "sous les 10 %", 4},
		{"serveur qui refuse la tête", "", 1, 0, 32768, nil, nil, "sorti, code 1", 2},
		{"active, petit gain : gardée", "mtp_draft = 3\nmtp_p_min = 0.6\n", 1, 10.5, 32768, int64(3), 0.6, "conservée", 2},
		{"active et plus lente", "mtp_draft = 3\nmtp_p_min = 0.6\n", 1, 8, 32768, int64(0), nil, "retirée", 2},
		{"réglage du model.toml gardé", "mtp_draft = 2\nmtp_p_min = 0.5\n", 1, 12.8, 32768, int64(2), 0.5, "10 → 12.8 t/s", 2},
		{"sans tête", "", 0, 12.8, 32768, nil, nil, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "models", "local", "text", "q")
			os.MkdirAll(dir, 0o755)
			kv := map[string]any{"general.architecture": "llama", "llama.block_count": int64(2), "llama.context_length": int64(262144),
				"llama.embedding_length": int64(64), "llama.attention.head_count_kv": int64(2)}
			tensors := []gguf.Tensor{{Name: "blk.0.attn_k.weight", Elems: 64 * 64, Size: 1 << 20}, {Name: "blk.0.attn_v.weight", Elems: 64 * 64, Size: 1 << 20}}
			if c.head > 0 {
				kv["llama.nextn_predict_layers"] = c.head
				tensors = append(tensors, gguf.Tensor{Name: "blk.1.nextn.eh_proj.weight", Elems: 1, Size: 1 << 20})
			}
			writeGGUF(t, filepath.Join(dir, "q.gguf"), &gguf.File{KV: kv, Tensors: append(tensors, gguf.Tensor{Name: "fin", Elems: 1})})
			os.WriteFile(filepath.Join(dir, "model.toml"), []byte("repo = \"r\"\nfilename = \"q.gguf\"\nn_layers = 2\nsize_mb = 3\n"+c.toml), 0o644)
			os.MkdirAll(filepath.Join(root, "config"), 0o755)
			cfg, err := config.Load(root)
			if err != nil || len(cfg.Locals) != 1 {
				t.Fatalf("config : %v %+v", err, cfg)
			}
			var log []string
			o := Options{Root: root, Model: cfg.Locals[0], Server: config.Server{Context: 8192, NParallel: 1, HeadroomMB: 640},
				HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 6144, FreeMB: 6000, Threads: 12}, RAMTotalMB: c.ramMB, Source: "/rebench",
				Sonde: func(m config.Local) Sonde {
					return &mtpSonde{fakeSonde{fakeProbe{tg: golden()}, 721, 6}, m, c.with, &log}
				}}
			out := Run(o)
			if out.Err != "" {
				t.Fatal(out.Err)
			}
			text, trace := strings.Join(out.Verdict, "\n"), strings.Join(log, " ")
			if n := strings.Count(trace, "usage"); n != c.usages || c.verdict == "" && strings.Contains(text, "MTP") || !strings.Contains(text, c.verdict) {
				t.Fatalf("%d mesures, verdict :\n%s", n, text)
			}
			// Placement comparé sans la tête ; contexte et réglage final avec, si elle est retenue.
			if c.usages > 0 {
				before, after := trace[:strings.Index(trace, "usage")], trace[strings.LastIndex(trace, "usage"):]
				kept := c.draft != nil && c.draft != int64(0)
				if strings.Contains(before, "+mtp") || strings.Contains(after, "run+mtp") != kept || strings.Contains(after, "run ") == kept {
					t.Fatalf("ordre des mesures : %s", trace)
				}
			}
			if err := Apply(o, out); err != nil {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(filepath.Join(dir, "model.toml"))
			d, _ := config.Load(root)
			got := map[string]any{"mtp_draft": nil, "mtp_p_min": nil}
			if strings.Contains(string(after), "mtp_draft") {
				got["mtp_draft"] = int64(d.Locals[0].MTPDraft)
			}
			if strings.Contains(string(after), "mtp_p_min") {
				got["mtp_p_min"] = d.Locals[0].MTPPMin
			}
			if got["mtp_draft"] != c.draft || got["mtp_p_min"] != c.pmin {
				t.Fatalf("model.toml :\n%s", after)
			}
		})
	}
}

// TestCompareMTPDoesNotFit : mémoire insuffisante avec la tête, sur une estimation sûre :
// rien n'est lancé.
func TestCompareMTPDoesNotFit(t *testing.T) {
	f := catalogFile(5, false, 0)
	f.Tensors = append(f.Tensors, gguf.Tensor{Name: "blk.4.nextn.eh_proj.weight", Elems: 1, Size: 7 * mib})
	var log []string
	o := Options{HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 500}, RAMTotalMB: 32768, Server: config.Server{Context: 4096},
		Sonde: func(m config.Local) Sonde { return &mtpSonde{m: m, with: 20, log: &log} }}
	r := compareMTP(o, config.Local{}, f, Placement{Label: "gpu_total", NGL: 999}, nil, false, func(string) {})
	if r.Elected || len(log) != 0 || !strings.Contains(r.Mechanism, "ne tient pas") {
		t.Fatalf("%+v, mesures %v", r, log)
	}
	if r = compareMTP(o, config.Local{}, f, Placement{Label: "gpu_total", NGL: 999}, nil, true, func(string) {}); !r.Elected {
		t.Fatalf("estimation incertaine : le serveur tranche : %+v", r)
	}
	// Mesure de base en échec : rien n'est comparé, le réglage du model.toml reste.
	o.Sonde = func(config.Local) Sonde { return &fakeSonde{} }
	for _, draft := range []int{0, 2} {
		o.Model = config.Local{MTPDraft: draft, MTPPMin: 0.5}
		if r = compareMTP(o, config.Local{}, f, Placement{Label: "gpu_total", NGL: 999}, nil, true, func(string) {}); r.Elected != (draft > 0) || !strings.Contains(r.Mechanism, "réglage inchangé") {
			t.Fatalf("base en échec, mtp_draft %d : %+v", draft, r)
		}
	}
}

// TestServerProbeUsage : tâches réelles envoyées au vrai point d'entrée de discussion,
// aux réglages de l'exécutant.
func TestServerProbeUsage(t *testing.T) {
	p, dir := newProbe(t)
	us, err := p.Usage(4096)
	if err != nil || len(us) != len(usageTasks) || us[0].TG != 21.37 || us[0].Draft != 40 || us[0].Accepted != 30 {
		t.Fatalf("%+v %v", us, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "completions.jsonl"))
	chats := 0
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var body map[string]any
		json.Unmarshal([]byte(l), &body)
		if body["messages"] == nil {
			continue
		}
		chats++
		if body["repeat_penalty"] != 1.1 || body["ignore_eos"] != true || body["max_tokens"] != float64(usageTokens) || body["temperature"] != nil {
			t.Fatalf("requête : %s", l)
		}
	}
	if chats != len(usageTasks) {
		t.Fatalf("%d discussions", chats)
	}
}
