package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Doc est un fichier TOML de modèle (model.toml) édité ligne à ligne : commentaires
// et lignes non touchées restent intacts. Un seul éditeur pour toutes les écritures
// (finalisation, test de chargement, calibration, réglages de l'UI).
//
// ponytail: clés de premier niveau seulement (aucun model.toml n'a de table) ; une
// clé ajoutée va avant la première table, jamais dedans.
type Doc struct{ lines []string }

// Field est une clé à poser ; Value nil = clé retirée.
type Field struct {
	Key   string
	Value any
}

// ParseDoc découpe un texte TOML.
func ParseDoc(text string) *Doc {
	text = strings.TrimSuffix(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if text == "" {
		return &Doc{}
	}
	return &Doc{lines: strings.Split(text, "\n")}
}

// ReadDoc lit un fichier.
func ReadDoc(path string) (*Doc, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseDoc(string(b)), nil
}

func (d *Doc) String() string {
	if len(d.lines) == 0 {
		return ""
	}
	return strings.Join(d.lines, "\n") + "\n"
}

// WriteFile écrit de façon atomique (fichier temporaire puis renommage).
func (d *Doc) WriteFile(path string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".model-*.toml")
	if err != nil {
		return err
	}
	if _, err := tmp.WriteString(d.String()); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// keyOf rend la clé d'une ligne `clé = valeur`, "" sinon.
func keyOf(line string) string {
	s := strings.TrimSpace(line)
	if s == "" || s[0] == '#' || s[0] == '[' {
		return ""
	}
	k, _, ok := strings.Cut(s, "=")
	if !ok {
		return ""
	}
	return strings.TrimSpace(k)
}

// Has dit si la clé est posée.
func (d *Doc) Has(key string) bool {
	for _, l := range d.lines {
		if keyOf(l) == key {
			return true
		}
	}
	return false
}

// tail : position d'ajout, après la dernière ligne non vide qui précède la première table.
func (d *Doc) tail() int {
	end := len(d.lines)
	for i, l := range d.lines {
		if strings.HasPrefix(strings.TrimSpace(l), "[") {
			end = i
			break
		}
	}
	for end > 0 && strings.TrimSpace(d.lines[end-1]) == "" {
		end--
	}
	return end
}

func (d *Doc) insert(at int, lines ...string) {
	d.lines = append(d.lines[:at], append(lines, d.lines[at:]...)...)
}

// trailing rend le commentaire de fin de ligne (espaces de tête compris), "" sans ;
// un `#` dans une chaîne n'en ouvre pas.
func trailing(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case quote == '"' && c == '\\':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '#':
			j := i
			for j > 0 && (line[j-1] == ' ' || line[j-1] == '\t') {
				j--
			}
			return line[j:]
		}
	}
	return ""
}

// rewrite : nouvelle ligne de la clé, commentaire de fin de l'ancienne gardé.
func rewrite(old, key string, v any) string {
	return key + " = " + tomlValue(v) + trailing(old)
}

// Set remplace la ligne de la clé, ou l'ajoute ; nil la retire.
func (d *Doc) Set(key string, v any) {
	for i, l := range d.lines {
		if keyOf(l) == key {
			if v == nil {
				d.lines = append(d.lines[:i], d.lines[i+1:]...)
			} else {
				d.lines[i] = rewrite(l, key, v)
			}
			return
		}
	}
	if v != nil {
		d.insert(d.tail(), key+" = "+tomlValue(v))
	}
}

// Add ajoute, après une ligne vide, des lignes de commentaire puis la clé.
func (d *Doc) Add(comments []string, key string, v any) {
	lines := []string{""}
	for _, c := range comments {
		lines = append(lines, "# "+c)
	}
	d.insert(d.tail(), append(lines, key+" = "+tomlValue(v))...)
}

