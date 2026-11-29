package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/Tough-Respawn/go-loom/internal/llm"
)

// classify range une erreur d'appel par action (AGT-25, `loom/agent/errors.py:8-54`).
func classify(err error) string {
	var ne net.Error
	if errors.Is(err, llm.ErrReadTimeout) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var se *llm.StatusError
	var pe *llm.ProviderError
	status := 0
	switch {
	case errors.As(err, &se):
		status = se.Status
	case errors.As(err, &pe): // fragment d'erreur en plein flux : sans statut
	default:
		return "connection"
	}
	if status == 404 {
		return "model_not_found"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "context") && containsAny(msg, []string{"exceed", "size", "length", "too long"}) {
		return "context_overflow"
	}
	if status != 0 && status < 500 {
		return "other"
	}
	if strings.Contains(msg, "exited prematurely") {
		return "backend_down"
	}
	return "overflow"
}

// errorReason rend la raison lisible d'une erreur non récupérable
// (`loom/agent/client.py:1453-1478`).
func (a *Agent) errorReason(kind string, err error) string {
	switch kind {
	case "timeout":
		return "le serveur a mis trop de temps à répondre (timeout) — souvent un long recalcul de contexte (après compaction) ; " +
			"relance, le cache rend la reprise plus rapide."
	case "connection":
		if a.Remote {
			return "API distante injoignable (réseau ou base_url à vérifier)."
		}
		return "serveur de modèle local injoignable — lance la stack modèle (llama-swap / serve) ou choisis un modèle distant."
	case "model_not_found":
		return fmt.Sprintf("modèle « %s » introuvable ou non chargé (vérifie le modèle sélectionné).", a.Model)
	case "backend_down":
		return fmt.Sprintf("le serveur du modèle « %s » s'est arrêté au démarrage, avant de produire un seul token — souvent un fichier "+
			"GGUF que ce build de llama.cpp ne sait pas charger (format de quantification récent ou d'un fork). Choisis un autre modèle ; "+
			"détails dans var/logs/serve.log.", a.Model)
	}
	return "erreur du serveur de modèle : " + trunc(err.Error(), 160)
}

// PrivateEgressError : appel distant tenté pendant une session privée (SEC-20). Son
// message s'affiche tel quel au client.
type PrivateEgressError struct{ Model string }

func (e *PrivateEgressError) Error() string {
	return fmt.Sprintf("session privée : le modèle « %s » est distant, rien ne doit sortir de la machine. Choisis un modèle local.", e.Model)
}

// egress est le point de sortie unique des appels modèle de la boucle (SEC-20).
func (a *Agent) egress() error {
	if a.Private && a.Remote {
		return &PrivateEgressError{Model: a.Model}
	}
	return nil
}
