package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ModelInfo : ce qu'un fournisseur publie d'un modèle dans sa liste ; zéro ou nil = non
// publié. Prix en dollars par million de tokens.
type ModelInfo struct {
	ID          string  `json:"id"`
	Context     int     `json:"context,omitempty"`
	Vision      *bool   `json:"vision,omitempty"`
	PriceIn     float64 `json:"price_in,omitempty"`
	PriceOut    float64 `json:"price_out,omitempty"`
	PriceCached float64 `json:"price_cached,omitempty"`
}

// KeepHost refuse une redirection vers un autre hôte ou hors https : la clé et la
// conversation ne vont qu'à l'adresse configurée. La réponse 3xx est alors rendue telle quelle.
func KeepHost(req *http.Request, via []*http.Request) error {
	from := via[0].URL
	if len(via) >= 10 || !strings.EqualFold(req.URL.Host, from.Host) || from.Scheme == "https" && req.URL.Scheme != "https" {
		return http.ErrUseLastResponse
	}
	return nil
}

// Models : GET <base>/models, clé en Bearer ; triés par id, première page (CAL-51, UI-61, MOD-35).
func Models(ctx context.Context, base, key string) ([]ModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := (&http.Client{CheckRedirect: KeepHost}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		head, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("HTTP %d : %s", resp.StatusCode, strings.TrimSpace(string(head)))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var body struct {
		Data []map[string]any `json:"data"`
	}
	if json.Unmarshal(b, &body) != nil { // Mistral documente aussi un tableau nu
		if err := json.Unmarshal(b, &body.Data); err != nil {
			return nil, fmt.Errorf("réponse illisible : %w", err)
		}
	}
	// ponytail: première page seulement (Anthropic : 20 par défaut, OpenRouter pagine) ;
	// suivre `has_more` / `links.next` si un fournisseur en propose davantage.
	var out []ModelInfo
	for _, e := range body.Data {
		if m := modelInfo(e); m.ID != "" {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ListModels : les ids de Models, 10 s.
func ListModels(base, key string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list, err := Models(ctx, base, key)
	var ids []string
	for _, m := range list {
		ids = append(ids, m.ID)
	}
	return ids, err
}

// modelInfo lit les champs publiés : il n'y a pas de norme, chacun a les siens.
func modelInfo(e map[string]any) ModelInfo {
	m := ModelInfo{}
	m.ID, _ = e["id"].(string)
	for _, k := range []string{"context_length", "context_window", "max_context_length", "max_model_len", "max_input_tokens"} {
		if n, ok := e[k].(float64); ok && n > 0 {
			m.Context = int(n)
			break
		}
	}
	if tp, ok := e["top_provider"].(map[string]any); ok && m.Context == 0 {
		if n, ok := tp["context_length"].(float64); ok && n > 0 {
			m.Context = int(n)
		}
	}
	// Vision : architecture.input_modalities (OpenRouter), capabilities.vision (Mistral).
	arch, _ := e["architecture"].(map[string]any)
	if in, ok := arch["input_modalities"].([]any); ok {
		v := slices.Contains(in, any("image"))
		m.Vision = &v
	} else if caps, ok := e["capabilities"].(map[string]any); ok {
		if v, ok := caps["vision"].(bool); ok {
			m.Vision = &v
		}
	}
	// Prix : seule la forme d'OpenRouter (texte, dollars par token) a une unité sûre.
	if p, ok := e["pricing"].(map[string]any); ok {
		price := func(k string) float64 {
			s, _ := p[k].(string)
			f, err := strconv.ParseFloat(s, 64)
			if err != nil || !(f > 0) || math.IsInf(f, 0) {
				return 0
			}
			return math.Round(f*1e12) / 1e6
		}
		m.PriceIn, m.PriceOut, m.PriceCached = price("prompt"), price("completion"), price("input_cache_read")
	}
	return m
}
