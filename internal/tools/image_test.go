package tools

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestReadImageReturnsInlineImageForTheLoop(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "shot.png"), "\x89PNG")
	write(t, filepath.Join(root, "a.tiff"), "x")
	write(t, filepath.Join(root, "noext"), "x")
	r := NewRegistry(ReadImage(root, 10))
	out := r.Run("read_image", map[string]any{"path": " shot.png "})
	caption, uri, ok := InlineImage(out)
	if !ok || caption != "shot.png" || uri != "data:image/png;base64,iVBORw==" || !OK(out) {
		t.Fatalf("got %q %q %v", caption, uri, ok)
	}
	if _, _, ok := InlineImage("shot.png"); ok {
		t.Fatal("texte ordinaire pris pour une image")
	}
	write(t, filepath.Join(root, "big.jpg"), strings.Repeat("x", 11))
	cases := map[string]string{
		"a.tiff":   "erreur: format image non géré (.tiff) : png/jpg/jpeg/gif/webp/bmp",
		"noext":    "erreur: format image non géré (aucune extension) : png/jpg/jpeg/gif/webp/bmp",
		"big.jpg":  "erreur: image trop volumineuse (11 octets > 10)",
		"nope.png": "erreur: fichier introuvable : nope.png",
		".":        "erreur: '.' est un répertoire, pas une image",
	}
	for p, want := range cases {
		if got := r.Run("read_image", map[string]any{"path": p}); got != want {
			t.Errorf("%s : %q", p, got)
		}
	}
	if d := ReadImage(root, 10).Description; d != "Reads an image on disk (png/jpg/gif/webp/bmp) so you SEE it — including chat-attached images flagged with their path. Use it to describe, read text, or compare a rendering. Non-image files -> read_file." {
		t.Fatalf("description : %q", d)
	}
}
