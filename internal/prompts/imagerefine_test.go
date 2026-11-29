package prompts

import (
	"strings"
	"testing"
)

// MOD-42 : prompt de raffinage porté tel quel (`loom/prompts/image_refine.system.md`).
func TestImageRefinePrompt(t *testing.T) {
	p := ImageRefine()
	if !strings.HasPrefix(p, "You rewrite a user's image request into ONE refined prompt for a text-to-image diffusion model.") ||
		!strings.HasSuffix(p, "The user's explicit wish always wins.") || strings.Contains(p, "\r") {
		t.Fatalf("prompt : %q...%q", p[:60], p[len(p)-60:])
	}
}
