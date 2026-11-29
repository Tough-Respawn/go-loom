package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/session"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

const wantOnlyThought = "(le modèle a seulement réfléchi — augmente max_tokens)"

// lockedBuffer est un journal partagé par le serveur et ses tâches de fond.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// testOptions : deux modèles locaux à un slot (aucun titre inféré, pas de réflexion),
// le workspace et la racine des sessions dans un dossier temporaire.
func testOptions(t *testing.T, fake *fakellm.Server) Options {
	t.Helper()
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("x"), 0o644)
	c := &llm.Client{BaseURL: fake.URL}
	return Options{
		Models: []Model{
			{ID: "local", Name: "fake-local", Client: c, Local: true, Slots: 1, Context: 32768},
			{ID: "fort", Name: "fake-fort", Client: c, Strong: true},
		},
		NewTools: func(env ToolEnv) *tools.Registry {
			return tools.NewRegistry(tools.ListDir(env.Workspace), tools.ReadFile(env.Workspace, 40000))
		},
		Enabled:       []string{"list_dir", "read_file"},
		PromptLocal:   "LOCAL",
		PromptStrong:  "FORT",
		SystemBlock:   "# Système\nTEST",
		MaxIters:      10,
		Log:           &lockedBuffer{},
		SessionsDir:   filepath.Join(root, "var", "sessions"),
		Workspace:     root,
		InterruptWait: 2 * time.Second,
	}
}

func msg(s string) url.Values { return url.Values{"message": {s}} }

func chatReq(form url.Values) *http.Request { return postReq("/chat", form) }

func postReq(path string, form url.Values) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	if req.Host == "example.com" { // hôte par défaut de httptest : un navigateur local
		req.Host = "127.0.0.1:8000"
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func post(h http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	return serve(h, postReq(path, form))
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	return serve(h, httptest.NewRequest(http.MethodGet, path, nil))
}

// waitBackground attend les tâches de fond (titre, réflexion) du serveur.
func waitBackground(h http.Handler) { h.(*server).bg.Wait() }

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("réponse %d non JSON : %q", rec.Code, rec.Body.String())
	}
	return m
}

// sessionFile relit session.json depuis le disque.
func sessionFile(t *testing.T, o Options, id string) map[string]any {
	t.Helper()
	raw, err := session.ReadRetry(filepath.Join(o.SessionsDir, id, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func conversation(t *testing.T, o Options, id string) map[string]any {
	return sessionFile(t, o, id)["conversation"].(map[string]any)
}

func messages(t *testing.T, o Options, id string) []map[string]any {
	var out []map[string]any
	for _, m := range conversation(t, o, id)["messages"].([]any) {
		out = append(out, m.(map[string]any))
	}
	return out
}

func focusID(h http.Handler) string {
	s := h.(*server)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.focus
}

// Protection contre le DNS rebinding : un domaine tiers résolu vers 127.0.0.1 garde
// son nom dans Host, et ses requêtes sont « same-origin » pour le navigateur.
func TestRejectsForeignHost(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	h := New(testOptions(t, fake))
	for _, host := range []string{"evil.example:8000", "evil.example", "192.168.1.10:8000"} {
		get := httptest.NewRequest(http.MethodGet, "/", nil)
		get.Host = host
		wantText(t, serve(h, get), 403, "hôte refusé")
		post := chatReq(msg("lis ~/.ssh/id_rsa"))
		post.Host = host
		post.Header.Set("Sec-Fetch-Site", "same-origin")
		wantText(t, serve(h, post), 403, "hôte refusé")
	}
	for _, host := range []string{"127.0.0.1:8000", "localhost:8000", "[::1]:8000", "localhost"} {
		get := httptest.NewRequest(http.MethodGet, "/", nil)
		get.Host = host
		if rec := serve(h, get); rec.Code != 200 {
			t.Errorf("%s : %d", host, rec.Code)
		}
	}
	if len(fake.Requests()) != 0 {
		t.Fatalf("le modèle a été appelé %d fois", len(fake.Requests()))
	}
}

// WEB-06 : toute réponse porte la CSP exacte de la spec, refus d'hôte et 404 compris. Une
// route qui pose la sienne la garde : bac à sable vérifié par TestScratchArtifacts (WEB-08).
func TestCSPOnEveryResponse(t *testing.T) {
	const want = "default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval'; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: blob:; font-src 'self' data:; media-src 'self' data: blob:; connect-src 'self'; " +
		"frame-src 'self' blob: data:; object-src 'none'; base-uri 'self'; form-action 'self'"
	fake := fakellm.Start()
	defer fake.Close()
	h := New(testOptions(t, fake))
	foreign := httptest.NewRequest(http.MethodGet, "/", nil)
	foreign.Host = "evil.example"
	for path, rec := range map[string]*httptest.ResponseRecorder{"/": get(h, "/"), "/sessions": get(h, "/sessions"),
		"/absent": get(h, "/absent"), "hôte refusé": serve(h, foreign)} {
		if got := rec.Header().Values("Content-Security-Policy"); len(got) != 1 || got[0] != want {
			t.Errorf("%s : CSP %q", path, got)
		}
	}
}

func wantText(t *testing.T, rec *httptest.ResponseRecorder, code int, body string) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); rec.Code != code || rec.Body.String() != body || ct != "text/plain; charset=utf-8" {
		t.Fatalf("réponse %d %q (%s), attendu %d %q", rec.Code, rec.Body.String(), ct, code, body)
	}
}

func wantPrefix(t *testing.T, rec *httptest.ResponseRecorder, code int, prefix string) {
	t.Helper()
	if rec.Code != code || !strings.HasPrefix(rec.Body.String(), prefix) {
		t.Fatalf("réponse %d %q, attendu %d commençant par %q", rec.Code, rec.Body.String(), code, prefix)
	}
}

// parseSSE vérifie le format SSE (WEB-10) et rend les événements décodés.
func parseSSE(t *testing.T, body string) []map[string]any {
	t.Helper()
	if !strings.HasSuffix(body, "\n\n") {
		t.Fatalf("flux mal terminé : %q", body)
	}
	var out []map[string]any
	for _, block := range strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n") {
		data, ok := strings.CutPrefix(block, "data: ")
		if !ok || !strings.HasPrefix(data, `{"type":`) || strings.Contains(data, "\n") {
			t.Fatalf("trame invalide : %q", block)
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatalf("trame %q : %v", block, err)
		}
		out = append(out, e)
	}
	return out
}

