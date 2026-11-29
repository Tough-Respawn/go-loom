package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultsWithoutLocalFile(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c.WebPort != 8000 || c.ServerPort != 8080 || c.MaxIters != 500 ||
		c.ReadFileMax != 40000 || c.Workspace != "." || c.RequestTimeout != 120 || c.MaxRetries != 6 {
		t.Fatalf("défauts : %+v", c)
	}
	if len(c.Enabled) != 2 || c.Enabled[0] != "list_dir" || c.Enabled[1] != "read_file" {
		t.Fatalf("outils : %v", c.Enabled)
	}
}

// CFG-05 et clés des sessions, de l'identité et de la réflexion.
func TestSessionKeys(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c.HistoryPath != "var/conversation.json" || c.IdentityMaxTokens != 1200 || c.ProjectMaxTokens != 600 ||
		c.LearnedSkillsDir != "var/skills_learned" || !c.ReflectEnabled || c.ReflectMinActions != 1 ||
		c.SoulPath != "var/identity/SOUL.md" || c.UserPath != "var/identity/USER.md" || c.MemoryPath != "var/identity/MEMORY.md" {
		t.Fatalf("défauts : %+v", c)
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[chat]\nhistory_path = \"D:/data/conv.json\"\nreflect_enabled = false\n")
	c, _ = Load(root)
	if c.HistoryPath != "D:/data/conv.json" || c.ReflectEnabled {
		t.Fatalf("surcharge : %+v", c)
	}
}

func TestLocalOverridesKeyByKeyAndReplacesArrays(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[chat]\nweb_port = 8100\n[tools]\nenabled = [\"read_file\"]\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.WebPort != 8100 || c.MaxIters != 500 || len(c.Enabled) != 1 || c.Enabled[0] != "read_file" {
		t.Fatalf("superposition : %+v", c)
	}
}

func TestRemoteModelsDiscovered(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GOLOOM_TEST_KEY", "abc")
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[remote]\nmax_tokens = 4096\n")
	writeFile(t, filepath.Join(root, "models", "remote", "glm", "model.toml"),
		"id = \"ignoré\"\nbase_url = \"http://127.0.0.1:9999/v1/\"\nmodel = \"x\"\napi_key_env = \"GOLOOM_TEST_KEY\"\n")
	writeFile(t, filepath.Join(root, "models", "remote", "faible", "model.toml"),
		"base_url = \"http://h/v1\"\nmodel = \"y\"\nstrong = false\nmax_tokens = 1000\napi_key = \"clair\"\napi_key_env = \"GOLOOM_TEST_KEY\"\n")
	writeFile(t, filepath.Join(root, "models", "remote", "casse", "model.toml"), "model = \"sans base_url\"\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Remotes) != 2 {
		t.Fatalf("distants : %+v", c.Remotes)
	}
	glm, faible := c.Remotes[1], c.Remotes[0] // triés par id
	if glm.ID != "glm" || glm.BaseURL != "http://127.0.0.1:9999/v1" || glm.Model != "x" || glm.APIKey != "abc" || !glm.Strong || glm.MaxTokens != 4096 {
		t.Fatalf("glm : %+v", glm)
	}
	if faible.ID != "faible" || faible.Strong || faible.MaxTokens != 1000 || faible.APIKey != "clair" {
		t.Fatalf("faible : %+v", faible)
	}
}

func TestModelsRootFromConfig(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[storage]\nmodels_root = '"+filepath.ToSlash(other)+"'\n")
	writeFile(t, filepath.Join(other, "remote", "r1", "model.toml"), "base_url = \"http://h/v1\"\nmodel = \"m\"\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Remotes) != 1 || c.Remotes[0].ID != "r1" {
		t.Fatalf("racine des modèles : %+v", c.Remotes)
	}
}
