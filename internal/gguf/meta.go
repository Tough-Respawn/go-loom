package gguf

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Meta : champs utiles de l'en-tête (CAL-26) ; 0 ou vide = absent.
type Meta struct {
	Architecture                 string
	Layers, ContextLength        int
	ExpertCount, ExpertUsed      int
	HeadCount, HeadCountKV       int
	EmbeddingLength              int
	KeyLength, ValueLength       int
	SlidingWindow                int
	PatternEvery                 int    // motif de fenêtre entier : une couche pleine toutes les N
	PatternLayers                []bool // motif de fenêtre par couche (true = fenêtre)
	FullAttentionInterval        int
	SSMConvKernel, SSMInnerSize  int
	SSMStateSize, SSMGroupCount  int
	WKVHeadSize, ShortconvLCache int
	SplitCount                   int
	KeyLengthMLA, KVLoraRank     int
	SharedKVLayers               int
	KeyLengthSWA, ValueLengthSWA int
	HeadCountKVArray             bool // head_count_kv par couche
	Recurrent                    bool // clé <arch>.ssm., .wkv. ou .shortconv.
	NextN                        int  // couches de la tête MTP (nextn_predict_layers)
}

// Int rend une valeur entière de l'en-tête (ni booléen, ni flottant, ni tableau).
func (f *File) Int(key string) (int, bool) {
	v, ok := f.KV[key].(int64)
	return int(v), ok
}

// Meta extrait les champs de CAL-26.
func (f *File) Meta() Meta {
	arch, _ := f.KV["general.architecture"].(string)
	g := func(suffix string) int {
		if arch == "" {
			return 0
		}
		n, _ := f.Int(arch + "." + suffix)
		return n
	}
	m := Meta{
		Architecture: arch, Layers: g("block_count"), ContextLength: g("context_length"),
		ExpertCount: g("expert_count"), ExpertUsed: g("expert_used_count"),
		HeadCount: g("attention.head_count"), HeadCountKV: g("attention.head_count_kv"),
		EmbeddingLength: g("embedding_length"), KeyLength: g("attention.key_length"), ValueLength: g("attention.value_length"),
		SlidingWindow: g("attention.sliding_window"), FullAttentionInterval: g("full_attention_interval"),
		SSMConvKernel: g("ssm.conv_kernel"), SSMInnerSize: g("ssm.inner_size"), SSMStateSize: g("ssm.state_size"),
		SSMGroupCount: g("ssm.group_count"), WKVHeadSize: g("wkv.head_size"), ShortconvLCache: g("shortconv.l_cache"),
		KeyLengthMLA: g("attention.key_length_mla"), KVLoraRank: g("attention.kv_lora_rank"),
		SharedKVLayers: g("attention.shared_kv_layers"), KeyLengthSWA: g("attention.key_length_swa"),
		ValueLengthSWA: g("attention.value_length_swa"), NextN: g("nextn_predict_layers"),
	}
	m.SplitCount, _ = f.Int("split.count")
	if arch != "" {
		_, m.HeadCountKVArray = f.KV[arch+".attention.head_count_kv"].([]any)
		m.PatternEvery, m.PatternLayers = pattern(f.KV[arch+".attention.sliding_window_pattern"])
		for k := range f.KV {
			if strings.HasPrefix(k, arch+".ssm.") || strings.HasPrefix(k, arch+".wkv.") || strings.HasPrefix(k, arch+".shortconv.") {
				m.Recurrent = true
				break
			}
		}
	}
	return m
}

func pattern(v any) (int, []bool) {
	switch p := v.(type) {
	case int64:
		return int(p), nil
	case []any:
		out := make([]bool, len(p))
		for i, x := range p {
			switch b := x.(type) {
			case bool:
				out[i] = b
			case int64:
				out[i] = b != 0
			}
		}
		return 0, out
	}
	return 0, nil
}

// LazyMinBytes : seuil de `--lazy-mode auto` de llama.cpp, par tenseur (auto_min_size,
// src/llama-model-loader.cpp, b12977) ; en dessous, la lecture à la demande coûte plus
// qu'elle ne rend.
const LazyMinBytes = 4 << 30

// LazyTensor : tenseur que llama.cpp sait laisser sur le disque et lire ligne à ligne
// (TENSOR_READ_LAZY, b12977 : la table n-gram « engram » de qwen4exp, la table par
// couche de gemma4). Couche d'entrée : jamais sur le device, lu sur le disque ou en RAM.
func LazyTensor(name string) bool { return name == "per_layer_token_embd.weight" }

