package llm

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ListModels : GET <base>/models, clé en Bearer, 10 s ; ids triés (CAL-51, UI-61).
func ListModels(base, key string) ([]string, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(base, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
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
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(b, &body) != nil { // Mistral documente aussi un tableau nu
		if err := json.Unmarshal(b, &body.Data); err != nil {
			return nil, fmt.Errorf("réponse illisible : %w", err)
		}
	}
	// ponytail: première page seulement (Anthropic : 20 par défaut, OpenRouter pagine) ;
	// suivre `has_more` / `links.next` si un fournisseur en propose davantage.
	var ids []string
	for _, d := range body.Data {
		ids = append(ids, d.ID)
	}
	sort.Strings(ids)
	return ids, nil
}
