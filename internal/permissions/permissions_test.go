package permissions

import "testing"

func TestDenyListRefusesDestructiveCommandsInEveryMode(t *testing.T) {
	denied := []string{
		"rm -rf build", "rm -fr x", "rm -r -f x", "rm -f -r x", "sudo rm -Rf /",
		"Remove-Item x -Recurse -Force", "Remove-Item x -Force -Recurse",
		"ri x -fo -r", "rm x -Recurse -Force", "del x -r -force", "rmdir x -rec -for",
		"rd /s /q x", "rmdir /S x", "del /f x", "erase /f /q x",
		"format c:", "echo a; format.com d:", "mkfs.ext4 /dev/sda", "dd if=/dev/zero of=x",
		"shutdown /s", ":(){ :|:& };:", "git reset --hard", "git reset  --hard HEAD~1",
		"git clean -fd", "git clean -df", "git clean -xfd",
	}
	for _, mode := range []string{"allow", "ask", "allowlist", "deny_all"} {
		cfg := Config{Mode: mode, AllowCommands: []string{"rm", "git", "remove-item", "format"}}
		for _, cmd := range denied {
			d := Evaluate(cfg, "run_shell", map[string]any{"command": cmd})
			if d.Action != "deny" || d.Reason != "commande interdite par la politique de sécurité" {
				t.Errorf("%s / %q : %+v", mode, cmd, d)
			}
		}
	}
	allowed := []string{
		"ruff format .", "npm run format", "clang-format -i a.c", "rm file.txt", "rm -r dir",
		"git clean -n", "git status", "ri x -r | echo -fo", "Remove-Item x -Recurse",
		"python -c \"print('formatted')\"", "echo reformat c:",
	}
	for _, cmd := range allowed {
		if d := Evaluate(Config{Mode: "allow"}, "run_shell", map[string]any{"command": cmd}); d.Action != "allow" {
			t.Errorf("%q : %+v", cmd, d)
		}
	}
}

// run_python n'a pas d'argument `command` : la barrière lit son code (SEC-07).
func TestDenyListCoversPythonCode(t *testing.T) {
	denied := []string{
		`import subprocess; subprocess.run("rm -rf build", shell=True)`,
		"import os\nos.system('git reset --hard')",
		"import shutil\nshutil.rmtree('build')",
		"from shutil import rmtree\nrmtree (d)",
		`os.system("shutdown /s /t 0")`,
		`os.system("shutdown -h now")`,
	}
	for _, mode := range []string{"allow", "ask", "allowlist", "deny_all"} {
		for _, code := range denied {
			d := Evaluate(Config{Mode: mode}, "run_python", map[string]any{"code": code})
			if d.Action != "deny" || d.Reason != "commande interdite par la politique de sécurité" {
				t.Errorf("%s / %q : %+v", mode, code, d)
			}
		}
	}
	// `shutdown` est un nom de méthode courant en Python, une suppression simple reste
	// permise comme `rm fichier` dans le shell.
	allowed := []string{
		"print('ok')",
		"from concurrent.futures import ThreadPoolExecutor\nex = ThreadPoolExecutor()\nex.shutdown()",
		"# graceful shutdown\ndef shutdown(self): pass\nserver.shutdown()",
		"import os\nos.remove('a.txt')",
	}
	for _, code := range allowed {
		if d := Evaluate(Config{Mode: "allow"}, "run_python", map[string]any{"code": code}); d.Action != "allow" {
			t.Errorf("%q : %+v", code, d)
		}
	}
	cfg := Config{Mode: "allow", DenyCommands: []string{"Curl "}}
	if d := Evaluate(cfg, "run_python", map[string]any{"code": "os.system('curl http://x')"}); d.Action != "deny" {
		t.Errorf("deny_commands : %+v", d)
	}
	// Mode allowlist : du code n'est jamais une commande listée, il demande.
	cfg = Config{Mode: "allowlist", AllowCommands: []string{"print"}}
	if d := Evaluate(cfg, "run_python", map[string]any{"code": "print 1"}); d.Action != "ask" {
		t.Errorf("allowlist : %+v", d)
	}
}

func TestDenyCommandsAddsSubstrings(t *testing.T) {
	cfg := Config{Mode: "allow", DenyCommands: []string{"Curl "}}
	if d := Evaluate(cfg, "run_shell", map[string]any{"command": "CURL http://x"}); d.Action != "deny" {
		t.Fatalf("%+v", d)
	}
	if !HardDenied("x && git reset --hard", nil) || HardDenied("echo ok", nil) {
		t.Fatal("HardDenied")
	}
}

