package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Emplacements hérités des distants de Loom (MOD-31) : tableau [[remote_models]] de
// config/local.toml et store JSON remote_models.json à côté de history_path.

var legacyIDRe = regexp.MustCompile(`^[\p{L}\p{N}_-][\p{L}\p{N}._-]{0,99}$`)

// legacyStore : remote_models.json sous le parent de history_path (CFG-05).
func legacyStore(root, history string) string {
	if !filepath.IsAbs(history) {
		history = filepath.Join(root, history)
	}
	return filepath.Join(filepath.Dir(history), "remote_models.json")
}

// tables rend les tables d'un tableau TOML ([[x]] ou x = [{…}]).
func tables(v any) []map[string]any {
	switch t := v.(type) {
	case []map[string]any:
		return t
	case []any:
		var out []map[string]any
		for _, x := range t {
			if m, ok := x.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

// readLegacyJSON lit le store JSON ; nombres entiers en int64, comme le TOML.
func readLegacyJSON(path string) ([]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var items []any
	if err := dec.Decode(&items); err != nil {
		return nil, err
	}
	for _, it := range items {
		m, _ := it.(map[string]any)
		for k, v := range m {
			if n, ok := v.(json.Number); ok {
				if i, err := n.Int64(); err == nil {
					m[k] = i
				} else if f, err := n.Float64(); err == nil {
					m[k] = f
				}
			}
		}
	}
	return items, nil
}

// legacyEntries : entrées encore présentes dans les deux sources héritées.
func legacyEntries(root string, merged map[string]any, history string) []map[string]any {
	out := tables(merged["remote_models"])
	items, _ := readLegacyJSON(legacyStore(root, history))
	return append(out, tables(items)...)
}

// MigrateLegacy replie au démarrage les distants des emplacements hérités en dossiers
// <première racine>/remote/<id>/model.toml, puis les retire de leur source. Idempotent ;
// un model.toml existant du même id (sur une racine quelconque) fait foi et l'entrée
// héritée est retirée ; une entrée non écrivable reste dans sa source, que Load monte en
// mémoire. Rend une ligne de console par entrée migrée ou laissée (MOD-31).
func MigrateLegacy(root string) []string {
	c, err := Load(root)
	if err != nil || len(c.ModelsRoots) == 0 {
		return nil // config illisible : le démarrage le signalera
	}
	var lines []string
	note := func(line string, ok bool) bool {
		if line != "" {
			lines = append(lines, line)
		}
		return ok
	}
	_, local, _ := Layers(root)
	if entries := tables(local["remote_models"]); len(entries) > 0 {
		var done []int
		for i, e := range entries {
			if note(migrateOne(c.ModelsRoots, e, "config/local.toml")) {
				done = append(done, i)
			}
		}
		if len(done) > 0 {
			if err := dropTOMLEntries(LocalPath(root), len(entries), done); err != nil {
				lines = append(lines, "[loom] config/local.toml laissé tel quel ([[remote_models]] à retirer à la main) : "+err.Error())
			}
		}
	}
	store := legacyStore(root, c.HistoryPath)
	items, err := readLegacyJSON(store)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		lines = append(lines, fmt.Sprintf("[loom] distants hérités illisibles, laissés tels quels : %s (%v)", store, err))
	default:
		all := true
		for _, it := range items {
			m, _ := it.(map[string]any)
			all = note(migrateOne(c.ModelsRoots, m, store)) && all
		}
		if all {
			os.Remove(store) // échec : re-migré au prochain démarrage, sans perte
		}
	}
	return lines
}

// migrateOne écrit une entrée héritée en dossier ; ok = elle peut quitter sa source.
func migrateOne(roots []string, e map[string]any, src string) (string, bool) {
	if e == nil {
		return "[loom] entrée de distant hérité inutilisable, laissée dans " + src, false
	}
	id := text(e["id"])
	left := func(why string) (string, bool) {
		return fmt.Sprintf("[loom] distant hérité « %s » laissé dans %s : %s", id, src, why), false
	}
	if !legacyIDRe.MatchString(id) {
		return left("id invalide")
	}
	for _, r := range roots {
		p := filepath.Join(r, "remote", id, "model.toml")
		if !isFile(p) {
			continue
		}
		// Le dossier fait foi s'il se charge ; sinon retirer l'entrée perdrait le distant et
		// sa clé (MOD-30 : base_url et model requis).
		var m map[string]any
		if _, err := toml.DecodeFile(p, &m); err == nil {
			if _, ok := parseRemote(id, nil, m); ok {
				return "", true
			}
		}
		return left("dossier remote/" + id + " existant mais invalide (base_url et model requis) : corrige-le ou supprime-le")
	}
	// Champs connus d'abord, puis le reste par ordre alphabétique : rien n'est perdu,
	// api_key_env compris (Loom l'oubliait).
	keys := slices.Concat(remoteBaseKeys, []string{"api_key_env"})
	var rest []string
	for k := range e {
		if k != "id" && !slices.Contains(keys, k) {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	d := ParseDoc("# Modèle distant migré par go-loom depuis " + filepath.ToSlash(src) + " (MOD-31).")
	for _, k := range append(keys, rest...) {
		v, ok := e[k]
		if !ok {
			continue
		}
		switch v.(type) {
		case string, bool, int64, float64:
			d.Set(k, v)
		default:
			return left("valeur de « " + k + " » non convertible")
		}
	}
	dir := filepath.Join(roots[0], "remote", id)
	_, statErr := os.Stat(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return left(err.Error())
	}
	path := filepath.Join(dir, "model.toml")
	if err := d.WriteFile(path); err != nil {
		if statErr != nil {
			os.Remove(dir) // jamais de dossier vide qui ferait foi au démarrage suivant
		}
		return left(err.Error())
	}
	return fmt.Sprintf("[loom] distant hérité « %s » migré : %s -> %s", id, filepath.ToSlash(src), filepath.ToSlash(path)), true
}

// dropTOMLEntries retire de local.toml les blocs [[remote_models]] d'indices done :
// en-tête et clés supprimés, lignes de commentaire et vides gardées. Le texte obtenu est
// relu : s'il ne garde pas exactement les autres entrées, rien n'est écrit.
func dropTOMLEntries(path string, count int, done []int) error {
	d, err := ReadDoc(path)
	if err != nil {
		return err
	}
	var blocks [][2]int // [en-tête, fin)
	for i, l := range d.lines {
		s := strings.TrimSpace(l)
		if !strings.HasPrefix(s, "[") {
			continue
		}
		if n := len(blocks); n > 0 && blocks[n-1][1] < 0 {
			blocks[n-1][1] = i
		}
		if head, _, _ := strings.Cut(s, "#"); strings.ReplaceAll(head, " ", "") == "[[remote_models]]" {
			blocks = append(blocks, [2]int{i, -1})
		}
	}
	if n := len(blocks); n > 0 && blocks[n-1][1] < 0 {
		blocks[n-1][1] = len(d.lines)
	}
	if len(blocks) != count {
		return errors.New("forme de [[remote_models]] non reconnue")
	}
	drop := map[int]bool{}
	for _, b := range done {
		for i := blocks[b][0]; i < blocks[b][1]; i++ {
			if s := strings.TrimSpace(d.lines[i]); s != "" && s[0] != '#' {
				drop[i] = true
			}
		}
	}
	out := &Doc{}
	for i, l := range d.lines {
		if !drop[i] {
			out.lines = append(out.lines, l)
		}
	}
	var check map[string]any
	if _, err := toml.Decode(out.String(), &check); err != nil {
		return err
	}
	if len(tables(check["remote_models"])) != count-len(done) {
		return errors.New("relecture inattendue")
	}
	return out.WriteFile(path)
}
