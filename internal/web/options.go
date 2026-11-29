// Package web sert l'interface et l'API HTTP (07-api-web.md).
package web

import (
	"io"

	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Model est un modèle du catalogue, prêt à interroger.
type Model struct {
	ID        string         // id affiché (nom du dossier du modèle)
	Name      string         // id côté fournisseur (champ "model" du corps de requête)
	Client    *llm.Client    // client OpenAI-compatible configuré
	MaxTokens int            // 0 = aucun plafond envoyé
	Strong    bool           // palier fort : prompt allégé (CTX-14)
	Extra     map[string]any // extra_body (modèles locaux, AGT-01)
}

// Options configure le serveur.
type Options struct {
	Models       []Model                // catalogue ; le premier sert de repli
	DefaultModel string                 // id ; vide = premier du catalogue
	NewTools     func() *tools.Registry // outils armés d'une nouvelle session
	PromptLocal  string                 // prompt système d'un modèle non fort
	PromptStrong string                 // prompt système d'un modèle fort
	MaxIters     int                    // filet anti-emballement (AGT-05)
	Log          io.Writer              // traces d'erreur côté serveur (WEB-12)
}
