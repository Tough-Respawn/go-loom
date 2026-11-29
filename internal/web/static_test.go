package web

import (
	"io/fs"
	"path"
	"regexp"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// WEB-59 : /favicon.ico sert l'icône SVG ; modules ES servis en JavaScript.
func TestFaviconAndModuleTypes(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	h := New(testOptions(t, fake))
	rec := get(h, "/favicon.ico")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "image/svg+xml") || !strings.Contains(rec.Body.String(), "<svg") {
		t.Fatalf("GET /favicon.ico : %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if ct := get(h, "/static/js/state/store.js").Header().Get("Content-Type"); ct != "text/javascript; charset=utf-8" {
		t.Fatalf("type d'un module : %q", ct)
	}
}

// Chaque import relatif d'un module de l'interface désigne un fichier embarqué : sans
// étape de build, un chemin cassé ne se voit qu'au chargement de la page.
func TestStaticImportsResolve(t *testing.T) {
	imp := regexp.MustCompile(`(?:from|import\()\s*'(\.[^']+)'`)
	n := 0
	fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".js") || strings.Contains(p, "/vendor/") {
			return err
		}
		b, _ := staticFS.ReadFile(p)
		for _, m := range imp.FindAllStringSubmatch(string(b), -1) {
			n++
			if _, err := staticFS.ReadFile(path.Join(path.Dir(p), m[1])); err != nil {
				t.Errorf("%s importe %s : absent", p, m[1])
			}
		}
		return nil
	})
	if n == 0 {
		t.Fatal("aucun import trouvé")
	}
}
