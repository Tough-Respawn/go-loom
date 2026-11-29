package config

import (
	"path/filepath"
	"testing"
)

func TestProfileFixes(t *testing.T) {
	r1, r2 := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(r1, "local", "text", "q", "profile.md"), "---\nfixes:\n  normalize_quotes: true\n  inconnu: true\n---\nTexte jamais injecté.\n")
	writeFile(t, filepath.Join(r2, "remote", "d", "profile.md"), "---\nfixes:\n  normalize_dashes: YES\n  normalize_quotes: false\n---\n")
	writeFile(t, filepath.Join(r2, "local", "text", "q", "profile.md"), "---\nfixes:\n  normalize_dashes: on\n---\n")
	roots := []string{r1, r2}

	q := LoadFixes(roots, "q") // première racine gagne
	if !q.Quotes || q.Dashes {
		t.Fatalf("q : %+v", q)
	}
	d := LoadFixes(roots, "d")
	if d.Quotes || !d.Dashes {
		t.Fatalf("d : %+v", d)
	}
	if none := LoadFixes(roots, "absent"); none.Quotes || none.Dashes {
		t.Fatalf("absent : %+v", none)
	}

	code := q.ToolArgs("write_file", map[string]any{"path": "t.py", "content": "a = “x’”"})
	if code["content"] != `a = "x'"` {
		t.Fatalf("t.py : %q", code["content"])
	}
	prose := q.ToolArgs("write_file", map[string]any{"path": "t.MD", "content": "a = “x”"})
	if prose["content"] != "a = “x”" {
		t.Fatalf("t.md : %q", prose["content"])
	}
	edit := q.ToolArgs("edit_file", map[string]any{"path": "t.go", "old_string": "‘a’", "new_string": "“b”"})
	if edit["old_string"] != "'a'" || edit["new_string"] != `"b"` {
		t.Fatalf("edit_file : %v", edit)
	}
	if other := q.ToolArgs("run_shell", map[string]any{"command": "“x”"}); other["command"] != "“x”" {
		t.Fatalf("outil hors écriture : %v", other)
	}
	if got := d.Text("a — b – c “d”"); got != "a - b - c “d”" {
		t.Fatalf("texte streamé : %q", got)
	}
}
