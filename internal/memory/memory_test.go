package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRememberRecallFTS(t *testing.T) {
	db := filepath.Join(t.TempDir(), "var", "memory", "memory.db")
	s, err := Open("local", db)
	if err != nil {
		t.Fatal(err)
	}
	s.Remember("  le port de prod est 8443  ", "episodic", "remember")
	s.Remember("pytest -x arrête au premier échec", "episodic", "reflect")
	s.Remember("   ", "episodic", "remember")
	s.Remember(strings.Repeat("é", 5000), "episodic", "remember")
	// Mots-clés FTS5 neutralisés : « NOT » ne fait pas planter MATCH (MEM-02).
	hits := s.Recall("port NOT prod", 5)
	if len(hits) != 1 || hits[0].Text != "le port de prod est 8443" || hits[0].Source != "remember" || hits[0].Kind != "episodic" {
		t.Fatalf("hits : %+v", hits)
	}
	if hits := s.Recall("échec", 5); len(hits) != 1 || hits[0].Source != "reflect" {
		t.Fatalf("accents : %+v", hits)
	}
	if hits := s.Recall("é", 5); len(hits) != 0 {
		t.Fatalf("aucun mot entier : %+v", hits)
	}
	if hits := s.Recall("", 5); len(hits) != 0 {
		t.Fatalf("requête vide : %+v", hits)
	}
	s.Close()
	// Persistant : une autre ouverture (autre session) retrouve l'épisode ; texte borné à 4000.
	s2, err := Open("local", db)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if hits := s2.Recall("8443", 5); len(hits) != 1 {
		t.Fatalf("réouverture : %+v", hits)
	}
	var n, maxLen int
	s2.db.QueryRow("SELECT count(*), max(length(text)) FROM episodes").Scan(&n, &maxLen)
	if n != 3 || maxLen != 4000 {
		t.Fatalf("épisodes=%d, plus long=%d", n, maxLen)
	}
}

func TestProviders(t *testing.T) {
	for name, want := range map[string]string{
		"mem0":  "provider mémoire 'mem0' non implémenté en v1 (Loom reste offline). Seul 'local' est disponible.",
		"redis": "provider mémoire 'redis' non implémenté en v1 (Loom reste offline). Seul 'local' est disponible.",
		"autre": "provider mémoire inconnu : 'autre' (attendu : 'local').",
	} {
		if _, err := Open(name, filepath.Join(t.TempDir(), "m.db")); err == nil || err.Error() != want {
			t.Errorf("%s : %v", name, err)
		}
	}
}

func TestAppendUnique(t *testing.T) {
	p := filepath.Join(t.TempDir(), "identity", "MEMORY.md")
	for _, l := range []string{"règle A", "  règle A ", "règle B", ""} {
		if err := AppendUnique(p, l); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	if string(b) != "règle A\nrègle B\n" {
		t.Fatalf("got %q", b)
	}
}
