package web

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/session"
)

func newSession(t *testing.T, h http.Handler, form url.Values) map[string]any {
	t.Helper()
	rec := post(h, "/session/new", form)
	if rec.Code != 200 {
		t.Fatalf("/session/new : %d %q", rec.Code, rec.Body.String())
	}
	return decodeJSON(t, rec)
}

// WEB-29 : création, modèle choisi mémorisé, nettoyage des sessions vierges.
func TestSessionNew(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	row := newSession(t, h, url.Values{"model": {"fort"}})
	if row["kind"] != "remote" || row["model"] != "fort" || row["title"] != "Nouvelle session" || row["workspace"] != o.Workspace {
		t.Fatalf("ligne : %v", row)
	}
	for _, k := range []string{"id", "updated_at"} {
		if row[k] == "" || row[k] == nil {
			t.Fatalf("%s absent : %v", k, row)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(o.SessionsDir), "last_model")); string(b) != "fort" {
		t.Fatalf("last_model : %q", b)
	}
	second := newSession(t, h, nil)
	if second["model"] != "fort" {
		t.Fatalf("défaut = dernier modèle choisi : %v", second)
	}
	list := decodeJSON(t, get(h, "/sessions"))
	rows := list["sessions"].([]any)
	if len(rows) != 1 || list["active"] != second["id"] {
		t.Fatalf("sessions vierges non nettoyées : %v", list)
	}
	if conv := conversation(t, o, second["id"].(string)); conv["active_tools"].([]any)[1] != "read_file" || conv["system_prompt"] != "LOCAL" {
		t.Fatalf("conversation neuve : %v", conv)
	}
}

// WEB-30 : liste triée, état d'hydratation, état embarqué dans la page.
func TestSessionListAndState(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	if l := decodeJSON(t, get(h, "/sessions")); len(l["sessions"].([]any)) != 0 || l["active"] != "" {
		t.Fatalf("GET /sessions ne doit rien créer : %v", l)
	}
	a := newSession(t, h, url.Values{"title": {"A"}})["id"].(string)
	b := newSession(t, h, url.Values{"title": {"B"}})["id"].(string)
	list := decodeJSON(t, get(h, "/sessions"))
	if rows := list["sessions"].([]any); rows[0].(map[string]any)["id"] != b || list["active"] != b || len(rows) != 2 {
		t.Fatalf("liste : %v", list)
	}
	st := decodeJSON(t, get(h, "/session_state?id="+a))
	for _, k := range []string{"id", "title", "workspace", "messages", "thinking", "local_only", "model", "active_tools", "disabled_skills", "usage_totals", "has_timeline"} {
		if _, ok := st[k]; !ok {
			t.Errorf("session_state sans %s", k)
		}
	}
	if st["has_timeline"] != false || st["title"] != "A" {
		t.Fatalf("état : %v", st)
	}
	events(t, serve(h, chatReq(url.Values{"message": {"x"}, "session_id": {a}})))
	if st := decodeJSON(t, get(h, "/session_state?id="+a)); st["has_timeline"] != true {
		t.Fatal("has_timeline après un tour")
	}
	if st := decodeJSON(t, get(h, "/session_state?id="+a)); st["usage_totals"].(map[string]any)["tokens_in"] != 10.0 {
		t.Fatalf("usage_totals : %v", st["usage_totals"])
	}
	wantText(t, get(h, "/session_state?id=../x"), 404, "session inconnue")

	init := pageInit(t, h)
	for _, k := range []string{"messages", "thinking", "local_only", "usage_totals", "active_session", "title", "model", "workspace",
		"sessions", "sessions_root", "tools", "active_tools", "skills"} {
		if _, ok := init[k]; !ok {
			t.Errorf("bloc JSON sans %s", k)
		}
	}
	if init["active_session"] != a || !filepath.IsAbs(init["sessions_root"].(string)) {
		t.Fatalf("bloc JSON : %v", init)
	}
}