// Lazy : octets des tenseurs LazyTensor de cet en-tête (une seule partie d'un GGUF découpé).
func (f *File) Lazy() uint64 {
	var n uint64
	for _, t := range f.Tensors {
		if LazyTensor(t.Name) {
			n += t.Size
		}
	}
	return n
}

// LazyBytes : Lazy sur toutes les parties d'un modèle ; une partie illisible compte 0
// (la table reste alors comptée en mémoire, l'erreur prudente).
func LazyBytes(paths ...string) uint64 {
	var n uint64
	for _, p := range paths {
		if f, err := Open(p); err == nil {
			n += f.Lazy()
		}
	}
	return n
}

// Weights : poids par famille et par couche, tailles par offsets (CAL-26).
type Weights struct {
	Total           uint64
	Families        map[string]uint64 // attention, experts, ffn, recurrent, embeddings, output, lazy, autres
	PerLayer        []uint64
	ExpertsPerLayer []uint64
	AttentionLayers []int // couches à cache KV (hors récurrentes et têtes nextn)
	RecurrentLayers []int
	NextNLayers     []int
	TiedOutput      bool // pas de output.weight : token_embd sert aussi de sortie
}

var recurrentPrefixes = []string{"ssm_", "time_mix", "shortconv"}

func hasPrefix(s string, ps ...string) bool {
	for _, p := range ps {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// layerOf : (indice, nom dans la couche) pour `blk.N.xxx`, sinon (-1, nom).
func layerOf(name string) (int, string) {
	if rest, ok := strings.CutPrefix(name, "blk."); ok {
		if n, part, ok := strings.Cut(rest, "."); ok {
			if i, err := strconv.Atoi(n); err == nil && i >= 0 {
				return i, part
			}
		}
	}
	return -1, name
}

// Weights résume le catalogue ; nil si le fichier ne liste aucun tenseur.
func (f *File) Weights() *Weights {
	if len(f.Tensors) == 0 {
		return nil
	}
	w := &Weights{Families: map[string]uint64{"attention": 0, "experts": 0, "ffn": 0, "recurrent": 0, "embeddings": 0, "output": 0, "lazy": 0, "autres": 0}, TiedOutput: true}
	recurrent, nextn, kv := map[int]bool{}, map[int]bool{}, map[int]bool{}
	for _, t := range f.Tensors {
		if l, part := layerOf(t.Name); l >= 0 {
			if hasPrefix(part, recurrentPrefixes...) {
				recurrent[l] = true
			}
			if strings.HasPrefix(part, "nextn.") {
				nextn[l] = true
			}
		}
	}
	per, exps := map[int]uint64{}, map[int]uint64{}
	n := 0
	for _, t := range f.Tensors {
		w.Total += t.Size
		if t.Name == "output.weight" {
			w.TiedOutput = false
		}
		l, part := layerOf(t.Name)
		if l < 0 {
			switch {
			case LazyTensor(t.Name):
				w.Families["lazy"] += t.Size
			case strings.HasPrefix(t.Name, "token_embd"):
				w.Families["embeddings"] += t.Size
			case strings.HasPrefix(t.Name, "output"):
				w.Families["output"] += t.Size
			default:
				w.Families["autres"] += t.Size
			}
			continue
		}
		n = max(n, l+1)
		per[l] += t.Size
		switch {
		case strings.Contains(part, "_exps"):
			w.Families["experts"] += t.Size
			exps[l] += t.Size
		case strings.HasPrefix(part, "ffn"):
			w.Families["ffn"] += t.Size
		case hasPrefix(part, recurrentPrefixes...) || (recurrent[l] && strings.HasPrefix(part, "attn")):
			w.Families["recurrent"] += t.Size
		case strings.HasPrefix(part, "attn"):
			w.Families["attention"] += t.Size
			if hasPrefix(part, "attn_k.", "attn_kv", "attn_qkv") {
				kv[l] = true
			}
		default:
			w.Families["autres"] += t.Size
		}
	}
	w.PerLayer, w.ExpertsPerLayer = make([]uint64, n), make([]uint64, n)
	for i := range n {
		w.PerLayer[i], w.ExpertsPerLayer[i] = per[i], exps[i]
		switch {
		case recurrent[i]:
			w.RecurrentLayers = append(w.RecurrentLayers, i)
		case kv[i] && !nextn[i]:
			w.AttentionLayers = append(w.AttentionLayers, i)
		}
		if nextn[i] {
			w.NextNLayers = append(w.NextNLayers, i)
		}
	}
	return w
}

// GGMLTypes : énumération ggml_type de llama.cpp (b11669). Un id absent n'est pas
// chargeable par le moteur officiel (ex. 142, PQ2_0 du fork Prism).
var GGMLTypes = map[uint32]string{
	0: "F32", 1: "F16", 2: "Q4_0", 3: "Q4_1", 6: "Q5_0", 7: "Q5_1", 8: "Q8_0",
	9: "Q8_1", 10: "Q2_K", 11: "Q3_K", 12: "Q4_K", 13: "Q5_K", 14: "Q6_K",
	15: "Q8_K", 16: "IQ2_XXS", 17: "IQ2_XS", 18: "IQ3_XXS", 19: "IQ1_S",
	20: "IQ4_NL", 21: "IQ3_S", 22: "IQ2_S", 23: "IQ4_XS", 24: "I8", 25: "I16",
	26: "I32", 27: "I64", 28: "F64", 29: "IQ1_M", 30: "BF16", 34: "TQ1_0",
	35: "TQ2_0", 39: "MXFP4", 40: "NVFP4", 41: "Q1_0", 42: "Q2_0",
}

// Summary : proportions qui gouvernent la vitesse (CAL-17).
type Summary struct {
	MoE                     bool
	ExpertCount, ExpertUsed int
	FExp, FEmb              float64 // part des experts ; de l'embedding d'entrée (si output.weight existe)
	Params                  uint64
	KVPerToken              int // lignes K et V des couches pleines, par token
	KVSWAPerToken           int // idem, couches à fenêtre glissante
	SWAWindow               int
	UnknownTypes            []uint32
	Recurrent               bool // tenseurs ssm_
}

var kvRe = regexp.MustCompile(`^blk\.(\d+)\.attn_[kv]\.weight$`)

// Summary calcule les proportions de CAL-17.
func (f *File) Summary() Summary {
	m := f.Meta()
	s := Summary{ExpertCount: m.ExpertCount, ExpertUsed: m.ExpertUsed, SWAWindow: m.SlidingWindow}
	heads, _ := f.KV[m.Architecture+".attention.head_count_kv"].([]any)
	var total, exp, emb uint64
	hasOutput, unknown := false, map[uint32]bool{}
	for _, t := range f.Tensors {
		total += t.Size
		s.Params += t.Elems
		if strings.Contains(t.Name, "_exps") {
			exp += t.Size
		}
		if t.Name == "output.weight" {
			hasOutput = true
		}
		if strings.Contains(t.Name, "ssm_") {
			s.Recurrent = true
		}
		if _, ok := GGMLTypes[t.Type]; !ok {
			unknown[t.Type] = true
		}
		if mm := kvRe.FindStringSubmatch(t.Name); mm != nil && m.EmbeddingLength > 0 {
			i, _ := strconv.Atoi(mm[1])
			if i < len(heads) && heads[i] == int64(0) {
				continue // couche récurrente : ses attn_k et attn_v n'alimentent aucun cache KV
			}
			swa := false
			if m.PatternLayers != nil {
				swa = i < len(m.PatternLayers) && m.PatternLayers[i]
			} else if m.PatternEvery > 0 {
				swa = (i+1)%m.PatternEvery != 0
			}
			rows := int(t.Elems) / m.EmbeddingLength
			if m.SlidingWindow > 0 && swa {
				s.KVSWAPerToken += rows
			} else {
				s.KVPerToken += rows
			}
		}
	}
	if hasOutput {
		for _, t := range f.Tensors {
			if t.Name == "token_embd.weight" {
				emb += t.Size
			}
		}
	}
	if total == 0 {
		total = 1
	}
	s.MoE = m.ExpertCount > 1 && exp > 0
	s.FExp, s.FEmb = float64(exp)/float64(total), float64(emb)/float64(total)
	for t := range unknown {
		s.UnknownTypes = append(s.UnknownTypes, t)
	}
	sort.Slice(s.UnknownTypes, func(i, j int) bool { return s.UnknownTypes[i] < s.UnknownTypes[j] })
	return s
}
