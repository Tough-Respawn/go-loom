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
	if len(c.Enabled) != 28 || c.Enabled[0] != "find_files" || c.Enabled[27] != "use_skill" {
		t.Fatalf("outils : %v", c.Enabled)
	}
	if c.MaxTokens != 8192 || c.DeferredTools || c.ShellTimeout != 180 || c.Permissions.Mode != "allow" || len(c.Permissions.AllowPaths) != 0 {
		t.Fatalf("défauts outils et permissions : %+v", c)
	}
}

func TestPermissionsAndToolKeys(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[chat]\nmax_tokens = 4096\ndeferred_tools = true\n"+
		"[tools]\nshell_timeout = 2\n[permissions]\nmode = \"allowlist\"\nallow_paths = [\"src\"]\nallow_commands = [\"git status\"]\n"+
		"deny_commands = [\"curl\"]\ndeny_paths = [\"secrets\"]\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	p := c.Permissions
	if c.MaxTokens != 4096 || !c.DeferredTools || c.ShellTimeout != 2 || p.Mode != "allowlist" ||
		p.AllowPaths[0] != "src" || p.AllowCommands[0] != "git status" || p.DenyCommands[0] != "curl" || p.DenyPaths[0] != "secrets" {
		t.Fatalf("%+v", c)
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
