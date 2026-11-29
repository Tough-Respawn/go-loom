// Package plugins héberge le store de plugins au format Claude Code (marketplaces,
// installation, cache, découverte) et sa ligne de commande (EXT-12 à EXT-20). Seuls les
// skills d'un plugin sont consommés.
package plugins

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/pluginguard"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Plugin est un plugin installé (dossier <version>/ du cache).
type Plugin struct {
	Name, Marketplace, Path, Version, Description string
	Skills                                        []string // skills/*/SKILL.md, triés
}

// Store est un store sous Root (chat.plugins_root).
type Store struct{ Root string }

// root crée la racine et ses sous-dossiers (EXT-12).
func (s *Store) root() (string, error) {
	for _, d := range []string{"marketplaces", "cache"} {
		if err := os.MkdirAll(filepath.Join(s.Root, d), 0o755); err != nil {
			return "", err
		}
	}
	return s.Root, nil
}

func readJSON(path string, def any) any {
	b, err := os.ReadFile(path)
	if err != nil {
		return def
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return def
	}
	return v
}

// writeJSON écrit de façon atomique, UTF-8, indentation 2.
func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, bytes.TrimSuffix(b.Bytes(), []byte("\n")), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func nowISO() string { return time.Now().UTC().Format("2006-01-02T15:04:05-07:00") }

func manifest(dir string) map[string]any {
	m, _ := readJSON(filepath.Join(dir, ".claude-plugin", "plugin.json"), nil).(map[string]any)
	return m
}

func fromDir(name, marketplace, dir string) (Plugin, bool) {
	man := manifest(dir)
	if man == nil {
		return Plugin{}, false
	}
	if n := str(man["name"]); n != "" {
		name = n
	}
	skills, _ := filepath.Glob(filepath.Join(dir, "skills", "*", "SKILL.md"))
	sort.Strings(skills)
	return Plugin{Name: name, Marketplace: marketplace, Path: dir, Version: version(man),
		Description: strings.TrimSpace(str(man["description"])), Skills: skills}, true
}

func version(man map[string]any) string {
	switch v := man["version"].(type) {
	case string:
		if v != "" {
			return v
		}
	case float64:
		return fmt.Sprint(v)
	}
	return "unknown"
}

