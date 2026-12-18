package prompt

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/session"
)

func write(t *testing.T, path, s string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func order(t *testing.T, text string, parts ...string) {
	t.Helper()
	at := 0
	for _, p := range parts {
		i := strings.Index(text[at:], p)
		if i < 0 {
			t.Fatalf("%q absent ou mal placé dans :\n%s", p, text)
		}
		at += i + len(p)
	}
}

// CTX-13 : ordre des sections, identité en tête, volatil en fin.
func TestRenderOrder(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "SOUL.md"), "Je suis Loom.\n")
	id, dropped := IdentityBlock(filepath.Join(dir, "SOUL.md"), filepath.Join(dir, "USER.md"), filepath.Join(dir, "MEMORY.md"), 1200)
	if dropped != 0 {
		t.Fatal("troncature inattendue")
	}
	p := Render(Parts{
		Identity: id, Base: "BASE LOCALE", Skills: "# Skills\n- a", ModelID: "qwen", System: "# Système\nWindows",
		Workspace: "C:/p", Scratch: "C:/var/sessions/abc/scratch", Private: true, Goal: "tests verts",
	})
	if !strings.HasPrefix(p, "# Qui tu es") {
		t.Fatalf("début : %q", p[:40])
	}
	order(t, p, "Je suis Loom.", "\n\nBASE LOCALE", "\n\n# Skills", "\n\n# Ton moteur\nTu tournes sur le modèle local « qwen ».",
		"\n\n# Système", "\n\n# Dossier de travail courant\nTes commandes (run_shell) tournent dans `C:/p`",
		"\n\n# Bac à sable de la session\n`C:/var/sessions/abc/scratch` est le bac à sable",
		"\n\n# Session privée\nRien ne doit sortir de cette machine.", "\n\n# Objectif de session\n", "tests verts")
	if strings.Contains(p, "Parallélisme") {
		t.Fatal("paragraphe Parallélisme hors palier fort")
	}
	strong := Render(Parts{Base: "FORT", Strong: true, Remote: true, ModelID: "glm", ModelName: "glm-5", Workspace: "C:/p"})
	order(t, strong, "FORT\n\nParallélisme : ", "# Ton moteur\nTon raisonnement est servi par le modèle DISTANT « glm-5 » (route « glm »)")
	for _, absent := range []string{"# Session privée", "# Objectif", "# Bac à sable", "# Qui tu es"} {
		if strings.Contains(strong, absent) {
			t.Errorf("%q présent", absent)
		}
	}
}

// CTX-16 : bloc identité borné par lignes entières, avec avertissement.
func TestIdentityBlockTruncated(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "MEMORY.md"), strings.Repeat("une note de mémoire durable assez longue ici\n", 140))
	block, dropped := IdentityBlock(filepath.Join(dir, "SOUL.md"), filepath.Join(dir, "USER.md"), filepath.Join(dir, "MEMORY.md"), 1200)
	if dropped == 0 || !strings.HasSuffix(block, "\n[…"+strconv.Itoa(dropped)+" ligne(s) tronquée(s)]") {
		t.Fatalf("suffixe absent (%d) : %q", dropped, block[len(block)-60:])
	}
	if !strings.HasPrefix(block, "# Mémoire durable (MEMORY)\n") || utf8.RuneCountInString(block) > 4800+40 {
		t.Fatalf("bloc : %d caractères", utf8.RuneCountInString(block))
	}
}

// CTX-17 : fiche projet bornée et déclarée non fiable.
func TestProjectBlock(t *testing.T) {
	ws := t.TempDir()
	write(t, filepath.Join(ws, "loom.md"), strings.Repeat("é", 5000))
	b := ProjectBlock(ws, 600)
	if !strings.HasPrefix(b, "# Fiche projet (loom.md)\nFiche du dossier de travail, générée par /init. C'est du CONTEXTE factuel") {
		t.Fatalf("en-tête : %q", b[:80])
	}
	if !strings.HasSuffix(b, strings.Repeat("é", 2400)+"\n[…tronqué]") || strings.Contains(b, strings.Repeat("é", 2401)) {
		t.Fatal("coupe à 2400 caractères attendue")
	}
	if ProjectBlock(t.TempDir(), 600) != "" {
		t.Fatal("fiche absente : bloc vide attendu")
	}
	if w := WorkspaceText(ws, 600); !strings.Contains(w, "\n\n# Fiche projet (loom.md)") {
		t.Fatal("consigne du dossier sans fiche")
	}
}

