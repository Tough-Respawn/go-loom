// Package skills lit les skills (format Claude Code), compose leur catalogue et porte
// l'outil use_skill (EXT-01 à EXT-11).
package skills

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// builtinFS : skills livrés par Loom, portés mot pour mot (EXT-11).
//
//go:embed builtin
var builtinFS embed.FS

// Skill est un skill lu sur disque.
type Skill struct {
	Name, Description, Body string
	BaseDir                 string // dossier absolu du SKILL.md ; vide = skill embarqué
	Learned                 bool
	Uses                    int
	CreatedAt, UpdatedAt    string
	Origin                  string // loom, user, learned, plugin
	source                  string // texte brut d'un skill embarqué
}

// PluginSkills : les SKILL.md d'un plugin installé, sous son nom de namespace.
type PluginSkills struct {
	Name  string
	Files []string
}

// Store agrège les quatre sources de skills (EXT-02).
type Store struct {
	LoomDir    string                // chat.skills_dir ; vide = skills embarqués, en lecture seule
	UserDir    string                // chat.user_skills_dir
	LearnedDir string                // chat.learned_skills_dir
	Plugins    func() []PluginSkills // skills des plugins installés ; nil = aucun
}

// Parse lit le frontmatter ligne à ligne puis le corps (EXT-01, `loom/extend/skills.py:33-58`).
func Parse(text, fallback string) Skill {
	s := Skill{Name: fallback, Body: text}
	if !strings.HasPrefix(text, "---") {
		return s
	}
	end := strings.Index(text[3:], "\n---")
	if end < 0 {
		return s
	}
	end += 3
	s.Body = strings.TrimLeft(text[end+4:], "\r\n")
	for _, line := range strings.Split(strings.ReplaceAll(text[3:end], "\r\n", "\n"), "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key, val = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(val)
		switch key {
		case "name":
			if val != "" {
				s.Name = val
			}
		case "description":
			s.Description = val
		case "learned":
			s.Learned = slices.Contains([]string{"true", "1", "yes", "oui"}, strings.ToLower(val))
		case "uses":
			s.Uses, _ = strconv.Atoi(val)
			if strings.ContainsFunc(val, func(r rune) bool { return r < '0' || r > '9' }) {
				s.Uses = 0
			}
		case "created_at":
			s.CreatedAt = val
		case "updated_at":
			s.UpdatedAt = val
		}
	}
	return s
}

func load(md, namespace, origin string) (Skill, bool) {
	b, err := os.ReadFile(md)
	if err != nil {
		return Skill{}, false
	}
	dir := filepath.Dir(md)
	s := Parse(string(b), filepath.Base(dir))
	if namespace != "" {
		s.Name = namespace + ":" + s.Name
	}
	s.BaseDir, _ = filepath.Abs(dir)
	if real, err := filepath.EvalSymlinks(s.BaseDir); err == nil {
		s.BaseDir = real
	}
	s.Origin = origin
	return s, true
}

