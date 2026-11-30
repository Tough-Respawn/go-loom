package llamacpp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tarGz rend une archive .tar.gz ; une entrée « nom -> cible » est un lien symbolique.
func tarGz(t *testing.T, entries ...string) string {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		name, link, isLink := strings.Cut(e, " -> ")
		h := &tar.Header{Name: name, Mode: 0o755, Typeflag: tar.TypeReg, Size: int64(len(name))}
		if isLink {
			h = &tar.Header{Name: name, Linkname: link, Typeflag: tar.TypeSymlink}
		}
		tw.WriteHeader(h)
		if !isLink {
			tw.Write([]byte(name))
		}
	}
	tw.Close()
	gz.Close()
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	os.WriteFile(p, b.Bytes(), 0o644)
	return p
}

// symlinks : le système crée des liens (Windows sans mode développeur : non).
func symlinks(t *testing.T) bool {
	return os.Symlink("x", filepath.Join(t.TempDir(), "l")) == nil
}

// CAL-06 : une cible de lien qui remonte (« .. ») est refusée, même si elle reste dans le
// dossier lexicalement : `a -> .` puis `a/b -> ..` puis `b/x` écrivait hors du dossier.
func TestExtractRefusesClimbingLinks(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dest")
	os.MkdirAll(dest, 0o755)
	if err := extract(tarGz(t, "a/b -> .."), dest); err == nil || !strings.Contains(err.Error(), "lien refusé") {
		t.Errorf("lien qui remonte : %v", err)
	}
	if !symlinks(t) {
		t.Skip("liens symboliques indisponibles ici : chaîne non rejouée")
	}
	dest = filepath.Join(t.TempDir(), "dest")
	os.MkdirAll(dest, 0o755)
	extract(tarGz(t, "a -> .", "a/b -> ..", "b/x"), dest)
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dest), "x")); err == nil {
		t.Error("chaîne de liens : fichier écrit hors du dossier")
	}
	// Lien déjà posé dans le dossier (extraction antérieure) qui mène dehors : aucune
	// écriture à travers lui.
	dest = filepath.Join(t.TempDir(), "dest")
	os.MkdirAll(dest, 0o755)
	os.Symlink("..", filepath.Join(dest, "up"))
	if err := extract(tarGz(t, "up/y"), dest); err == nil {
		t.Error("écriture à travers un lien existant acceptée")
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dest), "y")); err == nil {
		t.Fatal("lien existant : fichier écrit hors du dossier")
	}
}

// CAL-06 : les liens .so des archives Linux officielles (cible voisine, lien avant sa
// cible compris) s'extraient.
func TestExtractKeepsSharedObjectLinks(t *testing.T) {
	if !symlinks(t) {
		t.Skip("liens symboliques indisponibles ici")
	}
	dest := t.TempDir()
	if err := extract(tarGz(t, "llama-b1/libllama.so -> libllama.so.0", "llama-b1/libllama.so.0 -> libllama.so.0.0.1",
		"llama-b1/libllama.so.0.0.1", "llama-b1/llama-server"), dest); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "llama-b1", "libllama.so")); err != nil || string(b) != "llama-b1/libllama.so.0.0.1" {
		t.Fatalf("lien .so : %q %v", b, err)
	}
}
