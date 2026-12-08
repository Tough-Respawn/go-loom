package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// globRegexp traduit un motif glob en expression régulière, comme
// glob.translate(recursive=True, include_hidden=True, seps="/") de Python : `*` et `?`
// ne franchissent pas `/`, `**` couvre zéro ou plusieurs dossiers.
func globRegexp(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	parts := strings.Split(pattern, "/")
	last := len(parts) - 1
	for i, part := range parts {
		switch {
		case part == "*" && i < last:
			b.WriteString(`[^/]+/`)
		case part == "*":
			b.WriteString(`[^/]+`)
		case part == "**" && i < last:
			if parts[i+1] != "**" {
				b.WriteString(`(?:.+/)?`)
			}
		case part == "**":
			b.WriteString(`.*`)
		default:
			translatePart(&b, part)
			if i < last {
				b.WriteString("/")
			}
		}
	}
	flags := "(?s)"
	if runtime.GOOS == "windows" {
		flags = "(?si)"
	}
	return regexp.Compile(flags + `^(?:` + b.String() + `)\z`)
}

// translatePart : fnmatch d'un segment (`*`, `?`, classes `[...]` et `[!...]`).
func translatePart(b *strings.Builder, part string) {
	r := []rune(part)
	for i := 0; i < len(r); i++ {
		switch c := r[i]; c {
		case '*':
			b.WriteString(`[^/]*`)
			for i+1 < len(r) && r[i+1] == '*' {
				i++
			}
		case '?':
			b.WriteString(`[^/]`)
		case '[':
			j := i + 1
			if j < len(r) && r[j] == '!' {
				j++
			}
			if j < len(r) && r[j] == ']' {
				j++
			}
			for j < len(r) && r[j] != ']' {
				j++
			}
			if j >= len(r) {
				b.WriteString(`\[`)
				continue
			}
			stuff := strings.ReplaceAll(string(r[i+1:j]), `\`, `\\`)
			switch {
			case stuff == "!":
				b.WriteString(".")
			case strings.HasPrefix(stuff, "!"):
				b.WriteString("[^" + stuff[1:] + "]")
			case strings.HasPrefix(stuff, "^") || strings.HasPrefix(stuff, "["):
				b.WriteString(`[\` + stuff + "]")
			default:
				b.WriteString("[" + stuff + "]")
			}
			i = j
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
}

// globBase sépare un motif en dossier de départ et motif relatif (`loom/tools/search.py:106`).
// Relatif sans dossier : récursif. Absolu : plus long préfixe sans joker.
func globBase(root, pattern string) (string, string) {
	if runtime.GOOS == "windows" {
		pattern = strings.ReplaceAll(pattern, `\`, "/")
	}
	if !filepath.IsAbs(pattern) {
		if !strings.Contains(pattern, "/") && !strings.Contains(pattern, "**") {
			pattern = "**/" + pattern
		}
		return root, pattern
	}
	parts := strings.Split(pattern, "/")
	cut := len(parts)
	for i, p := range parts {
		if strings.ContainsAny(p, "*?[") {
			cut = i
			break
		}
	}
	base := strings.Join(parts[:cut], "/")
	if cut == len(parts) {
		return filepath.Dir(base), filepath.Base(base)
	}
	if !strings.Contains(base, "/") {
		base += "/" // `C:` seul désignerait le dossier courant du lecteur
	}
	return filepath.Clean(base), strings.Join(parts[cut:], "/")
}

// skipped dit si un chemin affiché traverse un dossier ignoré.
func skipped(shown string) bool {
	for _, part := range strings.Split(shown, "/") {
		if skipDirs[part] {
			return true
		}
	}
	return false
}

// display rend un chemin relatif au dossier de travail s'il y est, sinon absolu, en `/`.
func display(p, root string) string {
	if rel, err := filepath.Rel(root, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(p)
}

var errBudget = errors.New("budget dépassé")

// walkGlob émet les fichiers sous base dont le chemin relatif correspond, sans jamais
// entrer dans un dossier ignoré ; errBudget au-delà de deadline.
func walkGlob(base, pattern string, deadline time.Time, emit func(string) bool) error {
	rx, err := globRegexp(pattern)
	if err != nil {
		return err
	}
	maxDepth := -1
	if !strings.Contains(pattern, "**") {
		maxDepth = strings.Count(pattern, "/")
	}
	stop := errors.New("stop")
	err = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == base {
				return fs.SkipAll
			}
			return nil
		}
		rel, _ := filepath.Rel(base, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if p == base {
				return nil
			}
			if skipDirs[d.Name()] || (maxDepth >= 0 && strings.Count(rel, "/")+1 > maxDepth) {
				return fs.SkipDir
			}
			if time.Now().After(deadline) {
				return errBudget
			}
			return nil
		}
		if rx.MatchString(rel) && !emit(p) {
			return stop
		}
		return nil
	})
	if err == stop {
		return nil
	}
	return err
}

func resolvedRoot(workspace string) string {
	root, err := filepath.Abs(workspace)
	if err != nil {
		root = workspace
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	return root
}

// FindFiles rend l'outil find_files (OUT-13).
func FindFiles(workspace string) Spec {
	const maxResults, budget = 200, 20 * time.Second
	return Spec{
		Name: "find_files",
		Description: "Finds files by glob pattern \u2014 to LOCATE a file or see the structure. " +
			"Returns paths ready for read_file.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{
					"type": "string",
					"description": "Glob pattern relative to the working directory (e.g. '**/*.md') " +
						"or ABSOLUTE to search elsewhere (e.g. 'C:/Users/moi/docs/**/*.pdf').",
				},
			},
			"required": []any{"pattern"},
		},
		Run: func(args map[string]any) (string, error) {
			pattern := strArg(args, "pattern")
			if pattern == "" {
				return "", Errorf("argument 'pattern' manquant (ex: '**/*.py', 'src/*.js')")
			}
			root := resolvedRoot(workspace)
			base, pat := globBase(root, pattern)
			var hits []string
			err := walkGlob(base, pat, time.Now().Add(budget), func(p string) bool {
				hits = append(hits, display(p, root))
				return len(hits) < maxResults
			})
			note := ""
			if errors.Is(err, errBudget) {
				note = "\n[recherche arrêtée après 20 s : résultats PARTIELS \u2014 pars d'un dossier plus précis que la racine]"
			} else if err != nil {
				return "", Errorf("motif invalide : %s (%v)", pattern, err)
			}
			if len(hits) == 0 {
				return fmt.Sprintf("aucun fichier ne correspond à : %s%s", pattern, note), nil
			}
			sort.Strings(hits)
			return strings.Join(hits, "\n") + note, nil
		},
	}
}

// textExt : extensions lues par le scanner interne sans glob (OUT-14).
var textExt = map[string]bool{}

func init() {
	for _, e := range strings.Fields(".py .md .txt .toml .json .html .htm .css .js .mjs .ts .tsx .jsx .yaml .yml " +
		".sh .cfg .ini .xml .csv .rs .go .java .c .cpp .h .rb .php") {
		textExt[e] = true
	}
}

var (
	rgOnce sync.Once
	rgPath string
)

// findRg cherche ripgrep : PATH, puis dossier d'installation winget (OUT-14).
func findRg() string {
	rgOnce.Do(func() {
		if p, err := exec.LookPath("rg"); err == nil {
			rgPath = p
			return
		}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			pkgs := filepath.Join(local, "Microsoft", "WinGet", "Packages")
			var found []string
			dirs, _ := filepath.Glob(filepath.Join(pkgs, "*ripgrep*"))
			for _, d := range dirs {
				filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
					if err == nil && !e.IsDir() && strings.EqualFold(e.Name(), "rg.exe") {
						found = append(found, p)
					}
					return nil
				})
			}
			if len(found) > 0 {
				sort.Sort(sort.Reverse(sort.StringSlice(found)))
				rgPath = found[0]
			}
		}
	})
	return rgPath
}

// SearchText rend l'outil search_text (OUT-14) ; rg : [tools] rg, vide = détection.
func SearchText(workspace, rg string) Spec {
	return searchText(workspace, func() string { return rgBin(rg) })
}

// rgBin : le ripgrep configuré s'il existe (chemin, ou nom sur le PATH), sinon findRg.
func rgBin(configured string) string {
	if configured != "" {
		if p, err := exec.LookPath(filepath.FromSlash(configured)); err == nil {
			return p
		}
	}
	return findRg()
}

func searchText(workspace string, rg func() string) Spec {
	return Spec{
		Name: "search_text",
		Description: "Searches for a REGULAR EXPRESSION in file contents and returns the " +
			"matches (file:line: text). Use it to find WHERE a symbol, a string, or a " +
			"function is defined/used. Optional 'glob' filter relative to the working " +
			"directory (e.g. '**/*.py') or absolute to search elsewhere. To read an " +
			"entire file, use read_file instead.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				// ponytail: description de Loom (« Python re syntax ») alors que la regex est
				// RE2 (ni lookaround ni références arrière) ; voir À trancher de 02-outils.md.
				"pattern": map[string]any{"type": "string", "description": "Regular expression to search for (Python re syntax)."},
				"glob":    map[string]any{"type": "string", "description": "Optional glob filter on files (e.g. '**/*.js')."},
			},
			"required": []any{"pattern"},
		},
		Run: func(args map[string]any) (string, error) {
			pattern, _ := args["pattern"].(string)
			if pattern == "" {
				return "", Errorf("argument 'pattern' manquant")
			}
			rx, err := regexp.Compile(pattern)
			if err != nil {
				return "", Errorf("expression régulière invalide : %v", err)
			}
			globf := strArg(args, "glob")
			root := resolvedRoot(workspace)
			dir, gpat := root, ""
			if globf != "" {
				dir, gpat = globBase(root, globf)
			}
			if bin := rg(); bin != "" {
				if out, ok := rgSearch(bin, root, dir, pattern, gpat); ok {
					return out, nil
				}
			}
			return scanSearch(root, rx, pattern, globf), nil
		},
	}
}

const (
	maxMatches   = 80
	maxFileBytes = 1_000_000
	maxScanned   = 3000
)

func matchLine(shown string, n int, line string) string {
	return fmt.Sprintf("%s:%d: %s", shown, n, trunc(strings.TrimSpace(line), 200))
}

var rgLine = regexp.MustCompile(`^(.*?):(\d+):(.*)$`)

// rgSearch lance ripgrep ; ok=false (repli sur le scanner) si rg sort avec un code
// autre que 0 ou 1, échoue ou dépasse 30 s.
func rgSearch(bin, root, dir, pattern, gpat string) (string, bool) {
	argv := []string{"--line-number", "--no-heading", "--color", "never", "--max-filesize", fmt.Sprint(maxFileBytes), "-e", pattern}
	if gpat != "" {
		argv = append(argv, "-g", gpat)
	} else {
		for d := range skipDirs {
			argv = append(argv, "-g", "!"+d)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append(argv, ".")...)
	cmd.Dir = dir
	raw, err := cmd.Output()
	if ctx.Err() != nil {
		return "", false
	}
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
		return "", false
	}
	var out []string
	for _, l := range strings.Split(textOut(raw), "\n") {
		m := rgLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		shown := display(filepath.Join(dir, m[1]), root)
		if skipped(shown) {
			continue
		}
		var n int
		fmt.Sscan(m[2], &n)
		if out = append(out, matchLine(shown, n, m[3])); len(out) >= maxMatches {
			break
		}
	}
	if len(out) == 0 {
		return "aucune correspondance pour : " + pattern, true
	}
	return strings.Join(out, "\n"), true
}

// scanSearch : scanner interne, quand ripgrep manque ou échoue.
func scanSearch(root string, rx *regexp.Regexp, pattern, globf string) string {
	var files []string
	collect := func(p string) bool { files = append(files, p); return true }
	if globf != "" {
		base, gpat := globBase(root, globf)
		walkGlob(base, gpat, time.Now().Add(time.Hour), collect)
	} else {
		walkGlob(root, "**", time.Now().Add(time.Hour), func(p string) bool {
			if textExt[strings.ToLower(filepath.Ext(p))] {
				files = append(files, p)
			}
			return len(files) < maxScanned
		})
	}
	var out []string
	scanned := 0
	for _, p := range files {
		if len(out) >= maxMatches || scanned >= maxScanned {
			break
		}
		shown := display(p, root)
		info, err := os.Stat(p)
		if skipped(shown) || err != nil || info.Size() > maxFileBytes {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		scanned++
		for i, line := range splitLines(strings.ToValidUTF8(string(data), "")) {
			if rx.MatchString(line) {
				if out = append(out, matchLine(shown, i+1, line)); len(out) >= maxMatches {
					break
				}
			}
		}
	}
	if len(out) == 0 {
		return "aucune correspondance pour : " + pattern
	}
	return strings.Join(out, "\n")
}
