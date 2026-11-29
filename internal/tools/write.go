package tools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/permissions"
)

// Trois outils d'écriture distincts : chacun retire un mode d'échec (ADR 0005,
// `loom/tools/fs.py:1-11`).

var pathParam = map[string]any{"type": "string", "description": "Relative to the working directory, or absolute."}

// guardWrite refuse l'écriture vers un dossier système ou de secrets, dans tous les
// modes (SEC-08), sur le chemin résolu.
func guardWrite(p string) error {
	if permissions.ProtectedPath(p, nil) {
		return Errorf("chemin protégé par la politique de sécurité (dossier système ou secrets) " +
			"— écriture refusée. Vise un autre emplacement.")
	}
	return nil
}

// atomicWrite écrit dans <fichier>.tmp puis le renomme ; dossiers parents créés.
func atomicWrite(p string, data []byte) error {
	if err := guardWrite(p); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// contentArgs lit path et content communs à write_file et append_file.
func contentArgs(args map[string]any) (rel, content string, err error) {
	if rel = strArg(args, "path"); rel == "" {
		return "", "", Errorf("argument 'path' manquant")
	}
	content, ok := args["content"].(string)
	if !ok {
		return "", "", Errorf("argument 'content' manquant")
	}
	return rel, content, nil
}

// WriteFile rend write_file (OUT-21) ; le plafond d'un appel dérive de max_tokens.
func WriteFile(workspace string, maxBytes, maxTokens int) Spec {
	oneShot := int(float64(maxTokens) * 1.75)
	return Spec{
		Name: "write_file",
		Description: "Creates or overwrites a file with the provided content (new file, or " +
			"complete rewrite of a SMALL one). LARGE file (>~150 lines — the output " +
			"would truncate): write the skeleton here, then append_file one COMPLETE " +
			"logical unit per call (whole function/component), never cut mid-unit.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    pathParam,
				"content": map[string]any{"type": "string", "description": "Full content to write."},
			},
			"required": []any{"path", "content"},
		},
		Run: func(args map[string]any) (string, error) {
			rel, content, err := contentArgs(args)
			if err != nil {
				return "", err
			}
			if len(content) > maxBytes {
				return "", Errorf("contenu trop volumineux (> %d octets)", maxBytes)
			}
			if n := utf8.RuneCountInString(content); n > oneShot {
				return "", Errorf("fichier trop gros pour un seul write_file (%d car. > %d) : l'appel serait probablement tronqué par la limite de "+
					"tokens. Écris le SQUELETTE ici (imports + la 1re fonction/composant COMPLET), "+
					"puis ajoute chaque unité suivante via append_file — une fonction / un composant "+
					"ENTIER par appel, jamais coupé au milieu.", n, oneShot)
			}
			path, err := resolvePath(workspace, rel)
			if err != nil {
				return "", err
			}
			if err := atomicWrite(path, []byte(content)); err != nil {
				return "", err
			}
			return fmt.Sprintf("écrit : %s (%d caractères)", rel, utf8.RuneCountInString(content)) + lintHint(path), nil
		},
	}
}

// AppendFile rend append_file (OUT-22) : ajout non atomique en fin de fichier.
func AppendFile(workspace string, maxBytes, maxTokens int) Spec {
	oneShot := int(float64(maxTokens) * 1.75)
	return Spec{
		Name: "append_file",
		Description: "Appends content to the END of a file (creates it if missing). The way to " +
			"build a LARGE file without hitting the output limit: write_file the " +
			"start, then append in small chunks.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    pathParam,
				"content": map[string]any{"type": "string", "description": "Chunk to append."},
			},
			"required": []any{"path", "content"},
		},
		Run: func(args map[string]any) (string, error) {
			rel, content, err := contentArgs(args)
			if err != nil {
				return "", err
			}
			if len(content) > maxBytes {
				return "", Errorf("morceau trop volumineux (> %d octets) — découpe en plus petit", maxBytes)
			}
			if n := utf8.RuneCountInString(content); n > oneShot {
				return "", Errorf("morceau trop gros (%d car. > %d) : append UNE unité "+
					"logique complète à la fois (une fonction / un composant), pas plus.", n, oneShot)
			}
			path, err := resolvePath(workspace, rel)
			if err != nil {
				return "", err
			}
			if err := guardWrite(path); err != nil {
				return "", err
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return "", err
			}
			f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return "", err
			}
			_, err = f.WriteString(content)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("ajouté : %s (+%d caractères)", rel, utf8.RuneCountInString(content)) + lintHint(path), nil
		},
	}
}

