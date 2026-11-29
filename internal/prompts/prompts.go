// Package prompts embarque les prompts système portés tels quels depuis Loom
// (`loom/prompts/*.md`, validés par A/B, CTX-14).
package prompts

import (
	_ "embed"
	"strings"
)

var (
	//go:embed chat.system.md
	chatSystem string
	//go:embed chat.system.strong.md
	chatSystemStrong string
)

// Local est le prompt de base d'un modèle non fort.
func Local() string { return strings.TrimSpace(chatSystem) }

// Strong est le prompt de base d'un modèle fort.
func Strong() string { return strings.TrimSpace(chatSystemStrong) }
