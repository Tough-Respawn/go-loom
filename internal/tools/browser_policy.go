package tools

import "strings"

// debuggingBlocked : une stratégie d'entreprise interdit de piloter ce navigateur
// (RemoteDebuggingAllowed = 0) ; il démarre alors sans jamais répondre à chromedp.
var debuggingBlocked = remoteDebuggingBlocked

// policyKey : clé des stratégies du navigateur sous SOFTWARE\Policies (Windows) ; ""
// pour un navigateur inconnu.
func policyKey(exe string) string {
	name := strings.ToLower(exe[strings.LastIndexAny(exe, `/\`)+1:])
	switch name {
	case "chrome.exe":
		return `Google\Chrome`
	case "msedge.exe":
		return `Microsoft\Edge`
	case "brave.exe":
		return `BraveSoftware\Brave`
	case "chromium.exe":
		return `Chromium`
	}
	return ""
}