// scan lit les sous-dossiers directs d'une racine, triés par nom.
func scan(root, namespace, origin string) []Skill {
	entries, _ := os.ReadDir(root)
	var out []Skill
	for _, e := range entries {
		if e.IsDir() {
			if s, ok := load(filepath.Join(root, e.Name(), "SKILL.md"), namespace, origin); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func embedded() []Skill {
	entries, _ := fs.ReadDir(builtinFS, "builtin")
	var out []Skill
	for _, e := range entries {
		b, err := builtinFS.ReadFile("builtin/" + e.Name() + "/SKILL.md")
		if err == nil {
			s := Parse(string(b), e.Name())
			s.Origin, s.source = "loom", string(b)
			out = append(out, s)
		}
	}
	return out
}

// Materialize écrit les skills livrés dans LoomDir quand ils y manquent ; un skill
// déjà présent (édité ou non) n'est jamais réécrit.
// ponytail: une version plus récente d'un skill livré n'écrase pas une copie existante.
func (st *Store) Materialize() error {
	if st.LoomDir == "" {
		return nil
	}
	entries, _ := fs.ReadDir(builtinFS, "builtin")
	for _, e := range entries {
		target := filepath.Join(st.LoomDir, e.Name(), "SKILL.md")
		if _, err := os.Stat(target); err == nil {
			continue
		}
		b, _ := builtinFS.ReadFile("builtin/" + e.Name() + "/SKILL.md")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// All rend tous les skills : livrés (moins ceux remplacés par un skill utilisateur),
// utilisateur, appris, plugins (EXT-02, `loom/extend/skills.py:94-129`).
func (st *Store) All() []Skill {
	out := embedded()
	if st.LoomDir != "" {
		out = scan(st.LoomDir, "", "loom")
	}
	if st.UserDir != "" {
		seen := map[string]bool{}
		for _, s := range out {
			seen[s.Name] = true
		}
		for _, s := range scan(st.UserDir, "", "user") {
			if seen[s.Name] {
				out = slices.DeleteFunc(out, func(k Skill) bool { return k.Name == s.Name })
			}
			out = append(out, s)
		}
	}
	if st.LearnedDir != "" {
		out = append(out, scan(st.LearnedDir, "learned", "learned")...)
	}
	if st.Plugins != nil {
		for _, p := range st.Plugins() {
			for _, md := range p.Files {
				if s, ok := load(md, p.Name, "plugin"); ok {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// Effective retire les skills désactivés et applique les overrides de session, sans
// changer ni le nom ni l'origine (EXT-06).
func Effective(all []Skill, disabled []string, overrides map[string]string) []Skill {
	var out []Skill
	for _, s := range all {
		if slices.Contains(disabled, s.Name) {
			continue
		}
		if raw, ok := overrides[s.Name]; ok {
			o := Parse(raw, s.Name)
			o.Name, o.BaseDir, o.Origin = s.Name, s.BaseDir, s.Origin
			s = o
		}
		out = append(out, s)
	}
	return out
}

// Catalog rend le bloc du prompt système ; vide sans skill (EXT-03).
func Catalog(sk []Skill) string {
	if len(sk) == 0 {
		return ""
	}
	lines := []string{"# Skills disponibles",
		"Quand l'un de ces skills correspond à la demande, APPELLE l'outil `use_skill(name)` pour charger ses instructions, puis suis-les. Ne devine pas leur contenu."}
	for _, s := range sk {
		desc := []rune(strings.Join(strings.Fields(s.Description), " "))
		if len(desc) > 220 {
			desc = append(desc[:217], '…')
		}
		mark := ""
		if s.Learned {
			mark = " ⟳"
		}
		lines = append(lines, fmt.Sprintf("- %s%s : %s", s.Name, mark, string(desc)))
	}
	return strings.Join(lines, "\n")
}

// Catalog rend le catalogue des skills actifs d'une session.
func (st *Store) Catalog(disabled []string, overrides map[string]string) string {
	return Catalog(Effective(st.All(), disabled, overrides))
}

// Names rend tous les noms connus.
func (st *Store) Names() []string {
	var out []string
	for _, s := range st.All() {
		out = append(out, s.Name)
	}
	return out
}

// Find rend le skill de nom exact.
func (st *Store) Find(name string) (Skill, bool) {
	for _, s := range st.All() {
		if s.Name == name {
			return s, true
		}
	}
	return Skill{}, false
}

// Source rend le texte brut du SKILL.md, reconstitué s'il est illisible (EXT-06).
func (st *Store) Source(s Skill) string {
	if s.BaseDir != "" {
		if b, err := os.ReadFile(filepath.Join(s.BaseDir, "SKILL.md")); err == nil {
			return string(b)
		}
	}
	if s.source != "" {
		return s.source
	}
	short := s.Name[strings.LastIndex(s.Name, ":")+1:]
	return fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n%s", short, s.Description, s.Body)
}

// SaveGlobal réécrit le SKILL.md sur disque (EXT-06).
func (st *Store) SaveGlobal(s Skill, text string) error {
	if s.BaseDir == "" {
		return fmt.Errorf("skill '%s' sans fichier source (base_dir absent)", s.Name)
	}
	if err := os.MkdirAll(s.BaseDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.BaseDir, "SKILL.md"), []byte(text), 0o644)
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Create écrit un skill utilisateur et rend son slug, ou un code HTTP et l'erreur
// (EXT-07, `loom/web/routes/skills.py:170-215`).
func (st *Store) Create(name, description, body string) (string, int, error) {
	slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-")
	if len(slug) < 3 {
		return "", 400, errors.New("nom invalide (3+ caractères, lettres/chiffres/tirets)")
	}
	if _, exists := st.Find(slug); exists {
		return "", 409, fmt.Errorf("un skill « %s » existe déjà", slug)
	}
	description, body = strings.TrimSpace(description), strings.TrimSpace(body)
	var content string
	end := -1
	if strings.HasPrefix(body, "---") {
		if i := strings.Index(body[3:], "\n---"); i >= 0 {
			end = i + 3
		}
	}
	switch {
	case end >= 0: // le nom est forcé au slug, les autres lignes gardées
		var front []string
		for _, ln := range strings.Split(body[3:end], "\n") {
			if t := strings.TrimSpace(ln); t != "" && !strings.HasPrefix(strings.ToLower(t), "name:") {
				front = append(front, ln)
			}
		}
		content = "---\nname: " + slug + "\n" + strings.Join(front, "\n") + body[end:]
	case strings.HasPrefix(body, "---"):
		content = body
	default:
		if body == "" {
			body = "Décris ici la méthode : quand ce skill s'applique, les étapes à suivre, les pièges à éviter."
		}
		content = fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n%s", slug, description, body)
	}
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	target := filepath.Join(st.UserDir, slug)
	err := os.MkdirAll(st.UserDir, 0o755)
	if err == nil {
		err = os.Mkdir(target, 0o755)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(target, "SKILL.md"), []byte(content), 0o644)
	}
	if err != nil {
		return "", 400, fmt.Errorf("création impossible : %v", err)
	}
	return slug, 200, nil
}

// Deletable : skill appris ou utilisateur dont le dossier est strictement sous sa
// racine gérée (EXT-09).
func (st *Store) Deletable(s Skill) bool {
	if (s.Origin != "learned" && s.Origin != "user") || s.BaseDir == "" {
		return false
	}
	for _, root := range []string{st.LearnedDir, st.UserDir} {
		if root == "" {
			continue
		}
		r, _ := filepath.Abs(root)
		if real, err := filepath.EvalSymlinks(r); err == nil {
			r = real
		}
		if rel, err := filepath.Rel(r, s.BaseDir); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// Delete supprime le dossier d'un skill supprimable.
func (st *Store) Delete(s Skill) error {
	if !st.Deletable(s) {
		return errors.New("skill non supprimable")
	}
	return os.RemoveAll(s.BaseDir)
}

// UseSkill construit l'outil use_skill ; provider rend les skills actifs de la session,
// relus à chaque appel ; toolNames sert à reconnaître un outil pris pour un skill (EXT-04,
// `loom/tools/skills.py:13-73`).
func UseSkill(provider func() []Skill, toolNames []string) tools.Spec {
	return tools.Spec{
		Name: "use_skill",
		Description: "Loads the instructions of a skill listed in 'Available skills' of the system prompt. " +
			"Call it AS SOON AS a skill matches the request, then follow its content. " +
			"Argument: name (the exact catalog name, e.g. 'plugin:skill').",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"name": map[string]any{"type": "string", "description": "Exact skill name in the catalog."}},
			"required":   []any{"name"},
		},
		Run: func(args map[string]any) (string, error) {
			name, _ := args["name"].(string)
			if name = strings.TrimSpace(name); name == "" {
				return "", tools.Errorf("argument 'name' manquant (nom du skill à charger)")
			}
			sk := provider()
			s, err := resolve(sk, name, toolNames)
			if err != nil {
				return "", err
			}
			body := s.Body
			if s.BaseDir != "" {
				body = "Base directory for this skill: " + s.BaseDir + "\n\n" + body
			}
			if s.Origin == "plugin" { // EXT-05 : contenu tiers arrivé sous forme d'instructions
				body = tools.Untrusted(body, "skill du plugin tiers '"+s.Name+"'")
			}
			return body, nil
		},
	}
}

func resolve(sk []Skill, name string, toolNames []string) (Skill, error) {
	for _, s := range sk {
		if s.Name == name {
			return s, nil
		}
	}
	low := strings.ToLower(name)
	var exact, suffix []Skill
	for _, s := range sk {
		n := strings.ToLower(s.Name)
		if n == low {
			exact = append(exact, s)
		}
		if n[strings.LastIndex(n, ":")+1:] == low {
			suffix = append(suffix, s)
		}
	}
	match := exact
	if len(match) == 0 {
		match = suffix
	}
	if len(match) == 1 {
		return match[0], nil
	}
	if slices.Contains(toolNames, low) {
		return Skill{}, tools.Errorf("'%s' est un OUTIL, pas un skill : appelle-le directement (comme n'importe quel autre outil).", name)
	}
	var valid []string
	for _, s := range sk {
		valid = append(valid, s.Name)
	}
	list := strings.Join(valid, ", ")
	if list == "" {
		list = "(aucun)"
	}
	hint := ""
	if len(match) > 1 {
		hint = " (plusieurs skills matchent ce nom court, précise le namespace)"
	}
	return Skill{}, tools.Errorf("skill inconnu '%s'%s. Skills valides : %s", name, hint, list)
}
