package calib

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/gguf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

const mib = 1 << 20

// catalogFile : en-tête en mémoire, couches de 100 Mio (attention 20, FFN ou experts 80),
// embeddings 50 Mio, sortie liée ; recurrent > 0 : les premières couches sont des SSM.
func catalogFile(layers int, moe bool, recurrent int) *gguf.File {
	f := &gguf.File{KV: map[string]any{"general.architecture": "llama", "llama.block_count": int64(layers), "llama.embedding_length": int64(1024),
		"llama.attention.head_count": int64(8), "llama.attention.head_count_kv": int64(2), "llama.context_length": int64(32768)}}
	if recurrent > 0 {
		for k, v := range map[string]int64{"conv_kernel": 4, "inner_size": 4096, "state_size": 128, "group_count": 16} {
			f.KV["llama.ssm."+k] = v
		}
	}
	add := func(name string, elems, mb uint64) {
		f.Tensors = append(f.Tensors, gguf.Tensor{Name: name, Elems: elems, Size: mb * mib})
	}
	add("token_embd.weight", 1024*1000, 50)
	for i := range layers {
		p := fmt.Sprintf("blk.%d.", i)
		if i < recurrent {
			add(p+"ssm_in.weight", 1, 20)
		} else {
			add(p+"attn_q.weight", 1024*1024, 10)
			add(p+"attn_k.weight", 1024*256, 5)
			add(p+"attn_v.weight", 1024*256, 5)
		}
		if moe {
			add(p+"ffn_gate_exps.weight", 1, 60)
			add(p+"ffn_up.weight", 1, 20)
		} else {
			add(p+"ffn_up.weight", 1, 80)
		}
	}
	add("output_norm.weight", 1024, 0)
	return f
}

func TestLayoutSplit(t *testing.T) { // CAL-34 : règle des couches de llama.cpp
	l := newLayout(catalogFile(4, false, 0), 4096, 1, 2, false) // KV : 512 éléments x 4096 x 2 o = 4 Mio par couche
	for _, c := range []struct {
		p         Placement
		dev, host int
	}{
		{Placement{Label: "gpu_total", NGL: 999}, 400 + 50 + 16, 50},      // sortie liée : token_embd dupliqué
		{Placement{Label: "gpu_partiel", NGL: 4}, 300 + 50 + 12, 150 + 4}, // -ngl n_layers : couche 0 sur CPU
		{Placement{Label: "gpu_partiel", NGL: 1}, 0 + 50, 450 + 16},       // la sortie passe en premier
		{Placement{Label: "cpu"}, 0, 450 + 16},
	} {
		if dev, host := l.split(c.p); int(dev/mib) != c.dev || int(host/mib) != c.host {
			t.Errorf("%s : device %d hôte %d, attendu %d et %d", c.p.Key(), int(dev/mib), int(host/mib), c.dev, c.host)
		}
	}
	m := newLayout(catalogFile(4, true, 0), 4096, 1, 2, false)
	if dev, host := m.split(Placement{Label: "experts_cpu", NGL: 999}); int(dev/mib) != 160+50+16 || int(host/mib) != 240+50 {
		t.Errorf("experts_cpu : %d / %d", int(dev/mib), int(host/mib))
	}
	if dev, host := m.split(Placement{Label: "experts_partiel", NGL: 999, NCPUMoE: 1}); int(dev/mib) != 340+50+16 || int(host/mib) != 60+50 {
		t.Errorf("experts_partiel_n1 : %d / %d", int(dev/mib), int(host/mib))
	}
}

// TestLayoutLazyTable : la table d'entrée (engram) n'est jamais sur le device ; lue sur
// le disque (binaire qui connaît --lazy-mode), elle ne pèse pas non plus côté hôte.
func TestLayoutLazyTable(t *testing.T) {
	f := catalogFile(4, false, 0)
	f.Tensors = append(f.Tensors, gguf.Tensor{Name: "per_layer_token_embd.weight", Elems: 1, Size: 5000 * mib})
	m := config.Local{LazyMB: 5000}
	for _, c := range []struct {
		loadMode bool
		host     int
	}{{true, 50}, {false, 5050}} {
		o := Options{HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 1000}, RAMTotalMB: 32768, LoadMode: c.loadMode}
		in := o.planInput(f, m, 4096, 1, 2, 0, nil)
		if dev, host := in.Lay.split(Placement{Label: "gpu_total", NGL: 999}); int(dev/mib) != 400+50+16 || int(host/mib) != c.host {
			t.Errorf("load-mode %v : device %d hôte %d, attendu 466 et %d", c.loadMode, int(dev/mib), int(host/mib), c.host)
		}
	}
}