// pageInit rend l'état initial embarqué dans GET / (WEB-30).
func pageInit(t *testing.T, h http.Handler) map[string]any {
	t.Helper()
	page := get(h, "/").Body.String()
	i := strings.Index(page, `<script id="loom-init" type="application/json">`)
	if i < 0 {
		t.Fatal("bloc JSON absent de la page")
	}
	raw := page[i+len(`<script id="loom-init" type="application/json">`):]
	raw = raw[:strings.Index(raw, "</script>")]
	var init map[string]any
	if err := json.Unmarshal([]byte(raw), &init); err != nil {
		t.Fatalf("bloc JSON : %v (%q)", err, raw)
	}
	return init
}

// WEB-28 : focus global, routes focus et routes ciblées.
func TestFocusRouting(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	a := newSession(t, h, url.Values{"title": {"A"}})["id"].(string)
	b := newSession(t, h, url.Values{"title": {"B"}})["id"].(string)
	post(h, "/session/activate", url.Values{"id": {a}})
	if rec := post(h, "/thinking", url.Values{"thinking": {"0"}}); rec.Body.String() != "0" || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("/thinking : %d %q", rec.Code, rec.Body.String())
	}
	if conversation(t, o, a)["thinking"] != false || conversation(t, o, b)["thinking"] != true {
		t.Fatal("/thinking doit viser la session focus seulement")
	}
	act := decodeJSON(t, post(h, "/session/activate", url.Values{"id": {b}}))
	if act["id"] != b || act["title"] != "B" {
		t.Fatalf("activate : %v", act)
	}
	post(h, "/thinking", url.Values{"thinking": {"0"}})
	if conversation(t, o, b)["thinking"] != false {
		t.Fatal("focus non suivi")
	}
	if active, _ := os.ReadFile(filepath.Join(o.SessionsDir, "active")); string(active) != b {
		t.Fatalf("pointeur active : %q", active)
	}
	wantText(t, post(h, "/session/activate", url.Values{"id": {"000000000000"}}), 404, "session inconnue")
}

// WEB-31 : dossier de travail et suppression.
func TestSessionWorkspaceAndDelete(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	wantText(t, post(h, "/session/workspace", url.Values{"session_id": {id}}), 400, "workspace manquant")
	wantText(t, post(h, "/session/workspace", url.Values{"workspace": {"C:/x"}, "session_id": {"000000000000"}}), 404, "session introuvable")
	if ws := decodeJSON(t, post(h, "/session/workspace", url.Values{"workspace": {"C:/nulle-part"}, "session_id": {id}})); ws["workspace"] != "C:/nulle-part" {
		t.Fatalf("workspace : %v", ws)
	}
	if sessionFile(t, o, id)["workspace"] != "C:/nulle-part" {
		t.Fatal("workspace non sauvegardé")
	}
	wantText(t, post(h, "/session/delete", url.Values{"id": {"000000000000"}}), 404, "session introuvable")
	stopped := ""
	h.(*server).o.StopMonitors = func(sid string) { stopped = sid }
	if r := decodeJSON(t, post(h, "/session/delete", url.Values{"id": {id}})); r["ok"] != true {
		t.Fatalf("delete : %v", r)
	}
	if _, err := os.Stat(filepath.Join(o.SessionsDir, id)); !os.IsNotExist(err) || stopped != id {
		t.Fatalf("dossier encore là ou moniteurs non arrêtés (%q)", stopped)
	}
	wantText(t, get(h, "/session_state?id="+id), 404, "session inconnue")
}

// WEB-32 : rejeu, fragments fusionnés, appel orphelin fermé.
func TestTimelineReplay(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	lines := `{"event": "tool_call", "data": {"id": "t1", "name": "run_shell"}}
{"event": "text", "data": {"text": "a"}}
illisible
{"event": "text", "data": {"text": "b"}}
`
	os.WriteFile(filepath.Join(o.SessionsDir, id, "timeline.jsonl"), []byte(lines), 0o644)
	evs := decodeJSON(t, get(h, "/session/"+id+"/timeline"))["events"].([]any)
	if len(evs) != 3 {
		t.Fatalf("événements : %v", evs)
	}
	text := evs[1].(map[string]any)
	res := evs[2].(map[string]any)
	rd := res["data"].(map[string]any)
	if text["event"] != "text" || text["data"].(map[string]any)["text"] != "ab" || res["event"] != "tool_result" ||
		rd["id"] != "t1" || rd["ok"] != false || !strings.HasPrefix(rd["preview"].(string), "interrompu : Loom a été arrêté ou redémarré") {
		t.Fatalf("rejeu : %v", evs)
	}
	if e := decodeJSON(t, get(h, "/session/zzz/timeline"))["events"].([]any); len(e) != 0 {
		t.Fatal("id invalide : liste vide attendue")
	}
}

