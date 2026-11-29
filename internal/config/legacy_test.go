package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func remoteByID(c *Config, id string) (Remote, bool) {
	for _, r := range c.Remotes {
		if r.ID == id {
			return r, true
		}
	}
	return Remote{}, false
}

// MOD-31 : [[remote_models]] de local.toml migré en dossier, commentaires intacts,
// idempotent.
func TestMigrateLegacyTOML(t *testing.T) {
	root := t.TempDir()
	local := LocalPath(root)
	writeFile(t, local, "# machine perso\n[chat]\nweb_port = 8190 # port\n\n"+
		"# distant hérité\n[[remote_models]]\nid = \"r\"\n# commentaire interne\nbase_url = \"https://x/v1\"\nmodel = \"m\"\napi_key_env = \"K\"\n\n"+
		"[server]\nport = 1\n")
	lines := MigrateLegacy(root)
	if len(lines) != 1 || !strings.Contains(lines[0], "« r »") {
		t.Fatalf("console : %q", lines)
	}
	toml := read(t, filepath.Join(root, "models", "remote", "r", "model.toml"))
	for _, want := range []string{`base_url = "https://x/v1"`, `model = "m"`, `api_key_env = "K"`} {
		if !strings.Contains(toml, want) {
			t.Fatalf("model.toml sans %s :\n%s", want, toml)
		}
	}
	if strings.Contains(toml, "id =") {
		t.Fatalf("id écrit :\n%s", toml)
	}
	got := read(t, local)
	if strings.Contains(got, "remote_models") || strings.Contains(got, "base_url") {
		t.Fatalf("local.toml garde l'entrée :\n%s", got)
	}
	for _, want := range []string{"# machine perso", "web_port = 8190 # port", "# distant hérité", "# commentaire interne", "[server]\nport = 1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("local.toml sans %q :\n%s", want, got)
		}
	}
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := remoteByID(c, "r"); !ok || r.BaseURL != "https://x/v1" || c.WebPort != 8190 {
		t.Fatalf("après migration : %+v", c.Remotes)
	}
	// Second démarrage : rien ne change.
	if lines := MigrateLegacy(root); len(lines) != 0 || read(t, local) != got ||
		read(t, filepath.Join(root, "models", "remote", "r", "model.toml")) != toml {
		t.Fatalf("non idempotent : %q", lines)
	}
}

// MOD-31 : un dossier existant ne fait foi que s'il se charge ; sinon l'entrée héritée
// reste dans sa source (sa clé API n'est jamais perdue) et la console le dit.
func TestMigrateLegacyKeepsEntryOverInvalidFolder(t *testing.T) {
	root := t.TempDir()
	local := LocalPath(root)
	writeFile(t, local, "[[remote_models]]\nid = \"glm\"\nbase_url = \"https://x/v1\"\nmodel = \"m\"\napi_key = \"sk-garde\"\n")
	writeFile(t, filepath.Join(root, "models", "remote", "glm", "model.toml"), "description = \"sans model ni base_url\"\n")
	lines := MigrateLegacy(root)
	if got := read(t, local); !strings.Contains(got, "sk-garde") || !strings.Contains(got, "remote_models") {
		t.Fatalf("entrée héritée retirée malgré un dossier invalide :\n%s", got)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "« glm »") || !strings.Contains(lines[0], "invalide") {
		t.Fatalf("console : %q", lines)
	}
}

// MOD-31 : store JSON hérité ; un dossier existant fait foi ; JSON supprimé quand tout
// est replié ; un JSON illisible n'est jamais touché.
func TestMigrateLegacyJSON(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "var", "remote_models.json")
	writeFile(t, store, `[{"id": "a", "base_url": "https://a/v1", "model": "ma", "context": 128000, "price_in": 0.5, "vision": true},
		{"id": "b", "base_url": "https://b/v1", "model": "mb"}]`)
	mine := filepath.Join(root, "models", "remote", "b", "model.toml")
	writeFile(t, mine, "# à moi\nbase_url = \"https://b2/v1\"\nmodel = \"mb2\"\n")
	MigrateLegacy(root)
	a := read(t, filepath.Join(root, "models", "remote", "a", "model.toml"))
	for _, want := range []string{"context = 128000\n", "price_in = 0.5\n", "vision = true\n"} {
		if !strings.Contains(a, want) {
			t.Fatalf("a sans %q :\n%s", want, a)
		}
	}
	if read(t, mine) != "# à moi\nbase_url = \"https://b2/v1\"\nmodel = \"mb2\"\n" {
		t.Fatal("dossier existant écrasé")
	}
	if _, err := os.Stat(store); !os.IsNotExist(err) {
		t.Fatalf("JSON gardé alors que tout est replié : %v", err)
	}

	// JSON illisible : laissé tel quel, signalé, le démarrage continue.
	root = t.TempDir()
	store = filepath.Join(root, "var", "remote_models.json")
	writeFile(t, store, "{pas du json")
	lines := MigrateLegacy(root)
	if read(t, store) != "{pas du json" || len(lines) != 1 || !strings.Contains(lines[0], "illisible") {
		t.Fatalf("illisible : %q", lines)
	}
	if _, err := Load(root); err != nil {
		t.Fatal(err)
	}

	// Une entrée inutilisable (pas un objet) : le fichier reste entier.
	root = t.TempDir()
	store = filepath.Join(root, "var", "remote_models.json")
	writeFile(t, store, `[{"id": "c", "base_url": "https://c/v1", "model": "mc"}, 42]`)
	MigrateLegacy(root)
	if _, err := os.Stat(filepath.Join(root, "models", "remote", "c", "model.toml")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, store), "42") {
		t.Fatal("JSON partiellement migré supprimé")
	}
}

// MOD-31 : entrée non écrivable (id invalide, racine en lecture seule) laissée dans sa
// source et montée en mémoire.
func TestMigrateLegacyLeftovers(t *testing.T) {
	root := t.TempDir()
	writeFile(t, LocalPath(root), "[[remote_models]]\nid = \".cache\"\nbase_url = \"https://x/v1\"\nmodel = \"m\"\n")
	writeFile(t, filepath.Join(root, "var", "remote_models.json"), `[{"id": "j", "base_url": "https://j/v1", "model": "mj"}]`)
	writeFile(t, filepath.Join(root, "models"), "un fichier : la racine n'est pas écrivable")
	before := read(t, LocalPath(root))
	lines := MigrateLegacy(root)
	if read(t, LocalPath(root)) != before || len(lines) != 2 {
		t.Fatalf("source modifiée ou console : %q", lines)
	}
	if _, err := os.Stat(filepath.Join(root, "var", "remote_models.json")); err != nil {
		t.Fatal("JSON supprimé sans migration")
	}
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := remoteByID(c, ".cache"); !ok {
		t.Fatalf("entrée TOML non montée : %+v", c.Remotes)
	}
	if r, ok := remoteByID(c, "j"); !ok || r.BaseURL != "https://j/v1" {
		t.Fatalf("entrée JSON non montée : %+v", c.Remotes)
	}
}
