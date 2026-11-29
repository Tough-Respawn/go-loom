package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func lines(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "ligne %d\n", i)
	}
	return b.String()
}

func TestListDirDirsFirstWithReadyPaths(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "src", "a.py"), "")
	write(t, filepath.Join(root, "src", "B.py"), "")
	write(t, filepath.Join(root, "src", "lib", "x.go"), "")
	write(t, filepath.Join(root, "src", "node_modules", "m.js"), "")
	r := NewRegistry(ListDir(root))
	if got := r.Run("list_dir", map[string]any{"path": "src"}); got != "src/lib/\nsrc/a.py\nsrc/B.py" {
		t.Fatalf("got %q", got)
	}
	if got := r.Run("list_dir", map[string]any{}); got != "src/" {
		t.Fatalf("default '.': got %q", got)
	}
}

func TestListDirErrors(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "f.txt"), "x")
	os.Mkdir(filepath.Join(root, "vide"), 0o755)
	r := NewRegistry(ListDir(root))
	cases := map[string]string{
		"nope":  "erreur: introuvable : nope",
		"f.txt": "erreur: 'f.txt' n'est pas un dossier (utilise read_file)",
		"vide":  "(dossier vide : vide)",
	}
	for path, want := range cases {
		if got := r.Run("list_dir", map[string]any{"path": path}); got != want {
			t.Errorf("%s: got %q want %q", path, got, want)
		}
	}
}

func TestReadFileWindowWithAliases(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "f.txt"), lines(100))
	got := NewRegistry(ReadFile(root, 40000)).Run("read_file", map[string]any{"path": "f.txt", "offset": 10, "limit": 5})
	want := "10→ligne 10\n11→ligne 11\n12→ligne 12\n13→ligne 13\n14→ligne 14\n" +
		"[affiché lignes 10\u201314 sur 100 \u2014 le FICHIER est plus long. Lis la suite avec read_file(path, start_line=15), " +
		"ou cible une zone précise avec search_text puis read_file(start_line=\u2026).]"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestReadFileCoercedArgsAndEndFooter(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "f.txt"), lines(10))
	r := NewRegistry(ReadFile(root, 40000))
	got := r.Run("read_file", map[string]any{"path": "f.txt", "start_line": "3", "line_count": 2.0})
	if !strings.HasPrefix(got, " 3→ligne 3\n 4→ligne 4\n[affiché lignes 3\u20134 sur 10") {
		t.Fatalf("got %q", got)
	}
	got = r.Run("read_file", map[string]any{"path": "f.txt", "start_line": 9})
	want := " 9→ligne 9\n10→ligne 10\n[FIN DU FICHIER \u2014 lignes 9\u201310 sur 10. Pour éditer : edit_file (copie l'extrait exact à changer). " +
		"Si le code s'arrête net, c'est LE FICHIER qui est incomplet (pas ta lecture) : complète-le (append_file pour la fin) \u2014 ne relis pas en boucle.]"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestReadFileBudgetCutsBeforeOverflow(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "f.txt"), "aaaa\nbbbb\ncccc\n")
	got := NewRegistry(ReadFile(root, 10)).Run("read_file", map[string]any{"path": "f.txt"})
	if !strings.HasPrefix(got, " 1→aaaa\n 2→bbbb\n[affiché lignes 1\u20132 sur 3") {
		t.Fatalf("got %q", got)
	}
}