// WEB-33, MEM-09 : reset, reprise depuis un message, compaction.
func TestResetForkCompact(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"r1"}}, fakellm.Reply{Text: []string{"r2"}}, fakellm.Reply{Text: []string{"r3"}}, fakellm.Reply{Text: []string{"r4"}}, fakellm.Reply{Text: []string{"r5"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	for _, m := range []string{"un", "deux", "trois"} {
		events(t, serve(h, chatReq(url.Values{"message": {m}, "session_id": {id}})))
	}
	// Refus : ni l'historique ni le journal ne bougent.
	wantPrefix(t, post(h, "/fork", url.Values{"user_index": {"7"}, "message": {"jamais dit"}, "session_id": {id}}), 400, "ce message a été résumé par la compaction")
	l := h.(*server).get(id)
	l.tryLock()
	wantPrefix(t, post(h, "/fork", url.Values{"user_index": {"1"}, "message": {"deux"}, "session_id": {id}}), 429, "occupé : cette session génère déjà")
	l.unlock()
	if got := userLines(t, h, id); len(messages(t, o, id)) != 6 || got != "un deux trois" {
		t.Fatalf("après refus : %v, journal %q", messages(t, o, id), got)
	}
	// Relance en place : un seul « deux », dans l'historique comme dans le journal.
	events(t, post(h, "/fork", url.Values{"user_index": {"1"}, "message": {"deux"}, "session_id": {id}}))
	if ms := messages(t, o, id); len(ms) != 4 || ms[2]["content"] != "deux" || ms[3]["content"] != "r4" {
		t.Fatalf("après fork : %v", ms)
	}
	if got := userLines(t, h, id); got != "un deux" {
		t.Fatalf("journal après fork : %q", got)
	}
	events(t, post(h, "/fork", url.Values{"user_index": {"x"}, "message": {"un"}, "session_id": {id}})) // rang non entier : par contenu
	if ms := messages(t, o, id); len(ms) != 2 || ms[1]["content"] != "r5" || userLines(t, h, id) != "un" {
		t.Fatalf("user_index non entier : %v", ms)
	}

	// Budget mesuré sur le prompt figé réellement envoyé, pas sur le prompt de base
	// (défaut de Loom listé dans « À ne pas reproduire »).
	frozen := conversation(t, o, id)["frozen_prompt"].(map[string]any)["text"].(string)
	called := false
	h.(*server).o.Compact = func(ms []map[string]any, system string, target int) ([]map[string]any, int) {
		called = system == frozen && target == len([]rune(frozen))+4000
		return ms[:1], 7
	}
	c := decodeJSON(t, post(h, "/compact", url.Values{"session_id": {id}}))
	if c["collapsed"] != 7.0 || !called || len(messages(t, o, id)) != 1 {
		t.Fatalf("compact : %v (appel %v)", c, called)
	}
	if _, ok := c["tokens_in"]; !ok {
		t.Fatal("compact sans totals")
	}

	post(h, "/session/activate", url.Values{"id": {id}})
	rec := post(h, "/reset", nil)
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("reset : %d", rec.Code)
	}
	conv := conversation(t, o, id)
	if len(conv["messages"].([]any)) != 0 || conv["tokens_in"] != 0.0 || conv["frozen_prompt"] != nil {
		t.Fatalf("reset : %v", conv)
	}
	if _, err := os.Stat(filepath.Join(o.SessionsDir, id, "timeline.jsonl")); !os.IsNotExist(err) {
		t.Fatal("timeline non effacée")
	}
}

