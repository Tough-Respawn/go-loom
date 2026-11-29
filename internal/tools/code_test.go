package tools

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const samplePy = `"""Module."""
import os


@decorator
class A(Base, metaclass=M):
    """Doc
    def fake(): pas un symbole
    """

    def f(self, a: int=1, *args, b: "x"=None, **kw) -> int:
        def inner():
            pass
        return [
            1,
        ]

    async def g(self, /, x = {'a':1}, y=-1):  # commentaire
        pass

    # commentaire en fin de classe

if True:
    def hidden(): pass

def top(a,
        b=(1, 2),
        ): return a
class B: pass
`

func TestCodeOutline(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "m.py"), samplePy)
	write(t, filepath.Join(root, "small.py"), "class A:\n    def f(self):\n        return 1\n\n    x = 2\n")
	write(t, filepath.Join(root, "vide.py"), "x = 1\n")
	write(t, filepath.Join(root, "a.js"), "x")
	r := NewRegistry(CodeOutline(root))
	r.Run("tool_search", map[string]any{"names": []any{"code_outline"}})

	if got := r.Run("code_outline", map[string]any{"path": "small.py"}); got != "small.py (5 lignes) \u2014 symboles :\nclass A  [1-5]\n  def f(self)  [2-3]" {
		t.Fatalf("small : %q", got)
	}
	want := "m.py (29 lignes) \u2014 symboles :\n" +
		"class A  [6-19]\n" +
		"  def f(self, a: int=1, *args, b: 'x'=None, **kw)  [11-16]\n" +
		"  async def g(self, /, x={'a': 1}, y=-1)  [18-19]\n" +
		"def top(a, b=(1, 2))  [26-28]\n" +
		"class B  [29-29]"
	if got := r.Run("code_outline", map[string]any{"path": "m.py"}); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	cases := map[string]string{
		"vide.py": "vide.py : aucun symbole de niveau module.",
		"a.js":    "erreur: extension non couverte : .js \u2014 code_outline ne couvre que Python (.py). Pour un autre langage : read_file.",
		"no.py":   "erreur: fichier introuvable : no.py",
	}
	for p, want := range cases {
		if got := r.Run("code_outline", map[string]any{"path": p}); got != want {
			t.Errorf("%s : %q", p, got)
		}
	}
	bad := map[string]string{
		"def f(:\n    pass\n":    "1",
		"x = (1,\ny = 2\n":       "1",
		"s = 'abc\n":             "1",
		"def f()\n    pass\n":    "1",
		"if x:\n  a\n    b\n":    "3",
		"if x:\n    a\n  b\n":    "3",
		"def f():\nreturn 1\n":   "2",
		"x = 1\n)\n":             "2",
		"class A:\n    '''doc\n": "2",
	}
	for src, line := range bad {
		write(t, filepath.Join(root, "bad.py"), src)
		want := "erreur: bad.py : erreur de syntaxe ligne " + line + " \u2014 l'outline exige un fichier parsable ; corrige d'abord (ou lis le fichier directement)."
		if got := r.Run("code_outline", map[string]any{"path": "bad.py"}); got != want {
			t.Errorf("%q : %q", src, got)
		}
	}
}

func TestCodeDiagnostics(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "b.py"), "print(x)\n")
	write(t, filepath.Join(root, "ok.py"), "print(1)\n")
	write(t, filepath.Join(root, "docs", "a.md"), "x")
	write(t, filepath.Join(root, "a.txt"), "x")
	r := NewRegistry(CodeDiagnostics(root))
	r.Run("tool_search", map[string]any{"names": []any{"code_diagnostics"}})
	cases := map[string]string{
		"nope":  "erreur: chemin introuvable : nope",
		"a.txt": "erreur: extension non couverte : .txt \u2014 code_diagnostics ne couvre que Python (.py).",
		"docs":  "erreur: aucun fichier Python sous : docs",
	}
	for p, want := range cases {
		if got := r.Run("code_diagnostics", map[string]any{"path": p}); got != want {
			t.Errorf("%s : %q", p, got)
		}
	}
	if _, err := exec.LookPath("ruff"); err != nil {
		t.Skip("ruff absent")
	}
	got := r.Run("code_diagnostics", map[string]any{"path": "b.py"})
	if !strings.HasPrefix(got, "1 diagnostic(s) sous b.py :\n") || !strings.Contains(got, "b.py:1:7 [error F821] Undefined name `x`") {
		t.Fatalf("%q", got)
	}
	if got := r.Run("code_diagnostics", map[string]any{"path": "ok.py"}); got != "aucun diagnostic sous ok.py : propre." {
		t.Fatalf("propre : %q", got)
	}
	if got := r.Run("code_diagnostics", map[string]any{"path": "", "severity": "warning"}); got != "aucun diagnostic sous . : propre." {
		t.Fatalf("filtre warning sur le dossier : %q", got)
	}
}