// Discover liste les plugins du registre, puis ceux déposés à la main dans le cache
// (EXT-17, `loom/extend/plugins.py:93-121`).
func (s *Store) Discover() []Plugin {
	root, err := s.root()
	if err != nil {
		return nil
	}
	found := map[string]Plugin{}
	installed := obj(readJSON(filepath.Join(root, "installed_plugins.json"), nil))
	for ref, entries := range obj(installed["plugins"]) {
		name, mkt, ok := strings.Cut(ref, "@")
		if !ok {
			mkt = "_local"
		}
		list, _ := entries.([]any)
		for _, e := range list {
			path := str(obj(e)["installPath"])
			if st, err := os.Stat(path); err != nil || !st.IsDir() {
				continue
			}
			if p, ok := fromDir(name, mkt, path); ok {
				found[resolved(path)] = p
			}
		}
	}
	cache := filepath.Join(root, "cache")
	for _, mkt := range dirs(cache) {
		for _, plug := range dirs(filepath.Join(cache, mkt)) {
			for _, ver := range dirs(filepath.Join(cache, mkt, plug)) {
				dir := filepath.Join(cache, mkt, plug, ver)
				if _, seen := found[resolved(dir)]; seen {
					continue
				}
				if p, ok := fromDir(plug, mkt, dir); ok {
					found[resolved(dir)] = p
				}
			}
		}
	}
	out := make([]Plugin, 0, len(found))
	for _, p := range found {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Marketplace != out[j].Marketplace {
			return out[i].Marketplace < out[j].Marketplace
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func resolved(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return p
}

func dirs(p string) []string {
	entries, _ := os.ReadDir(p)
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

// segment refuse qu'un nom venu d'un fichier tiers serve de chemin (go-loom ; « À ne
// pas reproduire » de 09-extensions-delegation.md).
func segment(v, what string) error {
	if v == "" || v == "." || v == ".." || strings.ContainsAny(v, `/\:`) {
		return fmt.Errorf("%s invalide pour un dossier : '%s'", what, v)
	}
	return nil
}

func looksGit(source string) bool {
	return strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") ||
		strings.HasPrefix(source, "git@") || strings.HasSuffix(source, ".git")
}

// copyDir copie src dans dst (créé ; remplacé s'il existe).
func copyDir(src, dst string) error {
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return os.CopyFS(dst, os.DirFS(src))
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[1:])
		}
	}
	return p
}

// AddMarketplace copie une marketplace (dépôt git ou dossier) sous marketplaces/<nom>
// et rend son nom (EXT-13).
func (s *Store) AddMarketplace(source string) (string, error) {
	root, err := s.root()
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp("", "loom-mkt-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	repo := filepath.Join(tmp, "repo")
	if looksGit(source) {
		if _, err := pluginguard.GitClone(source, repo, ""); err != nil {
			return "", err
		}
	} else {
		repo = resolved(expandHome(source))
		if st, err := os.Stat(repo); err != nil || !st.IsDir() {
			return "", fmt.Errorf("chemin introuvable : %s", source)
		}
	}
	data, _ := readJSON(filepath.Join(repo, ".claude-plugin", "marketplace.json"), nil).(map[string]any)
	name := str(data["name"])
	if name == "" {
		return "", errors.New("source sans .claude-plugin/marketplace.json valide")
	}
	if err := segment(name, "nom de marketplace"); err != nil {
		return "", err
	}
	if err := copyDir(repo, filepath.Join(root, "marketplaces", name)); err != nil {
		return "", err
	}
	known := obj(readJSON(filepath.Join(root, "known_marketplaces.json"), nil))
	if known["version"] == nil {
		known["version"] = 1
	}
	mk := obj(known["marketplaces"])
	mk[name] = map[string]any{"source": source, "addedAt": nowISO()}
	known["marketplaces"] = mk
	return name, writeJSON(filepath.Join(root, "known_marketplaces.json"), known)
}

// Marketplaces rend les marketplaces ajoutées, triées par nom.
func (s *Store) Marketplaces() [][2]string {
	root, err := s.root()
	if err != nil {
		return nil
	}
	var out [][2]string
	for n, v := range obj(obj(readJSON(filepath.Join(root, "known_marketplaces.json"), nil))["marketplaces"]) {
		out = append(out, [2]string{n, str(obj(v)["source"])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

// findEntry trouve (marketplace, entrée) d'un plugin dans les marketplace.json.
func findEntry(root, plugin, marketplace string) (string, map[string]any, error) {
	names := []string{marketplace}
	if marketplace == "" {
		names = dirs(filepath.Join(root, "marketplaces"))
	}
	for _, m := range names {
		data := obj(readJSON(filepath.Join(root, "marketplaces", m, ".claude-plugin", "marketplace.json"), nil))
		list, _ := data["plugins"].([]any)
		for _, e := range list {
			if entry := obj(e); str(entry["name"]) == plugin {
				return m, entry, nil
			}
		}
	}
	return "", nil, fmt.Errorf("plugin '%s' introuvable dans les marketplaces installées (ajoute d'abord la marketplace via marketplace_add)", plugin)
}

// materialize copie la source d'un plugin dans staging et rend le SHA git (EXT-14 à
// EXT-16, `loom/extend/plugins.py:250-277`).
func materialize(root, mkt string, entry map[string]any, staging string) (string, error) {
	switch src := entry["source"].(type) {
	case string:
		dir, err := pluginguard.ResolveWithin(filepath.Join(root, "marketplaces", mkt), src, "source")
		if err != nil {
			return "", err
		}
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			return "", fmt.Errorf("source locale introuvable : %s", src)
		}
		return "", copyDir(dir, staging)
	case map[string]any:
		target := str(src["sha"])
		if target == "" {
			target = str(src["ref"])
		}
		switch str(src["source"]) {
		case "git":
			return pluginguard.GitClone(str(src["url"]), staging, target)
		case "git-subdir":
			tmp, err := os.MkdirTemp("", "loom-sub-")
			if err != nil {
				return "", err
			}
			defer os.RemoveAll(tmp)
			sha, err := pluginguard.GitClone(str(src["url"]), filepath.Join(tmp, "repo"), target)
			if err != nil {
				return "", err
			}
			sub, err := pluginguard.ResolveWithin(filepath.Join(tmp, "repo"), str(src["path"]), "path")
			if err != nil {
				return "", err
			}
			if st, err := os.Stat(sub); err != nil || !st.IsDir() {
				return "", fmt.Errorf("sous-dossier absent : %s", str(src["path"]))
			}
			return sha, copyDir(sub, staging)
		}
	}
	b, _ := json.Marshal(entry["source"])
	return "", fmt.Errorf("forme de source non gérée : %s", b)
}

func register(root, key, dest, ver, sha string) error {
	data := obj(readJSON(filepath.Join(root, "installed_plugins.json"), nil))
	if data["version"] == nil {
		data["version"] = 2
	}
	plugins := obj(data["plugins"])
	now := nowISO()
	plugins[key] = []any{map[string]any{"scope": "user", "installPath": resolved(dest), "version": ver,
		"installedAt": now, "lastUpdated": now, "gitCommitSha": sha}}
	data["plugins"] = plugins
	return writeJSON(filepath.Join(root, "installed_plugins.json"), data)
}

// Installed est le résultat d'une installation.
type Installed struct{ Name, Marketplace, Version, Path string }

// Install installe '<plugin>' ou '<plugin>@<marketplace>' sous
// cache/<marketplace>/<plugin>/<version>/ (EXT-14).
func (s *Store) Install(ref string) (Installed, error) {
	root, err := s.root()
	if err != nil {
		return Installed{}, err
	}
	plugin, mkt, _ := strings.Cut(ref, "@")
	plugin, mkt = strings.TrimSpace(plugin), strings.TrimSpace(mkt)
	mname, entry, err := findEntry(root, plugin, mkt)
	if err != nil {
		return Installed{}, err
	}
	for v, what := range map[string]string{mname: "nom de marketplace", plugin: "nom de plugin"} {
		if err := segment(v, what); err != nil {
			return Installed{}, err
		}
	}
	staging, err := os.MkdirTemp("", "loom-plug-")
	if err != nil {
		return Installed{}, err
	}
	defer os.RemoveAll(staging)
	p := filepath.Join(staging, "p")
	sha, err := materialize(root, mname, entry, p)
	if err != nil {
		return Installed{}, err
	}
	man := manifest(p)
	if man == nil {
		return Installed{}, errors.New("plugin sans .claude-plugin/plugin.json")
	}
	ver := version(man)
	if err := segment(ver, "version"); err != nil {
		return Installed{}, err
	}
	dest := filepath.Join(root, "cache", mname, plugin, ver)
	if err := copyDir(p, dest); err != nil {
		return Installed{}, err
	}
	return Installed{plugin, mname, ver, dest}, register(root, plugin+"@"+mname, dest, ver, sha)
}

// AddLocal copie un dossier de plugin sous cache/_local/<nom>/<version>/ (EXT-20).
func (s *Store) AddLocal(path string) (Installed, error) {
	root, err := s.root()
	if err != nil {
		return Installed{}, err
	}
	src := resolved(expandHome(path))
	man := manifest(src)
	if man == nil {
		return Installed{}, fmt.Errorf("pas de .claude-plugin/plugin.json dans %s", path)
	}
	name, ver := str(man["name"]), version(man)
	if name == "" {
		name = filepath.Base(src)
	}
	for v, what := range map[string]string{name: "nom de plugin", ver: "version"} {
		if err := segment(v, what); err != nil {
			return Installed{}, err
		}
	}
	dest := filepath.Join(root, "cache", "_local", name, ver)
	if err := copyDir(src, dest); err != nil {
		return Installed{}, err
	}
	return Installed{name, "_local", ver, dest}, register(root, name+"@_local", dest, ver, "")
}

// Remove retire les entrées `<ref>` ou dont la partie plugin vaut ref ; seuls les
// dossiers situés sous cache/ sont supprimés (go-loom, « À ne pas reproduire »).
func (s *Store) Remove(ref string) error {
	root, err := s.root()
	if err != nil {
		return err
	}
	data := obj(readJSON(filepath.Join(root, "installed_plugins.json"), nil))
	plugins := obj(data["plugins"])
	var keys []string
	for k := range plugins {
		if name, _, _ := strings.Cut(k, "@"); k == ref || name == ref {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return fmt.Errorf("plugin non installé : %s", ref)
	}
	cache := resolved(filepath.Join(root, "cache"))
	for _, k := range keys {
		list, _ := plugins[k].([]any)
		for _, e := range list {
			p := resolved(str(obj(e)["installPath"]))
			if rel, err := filepath.Rel(cache, p); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
				os.RemoveAll(p)
			}
		}
		delete(plugins, k)
	}
	data["plugins"] = plugins
	return writeJSON(filepath.Join(root, "installed_plugins.json"), data)
}

func line(p Plugin) string {
	return fmt.Sprintf("%s/%s (%s) — skills:%d", p.Marketplace, p.Name, p.Version, len(p.Skills))
}

// Tools rend add_marketplace, install_plugin et list_plugins (EXT-19,
// `loom/tools/plugins.py`).
func Tools(s *Store) map[string]tools.Spec {
	return map[string]tools.Spec{
		"add_marketplace": {
			Name:        "add_marketplace",
			Description: "Adds a Claude Code plugin marketplace (git URL or local path) to Loom's store. Prerequisite for install_plugin.",
			Parameters: map[string]any{"type": "object", "required": []any{"source"},
				"properties": map[string]any{"source": map[string]any{"type": "string", "description": "Git URL or local path."}}},
			Run: func(args map[string]any) (string, error) {
				source := strings.TrimSpace(str(args["source"]))
				if source == "" {
					return "", tools.Errorf("argument 'source' manquant (URL git ou chemin local)")
				}
				name, err := s.AddMarketplace(source)
				if err != nil {
					return "", tools.Errorf("%s", err.Error())
				}
				return "Marketplace ajoutée : " + name, nil
			},
		},
		"install_plugin": {
			Name:        "install_plugin",
			Description: "Installs a plugin from an added marketplace. ref = '<plugin>' or '<plugin>@<marketplace>'. Makes its skills available via use_skill.",
			Parameters: map[string]any{"type": "object", "required": []any{"ref"},
				"properties": map[string]any{"ref": map[string]any{"type": "string", "description": "<plugin> ou <plugin>@<marketplace>"}}},
			Run: func(args map[string]any) (string, error) {
				ref := strings.TrimSpace(str(args["ref"]))
				if ref == "" {
					return "", tools.Errorf("argument 'ref' manquant ('<plugin>' ou '<plugin>@<marketplace>')")
				}
				info, err := s.Install(ref)
				if err != nil {
					return "", tools.Errorf("%s", err.Error())
				}
				return fmt.Sprintf("Plugin installé : %s/%s (%s). Ses skills sont désormais au catalogue.", info.Marketplace, info.Name, info.Version), nil
			},
		},
		"list_plugins": {
			Name:        "list_plugins",
			Description: "Lists installed plugins and the inventory of their components.",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			Run: func(map[string]any) (string, error) {
				ps := s.Discover()
				if len(ps) == 0 {
					return "Aucun plugin installé.", nil
				}
				lines := make([]string, len(ps))
				for i, p := range ps {
					lines[i] = line(p)
				}
				return strings.Join(lines, "\n"), nil
			},
		},
	}
}

// Main est la ligne de commande du store : `go-loom plugins [--root R] <commande>`
// (EXT-20, `loom/extend/plugins.py:372-411`).
func Main(args []string, defaultRoot string, out io.Writer) int {
	root := defaultRoot
	if len(args) >= 2 && args[0] == "--root" {
		root, args = args[1], args[2:]
	}
	s := &Store{Root: root}
	usage := func() int {
		fmt.Fprintln(out, "usage : plugins [--root R] marketplace add <source> | marketplace list | install <ref> | add-local <chemin> | remove <ref> | list")
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	var err error
	switch {
	case len(args) == 3 && args[0] == "marketplace" && args[1] == "add":
		var name string
		if name, err = s.AddMarketplace(args[2]); err == nil {
			fmt.Fprintln(out, "ajoutée :", name)
		}
	case len(args) == 2 && args[0] == "marketplace" && args[1] == "list":
		for _, m := range s.Marketplaces() {
			fmt.Fprintf(out, "%s <- %s\n", m[0], m[1])
		}
	case len(args) == 2 && args[0] == "install":
		var info Installed
		if info, err = s.Install(args[1]); err == nil {
			fmt.Fprintf(out, "installé : %s/%s (%s)\n", info.Marketplace, info.Name, info.Version)
		}
	case len(args) == 2 && args[0] == "add-local":
		var info Installed
		if info, err = s.AddLocal(args[1]); err == nil {
			fmt.Fprintf(out, "ajouté : _local/%s (%s)\n", info.Name, info.Version)
		}
	case len(args) == 2 && args[0] == "remove":
		if err = s.Remove(args[1]); err == nil {
			fmt.Fprintln(out, "retiré :", args[1])
		}
	case len(args) == 1 && args[0] == "list":
		for _, p := range s.Discover() {
			fmt.Fprintln(out, line(p))
		}
	default:
		return usage()
	}
	if err != nil {
		fmt.Fprintf(out, "erreur : %v\n", err)
		return 1
	}
	return 0
}