// userLines rend les messages utilisateur du journal d'affichage, séparés par une espace.
func userLines(t *testing.T, h http.Handler, id string) string {
	t.Helper()
	var out []string
	for _, e := range decodeJSON(t, get(h, "/session/"+id+"/timeline"))["events"].([]any) {
		if ev := e.(map[string]any); ev["event"] == "user" {
			out = append(out, fmt.Sprint(ev["data"].(map[string]any)["content"]))
		}
	}
	return strings.Join(out, " ")
}

// UI-27 : la bulle porte le texte tapé, le message rangé son en-tête ou la commande
// développée.
func TestShowsAs(t *testing.T) {
	parts := []any{map[string]any{"type": "text", "text": "[1 image(s) jointe(s)]\nvois"}, map[string]any{"type": "image_url"}}
	for _, c := range []struct {
		content any
		text    string
		want    bool
	}{
		{"a", "a", true}, {"ab", "b", false}, {"ligne\nb", "b", false}, {parts, "vois", true},
		{"[User note received mid-turn: x] note", "note", true},
		{handoffPrompt("reçu", []session.Provenance{{}}), "reçu", true},
		{goalPrefix + "x y\nCommence", "/goal x y", true}, {goalPrefix + "x y\nCommence", "/goal x", false},
		{initMessage("d"), "/init", true}, {"a", "/init", false},
	} {
		if got := showsAs(map[string]any{"content": c.content}, c.text); got != c.want {
			t.Errorf("showsAs(%v, %q) = %v", c.content, c.text, got)
		}
	}
}

// WEB-36, WEB-37 : export puis import sous un id neuf.
func TestExportImportRoutes(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	id := newSession(t, h, url.Values{"title": {"Budget 2027"}})["id"].(string)
	events(t, serve(h, chatReq(url.Values{"message": {"x"}, "session_id": {id}})))
	rec := get(h, "/session/"+id+"/export")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/zip" ||
		rec.Header().Get("Content-Disposition") != `attachment; filename="loom-session-Budget-2027-`+id+`.zip"` {
		t.Fatalf("export : %d %v", rec.Code, rec.Header())
	}
	z, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil || len(z.File) != 4 {
		t.Fatalf("archive : %v", err)
	}
	j := get(h, "/session/"+id+"/journal")
	if j.Header().Get("Content-Type") != "text/plain; charset=utf-8" || !strings.HasPrefix(j.Body.String(), "# Journal de session") ||
		j.Header().Get("Content-Disposition") != `attachment; filename="journal-`+id+`.md"` {
		t.Fatalf("journal : %v %q", j.Header(), j.Body.String())
	}
	if r := get(h, "/session/000000000000/export"); r.Code != 404 || decodeJSON(t, r)["error"] != "session inconnue" {
		t.Fatalf("export inconnu : %d", r.Code)
	}

	upload := func(field string, data []byte) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		if field != "" {
			fw, _ := mw.CreateFormFile(field, "s.zip")
			fw.Write(data)
		}
		mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/session/import", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return serve(h, req)
	}
	if r := upload("", nil); r.Code != 400 || decodeJSON(t, r)["error"] != "fichier manquant (champ multipart « file »)" {
		t.Fatalf("sans fichier : %d %q", r.Code, r.Body.String())
	}
	if r := upload("file", []byte("pas un zip")); r.Code != 400 || !strings.HasPrefix(decodeJSON(t, r)["error"].(string), "archive illisible") {
		t.Fatalf("pas un zip : %d", r.Code)
	}
	r := upload("file", rec.Body.Bytes())
	row := decodeJSON(t, r)
	if r.Code != 200 || row["id"] == id || row["title"] != "Budget 2027" {
		t.Fatalf("import : %d %v", r.Code, row)
	}
	orig := get(h, "/session/"+id+"/timeline").Body.String()
	if got := get(h, "/session/"+row["id"].(string)+"/timeline").Body.String(); got != orig {
		t.Fatalf("timeline importée :\n%s\n%s", got, orig)
	}
	if focusID(h) != row["id"] {
		t.Fatal("la session importée doit devenir focus")
	}
}

