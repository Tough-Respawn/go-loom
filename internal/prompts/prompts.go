// Package prompts embarque les prompts système portés depuis Loom (`loom/prompts/*.md`,
// validés par A/B, CTX-14), plus la règle « pas d'emoji » propre à go-loom (CTX-15).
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
	//go:embed subagent.system.md
	subagentSystem string
)

// Subagent est le prompt d'un sous-agent (EXT-29, `loom/prompts/subagent.system.md`).
func Subagent() string { return load(subagentSystem) }

// load reproduit la lecture de Loom : sauts de ligne universels, bords nettoyés.
func load(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

// Local est le prompt de base d'un modèle non fort.
func Local() string { return load(chatSystem) }

// Strong est le prompt de base d'un modèle fort.
func Strong() string { return load(chatSystemStrong) }
