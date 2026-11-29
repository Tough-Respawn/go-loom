package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// skipDirs : dossiers jamais listés ni parcourus (OUT-13, `loom/tools/search.py:46`).
var skipDirs = map[string]bool{
	".claude": true, "node_modules": true, ".venv": true, "venv": true, ".git": true,
	"__pycache__": true, ".pytest_cache": true, ".ruff_cache": true, ".mypy_cache": true,
	"dist": true, "build": true, ".next": true, ".cache": true, ".idea": true,
	".vscode": true, ".tox": true, "site-packages": true,
}

var imageExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".bmp": true}

var docExt = map[string]bool{".pdf": true, ".xlsx": true, ".xlsm": true, ".docx": true}

// resolvePath applique OUT-07 : absolu tel quel, relatif sous le dossier de travail,
// sans confinement. La protection prévue est la deny-list (SEC-07, SEC-08), pas un
// périmètre ; elle arrive avec les outils d'écriture et le shell.
func resolvePath(root, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if len(rel) >= 2 && rel[0] == rel[len(rel)-1] && (rel[0] == '\'' || rel[0] == '"') {
		rel = strings.TrimSpace(rel[1 : len(rel)-1])
	}
	if rel == "~" || strings.HasPrefix(rel, "~/") || strings.HasPrefix(rel, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			rel = home + rel[1:]
		}
	}
	if runtime.GOOS == "windows" && rel != "" && (rel[0] == '/' || rel[0] == '\\') &&
		!strings.HasPrefix(rel, "//") && !strings.HasPrefix(rel, `\\`) {
		return "", Errorf("chemin unix absolu refusé (%s) : sur Windows il tomberait à la racine du lecteur. "+
			"Donne le chemin complet (C:/...) tel qu'il t'a été fourni, ou un chemin relatif au dossier de travail.", rel)
	}
	p := rel
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return p, nil
}

func strArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return strings.TrimSpace(s)
}

