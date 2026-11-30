package main

import "testing"

// WEB-01, DEP-03 : 127.0.0.1 par défaut ; LOOM_LISTEN_HOST (une IP) seulement en
// conteneur ; toute autre valeur arrête le démarrage au lieu d'écouter ailleurs.
func TestListenAddr(t *testing.T) {
	for _, c := range []struct{ env, want string }{
		{"", "127.0.0.1:8000"},
		{"0.0.0.0", "0.0.0.0:8000"},
		{"::", "[::]:8000"},
	} {
		got, err := listenAddr(c.env, 8000)
		if err != nil || got != c.want {
			t.Errorf("listenAddr(%q) = %q, %v ; attendu %q", c.env, got, err, c.want)
		}
	}
	for _, bad := range []string{"localhost", "0.0.0.0:9000", " 0.0.0.0", "tout"} {
		if got, err := listenAddr(bad, 8000); err == nil {
			t.Errorf("listenAddr(%q) = %q accepté", bad, got)
		}
	}
}
