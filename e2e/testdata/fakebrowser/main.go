// Faux navigateur de la fenêtre d'application liée (WEB-02), compilé par le test :
// écrit ses arguments dans <--user-data-dir>/args.txt, puis s'arrête tout seul dès
// que <--user-data-dir>/close existe (au plus 60 s).
package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	dir := "."
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "--user-data-dir="); ok {
			dir = v
		}
	}
	os.WriteFile(filepath.Join(dir, "args.txt"), []byte(strings.Join(os.Args[1:], "\n")), 0o644)
	for range 1200 {
		if _, err := os.Stat(filepath.Join(dir, "close")); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
