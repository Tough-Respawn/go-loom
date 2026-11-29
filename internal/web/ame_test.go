package web

import (
	"bytes"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// soulOptions : racines de l'Âme sous le dossier des sessions de testOptions.
func soulOptions(t *testing.T, fake *fakellm.Server) Options {
	o := testOptions(t, fake)
	v := filepath.Dir(o.SessionsDir)
	o.MemoryDB = filepath.Join(v, "memory", "memory.db")
	o.IdentitySoul, o.IdentityUser, o.IdentityMemory = filepath.Join(v, "identity", "SOUL.md"), filepath.Join(v, "identity", "USER.md"), filepath.Join(v, "identity", "MEMORY.md")
	o.LearnedSkillsDir, o.UserSkillsDir = filepath.Join(v, "skills_learned"), filepath.Join(v, "skills_user")
	return o
}

// WEB-44 : force d'une phrase, génération.
func TestSoulPassphrase(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	h := New(soulOptions(t, fake))
	if r := decodeJSON(t, post(h, "/soul/passphrase/check", url.Values{"passphrase": {"azerty"}})); r["ok"] != false || r["score"] != 0.0 ||
		r["crack_display"] != "less than a second" {
		t.Fatalf("azerty : %v", r)
	}
	if r := decodeJSON(t, post(h, "/soul/passphrase/check", nil)); r["ok"] != false || r["crack_display"] != "" {
		t.Fatalf("vide : %v", r)
	}
	p := decodeJSON(t, post(h, "/soul/passphrase/generate", nil))["passphrase"].(string)
	if len(strings.Split(p, "-")) != 5 || decodeJSON(t, post(h, "/soul/passphrase/check", url.Values{"passphrase": {p}}))["ok"] != true {
		t.Fatalf("phrase générée : %q", p)
	}
}

// WEB-45, WEB-46, WEB-30 : export puis réimport par les routes.
func TestSoulExportImportRoutes(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := soulOptions(t, fake)
	os.MkdirAll(filepath.Join(o.LearnedSkillsDir, "pytest"), 0o755)
	os.WriteFile(filepath.Join(o.LearnedSkillsDir, "pytest", "SKILL.md"), []byte("corps"), 0o644)
	h := New(o)
	id := newSession(t, h, url.Values{"title": {"Budget"}})["id"].(string)
	events(t, serve(h, chatReq(url.Values{"message": {"x"}, "session_id": {id}})))
	list := decodeJSON(t, get(h, "/soul/sessions"))["sessions"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["title"] != "Budget" {
		t.Fatalf("/soul/sessions : %v", list)
	}

	dest := t.TempDir()
	pass := decodeJSON(t, post(h, "/soul/passphrase/generate", nil))["passphrase"].(string)
	if r := post(h, "/soul/export", url.Values{"passphrase": {"azerty"}, "session_ids": {id}, "dest_dir": {dest}}); r.Code != 400 ||
		decodeJSON(t, r)["error"] != "passphrase trop faible (score zxcvbn < 3)" {
		t.Fatalf("phrase faible : %d %q", r.Code, r.Body.String())
	}
	if r := post(h, "/soul/export", url.Values{"passphrase": {pass}, "session_ids": {id}, "dest_dir": {filepath.Join(dest, "x")}}); r.Code != 400 ||
		!strings.HasPrefix(decodeJSON(t, r)["error"].(string), "dossier de destination introuvable") {
		t.Fatalf("dossier absent : %d %q", r.Code, r.Body.String())
	}
	exp := decodeJSON(t, post(h, "/soul/export", url.Values{"passphrase": {pass}, "session_ids": {id + ",000000000000"}, "dest_dir": {dest}}))
	if exp["sessions"] != 1.0 || exp["size"].(float64) <= 0 {
		t.Fatalf("export : %v", exp)
	}
	blob, _ := os.ReadFile(exp["path"].(string))
	if !bytes.HasPrefix(blob, []byte("LOOMSOUL1")) {
		t.Fatal("en-tête LOOMSOUL1 absent")
	}

	// Modification locale après l'export : la réimporter ne l'écrase pas.
	events(t, serve(h, chatReq(url.Values{"message": {"modif locale"}, "session_id": {id}})))
	if r := post(h, "/soul/import", url.Values{"file": {exp["path"].(string)}, "passphrase": {"faux"}}); r.Code != 400 ||
		decodeJSON(t, r)["error"] != "passphrase incorrecte ou fichier corrompu" {
		t.Fatalf("mauvaise phrase : %d %q", r.Code, r.Body.String())
	}
	rep := decodeJSON(t, post(h, "/soul/import", url.Values{"file": {exp["path"].(string)}, "passphrase": {pass}}))["report"].(map[string]any)
	if rep["sessions"].(map[string]any)["ignorees"] != 1.0 || rep["skills_learned"].(map[string]any)["ignores"] != 1.0 {
		t.Fatalf("rapport : %v", rep)
	}
	if ms := messages(t, o, id); len(ms) != 4 {
		t.Fatalf("modification locale perdue : %v", ms)
	}
	entries, _ := os.ReadDir(o.LearnedSkillsDir)
	if len(entries) != 1 {
		t.Fatalf("skill -importe créé : %v", entries)
	}

	// Machine vierge : la session arrive et se relit depuis le disque.
	o2 := soulOptions(t, fake)
	h2 := New(o2)
	rep2 := decodeJSON(t, post(h2, "/soul/import", url.Values{"file": {exp["path"].(string)}, "passphrase": {pass}}))["report"].(map[string]any)
	if rep2["sessions"].(map[string]any)["ajoutees"] != 1.0 {
		t.Fatalf("import vierge : %v", rep2)
	}
	if st := decodeJSON(t, get(h2, "/session_state?id="+id)); st["title"] != "Budget" {
		t.Fatalf("session importée : %v", st)
	}
	if r := post(h2, "/soul/import", url.Values{"file": {filepath.Join(dest, "absent.soul")}, "passphrase": {pass}}); r.Code != 400 ||
		!strings.HasPrefix(decodeJSON(t, r)["error"].(string), "fichier introuvable") {
		t.Fatalf("fichier absent : %d", r.Code)
	}
}

// WEB-46 : import refusé pendant une génération, sessions en mémoire rechargées.
func TestSoulImportBusyAndReload(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := soulOptions(t, fake)
	h := New(o)
	id := newSession(t, h, url.Values{"title": {"Avant"}})["id"].(string)
	pass := "Loom-soul-test-phrase-tres-longue-2026"
	exp := decodeJSON(t, post(h, "/soul/export", url.Values{"passphrase": {pass}, "session_ids": {id}, "dest_dir": {t.TempDir()}}))
	// La session de l'archive est plus récente que la copie locale, qui est en mémoire.
	path := filepath.Join(o.SessionsDir, id, "session.json")
	raw, _ := os.ReadFile(path)
	os.WriteFile(path, bytes.Replace(raw, []byte(`"updated_at": "20`), []byte(`"updated_at": "19`), 1), 0o644)
	h.(*server).get(id).s.Title = "Périmé en mémoire"

	l := h.(*server).get(id)
	l.tryLock()
	if r := post(h, "/soul/import", url.Values{"file": {exp["path"].(string)}, "passphrase": {pass}}); r.Code != 409 ||
		!strings.HasPrefix(decodeJSON(t, r)["error"].(string), "génération en cours") {
		t.Fatalf("pendant une génération : %d %q", r.Code, r.Body.String())
	}
	l.unlock()
	rep := decodeJSON(t, post(h, "/soul/import", url.Values{"file": {exp["path"].(string)}, "passphrase": {pass}}))["report"].(map[string]any)
	if rep["sessions"].(map[string]any)["remplacees"] != 1.0 {
		t.Fatalf("rapport : %v", rep)
	}
	if st := decodeJSON(t, get(h, "/session_state?id="+id)); st["title"] != "Avant" {
		t.Fatalf("session non rechargée depuis le disque : %v", st["title"])
	}
}
