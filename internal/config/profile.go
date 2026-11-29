package config

import (
	"os"
	"path/filepath"
	"strings"
)

// Fixes sont les correctifs déterministes activés par le profile.md d'un modèle
// (MOD-04). Le texte du profil n'est jamais injecté dans le contexte du modèle.
type Fixes struct {
	Quotes bool // normalize_quotes : ’ ‘ “ ” en ' et "
	Dashes bool // normalize_dashes : U+2014 et U+2013 en -
}

var (
	quotes  = strings.NewReplacer("’", "'", "‘", "'", "“", `"`, "”", `"`)
	dashes  = strings.NewReplacer("—", "-", "–", "-")
	prose   = map[string]bool{".md": true, ".markdown": true, ".txt": true, ".rst": true}
	written = map[string][]string{"write_file": {"content"}, "append_file": {"content"}, "edit_file": {"old_string", "new_string"}}
)

// LoadFixes lit, racine par racine, local/text/<id>/profile.md puis
// remote/<id>/profile.md ; le premier lisible gagne, absent = aucun correctif.
func LoadFixes(roots []string, id string) Fixes {
	if id == "" {
		return Fixes{}
	}
	for _, r := range roots {
		for _, p := range []string{filepath.Join(r, "local", "text", id, "profile.md"), filepath.Join(r, "remote", id, "profile.md")} {
			if b, err := os.ReadFile(p); err == nil {
				return parseFixes(string(b))
			}
		}
	}
	return Fixes{}
}

// parseFixes lit le bloc indenté `fixes:` du frontmatter (entre deux lignes `---`).
func parseFixes(text string) Fixes {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var f Fixes
	if strings.TrimSpace(lines[0]) != "---" {
		return f
	}
	in := false
	for _, line := range lines[1:] {
		s := strings.TrimSpace(line)
		if s == "---" {
			break
		}
		if strings.HasPrefix(s, "fixes:") {
			in = true
			continue
		}
		if !in {
			continue
		}
		if line != "" && line[0] != ' ' && line[0] != '\t' {
			in = false
			continue
		}
		name, val, ok := strings.Cut(s, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(val)) {
		case "true", "yes", "on", "1":
		default:
			continue
		}
		switch strings.TrimSpace(name) {
		case "normalize_quotes":
			f.Quotes = true
		case "normalize_dashes":
			f.Dashes = true
		}
	}
	return f
}

// Text applique les correctifs au texte streamé de la réponse, sans exception.
func (f Fixes) Text(s string) string {
	if f.Quotes {
		s = quotes.Replace(s)
	}
	if f.Dashes {
		s = dashes.Replace(s)
	}
	return s
}

// ToolArgs applique les correctifs aux contenus des outils d'écriture (write_file,
// append_file, edit_file), sauf pour un `path` de prose (.md, .markdown, .txt,
// .rst). Rend une copie ; les autres outils sont rendus tels quels.
func (f Fixes) ToolArgs(tool string, args map[string]any) map[string]any {
	keys := written[tool]
	if keys == nil || f == (Fixes{}) {
		return args
	}
	if p, ok := args["path"].(string); ok && prose[strings.ToLower(filepath.Ext(p))] {
		return args
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}
	for _, k := range keys {
		if s, ok := out[k].(string); ok {
			out[k] = f.Text(s)
		}
	}
	return out
}