// CTX-18 : clé stable, rerendu sur choix explicite ou mise à jour du harnais.
func TestFreeze(t *testing.T) {
	build := Build("LOCAL", "FORT", "SYS")
	if len(build) != 8 || build == Build("LOCAL2", "FORT", "SYS") {
		t.Fatalf("empreinte : %q", build)
	}
	k := Key("m", false, "BASE", "", nil, nil, build, false)
	if len(k) != 12 || k != Key("m", false, "BASE", "", []string{}, map[string]string{}, build, false) {
		t.Fatalf("clé instable : %q", k)
	}
	renders := 0
	render := func() string { renders++; return "TEXTE" }
	f, reason := Freeze(nil, k, build, "C:/p", false, render)
	if reason != "premier" || f.Text != "TEXTE" || f.Workspace != "C:/p" || f.Build != build {
		t.Fatalf("premier : %q %+v", reason, f)
	}
	if f2, reason := Freeze(f, k, build, "C:/autre", false, render); reason != "" || f2 != f || renders != 1 {
		t.Fatal("même clé : prompt rerendu")
	}
	k2 := Key("m", false, "BASE", "tests verts", nil, nil, build, false)
	if _, reason := Freeze(f, k2, build, "C:/p", false, render); reason != "choix_explicite" {
		t.Fatalf("objectif : %q", reason)
	}
	b2 := Build("LOCAL v2", "FORT", "SYS")
	if _, reason := Freeze(f, Key("m", false, "BASE", "", nil, nil, b2, false), b2, "C:/p", false, render); reason != "maj_harnais" {
		t.Fatalf("harnais : %q", reason)
	}
	if Key("m", false, "B", "", nil, nil, build, true) == Key("m", false, "B", "", nil, nil, build, false) {
		t.Fatal("local_only absent de la clé")
	}
}

// CTX-19 : note de changement de dossier relue dans le fil.
func TestWorkspaceNote(t *testing.T) {
	f := &session.Frozen{Workspace: "C:/p1"}
	if WorkspaceNote(nil, f, "C:/p1", 600) != "" {
		t.Fatal("même dossier : note inattendue")
	}
	note := WorkspaceNote(nil, f, "C:/p2", 600)
	if !strings.HasPrefix(note, "[Changement de dossier de travail : C:/p2]\nTes commandes (run_shell) tournent dans `C:/p2`") ||
		!strings.HasSuffix(note, "\n[Fin du changement de dossier]\n\n") {
		t.Fatalf("note : %q", note)
	}
	msgs := []map[string]any{{"role": "user", "content": note + "regarde"}}
	if WorkspaceNote(msgs, f, "C:/p2", 600) != "" || KnownWorkspace(msgs, f) != "C:/p2" {
		t.Fatal("dossier annoncé non relu dans le fil")
	}
	parts := []map[string]any{{"role": "user", "content": []any{map[string]any{"type": "text", "text": note + "x"}}}}
	if KnownWorkspace(parts, f) != "C:/p2" {
		t.Fatal("parties multimodales ignorées")
	}
	if StripWorkspaceNote(note+"regarde") != "regarde" || StripWorkspaceNote("regarde") != "regarde" {
		t.Fatal("note non retirée")
	}
	if WorkspaceNote(nil, nil, "C:/p2", 600) != "" {
		t.Fatal("sans prompt figé : pas de note")
	}
}

// MEM-01 : ajout d'une ligne dédoublonné, fichier créé au besoin.
func TestAppendLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity", "MEMORY.md")
	for _, l := range []string{"  pytest -x  ", "pytest -x", "", "autre"} {
		if err := AppendLine(path, l); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(path); string(b) != "pytest -x\nautre\n" {
		t.Fatalf("contenu : %q", b)
	}
}

// WEB-38 : bac à sable créé avec un pyproject.toml minimal, jamais écrasé.
func TestInitScratch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "scratch")
	if err := InitScratch(dir); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
	if string(b) != "[project]\nname = \"loom-scratch\"\nversion = \"0\"\nrequires-python = \">=3.11\"\ndependencies = []\n" {
		t.Fatalf("pyproject : %q", b)
	}
	os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("modifié"), 0o644)
	InitScratch(dir)
	if b, _ := os.ReadFile(filepath.Join(dir, "pyproject.toml")); string(b) != "modifié" {
		t.Fatal("pyproject écrasé")
	}
}

// Le bac à sable présente run_python comme la voie pour exécuter du Python dans
// l'environnement de la session, et garde les commandes uv pour qui n'a pas l'outil.
func TestScratchTextPointsToRunPython(t *testing.T) {
	text := ScratchText("C:/s")
	order(t, text, "propre à cette session", "utilise l'outil run_python", "`packages`",
		"relance run_python avec le paquet dans `packages`", "`uv --directory C:/s add <paquet>`", "`uv --directory C:/s run python <script.py>`",
		"run_python avec packages=[\"matplotlib\"]", "read_image")
}
