package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	if len(c.Enabled) != 29 || c.Enabled[0] != "find_files" || c.Enabled[28] != "use_skill" || !slices.Contains(c.Enabled, "run_python") {
		t.Fatalf("outils : %v", c.Enabled)
	}
	if c.MaxTokens != 8192 || c.DeferredTools || c.ShellTimeout != 180 || c.Permissions.Mode != "allow" || len(c.Permissions.AllowPaths) != 0 || c.Rg != "" {
		t.Fatalf("défauts outils et permissions : %+v", c)
	}
}

func TestPermissionsAndToolKeys(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[chat]\nmax_tokens = 4096\ndeferred_tools = true\n"+
		"[tools]\nshell_timeout = 2\nrg = \"C:/outils/rg.exe\"\n[permissions]\nmode = \"allowlist\"\nallow_paths = [\"src\"]\nallow_commands = [\"git status\"]\n"+
		"deny_commands = [\"curl\"]\ndeny_paths = [\"secrets\"]\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	p := c.Permissions
	if c.MaxTokens != 4096 || !c.DeferredTools || c.ShellTimeout != 2 || c.Rg != "C:/outils/rg.exe" || p.Mode != "allowlist" ||
		p.AllowPaths[0] != "src" || p.AllowCommands[0] != "git status" || p.DenyCommands[0] != "curl" || p.DenyPaths[0] != "secrets" {
		t.Fatalf("%+v", c)
	}
}

// CFG-05 et clés des sessions, de l'identité et de la réflexion.
// CFG-07, 05-configuration.md : cache KV, maintien au chaud, skills utilisateur.
func TestCacheKeys(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c.SlotKV || c.HotResume || c.RestoreSafe || !c.KeepWarmEnabled || c.KeepWarmInterval != 150 || c.UserSkillsDir != "var/skills_user" {
		t.Fatalf("défauts : %+v", c)
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[server]\nhot_resume = true\n[chat]\nkeepwarm_enabled = false\nkeepwarm_interval = 45\n")
	if c, _ = Load(root); !c.HotResume || c.KeepWarmEnabled || c.KeepWarmInterval != 45 {
		t.Fatalf("surcharge : %+v", c)
	}
}

func TestSessionKeys(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c.HistoryPath != "var/conversation.json" || c.IdentityMaxTokens != 1200 || c.ProjectMaxTokens != 600 ||
		c.LearnedSkillsDir != "var/skills_learned" || !c.ReflectEnabled || c.ReflectMinActions != 1 ||
		c.Memory.SoulPath != "var/identity/SOUL.md" || c.Memory.UserPath != "var/identity/USER.md" || c.Memory.MemoryMDPath != "var/identity/MEMORY.md" {
		t.Fatalf("défauts : %+v", c)
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[chat]\nhistory_path = \"D:/data/conv.json\"\nreflect_enabled = false\nkeep_recent_messages = 10\n")
	c, _ = Load(root)
	if c.HistoryPath != "D:/data/conv.json" || c.ReflectEnabled || c.KeepRecentMessages != 10 {
		t.Fatalf("surcharge : %+v", c)
	}
	if c, _ = Load(t.TempDir()); c.KeepRecentMessages != 6 {
		t.Fatalf("keep_recent_messages par défaut : %d", c.KeepRecentMessages)
	}
}

// CFG-13 : les deux couches brutes, pour la provenance d'une valeur dans la console.
func TestLayers(t *testing.T) {
	root := t.TempDir()
	def, loc, err := Layers(root)
	if err != nil || loc != nil || table(def, "chat")["max_tokens"] != int64(8192) || table(def, "web_search")["max_results"] != int64(5) {
		t.Fatalf("sans local.toml : %v %v %v", err, loc, def)
	}
	writeFile(t, LocalPath(root), "[server]\nport = 8081\n")
	if _, loc, err = Layers(root); err != nil || table(loc, "server")["port"] != int64(8081) {
		t.Fatalf("local.toml : %v %v", err, loc)
	}
	writeFile(t, LocalPath(root), "[server\n")
	if _, _, err = Layers(root); err == nil {
		t.Fatal("TOML invalide accepté")
	}
}

// EXT-02, EXT-12, MOD-38 : clés des extensions, défauts de Loom.
func TestExtensionKeys(t *testing.T) {
	c, _ := Load(t.TempDir())
	if c.SkillsDir != "var/skills" || c.UserSkillsDir != "var/skills_user" || c.PluginsRoot != "var/plugins" || len(c.DispatchModels) != 0 {
		t.Fatalf("défauts : %+v", c)
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[chat]\ndispatch_models = [\"a\", \"b\"]\n")
	if c, _ = Load(root); len(c.DispatchModels) != 2 || c.DispatchModels[1] != "b" {
		t.Fatalf("surcharge : %v", c.DispatchModels)
	}
}

// EXT-21, EXT-28, CFG-11 : serveurs MCP, déclaration fautive = refus de démarrer ; un
// serveur http activé est gardé (url, headers) pour être signalé indisponible.
func TestMCPServers(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[[mcp_servers]]\nname = \"a\"\ncommand = \"srv\"\nargs = [\"-x\"]\n"+
		"env = { K = \"v\" }\ntimeout_s = 0.01\ndanger_override = false\n[[mcp_servers]]\nname = \"off\"\nenabled = false\ntransport = \"http\"\nurl = \"http://x\"\n"+
		"[[mcp_servers]]\nname = \"h\"\ntransport = \" HTTP \"\nurl = \"http://h/mcp\"\nheaders = { Authorization = \"Bearer k\" }\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.MCPServers) != 2 {
		t.Fatalf("serveurs : %+v", c.MCPServers)
	}
	s := c.MCPServers[0]
	if s.Name != "a" || s.Transport != "stdio" || s.Command != "srv" || s.Args[0] != "-x" || s.Env["K"] != "v" || s.TimeoutS != 0.1 || !s.Trusted {
		t.Fatalf("serveur : %+v", s)
	}
	if h := c.MCPServers[1]; h.Name != "h" || h.Transport != "http" || h.URL != "http://h/mcp" || h.Headers["Authorization"] != "Bearer k" || h.Trusted {
		t.Fatalf("serveur http : %+v", h)
	}
	if c, _ = Load(t.TempDir()); len(c.MCPServers) != 0 {
		t.Fatal("serveur par défaut")
	}
	for body, want := range map[string]string{
		"[[mcp_servers]]\ncommand = \"x\"\n": "mcp_servers: champ 'name' obligatoire",
		"[[mcp_servers]]\nname = \"a\"\ncommand = \"x\"\n[[mcp_servers]]\nname = \"a\"\ncommand = \"y\"\n": "mcp_servers: chaque 'name' doit être unique",
		"[[mcp_servers]]\nname = \"a\"\ntransport = \"ws\"\n":                                              "serveur MCP 'a' : transport attendu 'stdio' ou 'http'",
		"[[mcp_servers]]\nname = \"a\"\ntransport = \"stdio\"\n":                                           "serveur MCP 'a' : champ 'command' obligatoire",
		"[[mcp_servers]]\nname = \"a\"\ntransport = \"http\"\n":                                            "serveur MCP 'a' : champ 'url' obligatoire",
	} {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "config", "local.toml"), body)
		if _, err := Load(root); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q : %v", body, err)
		}
	}
}

