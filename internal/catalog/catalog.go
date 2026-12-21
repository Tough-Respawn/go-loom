// Package catalog lit le catalogue public models.dev : les fournisseurs, leur adresse, la
// variable de leur clé, leurs modèles (WEB-49, UI-61). go-loom ne tient pas de liste ; seules
// les adresses que models.dev ne publie pas sont dans builtin.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/session"
)

// URL du catalogue ; LOOM_CATALOG_URL la remplace (miroir), "off" coupe tout appel.
const URL = "https://models.dev/api.json"

// format change avec la forme du cache : un cache d'un autre format est retéléchargé.
const format = 1

// Provider : un fournisseur. Sans clé collée, sa clé vient de l'une des variables KeyEnvs
// et ne part que vers BaseURL. BaseURL vide : adresse à saisir, Template et Doc aident.
type Provider struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	BaseURL  string   `json:"base_url,omitempty"`
	Template string   `json:"template,omitempty"` // adresse à trous (${COMPTE})
	Doc      string   `json:"doc,omitempty"`
	KeyEnvs  []string `json:"key_envs,omitempty"`
	Builtin  bool     `json:"-"` // adresse écrite dans go-loom, pas reçue du catalogue
	Models   []Model  `json:"models,omitempty"`
}

// Model : ce que go-loom utilise d'un modèle ; prix en dollars par million de tokens.
type Model struct {
	ID          string  `json:"id"`
	Context     int     `json:"context,omitempty"`
	Vision      bool    `json:"vision,omitempty"`
	Tools       bool    `json:"tools,omitempty"`
	Deprecated  bool    `json:"deprecated,omitempty"` // pas proposé, mais sa fiche sert si le fournisseur le liste encore
	PriceIn     float64 `json:"price_in,omitempty"`
	PriceOut    float64 `json:"price_out,omitempty"`
	PriceCached float64 `json:"price_cached,omitempty"`
}

// builtin : fournisseurs dont models.dev ne donne pas l'adresse, relevée sur leur
// documentation officielle le 2026-12-21 (API compatible OpenAI). Ces adresses et ces
// variables priment toujours sur le catalogue. Les ids sont ceux de models.dev.
var builtin = []Provider{
	{ID: "openai", Label: "OpenAI", BaseURL: "https://api.openai.com/v1", KeyEnvs: []string{"OPENAI_API_KEY"}},
	{ID: "anthropic", Label: "Anthropic", BaseURL: "https://api.anthropic.com/v1", KeyEnvs: []string{"ANTHROPIC_API_KEY"}},
	{ID: "google", Label: "Google Gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", KeyEnvs: []string{"GEMINI_API_KEY"}},
	{ID: "mistral", Label: "Mistral", BaseURL: "https://api.mistral.ai/v1", KeyEnvs: []string{"MISTRAL_API_KEY"}},
	{ID: "xai", Label: "xAI (Grok)", BaseURL: "https://api.grok.com/v1", KeyEnvs: []string{"XAI_API_KEY"}},
	{ID: "groq", Label: "Groq", BaseURL: "https://api.groq.com/openai/v1", KeyEnvs: []string{"GROQ_API_KEY"}},
}

// Catalog garde la dernière copie valide, en mémoire et dans Path.
type Catalog struct {
	Path string // fichier de cache
	URL  string // vide = LOOM_CATALOG_URL, sinon URL

	refresh   sync.Mutex // un téléchargement à la fois
	mu        sync.Mutex
	loaded    bool
	etag      string
	providers []Provider
}

type cacheFile struct {
	Format    int        `json:"format"`
	URL       string     `json:"url"`
	ETag      string     `json:"etag"`
	Providers []Provider `json:"providers"`
}

func (c *Catalog) source() string {
	if c.URL != "" {
		return c.URL
	}
	if u := strings.TrimSpace(os.Getenv("LOOM_CATALOG_URL")); u != "" {
		return u
	}
	return URL
}

