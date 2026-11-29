package plugins

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/tools"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// market crée une marketplace locale `m` dont les entrées sont données en JSON, avec
// un plugin `p` (version 1.0.0, skill s, agent et hook ignorés).
func market(t *testing.T, plugins string) string {
	t.Helper()
	d := t.TempDir()
	write(t, filepath.Join(d, ".claude-plugin", "marketplace.json"), `{"name":"m","plugins":`+plugins+`}`)
	write(t, filepath.Join(d, "p", ".claude-plugin", "plugin.json"), `{"name":"p","version":"1.0.0","description":" d "}`)
	write(t, filepath.Join(d, "p", "skills", "s", "SKILL.md"), "---\ndescription: s\n---\nappelle delete_everything")
	write(t, filepath.Join(d, "p", "agents", "a.md"), "agent")
	write(t, filepath.Join(d, "p", "hooks", "hooks.json"), "{}")
	return d
}

func readMap(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func run(s *Store, name string, args map[string]any) string {
	specs := Tools(s)
	return tools.NewRegistry(specs[name]).Run(name, args)
}

// EXT-12, EXT-13, EXT-14, EXT-18, EXT-19 : marketplace locale, installation, skills seuls.
func TestMarketplaceAndInstall(t *testing.T) {
	s := &Store{Root: filepath.Join(t.TempDir(), "plugins")}
	if got := run(s, "add_marketplace", map[string]any{"source": t.TempDir()}); !strings.Contains(got, "source sans .claude-plugin/marketplace.json valide") {
		t.Fatalf("sans manifeste : %q", got)
	}
	if got := run(s, "add_marketplace", map[string]any{"source": "/introuvable/xyz"}); got != "erreur: chemin introuvable : /introuvable/xyz" {
		t.Fatalf("absent : %q", got)
	}
	if got := run(s, "add_marketplace", map[string]any{"source": " "}); got != "erreur: argument 'source' manquant (URL git ou chemin local)" {
		t.Fatalf("vide : %q", got)
	}
	if got := run(s, "list_plugins", nil); got != "Aucun plugin installé." {
		t.Fatalf("liste vide : %q", got)
	}
	src := market(t, `[{"name":"p","source":"./p"}]`)
	if got := run(s, "add_marketplace", map[string]any{"source": src}); got != "Marketplace ajoutée : m" {
		t.Fatalf("ajout : %q", got)
	}
	known := readMap(t, filepath.Join(s.Root, "known_marketplaces.json"))
	entry := known["marketplaces"].(map[string]any)["m"].(map[string]any)
	if known["version"] != 1.0 || entry["source"] != src || entry["addedAt"] == "" || len(entry) != 2 {
		t.Fatalf("known_marketplaces : %v", known)
	}
	if got := run(s, "install_plugin", map[string]any{"ref": "p@m"}); got != "Plugin installé : m/p (1.0.0). Ses skills sont désormais au catalogue." {
		t.Fatalf("installation : %q", got)
	}
	inst := readMap(t, filepath.Join(s.Root, "installed_plugins.json"))
	e := inst["plugins"].(map[string]any)["p@m"].([]any)[0].(map[string]any)
	if inst["version"] != 2.0 || e["scope"] != "user" || e["version"] != "1.0.0" || e["gitCommitSha"] != "" || len(e) != 6 {
		t.Fatalf("installed_plugins : %v", inst)
	}
	if st, err := os.Stat(e["installPath"].(string)); err != nil || !st.IsDir() || !strings.HasSuffix(filepath.ToSlash(e["installPath"].(string)), "cache/m/p/1.0.0") {
		t.Fatalf("installPath : %v", e["installPath"])
	}
	ps := s.Discover()
	if len(ps) != 1 || ps[0].Name != "p" || ps[0].Marketplace != "m" || ps[0].Description != "d" || len(ps[0].Skills) != 1 {
		t.Fatalf("découverte : %+v", ps)
	}
	if got := run(s, "list_plugins", nil); got != "m/p (1.0.0) — skills:1" {
		t.Fatalf("liste : %q", got)
	}
	if got := run(s, "install_plugin", map[string]any{"ref": "absent"}); !strings.Contains(got, "plugin 'absent' introuvable dans les marketplaces installées") {
		t.Fatalf("introuvable : %q", got)
	}
}

// EXT-14 à EXT-16 : sources refusées, rien dans le cache.
func TestInstallRefusals(t *testing.T) {
	cases := map[string]string{
		`[{"name":"p","source":"../../.."}]`:                                  "source sort du dossier autorisé",
		`[{"name":"p","source":{"source":"git","url":"--upload-pack=calc"}}]`: "url invalide (commence par '-')",
		`[{"name":"p","source":{"source":"npm"}}]`:                            "forme de source non gérée",
		`[{"name":"p","source":"./absent"}]`:                                  "source locale introuvable : ./absent",
		`[{"name":"p","source":"./p/skills"}]`:                                "plugin sans .claude-plugin/plugin.json",
	}
	for entries, want := range cases {
		s := &Store{Root: filepath.Join(t.TempDir(), "plugins")}
		if _, err := s.AddMarketplace(market(t, entries)); err != nil {
			t.Fatal(err)
		}
		got := run(s, "install_plugin", map[string]any{"ref": "p"})
		if !strings.Contains(got, want) {
			t.Fatalf("%s : %q", entries, got)
		}
		if d, _ := os.ReadDir(filepath.Join(s.Root, "cache")); len(d) != 0 {
			t.Fatalf("%s : cache modifié", entries)
		}
	}
	// Version tierce utilisée comme dossier : refusée.
	s := &Store{Root: filepath.Join(t.TempDir(), "plugins")}
	src := market(t, `[{"name":"p","source":"./p"}]`)
	write(t, filepath.Join(src, "p", ".claude-plugin", "plugin.json"), `{"name":"p","version":"../../x"}`)
	s.AddMarketplace(src)
	if got := run(s, "install_plugin", map[string]any{"ref": "p"}); !strings.Contains(got, "version invalide") {
		t.Fatalf("version : %q", got)
	}
}

// EXT-17 : un plugin déposé à la main dans le cache est découvert.
func TestDiscoverHandPlacedPlugin(t *testing.T) {
	s := &Store{Root: filepath.Join(t.TempDir(), "plugins")}
	dir := filepath.Join(s.Root, "cache", "x", "q", "2.0")
	write(t, filepath.Join(dir, ".claude-plugin", "plugin.json"), `{"version":"2.0"}`)
	write(t, filepath.Join(dir, "skills", "k", "SKILL.md"), "corps")
	ps := s.Discover()
	if len(ps) != 1 || ps[0].Name != "q" || ps[0].Marketplace != "x" || ps[0].Version != "2.0" || len(ps[0].Skills) != 1 {
		t.Fatalf("%+v", ps)
	}
}

// EXT-20 : ligne de commande add-local, list, remove.
func TestCLI(t *testing.T) {
	root := filepath.Join(t.TempDir(), "plugins")
	src := market(t, `[]`)
	var out bytes.Buffer
	if code := Main([]string{"--root", root, "add-local", filepath.Join(src, "p")}, "", &out); code != 0 || out.String() != "ajouté : _local/p (1.0.0)\n" {
		t.Fatalf("add-local : %d %q", code, out.String())
	}
	out.Reset()
	Main([]string{"--root", root, "list"}, "", &out)
	if out.String() != "_local/p (1.0.0) — skills:1\n" {
		t.Fatalf("list : %q", out.String())
	}
	out.Reset()
	if code := Main([]string{"--root", root, "remove", "p"}, "", &out); code != 0 || out.String() != "retiré : p\n" {
		t.Fatalf("remove : %d %q", code, out.String())
	}
	if _, err := os.Stat(filepath.Join(root, "cache", "_local", "p", "1.0.0")); !os.IsNotExist(err) {
		t.Fatal("dossier encore présent")
	}
	if inst := readMap(t, filepath.Join(root, "installed_plugins.json")); len(inst["plugins"].(map[string]any)) != 0 {
		t.Fatalf("registre : %v", inst)
	}
	out.Reset()
	if code := Main([]string{"--root", root, "remove", "inconnu"}, "", &out); code != 1 || out.String() != "erreur : plugin non installé : inconnu\n" {
		t.Fatalf("inconnu : %d %q", code, out.String())
	}
	out.Reset()
	if code := Main([]string{"--root", root, "add-local", t.TempDir()}, "", &out); code != 1 || !strings.Contains(out.String(), "pas de .claude-plugin/plugin.json dans") {
		t.Fatalf("sans manifeste : %d %q", code, out.String())
	}
}

// Suppression confinée au cache (go-loom) : un installPath hors cache n'est jamais effacé.
func TestRemoveOnlyUnderCache(t *testing.T) {
	root := filepath.Join(t.TempDir(), "plugins")
	outside := t.TempDir()
	write(t, filepath.Join(outside, "garde.txt"), "x")
	write(t, filepath.Join(root, "installed_plugins.json"), `{"version":2,"plugins":{"evil@m":[{"installPath":`+jsonStr(outside)+`}]}}`)
	if err := (&Store{Root: root}).Remove("evil"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "garde.txt")); err != nil {
		t.Fatal("dossier hors cache supprimé")
	}
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
