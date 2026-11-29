// Package privacy porte les règles d'activation et de verrouillage de la session
// privée (SEC-19) ; les routes HTTP les appliquent.
package privacy

import "net/http"

// LocalOnly applique `POST /local_only` : rend l'état à persister, le code HTTP et le
// message de refus (`loom/web/routes/misc.py:177-203`).
func LocalOnly(current, want, hasMessages, modelRemote bool, model string) (bool, int, string) {
	if want && modelRemote {
		return current, http.StatusConflict, "Session privée impossible : le modèle « " + model + " » est distant. " +
			"Choisis d'abord un modèle local."
	}
	if !want && current && hasMessages {
		// Décocher enverrait silencieusement l'historique au prochain distant choisi.
		return current, http.StatusConflict, "Une session privée le reste : son historique ne doit jamais partir " +
			"vers une API distante. Ouvre une nouvelle session pour un modèle distant."
	}
	return want, http.StatusOK, ""
}

// TurnBlocked rend le refus 409 d'un tour privé sur un modèle distant, "" sinon
// (`loom/web/routes/chat.py:281-291`).
func TurnBlocked(private, modelRemote bool, model string) string {
	if !private || !modelRemote {
		return ""
	}
	return "Session privée : le modèle « " + model + " » est distant, rien ne doit " +
		"sortir de la machine. Choisis un modèle local."
}

// ModelSwitchBlocked rend la notification de `POST /model` vers un distant en session
// privée (sélecteur renvoyé inchangé), "" si le changement est permis
// (`loom/web/routes/models.py:736-757`).
func ModelSwitchBlocked(private, targetRemote bool, target string) string {
	if !private || !targetRemote {
		return ""
	}
	return "Session privée : « " + target + " » est distant, il ne " +
		"peut pas servir cette session. Ouvre une nouvelle session pour " +
		"l'utiliser."
}