func occurrenceLines(text, sub string) []int {
	var out []int
	for i := 0; ; {
		j := strings.Index(text[i:], sub)
		if j < 0 {
			return out
		}
		out = append(out, strings.Count(text[:i+j], "\n")+1)
		i += j + len(sub)
	}
}

var lineNumberPrefix = regexp.MustCompile(`(?m)^\s*\d+→`)

// EditFile rend edit_file (OUT-23) : remplacement exact, encodage et fins de ligne
// du fichier conservés.
func EditFile(workspace string) Spec {
	return Spec{
		Name: "edit_file",
		Description: "Edits an existing file by replacing old_string with new_string. Read the " +
			"file first and copy the EXACT snippet (whitespace character-for-character) " +
			"into old_string; it must be UNIQUE (on ambiguity the error lists the " +
			"lines — add context, or replace_all=true). Large rewrite -> write_file.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":        pathParam,
				"old_string":  map[string]any{"type": "string", "description": "Exact text to replace (unique, unless replace_all)."},
				"new_string":  map[string]any{"type": "string", "description": "Replacement text."},
				"replace_all": map[string]any{"type": "boolean", "description": "Replace ALL identical occurrences (default: false)."},
			},
			"required": []any{"path", "old_string", "new_string"},
		},
		Run: func(args map[string]any) (string, error) { return editFile(workspace, args) },
	}
}

func editFile(workspace string, args map[string]any) (string, error) {
	rel := strArg(args, "path")
	if rel == "" {
		return "", Errorf("argument 'path' manquant")
	}
	oldS, ok1 := args["old_string"].(string)
	newS, ok2 := args["new_string"].(string)
	if !ok1 || !ok2 {
		return "", Errorf("arguments 'old_string' et 'new_string' requis")
	}
	if oldS == "" {
		return "", Errorf("old_string vide")
	}
	replaceAll, _ := args["replace_all"].(bool)
	path, err := resolvePath(workspace, rel)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", Errorf("fichier introuvable : %s", rel)
	}
	if info.IsDir() {
		return "", Errorf("'%s' est un répertoire, pas un fichier", rel)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	raw, enc, err := decodeTextEnc(data, true)
	var bad invalidBytes
	if errors.As(err, &bad) {
		return "", Errorf("%s contient des octets invalides pour son encodage (%s) : édition refusée pour ne pas les corrompre. "+
			"Utilise write_file pour réécrire le fichier entier si c'est voulu.", rel, bad.enc)
	}
	if err != nil {
		return "", Errorf("fichier binaire non éditable : %s (aucun encodage texte détecté)", rel)
	}
	oldS = strings.ReplaceAll(oldS, "\r\n", "\n")
	newS = strings.ReplaceAll(newS, "\r\n", "\n")
	// Fins de ligne mixtes : texte brut, dans le style de la zone trouvée.
	mixed := strings.Contains(raw, "\r\n") && strings.Contains(strings.ReplaceAll(raw, "\r\n", ""), "\n")
	text := raw
	if mixed {
		for _, style := range []string{"\n", "\r\n"} {
			if cand := strings.ReplaceAll(oldS, "\n", style); strings.Contains(raw, cand) {
				oldS, newS = cand, strings.ReplaceAll(newS, "\n", style)
				break
			}
		}
	} else {
		text = strings.ReplaceAll(raw, "\r\n", "\n")
	}
	crlf := strings.Contains(raw, "\r\n") && !mixed
	count := strings.Count(text, oldS)
	if count == 0 {
		hint := ""
		if lineNumberPrefix.MatchString(oldS) {
			hint = " ATTENTION : ton old_string contient le préfixe « N→ » de " +
				"l'affichage read_file — RETIRE-le (numéros de ligne et flèche ne " +
				"sont PAS dans le fichier)."
		}
		return "", Errorf("old_string introuvable dans %s — copie l'extrait EXACT du fichier "+
			"(indentation et espaces au caractère près). Pour AJOUTER du code à la FIN, "+
			"utilise append_file, pas edit_file.%s", rel, hint)
	}
	lines := occurrenceLines(text, oldS)
	if count > 1 && !replaceAll {
		locs := make([]string, 0, 12)
		for i, n := range lines {
			if i == 12 {
				break
			}
			locs = append(locs, fmt.Sprint(n))
		}
		return "", Errorf("old_string ambigu : %d occurrences (lignes %s) dans %s. "+
			"Ajoute du contexte pour rendre old_string unique, OU passe replace_all=true.", count, strings.Join(locs, ", "), rel)
	}
	n := 1
	if replaceAll {
		n = -1
	}
	result := strings.Replace(text, oldS, newS, n)
	if crlf {
		result = strings.ReplaceAll(result, "\n", "\r\n")
	}
	out, err := encodeText(result, enc)
	if err != nil {
		return "", err
	}
	if err := atomicWrite(path, out); err != nil {
		return "", err
	}
	msg := "modifié : " + rel
	if replaceAll {
		msg = fmt.Sprintf("modifié : %s (%d occurrence(s))", rel, count)
	}
	if strings.Contains(oldS, "\n") || strings.Contains(newS, "\n") || utf8.RuneCountInString(newS) > 200 {
		msg += fmt.Sprintf(" — édition multi-ligne : relis la zone modifiée (read_file, "+
			"start_line %d) pour VÉRIFIER avant d'affirmer que c'est bon.", lines[0])
	}
	return msg + lintHint(path), nil
}

