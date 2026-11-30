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

// EXT-29 : prompt sous-agent porté tel quel, bords nettoyés comme `_load`.
func TestSubagentPrompt(t *testing.T) {
	s := Subagent()
	if !strings.HasPrefix(s, "You are a Loom sub-agent.") || strings.Contains(s, "\r") || s != strings.TrimSpace(s) ||
		!strings.Contains(s, "# TRUST BOUNDARY") {
		t.Fatalf("prompt sous-agent : %.80q", s)
	}
	// OUT-48 : exclusions exactes ; les notes sont celles de la session parente.
	if !strings.Contains(s, "EXCEPT dispatch_agent and run_workflow") || !strings.Contains(s, "never replace=true") ||
		strings.Contains(s, "(manage_todos, write_note, read_note)") {
		t.Fatalf("exclusions du prompt sous-agent : %s", s)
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

// CTX-15 : règle de style autonome, hors de la condition « sans SOUL ».
func TestNoEmojiRule(t *testing.T) {
	if !strings.Contains(Local(), "\n\nNO EMOJIS: never put an emoji") {
		t.Error("prompt local : règle NO EMOJIS absente")
	}
	if !strings.Contains(Strong(), "\n\nJamais d'emoji dans tes réponses") {
		t.Error("prompt fort : règle « Jamais d'emoji » absente")
	}
}