// Providers rend la dernière copie connue, sans réseau ; à défaut les seuls builtin.
func (c *Catalog) Providers() []Provider {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded {
		c.loaded = true
		var f cacheFile
		if b, err := session.ReadRetry(c.Path); err == nil && json.Unmarshal(b, &f) == nil && f.Format == format && f.URL == c.source() {
			c.etag, c.providers = f.ETag, f.Providers
		}
	}
	return merge(c.providers)
}

// Refresh demande le catalogue s'il a changé (ETag) ; en échec, la dernière copie reste.
func (c *Catalog) Refresh(ctx context.Context) error {
	src := c.source()
	if src == "off" {
		return nil
	}
	c.refresh.Lock()
	defer c.refresh.Unlock()
	c.Providers() // charge le cache
	c.mu.Lock()
	etag, wait := c.etag, 30*time.Second
	if len(c.providers) > 0 {
		wait = 5 * time.Second // une copie existe : ne pas faire attendre l'interface
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	list, err := parse(b)
	if err != nil {
		return err
	}
	f := cacheFile{Format: format, URL: src, ETag: resp.Header.Get("ETag"), Providers: list}
	c.mu.Lock()
	c.etag, c.providers = f.ETag, f.Providers
	c.mu.Unlock()
	out, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.Path), 0o755); err != nil {
		return err
	}
	return session.WriteAtomic(c.Path, out)
}

// At rend le fournisseur dont l'adresse est base (espaces et `/` finaux ignorés).
func (c *Catalog) At(base string) (Provider, bool) {
	base = clean(base)
	for _, p := range c.Providers() {
		if base != "" && p.BaseURL == base {
			return p, true
		}
	}
	return Provider{}, false
}

