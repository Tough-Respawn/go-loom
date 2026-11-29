package session

import "context"

type privateKey struct{}

// WithPrivate marque le contexte d'un tour de session privée ; les tâches lancées
// pendant le tour héritent du drapeau en recevant ce contexte (SEC-20).
func WithPrivate(ctx context.Context, private bool) context.Context {
	if !private {
		return ctx
	}
	return context.WithValue(ctx, privateKey{}, true)
}

// Private dit si le contexte appartient à un tour de session privée.
func Private(ctx context.Context) bool {
	v, _ := ctx.Value(privateKey{}).(bool)
	return v
}

// EgressError est le refus d'un appel distant pendant une session privée, affiché tel
// quel au client (SEC-20, `loom/agent/egress.py:22`).
type EgressError struct{ Model string }

func (e *EgressError) Error() string {
	return "session privée : le modèle « " + e.Model + " » est distant, rien ne doit sortir de la machine. Choisis un modèle local."
}

// CheckRemote refuse l'appel du modèle distant `model` dans un contexte privé. Tout
// appelant d'un modèle distant passe par ici (point de sortie unique).
func CheckRemote(ctx context.Context, model string) error {
	if Private(ctx) {
		return &EgressError{model}
	}
	return nil
}

// Provenance est un maillon de la chaîne d'un transfert entre sessions (WEB-20).
type Provenance struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	Model     string `json:"model"`
}

// Note est un message mis en file pendant une génération (WEB-24, AGT-27). Text est
// envoyé au modèle ; Display (vide = Text) est affiché ; Provenance non nulle marque un
// transfert.
type Note struct {
	Text, Display, HandoffID string
	Provenance               []Provenance
}

// Shown rend le texte affiché de la note.
func (n Note) Shown() string {
	if n.Display != "" {
		return n.Display
	}
	return n.Text
}
