package privacy

import "testing"

// SEC-19 : session neuve sur modèle local -> 1 ; après un message, plus de retour ;
// un distant ne sert jamais une session privée.
func TestLocalOnlyLifecycle(t *testing.T) {
	if on, code, msg := LocalOnly(false, true, false, false, "qwen"); !on || code != 200 || msg != "" {
		t.Fatalf("activation : %v %d %q", on, code, msg)
	}
	on, code, msg := LocalOnly(true, false, true, false, "qwen")
	if !on || code != 409 || msg != "Une session privée le reste : son historique ne doit jamais partir "+
		"vers une API distante. Ouvre une nouvelle session pour un modèle distant." {
		t.Fatalf("désactivation après message : %v %d %q", on, code, msg)
	}
	if on, code, _ := LocalOnly(true, false, false, false, "qwen"); on || code != 200 {
		t.Fatalf("désactivation sans message : %v %d", on, code)
	}
	on, code, msg = LocalOnly(false, true, false, true, "glm")
	if on || code != 409 || msg != "Session privée impossible : le modèle « glm » est distant. Choisis d'abord un modèle local." {
		t.Fatalf("activation sur distant : %v %d %q", on, code, msg)
	}
	if got := TurnBlocked(true, true, "glm"); got != "Session privée : le modèle « glm » est distant, rien ne doit sortir de la machine. Choisis un modèle local." {
		t.Fatalf("tour : %q", got)
	}
	if TurnBlocked(true, false, "qwen") != "" || TurnBlocked(false, true, "glm") != "" {
		t.Fatal("tour permis refusé")
	}
	if got := ModelSwitchBlocked(true, true, "glm"); got != "Session privée : « glm » est distant, il ne peut pas servir cette session. Ouvre une nouvelle session pour l'utiliser." {
		t.Fatalf("sélecteur : %q", got)
	}
	if ModelSwitchBlocked(true, false, "qwen") != "" {
		t.Fatal("changement vers un local refusé")
	}
}
