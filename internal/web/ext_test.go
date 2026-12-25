package web

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/skills"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// skillOptions : options de test avec un store de skills et use_skill dans les outils.
func skillOptions(t *testing.T, fake *fakellm.Server) (Options, *skills.Store) {
	o := testOptions(t, fake)
	d := t.TempDir()
	st := &skills.Store{LoomDir: filepath.Join(d, "loom"), UserDir: filepath.Join(d, "user"), LearnedDir: filepath.Join(d, "learned")}
	if err := st.Materialize(); err != nil {
		t.Fatal(err)
	}
	o.SkillStore, o.Skills, o.SkillNames = st, st.Catalog, st.Names
	o.NewTools = func(env ToolEnv) *tools.Registry {
		active := func() []skills.Skill { return skills.Effective(st.All(), env.DisabledSkills, env.SkillOverrides) }
		return tools.NewRegistry(tools.ListDir(env.Workspace), skills.UseSkill(active, []string{"list_dir", "use_skill"}))
	}
	return o, st
}

// WEB-30 : la page embarque les outils proposés, les outils actifs et les skills de la
// session focus (plugins compris, `enabled` selon ses skills désactivés, `has_override`).
func TestIndexInitToolsAndSkills(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o, st := skillOptions(t, fake)
	o.Available = []string{"list_dir", "read_file", "install_plugin"}
	md := filepath.Join(t.TempDir(), "s", "SKILL.md")
	os.MkdirAll(filepath.Dir(md), 0o755)
	os.WriteFile(md, []byte("---\ndescription: ps\n---\nb"), 0o644)
	st.Plugins = func() []skills.PluginSkills { return []skills.PluginSkills{{Name: "p", Files: []string{md}}} }
	h := New(o)
	if init := pageInit(t, h); strings.Join(toStrings(init["tools"]), ",") != "list_dir,read_file,install_plugin" ||
		strings.Join(toStrings(init["active_tools"]), ",") != "list_dir,read_file" {
		t.Fatalf("sans session : tools %v, active_tools %v", init["tools"], init["active_tools"])
	}
	newSession(t, h, nil)
	post(h, "/tools", url.Values{"tool": {"read_file"}})
	post(h, "/skills", url.Values{"skill": {"code-review", "p:s"}})
	post(h, "/skill/save", url.Values{"name": {"code-review"}, "body": {"x"}})
	init := pageInit(t, h)
	if strings.Join(toStrings(init["tools"]), ",") != "list_dir,read_file,install_plugin" || strings.Join(toStrings(init["active_tools"]), ",") != "read_file" {
		t.Fatalf("tools %v, active_tools %v", init["tools"], init["active_tools"])
	}
	got := map[string]map[string]any{}
	for _, s := range init["skills"].([]any) {
		m := s.(map[string]any)
		got[m["name"].(string)] = m
	}
	want := map[string]string{"debugging": "loom false false", "code-review": "loom true true", "security-review": "loom false false", "trust-boundary": "loom false false", "p:s": "plugin true false"}
	if len(got) != len(want) {
		t.Fatalf("skills : %v", init["skills"])
	}
	for name, w := range want {
		s := got[name]
		if s == nil || fmt.Sprint(s["origin"], " ", s["enabled"], " ", s["has_override"]) != w {
			t.Errorf("%s : %v, attendu %s", name, s, w)
		}
	}
	if got["p:s"]["description"] != "ps" {
		t.Fatalf("description : %v", got["p:s"])
	}
	if st := decodeJSON(t, get(h, "/session_state?id="+focusID(h))); strings.Join(toStrings(st["disabled_skills"]), ",") != "debugging,security-review,trust-boundary" {
		t.Fatalf("disabled_skills : %v", st["disabled_skills"])
	}
}

