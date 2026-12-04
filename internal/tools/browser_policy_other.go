//go:build !windows

package tools

// remoteDebuggingBlocked : stratégies lues sous Windows seulement ; ailleurs, le délai
// de lancement (launchTimeout) borne l'attente d'un navigateur muet.
func remoteDebuggingBlocked(string) bool { return false }