func events(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || ct != "text/event-stream; charset=utf-8" {
		t.Fatalf("réponse %d (%s) : %q", rec.Code, ct, rec.Body.String())
	}
	return parseSSE(t, rec.Body.String())
}

func types(evs []map[string]any) string {
	var b []string
	for _, e := range evs {
		b = append(b, fmt.Sprint(e["type"]))
	}
	return strings.Join(b, ",")
}

// core rend les types hors métriques, totaux et titre provisoire.
func core(evs []map[string]any) string {
	var b []string
	for _, e := range evs {
		switch e["type"] {
		case "metrics", "totals", "session_title":
		default:
			b = append(b, fmt.Sprint(e["type"]))
		}
	}
	return strings.Join(b, ",")
}

func find(evs []map[string]any, typ string) map[string]any {
	for _, e := range evs {
		if e["type"] == typ {
			return e
		}
	}
	return nil
}

// stream lit un flux SSE réel au fil de l'eau.
func stream(t *testing.T, resp *http.Response) <-chan map[string]any {
	t.Helper()
	out := make(chan map[string]any, 1000)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue
			}
			var e map[string]any
			if json.Unmarshal([]byte(data), &e) == nil {
				out <- e
			}
		}
	}()
	return out
}

func until(t *testing.T, ch <-chan map[string]any, typ string) (map[string]any, []map[string]any) {
	t.Helper()
	var seen []map[string]any
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatalf("flux fermé avant %s : %s", typ, types(seen))
			}
			seen = append(seen, e)
			if e["type"] == typ {
				return e, seen
			}
		case <-timeout:
			t.Fatalf("pas de %s en 10 s : %s", typ, types(seen))
		}
	}
}

func drainAll(ch <-chan map[string]any) []map[string]any {
	var all []map[string]any
	for e := range ch {
		all = append(all, e)
	}
	return all
}

func livePost(t *testing.T, base, path string, form url.Values) *http.Response {
	t.Helper()
	resp, err := http.PostForm(base+path, form)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("%s : jamais constaté en 10 s", what)
}