func TestReadFileFallsBackToCharactersOnLongLine(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "min.js"), strings.Repeat("x", 25))
	got := NewRegistry(ReadFile(root, 10)).Run("read_file", map[string]any{"path": "min.js"})
	want := "[LECTURE PAR CARACTÈRES \u2014 min.js est peu/pas découpé en lignes (ex. minifié) : je le lis par tranches de caractères, pas par lignes.]\n" +
		"xxxxxxxxxx\n[affiché caractères 1\u201310 sur 25 \u2014 le FICHIER continue. Lis la SUITE avec read_file(path, start_char=11).]"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestReadFileErrorsAndSpecialFiles(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "vide.txt"), "")
	write(t, filepath.Join(root, "img.PNG"), "x")
	write(t, filepath.Join(root, "bin.dat"), "\x81\x8d\x8f\x90\x9d")
	os.Mkdir(filepath.Join(root, "dir"), 0o755)
	r := NewRegistry(ReadFile(root, 40000))
	cases := map[string]string{
		"nope.txt": "erreur: fichier introuvable : nope.txt",
		"dir":      "erreur: 'dir' est un répertoire, pas un fichier",
		"img.PNG":  "erreur: 'img.PNG' est une image : utilise read_image",
		"bin.dat":  "erreur: fichier binaire non lisible : bin.dat",
		"vide.txt": "[fichier vide : vide.txt]",
	}
	for path, want := range cases {
		if got := r.Run("read_file", map[string]any{"path": path}); got != want {
			t.Errorf("%s: got %q want %q", path, got, want)
		}
	}
	write(t, filepath.Join(root, "f.txt"), "a\n")
	if got := r.Run("read_file", map[string]any{"path": "f.txt", "start_line": 5}); got != "erreur: start_line=5 hors fichier : f.txt a 1 lignes" {
		t.Errorf("hors fichier: %q", got)
	}
}

func TestReadFileDecodesWindowsEncodings(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "u16.txt"), "\xff\xfe\xe9\x00\n\x00") // UTF-16 LE BOM, « é »
	write(t, filepath.Join(root, "cp.txt"), "caf\xe9 \x80")            // cp1252 : « café € »
	write(t, filepath.Join(root, "crlf.txt"), "a\r\nb\r\n")
	r := NewRegistry(ReadFile(root, 40000))
	for path, wantPrefix := range map[string]string{"u16.txt": " 1→é\n", "cp.txt": " 1→café €\n", "crlf.txt": " 1→a\n 2→b\n[FIN"} {
		if got := r.Run("read_file", map[string]any{"path": path}); !strings.HasPrefix(got, wantPrefix) {
			t.Errorf("%s: got %q", path, got)
		}
	}
}

func TestPathResolutionStripsQuotesAndRefusesUnixAbsOnWindows(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "notes.md"), "n\n")
	r := NewRegistry(ReadFile(root, 40000))
	if got := r.Run("read_file", map[string]any{"path": `"notes.md"`}); !strings.HasPrefix(got, " 1→n") {
		t.Fatalf("quotes: %q", got)
	}
	if runtime.GOOS != "windows" {
		t.Skip("refus des chemins unix absolus : Windows seulement")
	}
	got := r.Run("read_file", map[string]any{"path": "/tmp/x.txt"})
	want := "erreur: chemin unix absolu refusé (/tmp/x.txt) : sur Windows il tomberait à la racine du lecteur. Donne le chemin complet (C:/...) tel qu'il t'a été fourni, ou un chemin relatif au dossier de travail."
	if got != want {
		t.Fatalf("got %q", got)
	}
}

func TestToolDescriptionsArePortedVerbatim(t *testing.T) {
	ld, rf := ListDir("."), ReadFile(".", 40000)
	if ld.Description != "Lists a directory (sub-directories suffixed with '/'). Returns READY-TO-USE paths: copy them as-is into read_file/edit_file. For a broad pattern search, find_files." {
		t.Errorf("list_dir: %q", ld.Description)
	}
	if rf.Description != "Reads any file: text/code (line-numbered) and documents \u2014 PDF, Excel, Word \u2014 text auto-extracted. Images -> read_image. LARGE file: read in chunks with start_line/line_count; the response footer says where to continue (minified single-line files switch to start_char automatically). To target a precise area, run search_text first." {
		t.Errorf("read_file: %q", rf.Description)
	}
}

func TestReadFileZeroStartMeansFirstLine(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "f.txt"), lines(3))
	r := NewRegistry(ReadFile(root, 40000))
	for _, args := range []map[string]any{{"path": "f.txt", "offset": 0}, {"path": "f.txt", "start_line": "0"}} {
		if got := r.Run("read_file", args); !strings.HasPrefix(got, " 1→ligne 1") {
			t.Errorf("%v : %q", args, got)
		}
	}
	if got := r.Run("read_file", map[string]any{"path": "f.txt", "offset": "0"}); got != "erreur: start_line doit être >= 1 (1-based)" {
		t.Errorf("offset texte \"0\" : %q", got)
	}
}