// WEB-39, SEC-19 : session privée.
func TestPrivateSession(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	id := newSession(t, h, url.Values{"model": {"local"}})["id"].(string)
	if rec := post(h, "/local_only", url.Values{"local_only": {"1"}}); rec.Body.String() != "1" {
		t.Fatalf("/local_only : %d %q", rec.Code, rec.Body.String())
	}
	rec := post(h, "/model", url.Values{"model": {"fort"}})
	var toast map[string]string
	trigger := rec.Header().Get("HX-Trigger")
	if json.Unmarshal([]byte(trigger), &toast); rec.Code != 200 || !strings.HasPrefix(toast["loomToast"], "Session privée : « fort » est distant") ||
		strings.ContainsFunc(trigger, func(r rune) bool { return r > 127 }) {
		t.Fatalf("/model distant : %d %q", rec.Code, trigger)
	}
	if st := decodeJSON(t, get(h, "/session_state?id="+id)); st["model"] != "local" {
		t.Fatalf("modèle changé : %v", st["model"])
	}
	evs := events(t, serve(h, chatReq(url.Values{"message": {"x"}, "session_id": {id}})))
	if core(evs) != "text,usage,done" {
		t.Fatalf("tour privé : %s", types(evs))
	}
	system := fake.Requests()[0].Body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(system, "# Session privée\nRien ne doit sortir de cette machine.") {
		t.Fatal("consigne de session privée absente (SEC-25)")
	}
	wantPrefix(t, post(h, "/local_only", url.Values{"local_only": {"0"}}), 409, "Une session privée le reste")

	// Session privée persistée avec un modèle distant : refus avant tout appel.
	other := newSession(t, h, url.Values{"model": {"fort"}})["id"].(string)
	wantPrefix(t, post(h, "/local_only", url.Values{"local_only": {"1"}}), 409, "Session privée impossible : le modèle « fort » est distant")
	path := filepath.Join(o.SessionsDir, other, "session.json")
	raw, _ := os.ReadFile(path)
	os.WriteFile(path, bytes.Replace(raw, []byte(`"local_only": false`), []byte(`"local_only": true`), 1), 0o644)
	h2 := New(o)
	before := len(fake.Requests())
	wantPrefix(t, serve(h2, chatReq(url.Values{"message": {"x"}, "session_id": {other}})), 409, "Session privée : le modèle « fort » est distant")
	if len(fake.Requests()) != before {
		t.Fatal("le modèle distant a reçu une requête")
	}
}