// SetGroup pose un groupe de clés sous un seul commentaire `# <stamp>` : les anciens
// commentaires écrits par l'outil (ligne qui commence par `# <marqueur>`, marqueurs
// exacts) sont retirés, jamais un commentaire humain ; les clés présentes sont
// réécrites sur place avec leur commentaire de fin de ligne, les absentes ajoutées au
// groupe (CAL-44).
func (d *Doc) SetGroup(stamp string, markers []string, fields ...Field) {
	want := map[string]Field{}
	for _, f := range fields {
		want[f.Key] = f
	}
	var out []string
	done := map[string]bool{}
	first := -1
	for _, l := range d.lines {
		s := strings.TrimSpace(l)
		if slices.ContainsFunc(markers, func(m string) bool { return strings.HasPrefix(s, "# "+m) }) {
			continue
		}
		f, ok := want[keyOf(l)]
		if !ok {
			out = append(out, l)
			continue
		}
		if f.Value == nil || done[f.Key] {
			continue
		}
		if first < 0 {
			first = len(out)
		}
		out = append(out, rewrite(l, f.Key, f.Value))
		done[f.Key] = true
	}
	var missing []string
	for _, f := range fields {
		if f.Value != nil && !done[f.Key] {
			missing = append(missing, f.Key+" = "+tomlValue(f.Value))
		}
	}
	d.lines = out
	if first < 0 {
		if len(missing) > 0 {
			d.insert(d.tail(), append([]string{"", "# " + stamp}, missing...)...)
		}
		return
	}
	d.insert(first+1, missing...)
	d.insert(first, "# "+stamp)
}

// section rend les bornes [début, fin) des lignes d'une table, en-tête exclu ; -1 si
// la table est absente.
func (d *Doc) section(name string) (int, int) {
	start := -1
	for i, l := range d.lines {
		s := strings.TrimSpace(l)
		if !strings.HasPrefix(s, "[") {
			continue
		}
		if start >= 0 {
			return start, i
		}
		if head, _, _ := strings.Cut(s, "#"); strings.TrimSpace(head) == "["+name+"]" {
			start = i + 1
		}
	}
	if start < 0 {
		return -1, -1
	}
	return start, len(d.lines)
}

// HasTable dit si la table existe.
func (d *Doc) HasTable(name string) bool { s, _ := d.section(name); return s >= 0 }

// SetIn pose une clé dans une table (créée en fin de fichier si absente) ; nil la retire.
func (d *Doc) SetIn(table, key string, v any) {
	start, end := d.section(table)
	if v == nil {
		for i := start; start >= 0 && i < end; i++ {
			if keyOf(d.lines[i]) == key {
				d.lines = append(d.lines[:i], d.lines[i+1:]...)
				return
			}
		}
		return
	}
	line := key + " = " + tomlValue(v)
	if start < 0 {
		if len(d.lines) > 0 {
			d.lines = append(d.lines, "")
		}
		d.lines = append(d.lines, "["+table+"]", line)
		return
	}
	last := start - 1
	for i := start; i < end; i++ {
		if keyOf(d.lines[i]) == key {
			d.lines[i] = rewrite(d.lines[i], key, v)
			return
		}
		if strings.TrimSpace(d.lines[i]) != "" {
			last = i
		}
	}
	d.insert(last+1, line)
}

// ReplaceTable remplace tout le contenu d'une table (créée si absente).
func (d *Doc) ReplaceTable(name string, fields ...Field) {
	start, end := d.section(name)
	if start >= 0 {
		head := start - 1
		for end > start && strings.TrimSpace(d.lines[end-1]) == "" {
			end--
		}
		d.lines = append(d.lines[:head], d.lines[end:]...)
		for head > 0 && head <= len(d.lines) && strings.TrimSpace(d.lines[head-1]) == "" {
			d.lines = append(d.lines[:head-1], d.lines[head:]...)
			head--
		}
	}
	for _, f := range fields {
		if f.Value != nil {
			d.SetIn(name, f.Key, f.Value)
		}
	}
}

func tomlValue(v any) string {
	switch x := v.(type) {
	case string:
		var b strings.Builder
		b.WriteByte('"')
		for _, r := range x {
			switch {
			case r == '"' || r == '\\':
				b.WriteByte('\\')
				b.WriteRune(r)
			case r == '\n':
				b.WriteString(`\n`)
			case r == '\t':
				b.WriteString(`\t`)
			case r < 0x20 || r == 0x7f:
				fmt.Fprintf(&b, `\u%04X`, r)
			default:
				b.WriteRune(r)
			}
		}
		b.WriteByte('"')
		return b.String()
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		s := strconv.FormatFloat(x, 'f', -1, 64)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return s
	}
	panic(fmt.Sprintf("valeur TOML non gérée : %T", v))
}
