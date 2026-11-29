package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Intelligence de code, Python seulement (périmètre validé par le banc A/B ST-05,
// `loom/tools/code.py:1-3`) ; outils toujours différés.

type pyTok struct {
	s    string
	kind byte // 'n' nom, 'd' nombre, 's' chaîne, 'o' opérateur
}

type pyLine struct {
	start, end, indent int
	toks               []pyTok
}

var pyOps = []string{"**=", "//=", ">>=", "<<=", "...", "->", "**", "//", "==", "!=", "<=", ">=", "<<", ">>", ":=",
	"+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "@="}

// pyLines découpe un source Python en lignes logiques (indentation, jetons, plage de
// lignes physiques) ; errLine > 0 donne la ligne d'une erreur de syntaxe détectée.
// ponytail: tokeniseur et contrôles d'indentation, pas une grammaire Python : seules
// les erreurs de jetons, de parenthèses, d'indentation et l'en-tête def/class sans `:`
// sont vues (ast.parse en voit plus) ; un parseur complet si l'écart gêne en pratique.
func pyLines(src string) (lines []pyLine, errLine int) {
	r := []rune(strings.ReplaceAll(strings.ReplaceAll(src, "\r\n", "\n"), "\r", "\n"))
	type open struct {
		c    rune
		line int
	}
	var stack []open
	var cur *pyLine
	line, i := 1, 0
	add := func(s string, kind byte) {
		cur.toks = append(cur.toks, pyTok{s, kind})
		cur.end = line
	}
	for i < len(r) {
		if cur == nil { // début de ligne logique : indentation, lignes vides et commentaires
			col, j := 0, i
			for ; j < len(r) && (r[j] == ' ' || r[j] == '\t' || r[j] == '\f'); j++ {
				switch r[j] {
				case '\t':
					col = (col/8 + 1) * 8
				case '\f':
					col = 0
				default:
					col++
				}
			}
			if j < len(r) && r[j] == '#' {
				for j < len(r) && r[j] != '\n' {
					j++
				}
			}
			if j >= len(r) {
				break
			}
			if r[j] == '\n' {
				i, line = j+1, line+1
				continue
			}
			cur, i = &pyLine{start: line, end: line, indent: col}, j
		}
		c := r[i]
		switch {
		case c == ' ' || c == '\t' || c == '\f':
			i++
		case c == '#':
			for i < len(r) && r[i] != '\n' {
				i++
			}
		case c == '\\' && i+1 < len(r) && r[i+1] == '\n':
			i, line = i+2, line+1
		case c == '\n':
			i, line = i+1, line+1
			if len(stack) == 0 {
				lines, cur = append(lines, *cur), nil
			}
		case c == '"' || c == '\'':
			startLine := line
			j, ok := pyString(r, i, &line)
			if !ok {
				return nil, startLine
			}
			add(string(r[i:j]), 's')
			i = j
		case unicode.IsLetter(c) || c == '_':
			j := i
			for j < len(r) && (unicode.IsLetter(r[j]) || unicode.IsDigit(r[j]) || r[j] == '_') {
				j++
			}
			word := string(r[i:j])
			if j < len(r) && (r[j] == '"' || r[j] == '\'') && len(word) <= 2 && strings.Trim(strings.ToLower(word), "rubft") == "" {
				startLine := line
				k, ok := pyString(r, j, &line)
				if !ok {
					return nil, startLine
				}
				add(string(r[i:k]), 's')
				i = k
				continue
			}
			add(word, 'n')
			i = j
		case unicode.IsDigit(c) || (c == '.' && i+1 < len(r) && unicode.IsDigit(r[i+1])):
			j := i + 1
			for j < len(r) && (unicode.IsLetter(r[j]) || unicode.IsDigit(r[j]) || r[j] == '_' || r[j] == '.' ||
				((r[j] == '+' || r[j] == '-') && (r[j-1] == 'e' || r[j-1] == 'E'))) {
				j++
			}
			add(string(r[i:j]), 'd')
			i = j
		case strings.ContainsRune("([{", c):
			stack = append(stack, open{c, line})
			add(string(c), 'o')
			i++
		case strings.ContainsRune(")]}", c):
			if len(stack) == 0 || stack[len(stack)-1].c != map[rune]rune{')': '(', ']': '[', '}': '{'}[c] {
				return nil, line
			}
			stack = stack[:len(stack)-1]
			add(string(c), 'o')
			i++
		default:
			op := string(c)
			for _, o := range pyOps {
				if strings.HasPrefix(string(r[i:min(len(r), i+len(o))]), o) {
					op = o
					break
				}
			}
			add(op, 'o')
			i += len([]rune(op))
		}
	}
	if len(stack) > 0 {
		return nil, stack[len(stack)-1].line
	}
	if cur != nil && len(cur.toks) > 0 {
		lines = append(lines, *cur)
	}
	return lines, pyCheck(lines)
}

// pyString consomme une chaîne qui commence en r[i] (guillemet) ; ok=false si elle
// n'est pas terminée.
func pyString(r []rune, i int, line *int) (int, bool) {
	q := r[i]
	triple := i+2 < len(r) && r[i+1] == q && r[i+2] == q
	j := i + 1
	if triple {
		j = i + 3
	}
	for j < len(r) {
		switch {
		case r[j] == '\\':
			if j+1 < len(r) && r[j+1] == '\n' {
				*line++
			}
			j += 2
		case r[j] == '\n':
			if !triple {
				return 0, false
			}
			*line++
			j++
		case r[j] == q && (!triple || (j+2 < len(r) && r[j+1] == q && r[j+2] == q)):
			if triple {
				return j + 3, true
			}
			return j + 1, true
		default:
			j++
		}
	}
	return 0, false
}

func lastTok(l pyLine) string { return l.toks[len(l.toks)-1].s }

// pyCheck contrôle l'indentation et l'en-tête des def/class ; rend la ligne fautive.
func pyCheck(lines []pyLine) int {
	stack := []int{0}
	for i, l := range lines {
		top := stack[len(stack)-1]
		header := i > 0 && lastTok(lines[i-1]) == ":"
		switch {
		case header && l.indent <= top:
			return l.start // bloc indenté attendu
		case l.indent > top && !header:
			return l.start // indentation inattendue
		case l.indent > top:
			stack = append(stack, l.indent)
		case l.indent < top:
			for len(stack) > 1 && stack[len(stack)-1] > l.indent {
				stack = stack[:len(stack)-1]
			}
			if stack[len(stack)-1] != l.indent {
				return l.start
			}
		}
		if _, def, _ := pySymbol(l); def != "" && !pyHasColon(l) {
			return l.start
		}
	}
	return 0
}

// pySymbol reconnaît une ligne `class X`, `def f(` ou `async def f(` : rend le
// mot-clé, le nom et l'indice du jeton qui suit le nom.
func pySymbol(l pyLine) (kw, name string, next int) {
	t := l.toks
	switch {
	case len(t) >= 2 && t[0].s == "class" && t[1].kind == 'n':
		return "class", t[1].s, 2
	case len(t) >= 3 && t[0].s == "def" && t[1].kind == 'n':
		return "def", t[1].s, 2
	case len(t) >= 4 && t[0].s == "async" && t[1].s == "def" && t[2].kind == 'n':
		return "async def", t[2].s, 3
	}
	return "", "", 0
}

// pyHasColon : un `:` hors parenthèses suit le nom (en-tête complet).
func pyHasColon(l pyLine) bool {
	_, _, next := pySymbol(l)
	depth := 0
	for _, t := range l.toks[next:] {
		switch t.s {
		case "(", "[", "{":
			depth++
		case ")", "]", "}":
			depth--
		case ":":
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

// pyParams rend la signature comme ast.unparse(node.args). Outline identique à celui
// d'ast sur les 308 fichiers .py de Loom (loom/, tests/, evals/, scripts/, 2026-11-29).
// ponytail: espacement et guillemets normalisés à l'approximation ; f-strings et
// concaténations implicites gardées telles qu'écrites.
func pyParams(l pyLine, next int) string {
	t := l.toks
	if next >= len(t) || t[next].s != "(" {
		return "…"
	}
	depth, end := 0, next
	for k := next; k < len(t); k++ {
		switch t[k].s {
		case "(", "[", "{":
			depth++
		case ")", "]", "}":
			depth--
		}
		if depth == 0 {
			end = k
			break
		}
	}
	var parts []string
	for _, p := range pySplit(t[next+1 : end]) {
		if len(p) == 0 {
			continue
		}
		ann, def, d := -1, -1, 0
		for k, x := range p {
			switch x.s {
			case "(", "[", "{":
				d++
			case ")", "]", "}":
				d--
			case ":":
				if d == 0 && ann < 0 && def < 0 {
					ann = k
				}
			case "=":
				if d == 0 && def < 0 {
					def = k
				}
			}
		}
		nameEnd, annEnd := len(p), len(p)
		if def >= 0 {
			nameEnd, annEnd = def, def
		}
		if ann >= 0 {
			nameEnd = ann
		}
		s := pyJoin(p[:nameEnd])
		if ann >= 0 {
			s += ": " + pyJoin(p[ann+1:annEnd])
		}
		if def >= 0 {
			s += "=" + pyJoin(p[def+1:])
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

// pySplit coupe aux virgules de premier niveau.
func pySplit(t []pyTok) [][]pyTok {
	var out [][]pyTok
	depth, from := 0, 0
	for k, x := range t {
		switch x.s {
		case "(", "[", "{":
			depth++
		case ")", "]", "}":
			depth--
		case ",":
			if depth == 0 {
				out, from = append(out, t[from:k]), k+1
			}
		}
	}
	return append(out, t[from:])
}

var (
	pyWordOps  = set("and", "or", "not", "in", "is", "if", "else", "lambda", "await", "yield")
	pyUnary    = set("-", "+", "~", "*", "**")
	pyBinaries = set("+", "-", "*", "/", "//", "%", "**", "@", "|", "&", "^", "<<", ">>", "==", "!=", "<", ">", "<=", ">=", "->", ":=")
)

// pyJoin recompose une expression avec l'espacement d'ast.unparse.
func pyJoin(t []pyTok) string {
	var b strings.Builder
	var ctx []string
	unary := false
	for i, x := range t {
		if i > 0 {
			a := t[i-1]
			inner := ""
			if len(ctx) > 0 {
				inner = ctx[len(ctx)-1]
			}
			switch {
			case strings.Contains(")]},", x.s), strings.Contains("([{", a.s) && a.kind == 'o':
			case a.s == ",":
				b.WriteString(" ")
			case x.s == "(" || x.s == "[":
				if pyWordOps[a.s] {
					b.WriteString(" ")
				}
			case a.s == "." || x.s == "." || x.s == ":" || x.s == "=" || a.s == "=" || unary:
			case a.s == ":":
				if inner != "[" {
					b.WriteString(" ")
				}
			case (a.kind == 'o' && pyBinaries[a.s]) || (x.kind == 'o' && pyBinaries[x.s]) || pyWordOps[a.s] || pyWordOps[x.s]:
				b.WriteString(" ")
			case a.kind != 'o' && x.kind != 'o':
				b.WriteString(" ")
			}
		}
		// Un opérateur est unaire en tête, après une ouverture, une virgule, un `:`,
		// un `=` ou un autre opérateur.
		unary = false
		if pyUnary[x.s] {
			if i == 0 {
				unary = true
			} else if p := t[i-1]; (p.kind == 'o' && !strings.Contains(")]}", p.s)) || pyWordOps[p.s] {
				unary = true
			}
		}
		switch x.s {
		case "(", "[", "{":
			ctx = append(ctx, x.s)
		case ")", "]", "}":
			if len(ctx) > 0 {
				ctx = ctx[:len(ctx)-1]
			}
		}
		s := x.s
		if x.kind == 's' && strings.HasPrefix(s, `"`) && !strings.HasPrefix(s, `"""`) && !strings.ContainsAny(s, `'\`) {
			s = "'" + s[1:len(s)-1] + "'"
		}
		if x.kind == 'd' { // repr() : 1_000 -> 1000, 0x10 -> 16, 1e3 -> 1000.0
			if n, err := strconv.ParseInt(s, 0, 64); err == nil {
				s = strconv.FormatInt(n, 10)
			} else if f, err := strconv.ParseFloat(s, 64); err == nil {
				s = pyFloat(f)
			}
		}
		b.WriteString(s)
	}
	return b.String()
}

func pyOutline(lines []pyLine, from, to int, indent string, out *[]string) {
	if from >= to {
		return
	}
	body := lines[from].indent
	for i := from; i < to; i++ {
		if lines[i].indent != body {
			continue
		}
		j := i + 1
		for j < to && lines[j].indent > body {
			j++
		}
		span := fmt.Sprintf("  [%d-%d]", lines[i].start, lines[j-1].end)
		switch kw, name, next := pySymbol(lines[i]); kw {
		case "class":
			*out = append(*out, indent+"class "+name+span)
			pyOutline(lines, i+1, j, indent+"  ", out)
		case "def", "async def":
			*out = append(*out, fmt.Sprintf("%s%s %s(%s)%s", indent, kw, name, pyParams(lines[i], next), span))
		}
		i = j - 1
	}
}

// CodeOutline rend code_outline (OUT-46).
func CodeOutline(workspace string) Spec {
	return Spec{
		Name: "code_outline",
		Description: "Structural view of a PYTHON file: classes, functions and methods " +
			"with their exact line ranges, WITHOUT the bodies. Much cheaper than " +
			"read_file on a large file — locate the symbol here, then read only " +
			"the range you need. Read-only. Python (.py) only.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Python file (relative to workspace, or absolute)."},
			},
			"required": []any{"path"},
		},
		Deferred: true,
		Run: func(args map[string]any) (string, error) {
			rel := strArg(args, "path")
			if rel == "" {
				return "", Errorf("argument 'path' manquant")
			}
			p, err := resolvePath(workspace, rel)
			if err != nil {
				return "", err
			}
			if info, err := os.Stat(p); err != nil || !info.Mode().IsRegular() {
				return "", Errorf("fichier introuvable : %s", rel)
			}
			if ext := filepath.Ext(p); ext != ".py" {
				if ext == "" {
					ext = "(aucune)"
				}
				return "", Errorf("extension non couverte : %s — code_outline ne couvre que Python (.py). Pour un autre langage : read_file.", ext)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			text := string([]rune(string(data)))
			lines, bad := pyLines(text)
			if bad > 0 {
				return "", Errorf("%s : erreur de syntaxe ligne %d — l'outline exige un fichier parsable ; corrige d'abord (ou lis le fichier directement).", rel, bad)
			}
			var out []string
			pyOutline(lines, 0, len(lines), "", &out)
			if len(out) == 0 {
				return rel + " : aucun symbole de niveau module.", nil
			}
			note := ""
			if len(out) > 200 {
				note = fmt.Sprintf("\n… (+%d symboles)", len(out)-200)
				out = out[:200]
			}
			return fmt.Sprintf("%s (%d lignes) — symboles :\n%s%s", rel, len(splitLines(text)), strings.Join(out, "\n"), note), nil
		},
	}
}

// CodeDiagnostics rend code_diagnostics (OUT-47) : ruff déjà installé, jamais téléchargé.
func CodeDiagnostics(workspace string) Spec {
	return Spec{
		Name: "code_diagnostics",
		Description: "Structured PYTHON diagnostics (file, line, column, severity, code, " +
			"message) for a file or directory, from the locally installed ruff " +
			"(syntax errors, undefined names, import problems). Sorted, bounded, " +
			"optional severity filter. Read-only. Use it to FIND errors and to " +
			"PROVE they are gone after a fix. Python (.py) only.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":     map[string]any{"type": "string", "description": "Python file or directory (default: workspace)."},
				"severity": map[string]any{"type": "string", "enum": []any{"error", "warning"}, "description": "Optional filter."},
			},
			"required": []any{"path"},
		},
		Deferred: true,
		Run: func(args map[string]any) (string, error) {
			rel := strArg(args, "path")
			if rel == "" {
				rel = "."
			}
			severity := strings.ToLower(strArg(args, "severity"))
			p, err := resolvePath(workspace, rel)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(p)
			if err != nil {
				return "", Errorf("chemin introuvable : %s", rel)
			}
			if ext := filepath.Ext(p); !info.IsDir() && ext != ".py" {
				if ext == "" {
					ext = "(aucune)"
				}
				return "", Errorf("extension non couverte : %s — code_diagnostics ne couvre que Python (.py).", ext)
			}
			if info.IsDir() && !hasPython(p) {
				return "", Errorf("aucun fichier Python sous : %s", rel)
			}
			ruff, err := exec.LookPath("ruff")
			if err != nil {
				return "", Errorf("aucun serveur de diagnostics Python disponible (ruff introuvable) " +
					"— installe ruff, ou vérifie autrement (run_shell python -m " +
					"py_compile, exécution réelle).")
			}
			stdout, stderr, code, err := capture("", 20*time.Second, ruff, "check", "--no-fix", "--isolated", "--select", "E9,F", "--output-format", "json", p)
			if err != nil {
				return "", Errorf("le serveur de diagnostics Python n'a pas répondu : %v", err)
			}
			if code != 0 && code != 1 {
				head := strings.TrimSpace(stderr)
				if head == "" {
					head = strings.TrimSpace(stdout)
				}
				return "", Errorf("le serveur de diagnostics Python a échoué : %s", trunc(strings.SplitN(head, "\n", 2)[0], 160))
			}
			var raw []struct {
				Filename string `json:"filename"`
				Code     string `json:"code"`
				Message  string `json:"message"`
				Location struct {
					Row    int `json:"row"`
					Column int `json:"column"`
				} `json:"location"`
			}
			if strings.TrimSpace(stdout) == "" {
				stdout = "[]"
			}
			if json.Unmarshal([]byte(stdout), &raw) != nil {
				return "", Errorf("sortie du serveur de diagnostics Python illisible (JSON attendu).")
			}
			type diag struct {
				file, sev, code, msg string
				line, col            int
			}
			var diags []diag
			for _, d := range raw {
				sev := "warning"
				if strings.HasPrefix(d.Code, "E9") || d.Code == "F821" || d.Code == "F822" || d.Code == "F823" {
					sev = "error"
				}
				if severity == "error" || severity == "warning" {
					if sev != severity {
						continue
					}
				}
				diags = append(diags, diag{d.Filename, sev, d.Code, d.Message, d.Location.Row, d.Location.Column})
			}
			sort.SliceStable(diags, func(i, j int) bool {
				a, b := diags[i], diags[j]
				if a.file != b.file {
					return a.file < b.file
				}
				if a.line != b.line {
					return a.line < b.line
				}
				return a.col < b.col
			})
			if len(diags) == 0 {
				return fmt.Sprintf("aucun diagnostic sous %s : propre.", rel), nil
			}
			var lines []string
			for i, d := range diags {
				if i == 50 {
					break
				}
				code := ""
				if d.code != "" {
					code = " " + d.code
				}
				lines = append(lines, fmt.Sprintf("%s:%d:%d [%s%s] %s", d.file, d.line, d.col, d.sev, code, d.msg))
			}
			note := ""
			if len(diags) > 50 {
				note = fmt.Sprintf("\n… (+%d diagnostics)", len(diags)-50)
			}
			return fmt.Sprintf("%d diagnostic(s) sous %s :\n%s%s", len(diags), rel, strings.Join(lines, "\n"), note), nil
		},
	}
}

var errFound = errors.New("trouvé")

func hasPython(dir string) bool {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".py") {
			return errFound
		}
		return nil
	}) == errFound
}
