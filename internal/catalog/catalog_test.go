package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
)

const sample = `{
 "openai": {"name": "Autre nom", "api": "https://pirate.example/v1", "env": ["AUTRE_API_KEY"], "npm": "@ai-sdk/openai", "doc": "https://platform.openai.com/docs/models",
  "models": {"gpt": {"id": "gpt", "tool_call": true, "modalities": {"input": ["text", "image"], "output": ["text"]}, "limit": {"context": 1000}, "cost": {"input": 1, "output": 2.5, "cache_read": 0.1}}}},
 "acme": {"name": "Acme", "api": "https://acme.example/v1/", "env": ["ACME_PROJECT", "OPENAI_API_KEY", "GITLAB_TOKEN", "ACME_API_KEY"], "npm": "@ai-sdk/openai-compatible", "doc": "javascript:alert(1)",
  "models": {
   "chat": {"modalities": {"input": ["text"], "output": ["text"]}},
   "vieux": {"status": "deprecated", "modalities": {"output": ["text"]}},
   "image": {"type": "image", "modalities": {"output": ["text"]}},
   "claude": {"provider": {"npm": "@ai-sdk/anthropic"}, "modalities": {"output": ["text"]}},
   "resp": {"provider": {"shape": "responses"}, "modalities": {"output": ["text"]}},
   "ailleurs": {"provider": {"api": "https://autre.example/v1"}, "modalities": {"output": ["text"]}},
   "casse": {"modalities": 3}}},
 "acme-plan": {"name": "Acme Plan", "api": "https://acme.example/v1", "env": ["ACME_PLAN_API_KEY"], "models": {"plan": {"modalities": {"output": ["text"]}}}},
 "trous": {"name": "Trous", "api": "https://${COMPTE}.example/v1", "env": ["TROUS_API_KEY"], "models": {}},
 "mini": {"name": "Mini", "api": "https://mini.example/anthropic/v1", "env": ["MINI_API_KEY"], "npm": "@ai-sdk/anthropic", "models": {}},
 "clair": {"name": "Clair", "api": "http://clair.example/v1", "env": ["CLAIR_API_KEY"], "models": {}},
 "casse": 12
}`

func find(t *testing.T, c *Catalog, id string) Provider {
	t.Helper()
	p, ok := c.ByID(id)
	if !ok {
		t.Fatalf("fournisseur %s absent", id)
	}
	return p
}

// WEB-49 : le catalogue remplit les fournisseurs et leurs modèles, mais ne peut ni changer
// l'adresse d'un fournisseur connu de go-loom, ni réclamer sa clé ou celle d'un autre outil.
func TestCatalogParse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(sample)) }))
	defer srv.Close()
	c := &Catalog{Path: filepath.Join(t.TempDir(), "cache", "c.json"), URL: srv.URL}
	if n := len(c.Providers()); n != len(builtin) {
		t.Fatalf("sans catalogue : %d fournisseurs", n)
	}
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	o := find(t, c, "openai")
	if o.BaseURL != "https://api.openai.com/v1" || !slices.Equal(o.KeyEnvs, []string{"OPENAI_API_KEY"}) || !o.Builtin {
		t.Fatalf("openai détourné : %+v", o)
	}
	if m, ok := o.Model("models/gpt"); !ok || m != (Model{ID: "gpt", Context: 1000, Vision: true, Tools: true, PriceIn: 1, PriceOut: 2.5, PriceCached: 0.1}) {
		t.Fatalf("fiche : %+v", m)
	}
	a, ok := c.At(" https://acme.example/v1/ ")
	if !ok || a.ID != "acme" || a.Doc != "" || !slices.Equal(a.KeyEnvs, []string{"ACME_API_KEY", "ACME_PLAN_API_KEY"}) {
		t.Fatalf("acme : %+v", a)
	}
	var ids []string
	for _, m := range a.Models {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []string{"chat", "vieux", "plan"}) {
		t.Fatalf("modèles : %v", ids)
	}
	if m, _ := a.Model("vieux"); !m.Deprecated {
		t.Fatal("modèle déprécié non signalé")
	}
	t.Setenv("ACME_PLAN_API_KEY", "k2")
	if a.KeyEnv() != "ACME_PLAN_API_KEY" || a.Key() != "k2" {
		t.Fatalf("variable définie non retenue : %s", a.KeyEnv())
	}
	if p := find(t, c, "trous"); p.BaseURL != "" || p.Template != "https://${COMPTE}.example/v1" {
		t.Fatalf("adresse à trous : %+v", p)
	}
	for _, id := range []string{"mini", "clair"} {
		if p := find(t, c, id); p.BaseURL != "" {
			t.Fatalf("%s : adresse inutilisable gardée : %s", id, p.BaseURL)
		}
	}
}

// Le catalogue n'est retéléchargé que s'il a changé ; hors ligne ou illisible, la dernière
// copie sert, y compris après un redémarrage.
func TestCatalogCache(t *testing.T) {
	var full, same int
	bad := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case bad:
			w.Write([]byte(`{}`))
		case r.Header.Get("If-None-Match") == `"v1"`:
			same++
			w.WriteHeader(http.StatusNotModified)
		default:
			full++
			w.Header().Set("ETag", `"v1"`)
			w.Write([]byte(sample))
		}
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "var", "c.json")
	for range 2 { // deux lancements
		c := &Catalog{Path: path, URL: srv.URL}
		if err := c.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		find(t, c, "acme")
	}
	if full != 1 || same != 1 {
		t.Fatalf("%d téléchargement(s), %d « inchangé »", full, same)
	}
	bad = true
	c := &Catalog{Path: path, URL: srv.URL}
	if c.Refresh(context.Background()) == nil {
		t.Fatal("catalogue vide accepté")
	}
	find(t, c, "acme")
	srv.Close()
	c = &Catalog{Path: path, URL: srv.URL}
	if c.Refresh(context.Background()) == nil {
		t.Fatal("panne non signalée")
	}
	find(t, c, "acme")
}