func TestChatRejectsInvalidMessage(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	h := New(testOptions(t, fake))
	for _, m := range []string{"", "  \n ", strings.Repeat("é", 5001)} {
		wantText(t, serve(h, chatReq(msg(m))), 400, "message invalide")
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("%d requêtes au modèle", n)
	}
	if evs := events(t, serve(h, chatReq(msg(strings.Repeat("é", 5000))))); evs[len(evs)-1]["type"] != "done" {
		t.Fatalf("5000 caractères refusés : %s", types(evs))
	}
}

func TestChatUnknownSession(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	h := New(testOptions(t, fake))
	wantText(t, serve(h, chatReq(url.Values{"message": {"bonjour"}, "session_id": {"000000000000"}})), 404, "session introuvable")
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("repli sur une autre session : %d requêtes", n)
	}
}

func TestCSRFGuard(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	h := New(testOptions(t, fake))
	for _, site := range []string{"cross-site", "same-site"} {
		for _, req := range []*http.Request{chatReq(msg("bonjour")), httptest.NewRequest(http.MethodPost, "/cancel", nil)} {
			req.Header.Set("Sec-Fetch-Site", site)
			wantText(t, serve(h, req), 403, "requête cross-origin refusée (CSRF)")
		}
	}
	req := chatReq(msg("bonjour"))
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if evs := events(t, serve(h, req)); evs[len(evs)-1]["type"] != "done" {
		t.Fatalf("same-origin : %s", types(evs))
	}
	cancel := httptest.NewRequest(http.MethodPost, "/cancel", nil)
	cancel.Header.Set("Sec-Fetch-Site", "same-origin")
	if rec := serve(h, cancel); rec.Code != 204 {
		t.Fatalf("/cancel same-origin : %d", rec.Code)
	}
	get := httptest.NewRequest(http.MethodGet, "/", nil)
	get.Header.Set("Sec-Fetch-Site", "cross-site")
	if rec := serve(h, get); rec.Code != 200 {
		t.Fatalf("GET filtré : %d", rec.Code)
	}
}

