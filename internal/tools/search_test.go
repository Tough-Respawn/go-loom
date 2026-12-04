package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFindFilesRecursiveSkipsHeavyDirs(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"src/a.py", "node_modules/b.py", "src/.hidden.py", "src/deep/c.py", "src/d.txt", ".venv/e.py", "top.py"} {
		write(t, filepath.Join(root, p), "")
	}
	r := NewRegistry(FindFiles(root))
	cases := map[string]string{
		"*.py":        "src/.hidden.py\nsrc/a.py\nsrc/deep/c.py\ntop.py",
		"src/*.py":    "src/.hidden.py\nsrc/a.py",
		"src/**/*.py": "src/.hidden.py\nsrc/a.py\nsrc/deep/c.py",
		"**/c.py":     "src/deep/c.py",
		"src/[ab].py": "src/a.py",
		"src/?.txt":   "src/d.txt",
		"*.rs":        "aucun fichier ne correspond à : *.rs",
	}
	for pat, want := range cases {
		if got := r.Run("find_files", map[string]any{"pattern": pat}); got != want {
			t.Errorf("%s : got %q want %q", pat, got, want)
		}
	}
	if got := r.Run("find_files", map[string]any{"pattern": " "}); got != "erreur: argument 'pattern' manquant (ex: '**/*.py', 'src/*.js')" {
		t.Errorf("vide : %q", got)
	}
	if got := r.Run("find_files", map[string]any{"pattern": "[z-a].py"}); !strings.HasPrefix(got, "erreur: motif invalide : [z-a].py (") {
		t.Errorf("motif invalide : %q", got)
	}
}

func TestFindFilesAbsolutePatternOutsideWorkspace(t *testing.T) {
	ws, other := t.TempDir(), t.TempDir()
	write(t, filepath.Join(other, "docs", "x.pdf"), "")
	write(t, filepath.Join(other, "docs", "sub", "y.pdf"), "")
	r := NewRegistry(FindFiles(ws))
	base := filepath.ToSlash(other)
	got := r.Run("find_files", map[string]any{"pattern": base + "/docs/**/*.pdf"})
	if got != base+"/docs/sub/y.pdf\n"+base+"/docs/x.pdf" {
		t.Fatalf("absolu : %q", got)
	}
	if got := r.Run("find_files", map[string]any{"pattern": filepath.Join(other, "docs", "x.pdf")}); got != base+"/docs/x.pdf" {
		t.Fatalf("sans joker : %q", got)
	}
	if runtime.GOOS == "windows" {
		if got := r.Run("find_files", map[string]any{"pattern": strings.ToUpper(filepath.ToSlash(other)) + "/DOCS/*.PDF"}); !strings.HasSuffix(strings.ToLower(got), "/docs/x.pdf") {
			t.Fatalf("casse ignorée sous Windows : %q", got)
		}
	}
}

func TestFindFilesCapsAt200(t *testing.T) {
	root := t.TempDir()
	for i := range 210 {
		write(t, filepath.Join(root, fmt.Sprintf("f%03d.txt", i)), "")
	}
	got := NewRegistry(FindFiles(root)).Run("find_files", map[string]any{"pattern": "*.txt"})
	if n := strings.Count(got, "\n") + 1; n != 200 {
		t.Fatalf("%d résultats", n)
	}
}

func searchFixture(t *testing.T) string {
	root := t.TempDir()
	app := lines(11) + "def main():\n    pass\n"
	write(t, filepath.Join(root, "app.py"), app)
	write(t, filepath.Join(root, "node_modules", "x.py"), "def main():\n")
	write(t, filepath.Join(root, "notes.bin"), "def main():\n")
	write(t, filepath.Join(root, "src", "b.js"), "  function main() {}   \n")
	return root
}

func TestSearchTextBothEngines(t *testing.T) {
	root := searchFixture(t)
	for _, engine := range []string{"scanner", "rg"} {
		t.Run(engine, func(t *testing.T) {
			rg := ""
			if engine == "rg" {
				if rg = findRg(); rg == "" {
					t.Skip("ripgrep absent")
				}
			}
			r := NewRegistry(searchText(root, func() string { return rg }))
			if got := r.Run("search_text", map[string]any{"pattern": "def main", "glob": "**/*.py"}); got != "app.py:12: def main():" {
				t.Errorf("glob : %q", got)
			}
			if got := r.Run("search_text", map[string]any{"pattern": "function main"}); got != "src/b.js:1: function main() {}" {
				t.Errorf("sans glob : %q", got)
			}
			if got := r.Run("search_text", map[string]any{"pattern": "introuvable"}); got != "aucune correspondance pour : introuvable" {
				t.Errorf("rien : %q", got)
			}
		})
	}
	r := NewRegistry(SearchText(root, ""))
	if got := r.Run("search_text", map[string]any{"pattern": "a("}); !strings.HasPrefix(got, "erreur: expression régulière invalide : ") {
		t.Errorf("regex invalide : %q", got)
	}
}

// OUT-14 : [tools] rg (posé par go-loom setup) passe avant la détection ; absent, la
// détection habituelle (PATH, dossier winget) reprend.
func TestRgBinPrefersConfigured(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if got := rgBin(filepath.ToSlash(self)); got != self {
		t.Fatalf("configuré : %q, attendu %q", got, self)
	}
	if got := rgBin(filepath.Join(t.TempDir(), "absent", "rg.exe")); got != findRg() {
		t.Fatalf("configuré absent : %q, détection %q attendue", got, findRg())
	}
	if got := rgBin(""); got != findRg() {
		t.Fatalf("vide : %q", got)
	}
}

func TestSearchTextScannerLimits(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "long.txt"), strings.Repeat("x", 300)+"\n")
	var many strings.Builder
	for range 100 {
		many.WriteString("hit\n")
	}
	write(t, filepath.Join(root, "many.md"), many.String())
	r := NewRegistry(searchText(root, func() string { return "" }))
	if got := r.Run("search_text", map[string]any{"pattern": "x+", "glob": "long.txt"}); got != "long.txt:1: "+strings.Repeat("x", 200) {
		t.Errorf("coupe à 200 : %q", got)
	}
	if got := r.Run("search_text", map[string]any{"pattern": "hit"}); strings.Count(got, "\n")+1 != 80 {
		t.Errorf("80 correspondances max : %d", strings.Count(got, "\n")+1)
	}
}

func TestRgFallbackWhenBinaryFails(t *testing.T) {
	root := searchFixture(t)
	bogus, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go absent du PATH")
	}
	r := NewRegistry(searchText(root, func() string { return bogus }))
	if got := r.Run("search_text", map[string]any{"pattern": "def main", "glob": "*.py"}); got != "app.py:12: def main():" {
		t.Fatalf("repli scanner : %q", got)
	}
}