// WEB-34 : outils, modèle, skills de la session focus.
func TestFocusSettings(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	o.SkillNames = func() []string { return []string{"a", "b"} }
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	rec := post(h, "/tools", url.Values{"tool": {"read_file"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `value="read_file" checked`) || strings.Contains(rec.Body.String(), `value="list_dir" checked`) {
		t.Fatalf("/tools : %q", rec.Body.String())
	}
	if tools := conversation(t, o, id)["active_tools"].([]any); len(tools) != 1 || tools[0] != "read_file" {
		t.Fatalf("outils : %v", tools)
	}
	rec = post(h, "/model", url.Values{"model": {"fort"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `value="fort" selected`) {
		t.Fatalf("/model : %q", rec.Body.String())
	}
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(o.SessionsDir), "last_model")); string(b) != "fort" {
		t.Fatalf("last_model : %q", b)
	}
	if rec := post(h, "/skills", url.Values{"skill": {"b"}}); rec.Code != 204 {
		t.Fatalf("/skills : %d", rec.Code)
	}
	if d := conversation(t, o, id)["disabled_skills"].([]any); len(d) != 1 || d[0] != "a" {
		t.Fatalf("skills désactivés : %v", d)
	}
}

// WEB-40 : catalogue des commandes.
func TestCommandsCatalog(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	cmds := decodeJSON(t, get(New(testOptions(t, fake)), "/commands"))["commands"].([]any)
	var names []string
	for _, c := range cmds {
		names = append(names, c.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "/add-model,/remove-model,/rebench,/goal,/init,/cancel" {
		t.Fatalf("commandes : %v", names)
	}
	if u := cmds[3].(map[string]any)["usage"]; u != "/goal <condition> · /goal (statut) · /goal clear" {
		t.Fatalf("usage /goal : %v", u)
	}
}

// WEB-41 : commandes d'interface, sans génération ni journal.
func TestInterfaceCommands(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	for m, want := range map[string]map[string]any{
		"/add-model qwen":  {"ui_action": "add_model", "argument": "qwen"},
		"/remove-model":    {"ui_action": "manage_models"},
		"/rebench  bonsai": {"ui_action": "rebench", "argument": "bonsai"},
		"/cancel":          {"ui_action": "cancel_interface", "message": "Commande d\u2019interface annulée."},
	} {
		got := decodeJSON(t, serve(h, chatReq(url.Values{"message": {m}, "session_id": {id}})))
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s : %v", m, got)
			}
		}
		if n := decodeJSON(t, post(h, "/note", url.Values{"text": {m}, "session_id": {id}})); n["ui_action"] != want["ui_action"] {
			t.Errorf("/note %s : %v", m, n)
		}
	}
	if len(fake.Requests()) != 0 || h.(*server).store.HasTimeline(id) {
		t.Fatal("une commande d'interface a généré ou journalisé")
	}
}

// WEB-42 : /goal statut, pose, effacement.
func TestGoalCommand(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"au travail"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	evs := events(t, serve(h, chatReq(url.Values{"message": {"/goal"}, "session_id": {id}})))
	if types(evs) != "text,done" || evs[0]["text"] != "Aucun objectif actif. Pose-en un : /goal <condition vérifiable>." {
		t.Fatalf("statut : %v", evs)
	}
	events(t, serve(h, chatReq(url.Values{"message": {"/goal tests verts"}, "session_id": {id}})))
	conv := conversation(t, o, id)
	if conv["goal"] != "tests verts" {
		t.Fatalf("objectif : %v", conv["goal"])
	}
	req := fake.Requests()[0].Body["messages"].([]any)
	system := req[0].(map[string]any)["content"].(string)
	user := req[len(req)-1].(map[string]any)["content"].(string)
	if !strings.Contains(system, "# Objectif de session") || !strings.HasPrefix(user, "Objectif à atteindre : tests verts\n") {
		t.Fatalf("pose : %q / %q", system, user)
	}
	if evs := events(t, serve(h, chatReq(url.Values{"message": {"/goal"}, "session_id": {id}}))); !strings.HasPrefix(evs[0]["text"].(string), "Objectif courant : « tests verts »") {
		t.Fatalf("statut : %v", evs)
	}
	evs = events(t, serve(h, chatReq(url.Values{"message": {"/goal CLEAR"}, "session_id": {id}})))
	if types(evs) != "text,done" || !strings.HasPrefix(evs[0]["text"].(string), "Objectif effacé") || conversation(t, o, id)["goal"] != "" {
		t.Fatalf("effacement : %v", evs)
	}
}

// WEB-43 : /init adopte le dossier et réécrit le message.
func TestInitCommand(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	demo := filepath.Join(t.TempDir(), "demo")
	os.MkdirAll(demo, 0o755)
	events(t, serve(h, chatReq(url.Values{"message": {"/init " + filepath.ToSlash(demo)}, "session_id": {id}})))
	st := decodeJSON(t, get(h, "/session_state?id="+id))
	if st["workspace"] != demo {
		t.Fatalf("workspace : %v, attendu %s", st["workspace"], demo)
	}
	req := fake.Requests()[0].Body["messages"].([]any)
	user := req[len(req)-1].(map[string]any)["content"].(string)
	if !strings.Contains(user, "« "+filepath.ToSlash(demo)+"/loom.md »") || !strings.Contains(user, "`## Points d'attention`") {
		t.Fatalf("consigne /init : %q", user)
	}
}