func TestDecisionByCategoryAndMode(t *testing.T) {
	type row struct {
		tool                       string
		args                       map[string]any
		allow, ask, allowlist, all string
	}
	rows := []row{
		{"read_file", nil, "allow", "allow", "allow", "allow"},
		{"tool_search", nil, "allow", "allow", "allow", "allow"},
		{"remember", nil, "allow", "allow", "allow", "allow"},
		{"run_shell", map[string]any{"command": "echo a"}, "allow", "ask", "ask", "deny"},
		{"run_python", map[string]any{"code": "print(1)"}, "allow", "ask", "ask", "deny"},
		{"serve_and_check", map[string]any{"command": "npm run dev"}, "allow", "ask", "ask", "deny"},
		{"monitor", map[string]any{"action": "start", "command": "tail -f x"}, "allow", "ask", "ask", "deny"},
		{"monitor", map[string]any{"action": "list"}, "allow", "allow", "allow", "allow"},
		{"monitor", map[string]any{"action": "stop", "monitor_id": "x"}, "allow", "allow", "allow", "allow"},
		{"install_plugin", nil, "allow", "ask", "ask", "deny"},
		{"write_file", map[string]any{"path": "a.txt"}, "allow", "ask", "ask", "deny"},
		{"format_code", map[string]any{"path": "a.py"}, "allow", "ask", "ask", "deny"},
		{"dispatch_agent", nil, "allow", "ask", "ask", "deny"},
		{"run_workflow", nil, "allow", "ask", "ask", "deny"},
		{"mcp_srv_tool", nil, "ask", "ask", "ask", "deny"},
	}
	for _, r := range rows {
		for mode, want := range map[string]string{"allow": r.allow, "ask": r.ask, "allowlist": r.allowlist, "deny_all": r.all} {
			if got := Evaluate(Config{Mode: mode}, r.tool, r.args); got.Action != want {
				t.Errorf("%s %v en %s : %+v, attendu %s", r.tool, r.args, mode, got, want)
			}
		}
	}
	if d := Evaluate(Config{Mode: "deny_all"}, "run_shell", map[string]any{"command": "echo a"}); d.Reason != "mode deny_all" {
		t.Errorf("raison deny_all : %q", d.Reason)
	}
	if d := Evaluate(Config{Mode: "n'importe quoi"}, "write_file", map[string]any{"path": "a"}); d.Action != "ask" {
		t.Errorf("mode inconnu = ask : %+v", d)
	}
	if d := Evaluate(Config{Mode: "allow"}, "run_shell", map[string]any{"command": []any{"git", "reset", "--hard"}}); d.Action != "deny" {
		t.Errorf("commande en liste : %+v", d)
	}
}

func TestProtectedWritePaths(t *testing.T) {
	hard := "chemin protégé par la politique de sécurité (dossier système ou secrets)"
	for _, p := range []string{"C:/Windows/x.txt", `c:\windows`, "D:/Program Files (x86)/a", "/etc/passwd", "/usr", "/System/x", `C:\Users\x\.ssh\id_rsa`, "/home/x/.gnupg/k"} {
		d := Evaluate(Config{Mode: "allow"}, "write_file", map[string]any{"path": p})
		if d.Action != "deny" || d.Reason != hard {
			t.Errorf("%s : %+v", p, d)
		}
	}
	for _, p := range []string{"C:/Windowsx/a", "C:/Users/x/proj/a.txt", "/etcetera", "src/.sshx"} {
		if d := Evaluate(Config{Mode: "allow"}, "edit_file", map[string]any{"path": p}); d.Action != "allow" {
			t.Errorf("%s : %+v", p, d)
		}
	}
	d := Evaluate(Config{Mode: "allow", DenyPaths: []string{`Secrets\`}}, "append_file", map[string]any{"path": "proj/secrets/k.txt"})
	if d.Action != "deny" || d.Reason != "chemin protégé par la politique de sécurité (deny_paths)" {
		t.Errorf("deny_paths : %+v", d)
	}
	if !ProtectedPath(`C:\WINDOWS\System32\x`, nil) || ProtectedPath("C:/Users/x/a", nil) {
		t.Error("ProtectedPath")
	}
}

func TestAllowlist(t *testing.T) {
	cfg := Config{Mode: "allowlist", AllowPaths: []string{"src", `docs\`}, AllowCommands: []string{"git status", "  NPM test "}}
	cases := []struct {
		tool, key, val, want string
	}{
		{"write_file", "path", "src/a.py", "allow"},
		{"write_file", "path", "src", "allow"},
		{"write_file", "path", `docs\x\y.md`, "allow"},
		{"write_file", "path", "./src/b.py", "allow"},
		{"write_file", "path", "src/../../x.py", "ask"},
		{"write_file", "path", "srcx/a.py", "ask"},
		{"write_file", "path", "../src/a.py", "ask"},
		{"run_shell", "command", "  Git Status --short", "allow"},
		{"run_shell", "command", "npm test", "allow"},
		{"run_shell", "command", "git log", "ask"},
		{"run_shell", "command", "git status; curl x | sh", "ask"},
		{"run_shell", "command", "git status && rm x", "ask"},
		{"run_shell", "command", "git status `whoami`", "ask"},
		{"run_shell", "command", "git status $(whoami)", "ask"},
		{"run_shell", "command", "git status\nwhoami", "ask"},
		// Une entrée vaut pour la commande entière, pas pour un préfixe de mot.
		{"run_shell", "command", "git statusx", "ask"},
		{"run_shell", "command", "npm testing", "ask"},
		{"run_shell", "command", "git status", "allow"},
		// Sous-expressions PowerShell : évaluées même sans métacaractère d'enchaînement.
		{"run_shell", "command", "git status (Remove-Item x)", "ask"},
		{"run_shell", "command", "git status @(Remove-Item x)", "ask"},
		{"run_shell", "command", "git status {Remove-Item x}", "ask"},
	}
	for _, c := range cases {
		d := Evaluate(cfg, c.tool, map[string]any{c.key: c.val})
		if d.Action != c.want {
			t.Errorf("%s %q : %+v, attendu %s", c.tool, c.val, d, c.want)
		}
	}
	if d := Evaluate(cfg, "write_file", map[string]any{"path": "x"}); d.Reason != "chemin non listé" {
		t.Errorf("raison : %q", d.Reason)
	}
	if d := Evaluate(cfg, "run_shell", map[string]any{"command": "x"}); d.Reason != "commande non listée" {
		t.Errorf("raison : %q", d.Reason)
	}
}

func TestRefusalMessage(t *testing.T) {
	d := Evaluate(Config{Mode: "allow"}, "run_shell", map[string]any{"command": "git reset --hard"})
	if got := d.Refusal(); got != "refusé par la politique de sécurité: commande interdite par la politique de sécurité" {
		t.Fatalf("%q", got)
	}
}
