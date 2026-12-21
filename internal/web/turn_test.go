package web

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mime/multipart"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/prompts"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// blocking fait attendre la première requête du faux modèle jusqu'à release.
func blocking(fake *fakellm.Server, after fakellm.Reply) (started chan struct{}, release func()) {
	started = make(chan struct{}, 10)
	gate := make(chan struct{})
	var once sync.Once
	fake.Next = func(n int) fakellm.Reply {
		if n == 0 {
			started <- struct{}{}
			<-gate
			return fakellm.Reply{Text: []string{"première"}}
		}
		return after
	}
	return started, func() { once.Do(func() { close(gate) }) }
}

func wait(t *testing.T, ch chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("le faux modèle n'a pas été appelé")
	}
}

func system(r fakellm.Request) string {
	return r.Body["messages"].([]any)[0].(map[string]any)["content"].(string)
}

func lastUser(r fakellm.Request) any {
	ms := r.Body["messages"].([]any)
	return ms[len(ms)-1].(map[string]any)["content"]
}

// WEB-17 : message user persisté avant le flux ; l'appel, son résultat et la réponse
// le suivent tels que le modèle les a vus.
func TestTurnPersistence(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"a.txt"}`}}}},
		fakellm.Reply{Text: []string{"ok"}},
	)
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	events(t, serve(h, chatReq(msg("lis a.txt"))))
	id := focusID(h)
	ms := messages(t, o, id)
	if roles(ms) != "user,assistant,tool,assistant" || ms[0]["content"] != "lis a.txt" || ms[3]["content"] != "ok" {
		t.Fatalf("messages : %v", ms)
	}
	var kinds []string
	for _, e := range h.(*server).store.Timeline(id) {
		kinds = append(kinds, e.Event)
	}
	if strings.Join(kinds, ",") != "user,tool_call,tool_result,text" {
		t.Fatalf("timeline : %v", kinds)
	}
}

func imagePart(mw *multipart.Writer, name, mime string, data []byte) {
	hdr := textproto.MIMEHeader{}
	hdr.Set("Content-Disposition", `form-data; name="image"; filename="`+name+`"`)
	if mime != "" {
		hdr.Set("Content-Type", mime)
	}
	w, _ := mw.CreatePart(hdr)
	w.Write(data)
}

func imageChat(h http.Handler, id string, images map[string][]byte, mime string) *httptest.ResponseRecorder {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("message", "regarde")
	mw.WriteField("session_id", id)
	for _, name := range []string{"a b.png", "é.png", "gros.png", "doc.txt"} {
		if data, ok := images[name]; ok {
			imagePart(mw, name, mime, data)
		}
	}
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/chat", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return serve(h, req)
}

// WEB-14 : images jointes, sans vision (chemins sur disque) et avec vision (en ligne).
func TestImages(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	png := []byte("\x89PNG fausse image")
	events(t, imageChat(h, id, map[string][]byte{"a b.png": png, "é.png": png}, "image/png"))
	up := filepath.Join(o.SessionsDir, id, "uploads")
	for _, name := range []string{"00_a_b.png", "01_é.png"} {
		if _, err := os.Stat(filepath.Join(up, name)); err != nil {
			t.Fatalf("%s absent : %v", name, err)
		}
	}
	user := messages(t, o, id)[0]["content"].(string)
	if !strings.HasPrefix(user, "[2 image(s) jointe(s) à ce message, enregistrée(s) sur disque.") ||
		!strings.Contains(user, filepath.Join(up, "00_a_b.png")) || !strings.HasSuffix(user, "]\nregarde") {
		t.Fatalf("message : %q", user)
	}
	wantPrefix(t, imageChat(h, id, map[string][]byte{"gros.png": make([]byte, 11<<20)}, "image/png"), 400, "image trop grande : gros.png")
	wantPrefix(t, imageChat(h, id, map[string][]byte{"doc.txt": png}, "text/plain"), 400, "fichier non-image : doc.txt")

	h.(*server).o.Models[0].Vision = true
	vis := newSession(t, h, url.Values{"model": {"local"}})["id"].(string)
	events(t, imageChat(h, vis, map[string][]byte{"a b.png": png}, ""))
	parts, ok := messages(t, o, vis)[0]["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("contenu multimodal attendu : %v", messages(t, o, vis)[0])
	}
	text := parts[0].(map[string]any)["text"].(string)
	img := parts[1].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if !strings.HasPrefix(text, "[1 image(s) jointe(s) à ce message \u2014 tu les VOIS déjà") || !strings.HasPrefix(img, "data:image/png;base64,") {
		t.Fatalf("parties : %q / %q", text, img[:30])
	}
}

// WEB-15, CTX-19, WEB-38 : adoption du dossier et note en tête du message, prompt figé.
func TestWorkspaceAdoptionAndNote(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	repo := t.TempDir()
	os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	os.MkdirAll(filepath.Join(repo, "src"), 0o755)
	id := newSession(t, h, nil)["id"].(string)
	post(h, "/session/workspace", url.Values{"workspace": {repo}, "session_id": {id}})
	evs := events(t, serve(h, chatReq(url.Values{"message": {"regarde " + filepath.ToSlash(filepath.Join(repo, "src"))}, "session_id": {id}})))
	if find(evs, "workspace") != nil {
		t.Fatalf("sous-dossier d'un dépôt adopté : %v", evs)
	}
	frozen := conversation(t, o, id)["frozen_prompt"].(map[string]any)["text"].(string)
	if frozen == "" {
		t.Fatal("prompt non figé")
	}

	other := t.TempDir()
	evs = events(t, serve(h, chatReq(url.Values{"message": {"regarde " + filepath.ToSlash(other) + "."}, "session_id": {id}})))
	if ws := find(evs, "workspace"); ws == nil || ws["path"] != other || evs[0]["type"] != "workspace" {
		t.Fatalf("événement workspace : %v", evs)
	}
	if st := decodeJSON(t, get(h, "/session_state?id="+id)); st["workspace"] != other {
		t.Fatalf("workspace : %v", st["workspace"])
	}
	reqs := fake.Requests()
	last := reqs[len(reqs)-1]
	if system(last) != frozen || conversation(t, o, id)["frozen_prompt"].(map[string]any)["text"] != frozen {
		t.Fatal("prompt système réécrit par le changement de dossier")
	}
	if u := lastUser(last).(string); !strings.HasPrefix(u, "[Changement de dossier de travail : "+other+"]\n") ||
		!strings.Contains(u, "\n[Fin du changement de dossier]\n\nregarde ") {
		t.Fatalf("note de dossier : %q", u)
	}
	events(t, serve(h, chatReq(url.Values{"message": {"et ensuite"}, "session_id": {id}})))
	reqs = fake.Requests()
	if u := lastUser(reqs[len(reqs)-1]).(string); u != "et ensuite" {
		t.Fatalf("note répétée : %q", u)
	}
	// /fork compare le texte sans la note, et la remplace si le dossier a changé depuis.
	third := t.TempDir()
	post(h, "/session/workspace", url.Values{"workspace": {third}, "session_id": {id}})
	events(t, post(h, "/fork", url.Values{"user_index": {"1"}, "message": {"regarde " + filepath.ToSlash(other) + "."}, "session_id": {id}}))
	reqs = fake.Requests()
	if u := lastUser(reqs[len(reqs)-1]).(string); !strings.HasPrefix(u, "[Changement de dossier de travail : "+third+"]\n") ||
		strings.Count(u, "[Changement de dossier") != 1 || !strings.HasSuffix(u, "\n\nregarde "+filepath.ToSlash(other)+".") {
		t.Fatalf("note après fork : %q", u)
	}
}

// CTX-13, CTX-14, CTX-18 : prompt composé, figé malgré la mémoire, refigé par un objectif.
func TestComposedAndFrozenPrompt(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := testOptions(t, fake)
	dir := t.TempDir()
	o.IdentitySoul, o.IdentityUser, o.IdentityMemory = filepath.Join(dir, "SOUL.md"), filepath.Join(dir, "USER.md"), filepath.Join(dir, "MEMORY.md")
	o.IdentityMaxTokens, o.ProjectMaxTokens = 1200, 600
	os.WriteFile(o.IdentitySoul, []byte("Je suis Loom."), 0o644)
	o.PromptLocal = prompts.Local()
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)
	events(t, serve(h, chatReq(url.Values{"message": {"un"}, "session_id": {id}})))
	p := system(fake.Requests()[0])
	scratch := filepath.ToSlash(filepath.Join(o.SessionsDir, id, "scratch"))
	order(t, p, "# Qui tu es", "FUNDAMENTAL RULE", "# Ton moteur\nTu tournes sur le modèle local « local ».", "# Système\nTEST",
		"# Dossier de travail courant", "# Bac à sable de la session\n`"+scratch+"`")
	if _, err := os.Stat(filepath.Join(o.SessionsDir, id, "scratch", "pyproject.toml")); err != nil {
		t.Fatal("bac à sable non créé")
	}
	os.WriteFile(o.IdentityMemory, []byte("nouvelle note"), 0o644)
	events(t, serve(h, chatReq(url.Values{"message": {"deux"}, "session_id": {id}})))
	if system(fake.Requests()[1]) != p {
		t.Fatal("la mémoire a refigé le prompt")
	}
	events(t, serve(h, chatReq(url.Values{"message": {"/goal tests verts"}, "session_id": {id}})))
	if p3 := system(fake.Requests()[2]); p3 == p || !strings.Contains(p3, "nouvelle note") {
		t.Fatal("un objectif doit refiger le prompt")
	}
	if log := o.Log.(*lockedBuffer).String(); !strings.Contains(log, "prompt.fige raison=premier") || !strings.Contains(log, "prompt.fige raison=choix_explicite") {
		t.Fatalf("journal : %q", log)
	}
}

func order(t *testing.T, text string, parts ...string) {
	t.Helper()
	at := 0
	for _, p := range parts {
		i := strings.Index(text[at:], p)
		if i < 0 {
			t.Fatalf("%q absent ou mal placé", p)
		}
		at += i + len(p)
	}
}

// WEB-16, AGT-35 : titre provisoire immédiat, vrai titre inféré après done.
func TestTitle(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}}, fakellm.Reply{Text: []string{" \"Budget 2027\" \n"}})
	defer fake.Close()
	o := testOptions(t, fake)
	o.DefaultModel = "fort"
	h := New(o)
	evs := events(t, serve(h, chatReq(msg("Analyse le budget 2027\nsuite"))))
	if evs[0]["type"] != "session_title" || evs[0]["title"] != "Analyse le budget 2027" || evs[0]["id"] != focusID(h) {
		t.Fatalf("titre provisoire : %v", evs[0])
	}
	waitBackground(h)
	if rows := decodeJSON(t, get(h, "/sessions"))["sessions"].([]any); rows[0].(map[string]any)["title"] != "Budget 2027" {
		t.Fatalf("titre inféré : %v", rows)
	}
	req := fake.Requests()[1].Body
	ms := req["messages"].([]any)
	if ms[0].(map[string]any)["content"] != "Tu génères des titres de conversation courts et clairs." || req["max_tokens"] != 96.0 ||
		req["thinking"].(map[string]any)["type"] != "disabled" || req["temperature"] != nil ||
		!strings.HasSuffix(ms[1].(map[string]any)["content"].(string), "Demande : Analyse le budget 2027\nsuite") {
		t.Fatalf("requête de titre : %v", req)
	}
}

// AGT-35 : un modèle qui raisonne malgré la consigne a droit à un seul appel de 1024.
func TestTitleThinkingModel(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}}, fakellm.Reply{Reasoning: []string{"hmm"}}, fakellm.Reply{Text: []string{"Titre"}})
	defer fake.Close()
	o := testOptions(t, fake)
	o.DefaultModel = "fort"
	h := New(o)
	events(t, serve(h, chatReq(msg("bonjour"))))
	waitBackground(h)
	if n := len(fake.Requests()); n != 3 || fake.Requests()[2].Body["max_tokens"] != 1024.0 {
		t.Fatalf("%d requêtes", n)
	}
	if rows := decodeJSON(t, get(h, "/sessions"))["sessions"].([]any); rows[0].(map[string]any)["title"] != "Titre" {
		t.Fatalf("titre : %v", rows)
	}
}

// AGT-35 : local à un slot, aucun titre ; à deux slots, slot annexe sans thinking.
func TestTitleLocalSlots(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}}, fakellm.Reply{Text: []string{"Titre local"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	events(t, serve(h, chatReq(msg("bonjour"))))
	waitBackground(h)
	if n := len(fake.Requests()); n != 1 {
		t.Fatalf("local à un slot : %d requêtes", n)
	}
	o2 := testOptions(t, fake)
	o2.Models[0].Slots = 2
	h2 := New(o2)
	events(t, serve(h2, chatReq(msg("bonjour"))))
	waitBackground(h2)
	req := fake.Requests()[2].Body
	if req["id_slot"] != 1.0 || req["chat_template_kwargs"].(map[string]any)["enable_thinking"] != false {
		t.Fatalf("titre local : %v", req)
	}
	if rows := decodeJSON(t, get(h2, "/sessions"))["sessions"].([]any); rows[0].(map[string]any)["title"] != "Titre local" {
		t.Fatalf("titre : %v", rows)
	}
}

// WEB-18 : demande de confirmation, décision, délai, STOP.
func TestToolConfirmation(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	o.ConfirmTimeout = 200 * time.Millisecond
	h := New(o)
	s := h.(*server)
	var mu sync.Mutex
	var got []agent.Event
	write := func(e agent.Event) { mu.Lock(); got = append(got, e); mu.Unlock() }
	res := make(chan bool)
	go func() {
		res <- s.confirm(context.Background(), write, "s1", "X", "run_shell", map[string]any{"command": "rm -r x"})
	}()
	eventually(t, "tool_request", func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 1 })
	if e := got[0]; e.Type != "tool_request" || e.Fields["id"] != "X" || e.Fields["name"] != "run_shell" || e.Fields["summary"] != "rm -r x" {
		t.Fatalf("tool_request : %+v", e)
	}
	if rec := post(h, "/tool_decision", url.Values{"id": {"X"}, "approve": {"0"}}); rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatalf("/tool_decision : %d", rec.Code)
	}
	if <-res {
		t.Fatal("refus non transmis")
	}
	go func() {
		res <- s.confirm(context.Background(), write, "s1", "Y", "write_file", map[string]any{"path": "a"})
	}()
	eventually(t, "tool_request Y", func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 2 })
	post(h, "/tool_decision", url.Values{"id": {"Y"}, "approve": {"1"}})
	if !<-res {
		t.Fatal("accord non transmis")
	}
	if s.confirm(context.Background(), write, "s1", "Z", "run_shell", nil) {
		t.Fatal("délai dépassé : refus attendu")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s.confirm(ctx, write, "s1", "W", "run_shell", nil) {
		t.Fatal("STOP : refus attendu")
	}
	if rec := post(h, "/tool_decision", url.Values{"id": {"inconnu"}, "approve": {"1"}}); rec.Code != 204 {
		t.Fatalf("id inconnu : %d", rec.Code)
	}
}

// WEB-19, WEB-08 : image du bac à sable annoncée et servie sous CSP sandbox.
func TestScratchArtifacts(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "make_png", Args: []string{`{}`}}}},
		fakellm.Reply{Text: []string{"voilà"}},
	)
	defer fake.Close()
	o := testOptions(t, fake)
	o.NewTools = func(env ToolEnv) *tools.Registry {
		return tools.NewRegistry(tools.Spec{Name: "make_png", Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
			Run: func(map[string]any) (string, error) {
				os.WriteFile(filepath.Join(env.Scratch, "plot.png"), []byte("\x89PNG\r\n\x1a\nxx"), 0o644)
				os.WriteFile(filepath.Join(env.Scratch, "run.py"), []byte("print()"), 0o644)
				return "écrit", nil
			}})
	}
	h := New(o)
	evs := events(t, serve(h, chatReq(msg("dessine"))))
	id := focusID(h)
	if got := core(evs); got != "tool_begin,tool_args,usage,tool_call,tool_result,artifact,text,usage,done" {
		t.Fatalf("événements : %s", got)
	}
	art := find(evs, "artifact")
	url := "/session/" + id + "/scratch/plot.png"
	if art["name"] != "plot.png" || art["url"] != url || art["size"] != 10.0 {
		t.Fatalf("artifact : %v", art)
	}
	rec := get(h, url)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" ||
		rec.Header().Get("Content-Security-Policy") != "default-src 'none'; style-src 'unsafe-inline'; sandbox" ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("scratch : %d %v", rec.Code, rec.Header())
	}
	wantText(t, get(h, "/session/"+id+"/scratch/run.py"), 404, "type non servi")
	wantText(t, get(h, "/session/zzz/scratch/plot.png"), 404, "session invalide")
	if rec := get(h, "/session/"+id+"/scratch/..%2F..%2Fsession.json.png"); rec.Code != 404 {
		t.Fatalf("sortie du bac à sable : %d", rec.Code)
	}
	var kinds []string
	for _, e := range h.(*server).store.Timeline(id) {
		kinds = append(kinds, e.Event)
	}
	if !strings.Contains(strings.Join(kinds, ","), "tool_result,artifact") {
		t.Fatalf("artifact non persisté : %v", kinds)
	}
}

// WEB-20 : transfert entre sessions.
func TestHandoff(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"résumé"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	a := newSession(t, h, url.Values{"title": {"Source"}})["id"].(string)
	b := newSession(t, h, url.Values{"title": {"Cible"}})["id"].(string)
	post(h, "/session/activate", url.Values{"id": {a}})
	form := func(extra url.Values) url.Values {
		f := url.Values{"message": {"resume ceci"}, "session_id": {b}, "source_session_id": {a}}
		for k, v := range extra {
			f[k] = v
		}
		return f
	}
	wantText(t, post(h, "/handoff", form(url.Values{"queue_only": {"1"}})), 409, "session cible disponible")
	wantText(t, post(h, "/handoff", form(url.Values{"source_session_id": {"000000000000"}})), 404, "session source introuvable")
	wantText(t, post(h, "/handoff", form(url.Values{"session_id": {a}})), 400, "transfert vers la session source refusé")
	wantText(t, post(h, "/handoff", form(url.Values{"provenance": {`{"x":1}`}})), 400, "provenance de transfert invalide")
	prev := `[{"session_id":"zz","title":"Avant","model":"m0","extra":"ignoré"}]`
	evs := events(t, post(h, "/handoff", form(url.Values{"provenance": {prev}, "handoff_id": {"h1"}})))
	if find(evs, "text")["provenance"] == nil || evs[len(evs)-1]["type"] != "done" {
		t.Fatalf("flux : %v", evs)
	}
	tl := h.(*server).store.Timeline(b)
	p := tl[0].Data["provenance"].([]any)
	if tl[0].Event != "user" || tl[0].Data["content"] != "resume ceci" || tl[0].Data["handoff_id"] != "h1" ||
		len(p) != 2 || p[1].(map[string]any)["session_id"] != a || p[0].(map[string]any)["title"] != "Avant" {
		t.Fatalf("timeline : %+v", tl[0])
	}
	u := lastUser(fake.Requests()[0]).(string)
	if !strings.HasPrefix(u, "[Message transferred from another Loom session]\nDirect source: model local, session « Source ».\n"+
		"Transfer route: m0 (session « Avant ») \u2192 local (session « Source »).") || !strings.HasSuffix(u, "--- transferred content ---\nresume ceci") {
		t.Fatalf("message transféré : %q", u)
	}
	if focusID(h) != a {
		t.Fatal("la cible d'un transfert ne devient pas focus")
	}
	// Relancé, le transfert garde son parcours et le même message (WEB-33).
	evs = events(t, post(h, "/fork", url.Values{"user_index": {"0"}, "message": {"resume ceci"}, "session_id": {b}}))
	if p, _ := find(evs, "text")["provenance"].([]any); len(p) != 2 {
		t.Fatalf("parcours perdu : %v", evs)
	}
	reqs := fake.Requests()
	if ms := messages(t, o, b); len(ms) != 2 || lastUser(reqs[len(reqs)-1]) != u {
		t.Fatalf("transfert relancé : %v", ms)
	}
}

// WEB-22 : deux sessions distantes génèrent en parallèle.
func TestParallelRemoteSessions(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}, Delay: time.Second})
	defer fake.Close()
	o := testOptions(t, fake)
	o.DefaultModel = "fort"
	h := New(o)
	srv := httptest.NewServer(h)
	defer srv.Close()
	a := newSession(t, h, url.Values{"title": {"A"}})["id"].(string)
	b := newSession(t, h, url.Values{"title": {"B"}})["id"].(string)
	firsts := make(chan time.Time, 2)
	var wg sync.WaitGroup
	for _, id := range []string{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ch := stream(t, livePost(t, srv.URL, "/chat", url.Values{"message": {"x"}, "session_id": {id}}))
			until(t, ch, "text")
			firsts <- time.Now()
			until(t, ch, "done")
		}()
	}
	wg.Wait()
	t1, t2 := <-firsts, <-firsts
	if d := t1.Sub(t2).Abs(); d > 900*time.Millisecond {
		t.Fatalf("premiers textes à %v d'écart : générations sérialisées", d)
	}
}

// WEB-23 : un seul travail à la fois sur le modèle local, la notice le dit.
func TestLocalSerialization(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	started, release := blocking(fake, fakellm.Reply{Text: []string{"seconde"}})
	defer release()
	o := testOptions(t, fake)
	h := New(o)
	srv := httptest.NewServer(h)
	defer srv.Close()
	a := newSession(t, h, url.Values{"title": {"A"}})["id"].(string)
	b := newSession(t, h, url.Values{"title": {"B"}})["id"].(string)
	first := stream(t, livePost(t, srv.URL, "/chat", url.Values{"message": {"x"}, "session_id": {a}}))
	wait(t, started)
	second := stream(t, livePost(t, srv.URL, "/chat", url.Values{"message": {"y"}, "session_id": {b}}))
	notice, _ := until(t, second, "notice")
	if !strings.HasPrefix(notice["text"].(string), "modèle local occupé : une autre session génère déjà sur la machine") {
		t.Fatalf("notice : %v", notice)
	}
	release()
	until(t, first, "done")
	if text, _ := until(t, second, "text"); text["text"] != "seconde" {
		t.Fatalf("second tour : %v", text)
	}
	until(t, second, "done")
}

// WEB-24, AGT-28 : file de notes et reprise sur note tardive.
func TestNotes(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	started, release := blocking(fake, fakellm.Reply{Text: []string{"reprise"}})
	defer release()
	o := testOptions(t, fake)
	h := New(o)
	srv := httptest.NewServer(h)
	defer srv.Close()
	id := newSession(t, h, nil)["id"].(string)

	if r := post(h, "/note", url.Values{"text": {"  "}, "session_id": {id}}); r.Code != 400 || decodeJSON(t, r)["error"] != "note vide" {
		t.Fatalf("note vide : %d", r.Code)
	}
	if r := post(h, "/note", url.Values{"text": {strings.Repeat("é", 5001)}, "session_id": {id}}); r.Code != 413 {
		t.Fatalf("note trop longue : %d", r.Code)
	}
	if r := post(h, "/note", url.Values{"text": {"x"}, "session_id": {"000000000000"}}); r.Code != 404 || decodeJSON(t, r)["error"] != "session inconnue" {
		t.Fatalf("session inconnue : %d", r.Code)
	}

	ch := stream(t, livePost(t, srv.URL, "/chat", url.Values{"message": {"long"}, "session_id": {id}}))
	wait(t, started)
	busy := post(h, "/chat", url.Values{"message": {"et ajoute un test"}, "session_id": {id}})
	wantPrefix(t, busy, 202, "message mis en file d'attente (génération en cours)")
	if r := decodeJSON(t, post(h, "/note", url.Values{"text": {"utilise C:/b"}, "session_id": {id}})); r["ok"] != true || r["queued"] != 2.0 {
		t.Fatalf("/note : %v", r)
	}
	release()
	all := drainAll(ch)
	var notes []string
	for _, e := range all {
		if e["type"] == "note" {
			notes = append(notes, e["text"].(string))
		}
	}
	// AGT-27 : injectées par la boucle au stop naturel, préfixées comme le modèle les voit.
	const prefix = "[User note received mid-turn"
	wrapped := func(s, text string) bool { return strings.HasPrefix(s, prefix) && strings.HasSuffix(s, "] "+text) }
	if len(notes) != 2 || !wrapped(notes[0], "et ajoute un test") || !wrapped(notes[1], "utilise C:/b") ||
		all[len(all)-1]["type"] != "done" || !strings.Contains(types(all), "note,user,note,") ||
		find(all[len(all)-6:], "text")["text"] != "reprise" {
		t.Fatalf("flux : %s %v", types(all), notes)
	}
	ms := messages(t, o, id)
	var roles []string
	for _, m := range ms {
		roles = append(roles, m["role"].(string)+":"+m["content"].(string))
	}
	if len(ms) != 5 || roles[0] != "user:long" || roles[1] != "assistant:première" ||
		!wrapped(strings.TrimPrefix(roles[2], "user:"), "et ajoute un test") ||
		!wrapped(strings.TrimPrefix(roles[3], "user:"), "utilise C:/b") || roles[4] != "assistant:reprise" {
		t.Fatalf("messages : %v", roles)
	}

	for i := 1; i <= 10; i++ {
		if r := post(h, "/note", url.Values{"text": {"n"}, "session_id": {id}}); r.Code != 200 {
			t.Fatalf("note %d : %d", i, r.Code)
		}
	}
	if r := post(h, "/note", url.Values{"text": {"n"}, "session_id": {id}}); r.Code != 429 {
		t.Fatalf("11e note : %d", r.Code)
	}
}

// WEB-25, AGT-29 : STOP garde la réponse partielle et pose le marqueur.
func TestStop(t *testing.T) {
	long := make([]string, 3000)
	for i := range long {
		long[i] = "a"
	}
	fake := fakellm.Start(fakellm.Reply{Text: long}, fakellm.Reply{Text: []string{"après"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	srv := httptest.NewServer(h)
	defer srv.Close()
	id := newSession(t, h, nil)["id"].(string)
	resp := livePost(t, srv.URL, "/chat", url.Values{"message": {"long"}, "session_id": {id}})
	ch := stream(t, resp)
	until(t, ch, "text")
	if r := post(h, "/cancel", url.Values{"session_id": {id}}); r.Code != 204 {
		t.Fatalf("/cancel : %d", r.Code)
	}
	rest := drainAll(ch)
	if find(rest, "done") != nil {
		t.Fatalf("STOP : done émis (%s)", core(rest))
	}
	next := post(h, "/chat", url.Values{"message": {"suite"}, "session_id": {id}})
	if next.Code != 200 {
		t.Fatalf("POST /chat après STOP : %d %q", next.Code, next.Body.String())
	}
	ms := messages(t, o, id)
	if len(ms) < 4 || ms[1]["role"] != "assistant" || !strings.HasPrefix(ms[1]["content"].(string), "a") ||
		ms[2]["content"] != "[Interrupted by the user here \u2014 the answer above is incomplete. Wait for the next instruction.]" {
		t.Fatalf("messages : %v", ms[:3])
	}
	if r := post(h, "/cancel", url.Values{"session_id": {"000000000000"}}); r.Code != 204 {
		t.Fatalf("/cancel inconnu : %d", r.Code)
	}
}

// WEB-25 : une note en file transforme le STOP en reprise.
func TestStopWithNoteResumes(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	started, release := blocking(fake, fakellm.Reply{Text: []string{"repris"}})
	defer release()
	o := testOptions(t, fake)
	h := New(o)
	srv := httptest.NewServer(h)
	defer srv.Close()
	id := newSession(t, h, nil)["id"].(string)
	ch := stream(t, livePost(t, srv.URL, "/chat", url.Values{"message": {"long"}, "session_id": {id}}))
	wait(t, started)
	post(h, "/note", url.Values{"text": {"change de cap"}, "session_id": {id}})
	post(h, "/cancel", url.Values{"session_id": {id}})
	release() // le faux modèle tient son verrou pendant Next : libérer la reprise
	all := drainAll(ch)
	if n := find(all, "note"); n == nil || n["text"] != "change de cap" || all[len(all)-1]["type"] != "done" {
		t.Fatalf("reprise : %s", types(all))
	}
	ms := messages(t, o, id)
	if ms[1]["content"] != "[Interrupted by the user here \u2014 the answer above is incomplete. Wait for the next instruction.]" ||
		ms[2]["content"] != "change de cap" || ms[3]["content"] != "repris" {
		t.Fatalf("messages : %v", ms)
	}
}

// WEB-26, AGT-30 : client parti, réponse partielle puis marqueur.
func TestClientGone(t *testing.T) {
	long := make([]string, 3000)
	for i := range long {
		long[i] = "b"
	}
	fake := fakellm.Start(fakellm.Reply{Text: long}, fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	srv := httptest.NewServer(h)
	defer srv.Close()
	id := newSession(t, h, nil)["id"].(string)
	resp := livePost(t, srv.URL, "/chat", url.Values{"message": {"long"}, "session_id": {id}})
	until(t, stream(t, resp), "text")
	resp.Body.Close()
	eventually(t, "marqueur de déconnexion", func() bool {
		ms := messages(t, o, id)
		return len(ms) == 3 && ms[2]["content"] == "[Interrupted by a new user submission \u2014 the answer above is incomplete.]"
	})
	if ms := messages(t, o, id); ms[1]["role"] != "assistant" || !strings.HasPrefix(ms[1]["content"].(string), "b") {
		t.Fatalf("réponse partielle : %v", ms[1])
	}
	if r := post(h, "/chat", url.Values{"message": {"encore"}, "session_id": {id}}); r.Code != 200 {
		t.Fatalf("session non libérée : %d", r.Code)
	}
}

// WEB-31, WEB-33 : suppression et compaction refusées pendant une génération.
func TestBusyRefusals(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	started, release := blocking(fake, fakellm.Reply{Text: []string{"ok"}})
	defer release()
	o := testOptions(t, fake)
	h := New(o)
	srv := httptest.NewServer(h)
	defer srv.Close()
	id := newSession(t, h, nil)["id"].(string)
	ch := stream(t, livePost(t, srv.URL, "/chat", url.Values{"message": {"x"}, "session_id": {id}}))
	wait(t, started)
	wantPrefix(t, post(h, "/session/delete", url.Values{"id": {id}}), 409, "occupé : cette session génère")
	wantPrefix(t, post(h, "/compact", url.Values{"session_id": {id}}), 429, "occupé : cette session génère déjà")
	release()
	drainAll(ch)
	if r := decodeJSON(t, post(h, "/session/delete", url.Values{"id": {id}})); r["ok"] != true {
		t.Fatalf("delete : %v", r)
	}
}

// MEM-03, MEM-04 : réflexion après un tour outillé, sortie filtrée avant écriture.
func TestReflection(t *testing.T) {
	body := strings.Repeat("Étape détaillée du savoir-faire à retenir. ", 3)
	reflection := `Voici : {"episodes":[{"text":"pytest -x arrête au premier échec"}],"memory_updates":["règle A",{"text":"règle A"}],` +
		`"new_skills":[{"name":"../evil","description":"Se déclenche quand test","body":"` + body + `"},` +
		`{"name":"Bon-Skill","description":"Se déclenche quand X arrive","body":"` + body + `"}]} fin`
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"a.txt"}`}}}},
		fakellm.Reply{Text: []string{"lu"}},
		fakellm.Reply{Text: []string{reflection}},
	)
	defer fake.Close()
	o := testOptions(t, fake)
	dir := t.TempDir()
	o.Reflect, o.ReflectMinActions, o.ReflectPrompt = true, 1, "REFLECT"
	o.LearnedSkillsDir = filepath.Join(dir, "learned")
	o.IdentitySoul, o.IdentityUser, o.IdentityMemory = filepath.Join(dir, "SOUL.md"), filepath.Join(dir, "USER.md"), filepath.Join(dir, "MEMORY.md")
	var mu sync.Mutex
	var remembered []string
	o.Remember = func(text, source string) error {
		mu.Lock()
		defer mu.Unlock()
		remembered = append(remembered, source+":"+text)
		return nil
	}
	h := New(o)
	newSession(t, h, url.Values{"model": {"fort"}, "title": {"déjà titrée"}})
	events(t, serve(h, chatReq(msg("lis a.txt"))))
	waitBackground(h)
	reqs := fake.Requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requêtes", len(reqs))
	}
	r := reqs[2].Body
	user := r["messages"].([]any)[1].(map[string]any)["content"].(string)
	if system(reqs[2]) != "REFLECT" || r["max_tokens"] != 800.0 ||
		user != "DEMANDE :\nlis a.txt\n\nACTIONS DU TOUR :\n- lu a.txt\n\nRÉPONSE FINALE :\nlu" {
		t.Fatalf("requête de réflexion : %v", r)
	}
	if strings.Join(remembered, "|") != "reflect:pytest -x arrête au premier échec" {
		t.Fatalf("épisodes : %v", remembered)
	}
	if b, _ := os.ReadFile(o.IdentityMemory); string(b) != "règle A\n" {
		t.Fatalf("MEMORY.md : %q", b)
	}
	entries, _ := os.ReadDir(o.LearnedSkillsDir)
	if len(entries) != 1 || entries[0].Name() != "bon-skill" {
		t.Fatalf("skills appris : %v", entries)
	}
	skill, _ := os.ReadFile(filepath.Join(o.LearnedSkillsDir, "bon-skill", "SKILL.md"))
	if !strings.HasPrefix(string(skill), "---\nname: bon-skill\ndescription: Se déclenche quand X arrive\nlearned: true\ncreated_at: ") ||
		!strings.Contains(string(skill), "\nuses: 0\n---\n"+strings.TrimSpace(body)+"\n") {
		t.Fatalf("SKILL.md : %q", skill)
	}
	if _, err := os.Stat(filepath.Join(dir, "evil")); !os.IsNotExist(err) {
		t.Fatal("chemin hors du dossier des skills écrit")
	}

	// Session privée : aucune réflexion.
	fake2 := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"a.txt"}`}}}},
		fakellm.Reply{Text: []string{"lu"}},
	)
	defer fake2.Close()
	o2 := testOptions(t, fake2)
	o2.Reflect, o2.ReflectMinActions, o2.ReflectPrompt = true, 1, "REFLECT"
	h2 := New(o2)
	newSession(t, h2, url.Values{"model": {"local"}})
	post(h2, "/local_only", url.Values{"local_only": {"1"}})
	events(t, serve(h2, chatReq(msg("lis a.txt"))))
	waitBackground(h2)
	if n := len(fake2.Requests()); n != 2 {
		t.Fatalf("session privée : %d requêtes (réflexion lancée ?)", n)
	}
}

// WEB-18 : deux sessions attendent un appel de même id (salvage-0) ; une décision sans
// session est ambiguë et n'est appliquée à aucune, avec session_id elle va à la bonne.
func TestToolDecisionTargetsItsSession(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	o.ConfirmTimeout = 2 * time.Second
	h := New(o)
	s := h.(*server)
	write := func(agent.Event) {}
	resA, resB := make(chan bool, 1), make(chan bool, 1)
	go func() { resA <- s.confirm(context.Background(), write, "a", "salvage-0", "run_shell", nil) }()
	go func() { resB <- s.confirm(context.Background(), write, "b", "salvage-0", "run_shell", nil) }()
	eventually(t, "deux attentes", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.pending) == 2 })
	post(h, "/tool_decision", url.Values{"id": {"salvage-0"}, "approve": {"1"}})
	post(h, "/tool_decision", url.Values{"id": {"salvage-0"}, "approve": {"1"}, "session_id": {"b"}})
	if !<-resB {
		t.Fatal("la décision avec session_id=b n'a pas atteint b")
	}
	if <-resA {
		t.Fatal("a a reçu une décision qui ne le visait pas")
	}
}

// AGT-31 : un événement monitor entre comme une paire appel/résultat `monitor_event_*`,
// persistée dans session.json ; le flux ne porte que les champs de WEB-11.
func TestMonitorEventEntersConversation(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"vu"}})
	defer fake.Close()
	o := testOptions(t, fake)
	served := false
	o.MonitorEvents = func(string) []agent.MonitorEvent {
		if served {
			return nil
		}
		served = true
		return []agent.MonitorEvent{{ID: "e1", MonitorID: "m1", Description: "build", Text: "ok", ModelContent: "[monitor] ok", Final: true}}
	}
	h := New(o)
	evs := events(t, serve(h, chatReq(msg("surveille"))))
	ev := find(evs, "monitor_event")
	if ev == nil || ev["monitor_id"] != "m1" || ev["text"] != "ok" || ev["_pair"] != nil {
		t.Fatalf("monitor_event : %v", ev)
	}
	var ids []string
	for _, m := range messages(t, o, focusID(h)) {
		if calls, ok := m["tool_calls"].([]any); ok {
			ids = append(ids, calls[0].(map[string]any)["id"].(string))
		}
		if m["role"] == "tool" {
			ids = append(ids, "tool:"+m["tool_call_id"].(string)+":"+m["content"].(string))
		}
	}
	if strings.Join(ids, "|") != "monitor_event_e1|tool:monitor_event_e1:[monitor] ok" {
		t.Fatalf("paire persistée : %v", ids)
	}
}