// ByID rend le fournisseur id.
func (c *Catalog) ByID(id string) (Provider, bool) {
	for _, p := range c.Providers() {
		if id != "" && p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

// Model rend la fiche d'un modèle (Google préfixe ses ids de « models/ » dans sa liste).
func (p Provider) Model(id string) (Model, bool) {
	id = strings.TrimPrefix(strings.TrimSpace(id), "models/")
	for _, m := range p.Models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

// KeyEnv : la première variable définie, sinon la première.
func (p Provider) KeyEnv() string {
	for _, e := range p.KeyEnvs {
		if os.Getenv(e) != "" {
			return e
		}
	}
	if len(p.KeyEnvs) > 0 {
		return p.KeyEnvs[0]
	}
	return ""
}

// Key : la valeur de cette variable.
func (p Provider) Key() string {
	if e := p.KeyEnv(); e != "" {
		return os.Getenv(e)
	}
	return ""
}

func clean(u string) string { return strings.TrimRight(strings.TrimSpace(u), "/") }

// merge pose les builtin en tête, complétés des modèles et de la doc du catalogue, puis le
// reste. Une seule entrée par adresse : la clé se retrouve par l'adresse.
func merge(list []Provider) []Provider {
	out := slices.Clone(builtin)
	at := map[string]int{}
	for i := range out {
		out[i].Builtin = true
		at[out[i].BaseURL] = i
	}
	for _, p := range list {
		if i := slices.IndexFunc(builtin, func(b Provider) bool { return b.ID == p.ID }); i >= 0 {
			out[i].Doc, out[i].Models = p.Doc, p.Models
			continue
		}
		if i, ok := at[p.BaseURL]; ok && p.BaseURL != "" {
			if !out[i].Builtin {
				out[i].KeyEnvs = union(out[i].KeyEnvs, p.KeyEnvs)
				for _, m := range p.Models {
					if _, dup := out[i].Model(m.ID); !dup {
						out[i].Models = append(slices.Clip(out[i].Models), m)
					}
				}
			}
			continue
		}
		at[p.BaseURL] = len(out)
		out = append(out, p)
	}
	return out
}

func union(a, b []string) []string {
	a = slices.Clip(a)
	for _, x := range b {
		if !slices.Contains(a, x) {
			a = append(a, x)
		}
	}
	return a
}

var (
	keyName = regexp.MustCompile(`^[A-Z0-9_]*(KEY|TOKEN|PAT)$`)
	// foreign : secrets d'autres outils, qu'un catalogue tiers ne doit jamais pouvoir réclamer.
	foreign = regexp.MustCompile(`^(AWS|GITHUB|GH|GITLAB|GOOGLE_APPLICATION|SSH|NPM|DOCKER)_`)
)

// keyEnvs garde les variables qui portent une clé, jamais celle d'un builtin.
func keyEnvs(env []string) []string {
	var out []string
	for _, e := range env {
		taken := slices.ContainsFunc(builtin, func(b Provider) bool { return slices.Contains(b.KeyEnvs, e) })
		if keyName.MatchString(e) && !foreign.MatchString(e) && !taken {
			out = append(out, e)
		}
	}
	return out
}

// endpoint rend une adresse utilisable telle quelle : https, ou http sur cette machine.
func endpoint(raw string) (string, bool) {
	u, err := url.Parse(clean(raw))
	if err != nil || u.Host == "" || u.User != nil || strings.Contains(raw, "$") {
		return "", false
	}
	h := u.Hostname()
	if u.Scheme != "https" && !(u.Scheme == "http" && (h == "127.0.0.1" || h == "localhost" || h == "::1")) {
		return "", false
	}
	return clean(raw), true
}

// chatKits : kits models.dev dont les modèles répondent sur /chat/completions ; les autres
// (Anthropic, Google, Bedrock...) parlent l'API propre à leur fournisseur.
var chatKits = map[string]bool{"": true, "@ai-sdk/openai": true, "@ai-sdk/openai-compatible": true,
	"@openrouter/ai-sdk-provider": true, "@ai-sdk/mistral": true, "@ai-sdk/azure": true, "@ai-sdk/groq": true, "@ai-sdk/xai": true}

type rawModel struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	ToolCall   bool   `json:"tool_call"`
	Modalities struct{ Input, Output []string }
	Limit      struct{ Context float64 }
	Cost       struct {
		Input, Output float64
		CacheRead     float64 `json:"cache_read"`
	}
	Provider struct{ NPM, API, Shape string }
}

// parse réduit le JSON de models.dev. Une fiche illisible est sautée, sans perdre les autres.
func parse(b []byte) ([]Provider, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("catalogue illisible : %w", err)
	}
	var out []Provider
	for id, msg := range raw {
		var r struct {
			Name, API, NPM, Doc string
			Env                 []string
			Models              map[string]json.RawMessage
		}
		if json.Unmarshal(msg, &r) != nil || r.Name == "" {
			continue
		}
		p := Provider{ID: id, Label: r.Name, KeyEnvs: keyEnvs(r.Env)}
		if strings.HasPrefix(r.Doc, "https://") {
			p.Doc = r.Doc
		}
		// Une adresse qui parle l'API d'Anthropic ne sert à rien ici : à saisir, comme une absente.
		if base, ok := endpoint(r.API); ok && r.NPM != "@ai-sdk/anthropic" {
			p.BaseURL = base
		} else if strings.Contains(r.API, "${") {
			p.Template = r.API
		}
		for mid, mm := range r.Models {
			var m rawModel
			if json.Unmarshal(mm, &m) != nil || !usable(m, r.API) {
				continue
			}
			p.Models = append(p.Models, Model{ID: mid, Context: int(m.Limit.Context), Vision: slices.Contains(m.Modalities.Input, "image"), Tools: m.ToolCall, Deprecated: m.Status == "deprecated",
				PriceIn: m.Cost.Input, PriceOut: m.Cost.Output, PriceCached: m.Cost.CacheRead})
		}
		sort.Slice(p.Models, func(i, j int) bool { return p.Models[i].ID < p.Models[j].ID })
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, errors.New("catalogue vide")
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := strings.ToLower(out[i].Label), strings.ToLower(out[j].Label)
		return a < b || a == b && out[i].ID < out[j].ID
	})
	return out, nil
}

// usable : un modèle de conversation sur /chat/completions à l'adresse api.
func usable(m rawModel, api string) bool {
	return (m.Type == "" || m.Type == "chat") && slices.Contains(m.Modalities.Output, "text") &&
		chatKits[m.Provider.NPM] && m.Provider.Shape != "responses" &&
		(m.Provider.API == "" || api == "" || clean(m.Provider.API) == clean(api))
}