// WEB-57, EXT-07, EXT-09 : créer, lire, supprimer.
func TestSkillRoutesCreateGetDelete(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o, st := skillOptions(t, fake)
	h := New(o)
	rec := post(h, "/skill/create", url.Values{"name": {"Mon Skill!"}, "description": {"d"}})
	if got := decodeJSON(t, rec); rec.Code != 200 || got["ok"] != true || got["name"] != "mon-skill" {
		t.Fatalf("création : %d %v", rec.Code, got)
	}
	b, _ := os.ReadFile(filepath.Join(st.UserDir, "mon-skill", "SKILL.md"))
	if !strings.Contains(string(b), "name: mon-skill") {
		t.Fatalf("fichier : %q", b)
	}
	if rec := post(h, "/skill/create", url.Values{"name": {"Mon Skill!"}}); rec.Code != 409 || decodeJSON(t, rec)["error"] != "un skill « mon-skill » existe déjà" {
		t.Fatalf("doublon : %d", rec.Code)
	}
	if rec := post(h, "/skill/create", url.Values{"name": {"a"}}); rec.Code != 400 {
		t.Fatalf("nom court : %d", rec.Code)
	}
	g := decodeJSON(t, get(h, "/skill?name=mon-skill"))
	if g["origin"] != "user" || g["deletable"] != true || g["has_override"] != false || g["editable_on_disk"] != true ||
		g["learned"] != false || g["description"] != "d" || !strings.HasPrefix(g["source"].(string), "---\nname: mon-skill") {
		t.Fatalf("GET /skill : %v", g)
	}
	if rec := get(h, "/skill?name=inconnu"); rec.Code != 404 || decodeJSON(t, rec)["error"] != "skill inconnu : inconnu" {
		t.Fatalf("inconnu : %d", rec.Code)
	}
	rec = post(h, "/skill/delete", url.Values{"name": {"debugging"}})
	if rec.Code != 403 || decodeJSON(t, rec)["error"] != "seuls les skills appris ou ajoutés par l'utilisateur sont supprimables (pour un skill du package ou d'un plugin : décoche-le)" {
		t.Fatalf("suppression d'un skill du package : %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(st.LoomDir, "debugging")); err != nil {
		t.Fatal("skill du package supprimé")
	}
	if rec := post(h, "/skill/delete", url.Values{"name": {"mon-skill"}}); rec.Code != 200 || decodeJSON(t, rec)["ok"] != true {
		t.Fatalf("suppression : %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(st.UserDir, "mon-skill")); !os.IsNotExist(err) {
		t.Fatal("dossier encore présent")
	}
	if rec := post(h, "/skill/delete", url.Values{"name": {"mon-skill"}}); rec.Code != 404 {
		t.Fatalf("suppression d'un inconnu : %d", rec.Code)
	}
}

// EXT-06 : override de session (nom conservé), écriture globale qui l'efface.
func TestSkillSaveScopes(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o, st := skillOptions(t, fake)
	h := New(o)
	override := "---\nname: autre\ndescription: neuve\n---\ncorps"
	rec := post(h, "/skill/save", url.Values{"name": {"debugging"}, "body": {override}})
	if got := decodeJSON(t, rec); got["ok"] != true || got["scope"] != "session" {
		t.Fatalf("save session : %v", got)
	}
	g := decodeJSON(t, get(h, "/skill?name=debugging"))
	if g["has_override"] != true || g["source"] != override || g["name"] != "debugging" {
		t.Fatalf("override : %v", g)
	}
	if conv := conversation(t, o, focusID(h)); conv["skill_overrides"].(map[string]any)["debugging"] != override {
		t.Fatalf("override non persisté : %v", conv["skill_overrides"])
	}
	rec = post(h, "/skill/save", url.Values{"name": {"debugging"}, "body": {"---\nname: debugging\ndescription: globale\n---\nb"}, "scope": {"global"}})
	if got := decodeJSON(t, rec); got["scope"] != "global" {
		t.Fatalf("save global : %v", got)
	}
	if s, _ := st.Find("debugging"); s.Description != "globale" {
		t.Fatalf("fichier non réécrit : %+v", s)
	}
	if g := decodeJSON(t, get(h, "/skill?name=debugging")); g["has_override"] != false {
		t.Fatalf("override non effacé : %v", g)
	}
	if rec := post(h, "/skill/save", url.Values{"name": {"x"}, "body": {"y"}}); rec.Code != 404 {
		t.Fatalf("save d'un inconnu : %d", rec.Code)
	}
}

// WEB-27 : annulation ciblée d'un sous-agent, toujours 200.
func TestSubagentCancelRoute(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	if got := decodeJSON(t, post(New(o), "/session/s1/subagent/a1/cancel", nil)); got["state"] != "unknown" {
		t.Fatalf("sans registre : %v", got)
	}
	var asked string
	o.CancelSubagent = func(sid, aid string) string { asked = sid + "/" + aid; return "cancelling" }
	rec := post(New(o), "/session/s1/subagent/a1/cancel", nil)
	if got := decodeJSON(t, rec); rec.Code != 200 || got["state"] != "cancelling" || asked != "s1/a1" {
		t.Fatalf("%d %v %q", rec.Code, got, asked)
	}
}

// EXT-03, EXT-04, EXT-06 : catalogue au prompt, use_skill, désactivation par session.
func TestSkillCatalogAndUseSkillInTurn(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "use_skill", Args: []string{`{"name":"DEBUGGING"}`}}}},
		fakellm.Reply{Text: []string{"ok"}},
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c2", Name: "use_skill", Args: []string{`{"name":"debugging"}`}}}},
		fakellm.Reply{Text: []string{"ok"}},
	)
	defer fake.Close()
	o, _ := skillOptions(t, fake)
	h := New(o)
	evs := events(t, serve(h, chatReq(msg("bug"))))
	system := fake.Requests()[0].Body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(system, "# Skills disponibles\n") || strings.Count(system, "\n- debugging : ") != 1 {
		t.Fatalf("catalogue absent du prompt : %q", system)
	}
	res := find(evs, "tool_result")
	if res["ok"] != true || !strings.HasPrefix(res["out_full"].(string), "Base directory for this skill: ") {
		t.Fatalf("use_skill : %v", res)
	}
	if rec := post(h, "/skills", url.Values{"skill": {"code-review", "trust-boundary"}}); rec.Code != 204 {
		t.Fatalf("POST /skills : %d", rec.Code)
	}
	evs = events(t, serve(h, chatReq(msg("encore"))))
	system = fake.Requests()[2].Body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Contains(system, "- debugging") {
		t.Fatal("skill désactivé encore au catalogue")
	}
	if res := find(evs, "tool_result"); res["ok"] != false || !strings.Contains(res["out_full"].(string), "skill inconnu 'debugging'") {
		t.Fatalf("use_skill d'un skill désactivé : %v", res)
	}
}

