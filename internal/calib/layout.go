package calib

import (
	"cmp"
	"regexp"
	"strconv"

	"github.com/Tough-Respawn/go-loom/internal/gguf"
)

// layout : mémoire ventilée couche par couche depuis le catalogue des tenseurs (CAL-34).
// Poids selon la règle des couches de llama.cpp ; KV et état récurrent vivant vivent avec
// leur couche (src/llama-kv-cache.cpp, src/llama-memory-recurrent.cpp).
type layout struct {
	w    *gguf.Weights
	n    int       // block_count : n_layer_all de llama.cpp
	ctxB []float64 // octets de contexte par couche (KV au contexte, état vivant), x slots
	lazy bool      // famille lazy lue sur le disque (runtime.LazyOn) : ni device ni hôte
	mtp  bool      // tête MTP (blocs nextn) chargée : `mtp_draft` du model.toml
}

var kvTensorRe = regexp.MustCompile(`^blk\.(\d+)\.attn_[kv]\.weight$`)

// newLayout : ventilation au contexte ctx par slot, cache KV à bpe octets par élément ;
// nil sans catalogue (faisabilité par proportion de la taille du fichier). mtp : la tête
// MTP est chargée, avec son propre cache KV, en f16 quel que soit bpe (-ctkd, -ctvd).
func newLayout(f *gguf.File, ctx, slots int, bpe float64, mtp bool) *layout {
	if f == nil {
		return nil
	}
	w := f.Weights()
	if w == nil {
		return nil
	}
	m := f.Meta()
	l := &layout{w: w, n: cmp.Or(m.Layers, len(w.PerLayer)), mtp: mtp}
	l.ctxB = make([]float64, max(l.n, len(w.PerLayer)))
	// Lignes K et V par token de chaque couche (attn_k, attn_v : n_embd x lignes).
	rows := map[int]int{}
	for _, t := range f.Tensors {
		if mm := kvTensorRe.FindStringSubmatch(t.Name); mm != nil && m.EmbeddingLength > 0 {
			i, _ := strconv.Atoi(mm[1])
			rows[i] += int(t.Elems) / m.EmbeddingLength
		}
	}
	att := w.AttentionLayers
	if len(att) == 0 && len(w.RecurrentLayers) == 0 { // couches d'attention inconnues : toutes
		for i := range l.n {
			att = append(att, i)
		}
	}
	known := 0
	for _, i := range att {
		known += rows[i]
	}
	for _, i := range att {
		if i >= len(l.ctxB) {
			continue
		}
		if known == 0 { // dimensions inconnues : forfait de 150 000 octets par token (CAL-27)
			l.ctxB[i] += 150000 * float64(ctx) * float64(slots) / float64(len(att))
			continue
		}
		toks := ctx
		if m.SlidingWindow > 0 && swaLayer(m, i) {
			toks = min(ctx, m.SlidingWindow)
		}
		l.ctxB[i] += float64(rows[i]*toks) * bpe * float64(slots)
	}
	if mtp {
		for _, i := range w.NextNLayers {
			l.ctxB[i] += float64(rows[i]*ctx) * 2 * float64(slots)
		}
	}
	if rec := recurrentStateBytes(m, len(w.RecurrentLayers)); rec > 0 {
		for _, i := range w.RecurrentLayers {
			if i < len(l.ctxB) {
				l.ctxB[i] += float64(rec) / float64(len(w.RecurrentLayers)) * float64(slots)
			}
		}
	}
	return l
}

// swaLayer : la couche i est à fenêtre glissante (motif par couche, ou une couche pleine
// toutes les PatternEvery).
func swaLayer(m gguf.Meta, i int) bool {
	if m.PatternLayers != nil {
		return i < len(m.PatternLayers) && m.PatternLayers[i]
	}
	return m.PatternEvery > 0 && (i+1)%m.PatternEvery != 0
}

// recurrentStateBytes : état récurrent f32 d'une séquence sur n couches récurrentes,
// formule de llama.cpp (n_embd_r + n_embd_s) ; 0 sans récurrence ou dimensions absentes.
// Chaque checkpoint du serveur en pèse autant.
func recurrentStateBytes(m gguf.Meta, n int) int {
	e := m.EmbeddingLength
	var per int
	switch {
	case n <= 0:
		return 0
	case m.WKVHeadSize > 0 && e > 0: // RWKV : 2 décalages + n_embd x head_size
		per = 2*e + e*m.WKVHeadSize
	case m.ShortconvLCache > 0 && e > 0: // LFM2
		per = e * (m.ShortconvLCache - 1)
	case m.SSMConvKernel > 0 && m.SSMInnerSize > 0 && m.SSMStateSize > 0: // Mamba, GDN
		per = (m.SSMConvKernel-1)*(m.SSMInnerSize+2*max(1, m.SSMGroupCount)*m.SSMStateSize) + m.SSMStateSize*m.SSMInnerSize
	default:
		return 0
	}
	return per * 4 * n
}

// split : (device, hôte) en octets pour ce placement. Device : couches
// [n+1-ngl, n) (la sortie passe en premier, la couche 0 en dernier), sans les experts
// gardés sur CPU, sortie dès ngl >= 1 (token_embd dupliqué si elle est liée), KV et état
// vivant de ces couches ; hôte : le reste des poids chargés (blocs nextn alloués
// seulement avec mtp) et du contexte.
func (l *layout) split(p Placement) (dev, host float64) {
	ngl, ncm := p.NGL, -1
	switch p.Label {
	case "cpu":
		ngl = 0
	case "experts_partiel":
		ncm = p.NCPUMoE
	}
	start := l.n
	if ngl > 0 {
		start = max(l.n+1-ngl, 0)
	}
	nextn := map[int]bool{}
	for _, i := range l.w.NextNLayers {
		nextn[i] = !l.mtp
	}
	var devW, skip, dup float64
	for i, b := range l.w.PerLayer {
		if nextn[i] {
			skip += float64(b)
			continue
		}
		if i >= start && i < l.n {
			x := float64(b)
			if p.Label == "experts_cpu" || i < ncm {
				x -= float64(l.w.ExpertsPerLayer[i])
			}
			devW += x
		}
	}
	if ngl >= 1 {
		devW += float64(l.w.Families["output"])
		if l.w.TiedOutput {
			dup = float64(l.w.Families["embeddings"])
			devW += dup
		}
	}
	var devC, hostC float64
	for i, b := range l.ctxB {
		if i >= start && i < l.n {
			devC += b
		} else {
			hostC += b
		}
	}
	hostW := float64(l.w.Total) - skip - (devW - dup)
	if l.lazy {
		hostW -= float64(l.w.Families["lazy"])
	}
	return devW + devC, max(0, hostW) + hostC
}

// ctxMB : mémoire de contexte totale (KV et état vivant), en Mio.
func (l *layout) ctxMB() int {
	t := 0.0
	for _, b := range l.ctxB {
		t += b
	}
	return int(t / (1 << 20))
}