// WEB-11 : métriques et totaux suivent chaque usage.
func TestChatToolTurnStream(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "list_dir", Args: []string{`{"path":"."}`}}}},
		fakellm.Reply{Text: []string{"Dossier listé : <a> & b"}},
	)
	defer fake.Close()
	rec := serve(New(testOptions(t, fake)), chatReq(msg("liste")))
	raw := rec.Body.String()
	evs := events(t, rec)
	if got := core(evs); got != "tool_begin,tool_args,usage,tool_call,tool_result,text,usage,done" {
		t.Fatalf("événements : %s", got)
	}
	if got := types(evs); !strings.Contains(got, "usage,metrics,totals,tool_call") || !strings.Contains(got, "text,metrics,usage") {
		t.Fatalf("métriques : %s", got)
	}
	call, res := find(evs, "tool_call"), find(evs, "tool_result")
	if call["id"] != "c1" || res["id"] != "c1" || res["ok"] != true {
		t.Fatalf("tool_call %v / tool_result %v", call, res)
	}
	if find(evs, "text")["text"] != "Dossier listé : <a> & b" || !strings.Contains(raw, "listé : <a> & b") ||
		strings.Contains(raw, `\`+"u00e9") || strings.Contains(raw, `\`+"u003c") {
		t.Fatalf("texte échappé : %q", raw)
	}
	tot := find(evs, "totals")
	if tot["tokens_in"] != 10.0 || tot["api_calls"] != 1.0 || tot["context_window"] != 32768.0 || tot["context_source"] != "local" {
		t.Fatalf("totals : %v", tot)
	}
	body := fake.Requests()[0].Body
	system := body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if body["model"] != "fake-local" || !strings.HasPrefix(system, "LOCAL\n\n# Ton moteur") {
		t.Fatalf("requête modèle : %v", body)
	}
}

// Une coupure de connexion en plein flux est une erreur du serveur modèle (AGT-25) :
// texte d'interruption, raison api_error, puis fin normale du tour.
func TestChatCutStreamEndsWithInterruption(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"Bonjour", " le monde"}, CutAfter: 1})
	defer fake.Close()
	o := testOptions(t, fake)
	evs := events(t, serve(New(o), chatReq(msg("salut"))))
	var texts []string
	for _, e := range evs {
		if e["type"] == "text" {
			texts = append(texts, e["text"].(string))
		}
	}
	joined := strings.Join(texts, "")
	if !strings.HasPrefix(joined, "Bonjour") || !strings.Contains(joined, "[génération interrompue") || evs[len(evs)-1]["type"] != "done" {
		t.Fatalf("événements : %v", evs)
	}
}

// Une réponse faite seulement de raisonnement est une réponse vide (AGT-18) : 2 relances
// `réponse vide`, puis le texte d'interruption et la fin du tour.
func TestChatReasoningOnlyIsEmptyResponse(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Reasoning: []string{"je pense"}})
	defer fake.Close()
	evs := events(t, serve(New(testOptions(t, fake)), chatReq(msg("x"))))
	harness, last := 0, ""
	for _, e := range evs {
		switch e["type"] {
		case "harness":
			if e["kind"] == "réponse vide" {
				harness++
			}
		case "text":
			last = e["text"].(string)
		}
	}
	if len(fake.Requests()) != 3 || harness != 2 || !strings.Contains(last, "réponse vide malgré les relances") ||
		evs[len(evs)-1]["type"] != "done" {
		t.Fatalf("requêtes=%d relances=%d dernier texte=%q", len(fake.Requests()), harness, last)
	}
}

func TestChatKeepsSessionHistory(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"réponse 1"}}, fakellm.Reply{Text: []string{"réponse 2"}})
	defer fake.Close()
	o := testOptions(t, fake)
	o.DefaultModel = "fort"
	h := New(o)
	events(t, serve(h, chatReq(msg("premier"))))
	waitBackground(h) // titre inféré du modèle distant
	id := focusID(h)
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(id) {
		t.Fatalf("id de session : %q", id)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("message", "  second  ")
	mw.WriteField("session_id", id)
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/chat", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if evs := events(t, serve(h, req)); core(evs) != "text,usage,done" {
		t.Fatalf("second tour : %s", types(evs))
	}

	var second map[string]any
	for _, r := range fake.Requests() {
		if n := len(r.Body["messages"].([]any)); n == 4 {
			second = r.Body
		}
	}
	var got []string
	for _, m := range second["messages"].([]any)[1:] {
		mm := m.(map[string]any)
		got = append(got, fmt.Sprint(mm["role"], ":", mm["content"]))
	}
	if want := "user:premier|assistant:réponse 1|user:second"; strings.Join(got, "|") != want {
		t.Fatalf("historique : %s", strings.Join(got, "|"))
	}
	if second["model"] != "fake-fort" || !strings.HasPrefix(second["messages"].([]any)[0].(map[string]any)["content"].(string), "FORT") {
		t.Fatalf("modèle %v", second["model"])
	}
}

func TestChatUnknownDefaultModelFallsBackToFirst(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	o.DefaultModel = "absent"
	events(t, serve(New(o), chatReq(msg("x"))))
	if m := fake.Requests()[0].Body["model"]; m != "fake-local" {
		t.Fatalf("modèle : %v", m)
	}
}

func TestStaticPages(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	h := New(testOptions(t, fake))
	want, _ := staticFS.ReadFile("static/app.js")
	rec := get(h, "/static/app.js")
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || !strings.Contains(ct, "charset=utf-8") || rec.Body.String() != string(want) {
		t.Fatalf("GET /static/app.js : %d (%s)", rec.Code, ct)
	}
	page := get(h, "/")
	if ct := page.Header().Get("Content-Type"); page.Code != 200 || ct != "text/html; charset=utf-8" {
		t.Fatalf("GET / : %d (%s)", page.Code, ct)
	}
	if regexp.MustCompile(`src\s*=\s*["']?https?://`).MatchString(page.Body.String()) {
		t.Fatal("index.html référence une URL externe en src")
	}
	if rec := get(h, "/static/absent.js"); rec.Code != 404 {
		t.Fatalf("statique absent : %d", rec.Code)
	}
}

func TestWithCharset(t *testing.T) {
	for in, want := range map[string]string{
		"text/css":                 "text/css; charset=utf-8",
		"application/javascript":   "application/javascript; charset=utf-8",
		"application/json":         "application/json; charset=utf-8",
		"image/svg+xml":            "image/svg+xml; charset=utf-8",
		"text/html; Charset=UTF-8": "text/html; Charset=UTF-8",
		"image/png":                "image/png",
	} {
		if got := withCharset(in); got != want {
			t.Errorf("withCharset(%q) = %q, attendu %q", in, got, want)
		}
	}
}

// readAll lit tout le corps d'une réponse réelle.
func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