// EXT-08, WEB-57 : génération assistée d'un SKILL.md, rien n'est écrit sur disque.
func TestSkillGenerate(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"```\n---\nname: x\n---\ncorps\n```"}}, fakellm.Reply{Status: 500, Body: "boom"})
	defer fake.Close()
	o, st := skillOptions(t, fake)
	o.DefaultModel = "fort" // distant
	h := New(o)
	if rec := post(h, "/skill/generate", url.Values{"description": {" "}}); rec.Code != 400 || decodeJSON(t, rec)["error"] != "décris d'abord le skill" {
		t.Fatalf("sans description : %d", rec.Code)
	}
	rec := post(h, "/skill/generate", url.Values{"description": {"test"}})
	got := decodeJSON(t, rec)
	src, _ := got["source"].(string)
	if rec.Code != 200 || got["ok"] != true || !strings.HasPrefix(src, "---") || strings.Contains(src, "```") {
		t.Fatalf("génération : %d %v", rec.Code, got)
	}
	body := fake.Requests()[0].Body
	msgs := body["messages"].([]any)
	user := msgs[1].(map[string]any)["content"].(string)
	if body["max_tokens"] != 900.0 || msgs[0].(map[string]any)["content"] != "" || !strings.Contains(user, `(---\nname: nouveau-skill\ndescription:`) ||
		!strings.HasSuffix(user, "\n\nSkill idea: test") {
		t.Fatalf("requête : %v", body)
	}
	if entries, _ := os.ReadDir(st.UserDir); len(entries) != 0 {
		t.Fatal("fichier écrit")
	}
	if rec := post(h, "/skill/generate", url.Values{"description": {"test"}}); rec.Code != 502 ||
		!strings.HasPrefix(decodeJSON(t, rec)["error"].(string), "modèle injoignable : ") {
		t.Fatalf("modèle en erreur : %d", rec.Code)
	}
	// Modèle local occupé : 409 sans attente.
	o.DefaultModel, o.SessionsDir = "local", filepath.Join(t.TempDir(), "sessions")
	h = New(o)
	h.(*server).machine.try("génération", nil)
	if rec := post(h, "/skill/generate", url.Values{"description": {"test"}}); rec.Code != 409 {
		t.Fatalf("local occupé : %d", rec.Code)
	}
}
