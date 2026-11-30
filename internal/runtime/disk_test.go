package runtime

import (
	"path/filepath"
	"testing"
)

// CAL-51 : la place libre d'un dossier pas encore créé (racine de modèles neuve) est celle
// de son disque, pas 0.
func TestFreeDiskGBOfMissingFolder(t *testing.T) {
	dir := t.TempDir()
	if got, want := FreeDiskGB(filepath.Join(dir, "models", "local")), FreeDiskGB(dir); got != want {
		t.Fatalf("dossier absent : %d Go, disque : %d Go", got, want)
	}
}
