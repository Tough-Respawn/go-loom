package prompts

import (
	"strings"
	"testing"
)

// MEM-03 : prompt de réflexion porté tel quel, sauts de ligne LF.
func TestReflectPrompt(t *testing.T) {
	p := Reflect()
	if !strings.HasPrefix(p, "Tu es la phase de RÉFLEXION de Loom") || strings.Contains(p, "\r") || !strings.Contains(p, "new_skills") {
		t.Fatalf("prompt de réflexion : %q", p[:min(len(p), 80)])
	}
}
