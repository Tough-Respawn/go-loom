package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func readBytes(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeTools(root string) *Registry {
	return NewRegistry(WriteFile(root, 40000, 8192), AppendFile(root, 40000, 8192), EditFile(root), FormatCode(root))
}

func TestWriteFileAtomicWithCaps(t *testing.T) {
	root := t.TempDir()
	r := writeTools(root)
	if got := r.Run("write_file", map[string]any{"path": "sub/dir/a.txt", "content": "a\r\nb"}); got != "écrit : sub/dir/a.txt (4 caractères)" {
		t.Fatalf("%q", got)
	}
	if got := readBytes(t, filepath.Join(root, "sub", "dir", "a.txt")); got != "a\r\nb" {
		t.Fatalf("contenu : %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "sub", "dir", "a.txt.tmp")); err == nil {
		t.Fatal(".tmp laissé")
	}
	got := r.Run("write_file", map[string]any{"path": "big.txt", "content": strings.Repeat("x", 20000)})
	if !strings.HasPrefix(got, "erreur: fichier trop gros pour un seul write_file (20000 car. > 14336) : l'appel serait probablement tronqué") ||
		!strings.HasSuffix(got, "une fonction / un composant ENTIER par appel, jamais coupé au milieu.") {
		t.Fatalf("plafond tokens : %q", got)
	}
	if got := r.Run("write_file", map[string]any{"path": "big.txt", "content": strings.Repeat("é", 20001)}); got != "erreur: contenu trop volumineux (> 40000 octets)" {
		t.Fatalf("plafond octets : %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "big.txt")); err == nil {
		t.Fatal("big.txt ne doit pas exister")
	}
	got = r.Run("write_file", map[string]any{"path": "a.txt", "contents": "x"})
	if got != "erreur: arguments de 'write_file' invalides : 'content' manquant (tu as envoyé 'contents' ? renomme-le). Réémets l'appel corrigé (ne répète pas l'appel à l'identique)." {
		t.Fatalf("argument mal nommé : %q", got)
	}
}

func TestWritesRefuseProtectedPaths(t *testing.T) {
	root := t.TempDir()
	target := "/etc/loom-test.txt"
	if runtime.GOOS == "windows" {
		target = filepath.VolumeName(root) + `\Windows\loom-test.txt`
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		t.Fatal(err)
	}
	r := writeTools(root)
	want := "erreur: chemin protégé par la politique de sécurité (dossier système ou secrets) — écriture refusée. Vise un autre emplacement."
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"write_file", map[string]any{"path": rel, "content": "x"}},
		{"append_file", map[string]any{"path": rel, "content": "x"}},
		{"edit_file", map[string]any{"path": filepath.Join(root, ".ssh", "k"), "old_string": "a", "new_string": "b"}},
	} {
		if c.tool == "edit_file" {
			write(t, filepath.Join(root, ".ssh", "k"), "a")
		}
		if got := r.Run(c.tool, c.args); got != want {
			t.Errorf("%s : %q", c.tool, got)
		}
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("fichier créé dans un dossier protégé")
	}
	if got := readBytes(t, filepath.Join(root, ".ssh", "k")); got != "a" {
		t.Fatalf("édition .ssh : %q", got)
	}
	write(t, filepath.Join(root, ".gnupg", "f.py"), "x=1\n")
	if got := r.Run("format_code", map[string]any{"path": ".gnupg/f.py"}); got != want {
		t.Errorf("format_code : %q", got)
	}
}

func TestAppendFile(t *testing.T) {
	root := t.TempDir()
	r := writeTools(root)
	r.Run("write_file", map[string]any{"path": "a.py", "content": "import os\n"})
	if got := r.Run("append_file", map[string]any{"path": "a.py", "content": "x = 1\n"}); got != "ajouté : a.py (+6 caractères)" {
		t.Fatalf("%q", got)
	}
	if got := readBytes(t, filepath.Join(root, "a.py")); got != "import os\nx = 1\n" {
		t.Fatalf("contenu : %q", got)
	}
	if got := r.Run("append_file", map[string]any{"path": "new/b.txt", "content": "z"}); got != "ajouté : new/b.txt (+1 caractères)" {
		t.Fatalf("création : %q", got)
	}
	if got := r.Run("append_file", map[string]any{"path": "a.py", "content": strings.Repeat("x", 15000)}); got != "erreur: morceau trop gros (15000 car. > 14336) : append UNE unité logique complète à la fois (une fonction / un composant), pas plus." {
		t.Fatalf("plafond : %q", got)
	}
	if got := r.Run("append_file", map[string]any{"path": "a.py", "content": strings.Repeat("€", 14000)}); got != "erreur: morceau trop volumineux (> 40000 octets) — découpe en plus petit" {
		t.Fatalf("octets : %q", got)
	}
}

func TestEditFileLineEndingsAndAmbiguity(t *testing.T) {
	root := t.TempDir()
	r := writeTools(root)
	f := filepath.Join(root, "f.txt")
	write(t, f, "a\r\nb\r\nc\r\n")
	got := r.Run("edit_file", map[string]any{"path": "f.txt", "old_string": "a\nb", "new_string": "x\ny"})
	if got != "modifié : f.txt — édition multi-ligne : relis la zone modifiée (read_file, start_line 1) pour VÉRIFIER avant d'affirmer que c'est bon." {
		t.Fatalf("%q", got)
	}
	if got := readBytes(t, f); got != "x\r\ny\r\nc\r\n" {
		t.Fatalf("CRLF : %q", got)
	}

	write(t, f, "l1\nfoo\nl3\nfoo\n")
	got = r.Run("edit_file", map[string]any{"path": "f.txt", "old_string": "foo", "new_string": "bar"})
	if got != "erreur: old_string ambigu : 2 occurrences (lignes 2, 4) dans f.txt. Ajoute du contexte pour rendre old_string unique, OU passe replace_all=true." {
		t.Fatalf("ambigu : %q", got)
	}
	if got := readBytes(t, f); got != "l1\nfoo\nl3\nfoo\n" {
		t.Fatal("fichier modifié malgré l'ambiguïté")
	}
	if got := r.Run("edit_file", map[string]any{"path": "f.txt", "old_string": "foo", "new_string": "bar", "replace_all": "true"}); got != "modifié : f.txt (2 occurrence(s))" {
		t.Fatalf("replace_all : %q", got)
	}

	write(t, f, "a\r\nb\nc\r\n") // mixte : seule la zone éditée change
	r.Run("edit_file", map[string]any{"path": "f.txt", "old_string": "b\nc", "new_string": "B\nC"})
	if got := readBytes(t, f); got != "a\r\nB\nC\r\n" {
		t.Fatalf("mixte : %q", got)
	}

	got = r.Run("edit_file", map[string]any{"path": "f.txt", "old_string": " 2→B", "new_string": "x"})
	want := "erreur: old_string introuvable dans f.txt — copie l'extrait EXACT du fichier (indentation et espaces au caractère près). " +
		"Pour AJOUTER du code à la FIN, utilise append_file, pas edit_file. ATTENTION : ton old_string contient le préfixe « N→ » de " +
		"l'affichage read_file — RETIRE-le (numéros de ligne et flèche ne sont PAS dans le fichier)."
	if got != want {
		t.Fatalf("introuvable : %q", got)
	}
	cases := map[string]map[string]any{
		"erreur: old_string vide":          {"path": "f.txt", "old_string": "", "new_string": "x"},
		"erreur: fichier introuvable : no": {"path": "no", "old_string": "a", "new_string": "x"},
	}
	for want, args := range cases {
		if got := r.Run("edit_file", args); got != want {
			t.Errorf("%q", got)
		}
	}
}

func TestEditFileKeepsEncoding(t *testing.T) {
	root := t.TempDir()
	r := writeTools(root)
	cases := []struct{ name, before, after string }{
		{"le.ps1", "\xff\xfec\x00a\x00f\x00\xe9\x00", "\xff\xfec\x00o\x00f\x00\xe9\x00"},
		{"be.txt", "\xfe\xff\x00c\x00a\x00f\x00\xe9", "\xfe\xff\x00c\x00o\x00f\x00\xe9"},
		{"bom.txt", "\xef\xbb\xbfcaf\xc3\xa9", "\xef\xbb\xbfcof\xc3\xa9"},
		{"cp.txt", "caf\xe9 \x80", "cof\xe9 \x80"},
	}
	for _, c := range cases {
		write(t, filepath.Join(root, c.name), c.before)
		if got := r.Run("edit_file", map[string]any{"path": c.name, "old_string": "a", "new_string": "o"}); got != "modifié : "+c.name {
			t.Errorf("%s : %q", c.name, got)
		}
		if got := readBytes(t, filepath.Join(root, c.name)); got != c.after {
			t.Errorf("%s : %q", c.name, got)
		}
	}
	write(t, filepath.Join(root, "bad.txt"), "\xef\xbb\xbfa\xff")
	if got := r.Run("edit_file", map[string]any{"path": "bad.txt", "old_string": "a", "new_string": "o"}); got != "erreur: bad.txt contient des octets invalides pour son encodage (utf-8) : édition refusée pour ne pas les corrompre. Utilise write_file pour réécrire le fichier entier si c'est voulu." {
		t.Errorf("octets invalides : %q", got)
	}
	write(t, filepath.Join(root, "bin.dat"), "\x81\x8d\x8f")
	if got := r.Run("edit_file", map[string]any{"path": "bin.dat", "old_string": "a", "new_string": "o"}); got != "erreur: fichier binaire non éditable : bin.dat (aucun encodage texte détecté)" {
		t.Errorf("binaire : %q", got)
	}
}

func TestLintAfterWriteWithRuff(t *testing.T) {
	if _, err := exec.LookPath("ruff"); err != nil {
		t.Skip("ruff absent")
	}
	root := t.TempDir()
	got := writeTools(root).Run("write_file", map[string]any{"path": "a.py", "content": "print(undefined_name)\n"})
	if !strings.HasPrefix(got, "écrit : a.py (22 caractères)\nruff (auto) — erreurs à corriger :\n") || !strings.Contains(got, "F821") {
		t.Fatalf("%q", got)
	}
	if got := writeTools(root).Run("write_file", map[string]any{"path": "b.py", "content": "import os\n"}); got != "écrit : b.py (10 caractères)" {
		t.Fatalf("fichier sain : %q", got)
	}
}

func TestLintAfterWriteWithOxlint(t *testing.T) {
	if _, err := exec.LookPath("oxlint"); err != nil {
		t.Skip("oxlint absent")
	}
	root := t.TempDir()
	got := writeTools(root).Run("write_file", map[string]any{"path": "a.js", "content": "if (x == NaN) {}\n"})
	if !strings.Contains(got, "\noxlint (auto) — erreurs à corriger :\n") {
		t.Fatalf("%q", got)
	}
}

func TestFormatCode(t *testing.T) {
	root := t.TempDir()
	r := writeTools(root)
	write(t, filepath.Join(root, "a.rb"), "x")
	os.Mkdir(filepath.Join(root, "d.py"), 0o755)
	cases := map[string]string{
		"a.rb":  "erreur: extension '.rb' non gérée par format_code. Python (.py) via ruff ; web (.js/.ts/.jsx/.tsx/.json/.html/.css/.scss/.md/.yaml/.vue) via prettier.",
		"no.py": "erreur: fichier introuvable : no.py",
		"d.py":  "erreur: 'd.py' n'est pas un fichier (format_code vise un fichier)",
	}
	for p, want := range cases {
		if got := r.Run("format_code", map[string]any{"path": p}); got != want {
			t.Errorf("%s : %q", p, got)
		}
	}
	if _, err := exec.LookPath("ruff"); err == nil {
		write(t, filepath.Join(root, "a.py"), "x=1")
		got := r.Run("format_code", map[string]any{"path": "a.py"})
		if !strings.HasPrefix(got, "format_code (ruff) : a.py") || readBytes(t, filepath.Join(root, "a.py")) != "x = 1\n" {
			t.Errorf("ruff : %q / %q", got, readBytes(t, filepath.Join(root, "a.py")))
		}
	}
	if _, err := exec.LookPath("npx"); err == nil {
		write(t, filepath.Join(root, "a.json"), `{"a":1}`)
		got := r.Run("format_code", map[string]any{"path": "a.json"})
		if strings.HasPrefix(got, "erreur: prettier introuvable") {
			t.Skip("prettier absent : " + got)
		}
		if !strings.HasPrefix(got, "format_code (prettier) : a.json") || readBytes(t, filepath.Join(root, "a.json")) != "{ \"a\": 1 }\n" {
			t.Errorf("prettier : %q / %q", got, readBytes(t, filepath.Join(root, "a.json")))
		}
		write(t, filepath.Join(root, "bad.json"), `{"a":`)
		if got := r.Run("format_code", map[string]any{"path": "bad.json"}); !strings.HasPrefix(got, "erreur: prettier a échoué sur bad.json.\n") {
			t.Errorf("syntaxe : %q", got)
		}
	}
}