var (
	lintJSExt = map[string]bool{".js": true, ".mjs": true, ".cjs": true, ".jsx": true, ".ts": true, ".tsx": true}
	lintNoise = regexp.MustCompile(`^(Found \d+|\[\*\]|\d+ problems?\b)`)
)

// lintHint : erreurs certaines d'un linter non mutant après une écriture réussie
// (OUT-24) ; vide si l'extension n'est pas couverte, le fichier sain ou le linter absent.
func lintHint(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	var label string
	var argv []string
	if ext == ".py" || ext == ".pyi" {
		label, argv = "ruff", []string{"check", "--no-fix", "--isolated", "--select", "E9,F63,F7,F82", "--output-format", "concise", path}
	} else if lintJSExt[ext] {
		label, argv = "oxlint", []string{"-f", "unix", "-D", "correctness", "-A", "no-unused-vars", path}
	} else {
		return ""
	}
	bin, err := exec.LookPath(label)
	if err != nil {
		return ""
	}
	stdout, _, code, err := capture("", 10*time.Second, append([]string{bin}, argv...)...)
	if err != nil || code != 1 {
		return ""
	}
	var lines []string
	for _, l := range splitLines(stdout) {
		if strings.TrimSpace(l) != "" && !lintNoise.MatchString(l) {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	more := ""
	if len(lines) > 8 {
		more = fmt.Sprintf("\n… (+%d autres)", len(lines)-8)
		lines = lines[:8]
	}
	return fmt.Sprintf("\n%s (auto) — erreurs à corriger :\n%s%s", label, strings.Join(lines, "\n"), more)
}

var prettierExt = map[string]bool{}

func init() {
	for _, e := range strings.Fields(".js .jsx .ts .tsx .mjs .cjs .json .html .htm .css .scss .less .md .markdown .yaml .yml .vue") {
		prettierExt[e] = true
	}
}

// joinClean joint les morceaux non vides, espaces de bord retirés.
func joinClean(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}

// FormatCode rend format_code (OUT-25) : ruff ou prettier déjà installés, jamais
// téléchargés ; le chemin protégé est refusé comme pour les écritures.
func FormatCode(workspace string) Spec {
	const ruffHint = "ruff introuvable. Il est normalement livré avec Loom (`uv sync`) ; sinon " +
		"`uv tool install ruff` (ou assure-toi que `ruff`/`uvx` est sur le PATH)."
	const prettierHint = "prettier introuvable (hors-ligne). Installe-le une fois : `npm install -g prettier` " +
		"(node requis), puis relance format_code."
	return Spec{
		Name: "format_code",
		Description: "Reformats a code file IN PLACE (Python via ruff, web/JS/CSS/MD/YAML via " +
			"prettier). Call it AFTER writing or editing code instead of fixing " +
			"alignment by hand. Returns what changed and remaining issues.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Path of the file to reformat (relative to the working directory " +
					"or absolute)."},
			},
			"required": []any{"path"},
		},
		Run: func(args map[string]any) (string, error) {
			rel := strArg(args, "path")
			if rel == "" {
				return "", Errorf("argument 'path' manquant (chemin du fichier à formater)")
			}
			path, err := resolvePath(workspace, rel)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(path)
			if err != nil {
				return "", Errorf("fichier introuvable : %s", rel)
			}
			if !info.Mode().IsRegular() {
				return "", Errorf("'%s' n'est pas un fichier (format_code vise un fichier)", rel)
			}
			ext := strings.ToLower(filepath.Ext(path))
			name := filepath.Base(path)
			if ext == ".py" || ext == ".pyi" || prettierExt[ext] {
				if err := guardWrite(path); err != nil {
					return "", err
				}
			}
			switch {
			case ext == ".py" || ext == ".pyi":
				// ponytail: ruff du PATH seulement (pas de repli `uvx ruff`, qui peut
				// télécharger, même en session privée) ; message d'installation de Loom.
				ruff, err := exec.LookPath("ruff")
				if err != nil {
					return "", Errorf(ruffHint)
				}
				fixOut, fixErr, fixCode, err := capture(workspace, 60*time.Second, ruff, "check", "--fix", path)
				if err == nil {
					var fmtOut, fmtErr string
					fmtOut, fmtErr, _, err = capture(workspace, 60*time.Second, ruff, "format", path)
					fixLog, fmtLog := joinClean(fixOut, fixErr), joinClean(fmtOut, fmtErr)
					lines := []string{"format_code (ruff) : " + name}
					if fmtLog != "" {
						lines = append(lines, fmtLog)
					}
					if fixCode != 0 && fixLog != "" {
						lines = append(lines, "lint restant (à corriger) :", fixLog)
					} else if fixLog != "" {
						lines = append(lines, fixLog)
					}
					if err == nil {
						return strings.Join(lines, "\n"), nil
					}
				}
				if errors.Is(err, errTimeout) {
					return "", Errorf("ruff : délai dépassé (>60s)")
				}
				return "", err
			case prettierExt[ext]:
				npx, err := exec.LookPath("npx")
				if err != nil {
					return "", Errorf(prettierHint)
				}
				stdout, stderr, code, err := capture(workspace, 90*time.Second, npx, "--no-install", "prettier", "--write", path)
				if errors.Is(err, errTimeout) {
					return "", Errorf("prettier : délai dépassé (>90s)")
				}
				if err != nil {
					return "", err
				}
				out := joinClean(stdout, stderr)
				if code != 0 {
					low := strings.ToLower(out)
					for _, m := range []string{"could not determine executable", "missing packages", "not found", "npx canceled"} {
						if strings.Contains(low, m) {
							return "", Errorf(prettierHint)
						}
					}
					return fmt.Sprintf("erreur: prettier a échoué sur %s.\n%s", name, out), nil
				}
				return joinClean("format_code (prettier) : "+name, out), nil
			}
			if ext == "" {
				ext = "(aucune)"
			}
			return "", Errorf("extension '%s' non gérée par format_code. "+
				"Python (.py) via ruff ; web (.js/.ts/.jsx/.tsx/.json/.html/.css/.scss/"+
				".md/.yaml/.vue) via prettier.", ext)
		},
	}
}