// CFG-09 : fenêtre d'application liée (WEB-02), coupée par défaut.
func TestAppWindowKeys(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c.AppWindow || c.Browser != "" {
		t.Fatalf("défauts : app_window=%v browser=%q", c.AppWindow, c.Browser)
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[chat]\napp_window = true\nbrowser = '%LOCALAPPDATA%\\b.exe'\n")
	if c, err = Load(root); err != nil {
		t.Fatal(err)
	}
	if !c.AppWindow || c.Browser != `%LOCALAPPDATA%\b.exe` {
		t.Fatalf("lu : app_window=%v browser=%q", c.AppWindow, c.Browser)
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

// CFG-04 : seules les clés retenues de [remote] servent de base ; api_key_env est ignoré.
func TestRemoteBaseKeepsOnlyRetainedKeys(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GOLOOM_TEST_KEY", "fuite")
	writeFile(t, filepath.Join(root, "config", "local.toml"),
		"[remote]\nbase_url = \"http://commun/v1\"\napi_key_env = \"GOLOOM_TEST_KEY\"\nmax_tokens = 8192\n")
	writeFile(t, filepath.Join(root, "models", "remote", "a", "model.toml"), "model = \"x\"\n")
	writeFile(t, filepath.Join(root, "models", "remote", "b", "model.toml"), "model = \"y\"\napi_key_env = \"GOLOOM_TEST_KEY\"\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Remotes) != 2 {
		t.Fatalf("distants : %+v", c.Remotes)
	}
	a, b := c.Remotes[0], c.Remotes[1]
	if a.BaseURL != "http://commun/v1" || a.MaxTokens != 8192 || a.APIKey != "" {
		t.Fatalf("a : %+v", a)
	}
	if b.APIKey != "fuite" { // posé dans son model.toml : honoré
		t.Fatalf("b : %+v", b)
	}
}

func TestWebSearchAndMemoryKeys(t *testing.T) {
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, me := c.WebSearch, c.Memory
	if ws.Backend != "auto" || ws.SearxngURL != "" || ws.MaxResults != 5 || ws.HTTPTimeout != 6 || ws.FetchPages ||
		ws.MaxCharsPerPage != 4000 || ws.FetchMaxBytes != 5000000 || ws.FetchTotalTimeout != 60 {
		t.Fatalf("[web_search] défauts : %+v", ws)
	}
	if me.Provider != "local" || me.DBPath != "var/memory/memory.db" || me.SoulPath != "var/identity/SOUL.md" ||
		me.UserPath != "var/identity/USER.md" || me.MemoryMDPath != "var/identity/MEMORY.md" ||
		!me.RecallSummarize || me.RecallSummarizeThreshold != 5 {
		t.Fatalf("[memory] défauts : %+v", me)
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[web_search]\nsearxng_url = \"http://127.0.0.1:8890\"\n"+
		"fetch_pages = true\nfetch_max_bytes = 1000\nmax_results = 3\n[memory]\nrecall_summarize = false\ndb_path = \"m.db\"\n")
	if c, err = Load(root); err != nil {
		t.Fatal(err)
	}
	if c.WebSearch.SearxngURL != "http://127.0.0.1:8890" || !c.WebSearch.FetchPages || c.WebSearch.FetchMaxBytes != 1000 ||
		c.WebSearch.MaxResults != 3 || c.WebSearch.HTTPTimeout != 6 || c.Memory.RecallSummarize || c.Memory.DBPath != "m.db" {
		t.Fatalf("surcharge : %+v %+v", c.WebSearch, c.Memory)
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
