package install

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// ornithHF : la recherche « ornith 1.5 » rend le 9B en tête (le plus téléchargé), le
// 35B-A3B ensuite et un 397B trop gros ; les poids ne sont pas servis (404).
func ornithHF() http.Handler {
	sib := func(files ...string) string {
		var parts []string
		for i := 0; i < len(files); i += 2 {
			parts = append(parts, fmt.Sprintf(`{"rfilename":%q,"size":%s}`, files[i], files[i+1]))
		}
		return `{"siblings":[` + strings.Join(parts, ",") + `]}`
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models":
			switch r.URL.Query().Get("search") {
			case "ornith 1.5 a3b":
				fmt.Fprint(w, `[{"id":"ornith-ai/Ornith-1.5-35B-A3B-GGUF","downloads":3741497}]`)
				return
			case "ornith 1.5":
			default:
				fmt.Fprint(w, `[]`)
				return
			}
			fmt.Fprint(w, `[
				{"id":"ornith-ai/Ornith-1.5-9B-GGUF","downloads":5013781},
				{"id":"ornith-ai/Ornith-1.5-35B-A3B-GGUF","downloads":3741497},
				{"id":"ornith-ai/Ornith-1.5-397B-GGUF","downloads":1146898}]`)
		case "/api/models/ornith-ai/Ornith-1.5-9B-GGUF":
			fmt.Fprint(w, sib("Ornith-1.5-9B-Q4_K_M.gguf", "5798205850", "Ornith-1.5-9B-Q8_0.gguf", "9771050598"))
		case "/api/models/ornith-ai/Ornith-1.5-35B-A3B-GGUF":
			fmt.Fprint(w, sib("Ornith-1.5-35B-A3B-Q4_K_M.gguf", "21474836480", "Ornith-1.5-35B-A3B-Q8_0.gguf", "38654705664"))
		default:
			http.NotFound(w, r)
		}
	})
}

// ornithSetup : installeur interactif sur ornithHF, 32 Go de RAM disponibles (budget
// du catalogue ~27,9 Go), 64 Go au total.
func ornithSetup(t *testing.T, input string) (*Setup, *bytes.Buffer, string) {
	srv := httptest.NewServer(ornithHF())
	t.Cleanup(srv.Close)
	root := t.TempDir()
	s, out := setupFor(t, root, false, input)
	s.HF = &hf.Client{Base: srv.URL, HTTP: srv.Client()}
	s.RAMAvail = func() int { return 32000 }
	s.RAMTotal = func() int { return 64000 }
	s.defaults()
	return s, out, root
}

func modelTOML(t *testing.T, root, id string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "models", "local", "text", id, "model.toml"))
	if err != nil {
		t.Fatalf("model.toml de %s : %v", id, err)
	}
	return string(b)
}

// CAL-15 : un nom tapé à « Choix ? » lance la recherche ; les dépôts trouvés sont listés
// (trop gros masqués) et le choix se fait par numéro, pas sur le premier résultat.
func TestSetupFreeSearchListsRepos(t *testing.T) {
	s, out, root := ornithSetup(t, "ornith 1.5\n2\n1\n\n")
	s.stepModel(runtime.Hardware{})
	for _, want := range []string{
		"    1. ornith-ai/Ornith-1.5-9B-GGUF (5013781 téléchargements)\n",
		"    2. ornith-ai/Ornith-1.5-35B-A3B-GGUF (3741497 téléchargements)\n",
		"1 résultat(s) masqué(s) : trop gros pour cette machine.",
		"  Quants de ornith-ai/Ornith-1.5-35B-A3B-GGUF :",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("sans %q :\n%s", want, out)
		}
	}
	if strings.Contains(out.String(), "Ornith-1.5-397B") {
		t.Fatalf("397B proposé malgré le budget :\n%s", out)
	}
	toml := modelTOML(t, root, "ornith-1.5-35b-a3b")
	if !strings.Contains(toml, `repo = "ornith-ai/Ornith-1.5-35B-A3B-GGUF"`) || !strings.Contains(toml, "Ornith-1.5-35B-A3B-Q4_K_M.gguf") {
		t.Fatalf("model.toml :\n%s", toml)
	}
}

// Le numéro de la recherche libre mène au même endroit que le nom tapé directement.
func TestSetupFreeSearchFromMenuNumber(t *testing.T) {
	s, out, _ := ornithSetup(t, "8\nornith 1.5\n2\n1\n\n")
	s.stepModel(runtime.Hardware{})
	if !strings.Contains(out.String(), "  Quants de ornith-ai/Ornith-1.5-35B-A3B-GGUF :") {
		t.Fatalf("recherche par le menu :\n%s", out)
	}
}

// Un numéro hors du menu repose la question au lieu de passer à la recherche ou au modèle
// suivant sans le dire.
func TestSetupMenuReasksOnUnknownNumber(t *testing.T) {
	s, out, _ := ornithSetup(t, "12\n0\n")
	s.stepModel(runtime.Hardware{})
	if strings.Count(out.String(), "Choix ?") != 2 || !strings.Contains(out.String(), "Choisis un numéro de la liste") {
		t.Fatalf("menu :\n%s", out)
	}
	if got := s.report[len(s.report)-1]; got[0] != "modèle" || got[1] != "ignore" {
		t.Fatalf("bilan : %v", got)
	}
}

// Une recherche sans résultat le dit, puis laisse en taper une autre ; Entrée passe.
func TestSetupFreeSearchNoHitSaysSo(t *testing.T) {
	s, out, _ := ornithSetup(t, "zzz introuvable\n\n")
	s.stepModel(runtime.Hardware{})
	if !strings.Contains(out.String(), "Aucun dépôt GGUF jouable sur cette machine pour « zzz introuvable »") {
		t.Fatalf("recherche vide :\n%s", out)
	}
	if got := s.report[len(s.report)-1]; got[0] != "modèle" || got[1] != "manuel" {
		t.Fatalf("bilan : %v", got)
	}
}

// Un texte à « Dépôt ? » relance une recherche, comme /add-model.
func TestSetupFreeSearchTextIsNewSearch(t *testing.T) {
	s, out, _ := ornithSetup(t, "ornith 1.5\nornith 1.5 a3b\n1\n1\n\n")
	s.stepModel(runtime.Hardware{})
	if !strings.Contains(out.String(), "    1. ornith-ai/Ornith-1.5-35B-A3B-GGUF (3741497 téléchargements)\n") ||
		!strings.Contains(out.String(), "  Quants de ornith-ai/Ornith-1.5-35B-A3B-GGUF :") {
		t.Fatalf("seconde recherche :\n%s", out)
	}
}

// Une réponse invalide à « Quant ? » repose la question au lieu de prendre le défaut.
func TestSetupQuantReasksOnInvalidAnswer(t *testing.T) {
	s, out, root := ornithSetup(t, "Ornith-1.5 35\n1\n\n")
	cfg := &config.Config{ModelsRoots: []string{filepath.Join(root, "models")}}
	s.installRepo("ornith-ai/Ornith-1.5-35B-A3B-GGUF", runtime.Hardware{}, cfg)
	if strings.Count(out.String(), "Quant ?") != 2 || !strings.Contains(out.String(), "Choisis un numéro de la liste") {
		t.Fatalf("quant :\n%s", out)
	}
	if toml := modelTOML(t, root, "ornith-1.5-35b-a3b"); !strings.Contains(toml, "Ornith-1.5-35B-A3B-Q4_K_M.gguf") {
		t.Fatalf("model.toml :\n%s", toml)
	}
}