// ListDir rend l'outil list_dir (OUT-15).
func ListDir(workspace string) Spec {
	const maxEntries = 300
	return Spec{
		Name: "list_dir",
		Description: "Lists a directory (sub-directories suffixed with '/'). Returns " +
			"READY-TO-USE paths: copy them as-is into read_file/edit_file. For a " +
			"broad pattern search, find_files.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Directory: relative to the working directory (default '.') or absolute.",
				},
			},
			"required": []any{},
		},
		Run: func(args map[string]any) (string, error) {
			rel := strArg(args, "path")
			if rel == "" {
				rel = "."
			}
			target, err := resolvePath(workspace, rel)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(target)
			if err != nil {
				return "", Errorf("introuvable : %s", rel)
			}
			if !info.IsDir() {
				return "", Errorf("'%s' n'est pas un dossier (utilise read_file)", rel)
			}
			prefix := ""
			if rel != "." && rel != "./" {
				prefix = strings.TrimRight(strings.ReplaceAll(rel, `\`, "/"), "/") + "/"
			}
			items, err := os.ReadDir(target)
			if err != nil {
				return "", err
			}
			sort.SliceStable(items, func(i, j int) bool {
				if items[i].IsDir() != items[j].IsDir() {
					return items[i].IsDir()
				}
				return strings.ToLower(items[i].Name()) < strings.ToLower(items[j].Name())
			})
			var entries []string
			for _, it := range items {
				if skipDirs[it.Name()] {
					continue
				}
				e := prefix + it.Name()
				if it.IsDir() {
					e += "/"
				}
				if entries = append(entries, e); len(entries) >= maxEntries {
					break
				}
			}
			if len(entries) == 0 {
				return fmt.Sprintf("(dossier vide : %s)", rel), nil
			}
			return strings.Join(entries, "\n"), nil
		},
	}
}

// firstArg rend le premier alias non vide (OUT-16).
func firstArg(args map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := args[k]; ok && v != nil && v != "" {
			return v
		}
	}
	return nil
}

// numericZero : un 0 numérique vaut « absent », comme `int(sl or 1)` dans Loom ; la
// chaîne "0" reste une valeur.
func numericZero(v any) bool {
	f, _, ok := number(v)
	return ok && f == 0
}

func intArg(v any) (int, bool) {
	switch t := coerceScalar(v, "integer").(type) {
	case int64:
		return int(t), true
	case int:
		return t, true
	}
	return 0, false
}

// ReadFile rend l'outil read_file (OUT-16, OUT-17, OUT-19).
func ReadFile(workspace string, maxChars int) Spec {
	return Spec{
		Name: "read_file",
		Description: "Reads any file: text/code (line-numbered) and documents \u2014 PDF, Excel, " +
			"Word \u2014 text auto-extracted. Images -> read_image. LARGE file: read in " +
			"chunks with start_line/line_count; the response footer says where to " +
			"continue (minified single-line files switch to start_char automatically). " +
			"To target a precise area, run search_text first.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":       map[string]any{"type": "string", "description": "Relative to the working directory, or absolute."},
				"start_line": map[string]any{"type": "integer", "description": "First line to read (1-based, default 1)."},
				"line_count": map[string]any{"type": "integer", "description": "Lines to read from start_line (default: to end/limit)."},
				"start_char": map[string]any{
					"type":        "integer",
					"description": "Character start (1-based) for minified/single-line files \u2014 reuse the value given in the footer.",
				},
			},
			"required": []any{"path"},
		},
		Run: func(args map[string]any) (string, error) { return readFile(workspace, maxChars, args) },
	}
}

func readFile(workspace string, maxChars int, args map[string]any) (string, error) {
	rel := strArg(args, "path")
	if rel == "" {
		return "", Errorf("argument 'path' manquant")
	}
	path, err := resolvePath(workspace, rel)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", Errorf("fichier introuvable : %s", rel)
	}
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", Errorf("'%s' est un répertoire, pas un fichier", rel)
	}
	ext := strings.ToLower(filepath.Ext(path))
	if docExt[ext] {
		// ponytail: extraction PDF/Excel/Word pas encore portée (OUT-18, tranche suivante).
		return "", Errorf("lecture des documents PDF, Excel et Word pas encore disponible dans go-loom : %s", rel)
	}
	if imageExt[ext] {
		return "", Errorf("'%s' est une image : utilise read_image", rel)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text, ok := decodeText(data)
	if !ok {
		return "", Errorf("fichier binaire non lisible : %s", rel)
	}
	totalChars := utf8.RuneCountInString(text)
	if totalChars == 0 {
		return fmt.Sprintf("[fichier vide : %s]", rel), nil
	}

	start := 1
	if v := firstArg(args, "start_line", "offset", "start", "from_line", "line"); v != nil && !numericZero(v) {
		n, ok := intArg(v)
		if !ok {
			return "", Errorf("start_line doit être un entier (1-based)")
		}
		start = n
	}
	if start < 1 {
		return "", Errorf("start_line doit être >= 1 (1-based)")
	}
	count := -1
	if v := firstArg(args, "line_count", "limit", "n", "count", "num_lines"); v != nil {
		n, ok := intArg(v)
		if !ok {
			return "", Errorf("line_count/end_line doit être un entier")
		}
		count = n
	} else if v := firstArg(args, "end_line", "to_line"); v != nil {
		n, ok := intArg(v)
		if !ok {
			return "", Errorf("line_count/end_line doit être un entier")
		}
		count = max(0, n-start+1)
	}
	if count != -1 && count < 1 {
		return "", Errorf("line_count doit être >= 1 (ou omis pour lire jusqu'au bout)")
	}
	startChar := 0
	if v, ok := args["start_char"]; ok && v != nil && v != "" {
		n, ok := intArg(v)
		if !ok {
			return "", Errorf("start_char doit être un entier (1-based)")
		}
		startChar = n
		if startChar == 0 {
			startChar = -1 // 0 explicite : refusé plus bas comme < 1
		}
	}

	lines := splitLines(text)
	total := len(lines)
	if total == 0 {
		return fmt.Sprintf("[fichier vide : %s]", rel), nil
	}
	if start > total && startChar == 0 {
		return "", Errorf("start_line=%d hors fichier : %s a %d lignes", start, rel, total)
	}
	endLimit := total
	if count != -1 {
		endLimit = min(total, start-1+count)
	}
	longest := 0
	for i := start - 1; i < endLimit; i++ {
		longest = max(longest, utf8.RuneCountInString(lines[i]))
	}

	if startChar != 0 || longest > maxChars {
		return readByChars(text, rel, startChar, totalChars, maxChars)
	}

	var b strings.Builder
	chars, i := 0, start-1
	var selected []string
	for i < endLimit {
		n := utf8.RuneCountInString(lines[i])
		if len(selected) > 0 && chars+n+1 > maxChars {
			break
		}
		selected = append(selected, lines[i])
		chars += n + 1
		i++
	}
	last := i
	width := max(2, len(fmt.Sprint(last)))
	for k, line := range selected {
		if k > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%*d\u2192%s", width, start+k, line)
	}
	if last >= total {
		fmt.Fprintf(&b, "\n[FIN DU FICHIER \u2014 lignes %d\u2013%d sur %d. Pour éditer : edit_file (copie l'extrait exact à changer). "+
			"Si le code s'arrête net, c'est LE FICHIER qui est incomplet (pas ta lecture) : complète-le "+
			"(append_file pour la fin) \u2014 ne relis pas en boucle.]", start, total, total)
	} else {
		fmt.Fprintf(&b, "\n[affiché lignes %d\u2013%d sur %d \u2014 le FICHIER est plus long. "+
			"Lis la suite avec read_file(path, start_line=%d), ou cible une zone précise avec search_text "+
			"puis read_file(start_line=\u2026).]", start, last, total, last+1)
	}
	return b.String(), nil
}

// readByChars : repli par tranches de caractères pour les fichiers peu découpés (OUT-17).
func readByChars(text, rel string, startChar, totalChars, maxChars int) (string, error) {
	if startChar == 0 {
		startChar = 1
	}
	if startChar < 1 {
		return "", Errorf("start_char doit être >= 1 (1-based)")
	}
	if startChar > totalChars {
		return "", Errorf("start_char=%d hors fichier : %s a %d caractères", startChar, rel, totalChars)
	}
	runes := []rune(text)
	chunk := runes[startChar-1 : min(len(runes), startChar-1+maxChars)]
	endChar := startChar - 1 + len(chunk)
	head := fmt.Sprintf("[LECTURE PAR CARACTÈRES \u2014 %s est peu/pas découpé en lignes (ex. minifié) : "+
		"je le lis par tranches de caractères, pas par lignes.]\n", rel)
	var footer string
	if endChar >= totalChars {
		footer = fmt.Sprintf("\n[FIN DU FICHIER \u2014 caractères %d\u2013%d sur %d.]", startChar, totalChars, totalChars)
	} else {
		footer = fmt.Sprintf("\n[affiché caractères %d\u2013%d sur %d \u2014 le FICHIER continue. "+
			"Lis la SUITE avec read_file(path, start_char=%d).]", startChar, endChar, totalChars, endChar+1)
	}
	return head + string(chunk) + footer, nil
}

// splitLines reproduit str.splitlines() de Python (mêmes séparateurs, pas de ligne
// vide finale).
func splitLines(s string) []string {
	var out []string
	start := 0
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '\r':
			out = append(out, string(runes[start:i]))
			if i+1 < len(runes) && runes[i+1] == '\n' {
				i++
			}
			start = i + 1
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
			out = append(out, string(runes[start:i]))
			start = i + 1
		}
	}
	if start < len(runes) {
		out = append(out, string(runes[start:]))
	}
	return out
}

// decodeText applique OUT-19 ; ok=false pour un fichier binaire.
func decodeText(data []byte) (string, bool) {
	s, _, err := decodeTextEnc(data, false)
	return s, err == nil
}

var errBinary = errors.New("binaire")

// invalidBytes : octets invalides après un BOM, en mode strict (édition).
type invalidBytes struct{ enc string }

func (e invalidBytes) Error() string { return "octets invalides (" + e.enc + ")" }

// decodeTextEnc décode et rend l'encodage pour réécrire à l'identique (OUT-19,
// OUT-23) ; strict refuse les octets invalides après un BOM au lieu de les remplacer.
func decodeTextEnc(data []byte, strict bool) (string, string, error) {
	switch {
	case len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF:
		if strict && !utf8.Valid(data[3:]) {
			return "", "", invalidBytes{"utf-8"}
		}
		return string([]rune(string(data[3:]))), "utf-8-sig", nil
	case len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE:
		s, ok := decodeUTF16(data[2:], false, strict)
		if !ok {
			return "", "", invalidBytes{"utf-16-le"}
		}
		return s, "utf-16-le-bom", nil
	case len(data) >= 2 && data[0] == 0xFE && data[1] == 0xFF:
		s, ok := decodeUTF16(data[2:], true, strict)
		if !ok {
			return "", "", invalidBytes{"utf-16-be"}
		}
		return s, "utf-16-be-bom", nil
	}
	if utf8.Valid(data) {
		return string(data), "utf-8", nil
	}
	if len(data) > 0 && strings.Count(string(data), "\x00") > len(data)/4 {
		for _, enc := range []string{"utf-16-le", "utf-16-be"} {
			if s, ok := decodeUTF16(data, enc == "utf-16-be", true); ok {
				return s, enc, nil
			}
		}
	}
	if s, ok := decodeCP1252(data); ok {
		return s, "cp1252", nil
	}
	return "", "", errBinary
}

// encodeText encode pour réécrire un fichier dans son encodage d'origine.
func encodeText(s, enc string) ([]byte, error) {
	switch enc {
	case "utf-8-sig":
		return append([]byte{0xEF, 0xBB, 0xBF}, s...), nil
	case "utf-16-le-bom", "utf-16-be-bom", "utf-16-le", "utf-16-be":
		be := strings.HasPrefix(enc, "utf-16-be")
		units := utf16.Encode([]rune(s))
		var out []byte
		if strings.HasSuffix(enc, "-bom") {
			units = append([]uint16{0xFEFF}, units...)
		}
		for _, u := range units {
			if be {
				out = append(out, byte(u>>8), byte(u))
			} else {
				out = append(out, byte(u), byte(u>>8))
			}
		}
		return out, nil
	case "cp1252":
		out := make([]byte, 0, len(s))
		for _, r := range s {
			b, ok := cp1252Byte(r)
			if !ok {
				return nil, fmt.Errorf("'charmap' codec can't encode character %q", r)
			}
			out = append(out, b)
		}
		return out, nil
	}
	return []byte(s), nil
}

func cp1252Byte(r rune) (byte, bool) {
	if r < 0x80 || (r >= 0xA0 && r <= 0xFF) {
		return byte(r), true
	}
	for i, c := range cp1252High {
		if c == r && c != 0 {
			return byte(0x80 + i), true
		}
	}
	return 0, false
}

// decodeUTF16 décode de l'UTF-16 ; strict=true échoue sur une donnée invalide, sinon
// remplace par U+FFFD.
func decodeUTF16(data []byte, bigEndian, strict bool) (string, bool) {
	odd := len(data)%2 != 0
	if odd {
		if strict {
			return "", false
		}
		data = data[:len(data)-1]
	}
	units := make([]uint16, len(data)/2)
	for i := range units {
		if bigEndian {
			units[i] = uint16(data[2*i])<<8 | uint16(data[2*i+1])
		} else {
			units[i] = uint16(data[2*i+1])<<8 | uint16(data[2*i])
		}
	}
	if strict {
		for i := 0; i < len(units); i++ {
			switch u := units[i]; {
			case u >= 0xD800 && u < 0xDC00:
				if i+1 >= len(units) || units[i+1] < 0xDC00 || units[i+1] >= 0xE000 {
					return "", false
				}
				i++
			case u >= 0xDC00 && u < 0xE000:
				return "", false
			}
		}
	}
	s := string(utf16.Decode(units))
	if odd {
		s += "�"
	}
	return s, true
}

// cp1252High : code points de 0x80 à 0x9F en Windows-1252 ; 0 = octet non défini.
var cp1252High = [32]rune{
	0x20AC, 0, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021, 0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0, 0x017D, 0,
	0, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014, 0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0, 0x017E, 0x0178,
}

// decodeCP1252 décode en Windows-1252 strict, comme le codec `cp1252` de Python.
func decodeCP1252(data []byte) (string, bool) {
	var b strings.Builder
	for _, c := range data {
		switch {
		case c < 0x80 || c >= 0xA0:
			b.WriteRune(rune(c))
		case cp1252High[c-0x80] != 0:
			b.WriteRune(cp1252High[c-0x80])
		default:
			return "", false
		}
	}
	return b.String(), true
}
