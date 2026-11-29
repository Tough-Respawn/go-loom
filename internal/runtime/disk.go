package runtime

import (
	"os"
	"path/filepath"
)

// FreeDiskGB : espace libre du disque qui porterait path, en Go entiers ; un dossier pas
// encore créé (racine de modèles neuve) se mesure sur son premier parent existant.
func FreeDiskGB(path string) int {
	p := filepath.Clean(path)
	for {
		if _, err := os.Stat(p); err == nil {
			return freeDiskGB(p)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return 0
		}
		p = parent
	}
}
