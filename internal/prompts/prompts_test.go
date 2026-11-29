package prompts

import (
	"strings"
	"testing"
)

// Loom lit ses prompts en sauts de ligne universels (LF) : go-loom doit envoyer le
// même texte quelle que soit la fin de ligne du fichier extrait.
func TestPromptsAreLFOnly(t *testing.T) {
	for name, p := range map[string]string{"local": Local(), "strong": Strong()} {
		if strings.Contains(p, "\r") {
			t.Errorf("%s : retour chariot présent", name)
		}
	}
}

// CTX-14 : prompt local ou fort.
func TestLocalAndStrongPrompts(t *testing.T) {
	if !strings.Contains(Local(), "FUNDAMENTAL RULE") {
		t.Error("le prompt local doit contenir FUNDAMENTAL RULE")
	}
	if s := Strong(); !strings.Contains(s, "# Ta mémoire") || strings.Contains(s, "GOLDEN RULES") {
		t.Error("le prompt fort doit contenir « # Ta mémoire » et pas GOLDEN RULES")
	}
}
