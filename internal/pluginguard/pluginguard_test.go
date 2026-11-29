package pluginguard

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveWithin(t *testing.T) {
	base := t.TempDir()
	os.MkdirAll(filepath.Join(base, "plugins", "p"), 0o755)
	if p, err := ResolveWithin(base, "plugins/p", "source"); err != nil || p != filepath.Join(base, "plugins", "p") {
		t.Fatalf("dedans : %q %v", p, err)
	}
	for _, rel := range []string{"../../windows", "plugins/../../x", `..\x`} {
		if _, err := ResolveWithin(base, rel, "source"); err == nil || err.Error() != "source sort du dossier autorisé : '"+rel+"'" {
			t.Errorf("%s : %v", rel, err)
		}
	}
	if _, err := ResolveWithin(base, filepath.Join(filepath.Dir(base), "voisin"), "path"); err == nil || !strings.HasPrefix(err.Error(), "path sort du dossier autorisé : ") {
		t.Errorf("absolu hors base : %v", err)
	}
}

func TestGitCloneRefusesOptionInjection(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "d")
	if _, err := GitClone("-uhack.git", dest, ""); err == nil || err.Error() != "url invalide (commence par '-') : -uhack.git" {
		t.Fatalf("url : %v", err)
	}
	if _, err := os.Stat(dest); err == nil {
		t.Fatal("git lancé malgré le refus")
	}
	long := "--upload-pack=" + strings.Repeat("x", 100)
	if _, err := GitClone("https://example.invalid/r.git", dest, long); err == nil || err.Error() != "ref invalide (commence par '-') : "+long[:60] {
		t.Fatalf("ref : %v", err)
	}
}

func TestGitCloneLocalRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git absent")
	}
	src := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "x"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v : %s", err, out)
		}
	}
	dest := filepath.Join(t.TempDir(), "clone")
	sha, err := GitClone("file://"+filepath.ToSlash(src), dest, "")
	if err != nil || len(sha) != 40 {
		t.Fatalf("clone : %q %v", sha, err)
	}
	if _, err := os.Stat(filepath.Join(dest, ".git")); err != nil {
		t.Fatal("dépôt non cloné")
	}
}
