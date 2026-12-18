package web

import "testing"

// AGT-32 : un run_python laisse sa trace dans le tour comme un run_shell, avec la
// première ligne de sa sortie.
func TestTraceLineRunPython(t *testing.T) {
	cases := map[string]map[string]any{
		"exécuté python: 42": {"name": "run_python", "ok": true, "preview": "42\nsuite"},
		"✗ exécuté python: erreur: exit 1 — ValueError: x": {"name": "run_python", "ok": false, "preview": "erreur: exit 1 — ValueError: x\nTraceback"},
		"exécuté shell: ok": {"name": "run_shell", "ok": true, "preview": "ok"},
	}
	for want, f := range cases {
		if got := traceLine(f); got != want {
			t.Errorf("%v : %q, attendu %q", f, got, want)
		}
	}
}