// TestLayoutMTP : la tête MTP (bloc nextn, dernière couche) n'est chargée que si le
// model.toml l'active ; elle pèse alors ses poids et son cache KV, que llama.cpp laisse
// en f16 même quand celui du modèle est en q8_0.
func TestLayoutMTP(t *testing.T) {
	f := catalogFile(5, false, 0)
	f.Tensors = append(f.Tensors, gguf.Tensor{Name: "blk.4.nextn.eh_proj.weight", Elems: 1, Size: 7 * mib})
	for _, c := range []struct {
		draft, dev, host, kv int
	}{{0, 400 + 50 + 8, 50, 8}, {3, 400 + 50 + 8 + 107 + 4, 50, 12}} {
		o := Options{HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 1000}, RAMTotalMB: 32768}
		in := o.planInput(f, config.Local{MTPDraft: c.draft}, 4096, 1, 1, 0, nil)
		if dev, host := in.Lay.split(Placement{Label: "gpu_total", NGL: 999}); int(dev/mib) != c.dev || int(host/mib) != c.host || in.KVMB != c.kv {
			t.Errorf("mtp_draft %d : device %d hôte %d contexte %d, attendu %d, %d et %d", c.draft, int(dev/mib), int(host/mib), in.KVMB, c.dev, c.host, c.kv)
		}
	}
}

func TestPlanInputRecurrentAndCheckpoints(t *testing.T) { // CAL-34 : état vivant device, checkpoints hôte
	f := catalogFile(4, false, 3) // 3 couches SSM, 1 couche d'attention
	o := Options{HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 1400}, RAMTotalMB: 3072 + 500, Server: config.Server{HeadroomMB: 0}}
	in := o.planInput(f, config.Local{}, 4096, 2, 2, 32, nil)
	// État d'une séquence : 3 couches x (3 x (4096 + 2x16x128) + 128 x 4096) x 4 o = 6,28 Mio.
	if in.HostExtraMB != 402 || in.Lay == nil {
		t.Fatalf("checkpoints : %d Mo, catalogue %v", in.HostExtraMB, in.Lay != nil)
	}
	ok, why := in.fits(Placement{Label: "gpu_total", NGL: 999})
	// Device : poids 400 + 50, KV d'une couche x 2 slots 8, état vivant 12 ; hôte : 50 + 402.
	if !ok || !strings.Contains(why, "470 Mo device") || !strings.Contains(why, "452 Mo hôte") || strings.Contains(why, "~") {
		t.Fatalf("tout GPU : %v %s", ok, why)
	}
	o.RAMTotalMB = 3072 + 400 // les checkpoints ne tiennent plus côté hôte
	if ok, why := o.planInput(f, config.Local{}, 4096, 2, 2, 32, nil).fits(Placement{Label: "gpu_total", NGL: 999}); ok {
		t.Fatalf("checkpoints hors budget hôte : %s", why)
	}
}

func TestPlanCatalogPartialDense(t *testing.T) { // CAL-34 : -ngl maximal par la recherche couche par couche
	f := catalogFile(10, false, 0) // 1050 Mio de poids, 4 Mio de KV par couche à 4096
	o := Options{HW: runtime.Hardware{GPU: true, Discrete: true, TotalMB: 600}, RAMTotalMB: 32768, Server: config.Server{HeadroomMB: 0}}
	p := planPlacements(o.planInput(f, config.Local{}, 4096, 1, 2, 0, nil))
	// -ngl k : (k-1) couches + sortie liée 50 Mio ; 5 couches -> 50 + 500 + 20 = 570 <= 600.
	var keys []string
	for _, c := range p.Cands {
		keys = append(keys, c.Key())
	}
	if fmt.Sprint(keys) != "[gpu_partiel_ngl6 gpu_partiel_ngl5]" || strings.Contains(p.Cands[0].Fit, "~") || !strings.Contains(p.Cands[0].Fit, "catalogue") {
		t.Fatalf("partiels : %v %+v", keys, p.Cands)
	}
}
