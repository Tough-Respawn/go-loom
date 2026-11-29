package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

const wantOnlyThought = "(le modèle a seulement réfléchi \u2014 augmente max_tokens)"

func testOptions(t *testing.T, fake *fakellm.Server) Options {
	t.Helper()
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("x"), 0o644)
	c := &llm.Client{BaseURL: fake.URL}
	return Options{
		Models: []Model{
			{ID: "local", Name: "fake-local", Client: c},
			{ID: "fort", Name: "fake-fort", Client: c, Strong: true},
		},
		NewTools:     func() *tools.Registry { return tools.NewRegistry(tools.ListDir(root), tools.ReadFile(root, 40000)) },
		PromptLocal:  "LOCAL",
		PromptStrong: "FORT",
		MaxIters:     10,
		Log:          &bytes.Buffer{},
	}
}

func msg(s string) url.Values { return url.Values{"message": {s}} }

func chatReq(form url.Values) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(form.Encode()))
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

func wantText(t *testing.T, rec *httptest.ResponseRecorder, code int, body string) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); rec.Code != code || rec.Body.String() != body || ct != "text/plain; charset=utf-8" {
		t.Fatalf("réponse %d %q (%s), attendu %d %q", rec.Code, rec.Body.String(), ct, code, body)
	}
}

// events vérifie le format SSE (WEB-10) et rend les événements décodés.
func events(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	body := rec.Body.String()
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || ct != "text/event-stream; charset=utf-8" {
		t.Fatalf("réponse %d (%s) : %q", rec.Code, ct, body)
	}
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

func types(evs []map[string]any) string {
	var b []string
	for _, e := range evs {
		b = append(b, fmt.Sprint(e["type"]))
	}
	return strings.Join(b, ",")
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
	get := httptest.NewRequest(http.MethodGet, "/", nil)
	get.Header.Set("Sec-Fetch-Site", "cross-site")
	if rec := serve(h, get); rec.Code != 200 {
		t.Fatalf("GET filtré : %d", rec.Code)
	}
}

func TestChatToolTurnStream(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "list_dir", Args: []string{`{"path":"."}`}}}},
		fakellm.Reply{Text: []string{"Dossier listé : <a> & b"}},
	)
	defer fake.Close()
	rec := serve(New(testOptions(t, fake)), chatReq(msg("liste")))
	raw := rec.Body.String()
	evs := events(t, rec)
	if got := types(evs); got != "tool_begin,tool_args,usage,tool_call,tool_result,text,usage,done" {
		t.Fatalf("événements : %s", got)
	}
	if call, res := evs[3], evs[4]; call["id"] != "c1" || res["id"] != "c1" || res["ok"] != true {
		t.Fatalf("tool_call %v / tool_result %v", call, res)
	}
	if evs[5]["text"] != "Dossier listé : <a> & b" || !strings.Contains(raw, "listé : <a> & b") ||
		strings.Contains(raw, `\u00e9`) || strings.Contains(raw, `\u003c`) {
		t.Fatalf("texte échappé : %q", raw)
	}
	body := fake.Requests()[0].Body
	if body["model"] != "fake-local" || body["messages"].([]any)[0].(map[string]any)["content"] != "LOCAL" {
		t.Fatalf("requête modèle : %v", body)
	}
}

func TestChatCutStreamEmitsError(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"Bonjour", " le monde"}, CutAfter: 1})
	defer fake.Close()
	o := testOptions(t, fake)
	evs := events(t, serve(New(o), chatReq(msg("salut"))))
	if types(evs) != "text,error" || evs[1]["message"] != "erreur interne" || len(evs[1]) != 2 {
		t.Fatalf("événements : %v", evs)
	}
	if log := o.Log.(*bytes.Buffer).String(); !strings.Contains(log, "unexpected EOF") {
		t.Fatalf("trace absente du journal : %q", log)
	}
}

func TestChatWithoutTextSaysOnlyThought(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Reasoning: []string{"je pense"}})
	defer fake.Close()
	evs := events(t, serve(New(testOptions(t, fake)), chatReq(msg("x"))))
	if types(evs) != "reasoning,usage,text,done" || evs[2]["text"] != wantOnlyThought {
		t.Fatalf("événements : %v", evs)
	}
}

func TestChatKeepsSessionHistory(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"réponse 1"}}, fakellm.Reply{Text: []string{"réponse 2"}})
	defer fake.Close()
	o := testOptions(t, fake)
	o.DefaultModel = "fort"
	made, newTools := 0, o.NewTools
	o.NewTools = func() *tools.Registry { made++; return newTools() }
	h := New(o)
	events(t, serve(h, chatReq(msg("premier"))))
	id := h.(*server).focus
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
	if evs := events(t, serve(h, req)); types(evs) != "text,usage,done" {
		t.Fatalf("second tour : %s", types(evs))
	}

	second := fake.Requests()[1].Body
	var got []string
	for _, m := range second["messages"].([]any) {
		mm := m.(map[string]any)
		got = append(got, fmt.Sprint(mm["role"], ":", mm["content"]))
	}
	if want := "system:FORT|user:premier|assistant:réponse 1|user:second"; strings.Join(got, "|") != want {
		t.Fatalf("historique : %s", strings.Join(got, "|"))
	}
	if second["model"] != "fake-fort" || made != 1 {
		t.Fatalf("modèle %v, outils créés %d fois", second["model"], made)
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

func TestChatBusySessionReturns429(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	fake := fakellm.Start()
	fake.Next = func(int) fakellm.Reply {
		started <- struct{}{}
		<-release
		return fakellm.Reply{Text: []string{"ok"}}
	}
	defer fake.Close()
	h := New(testOptions(t, fake))
	first := make(chan *httptest.ResponseRecorder)
	go func() { first <- serve(h, chatReq(msg("long"))) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("la première génération n'a pas démarré")
	}
	busy := serve(h, chatReq(msg("encore")))
	close(release)
	wantText(t, busy, 429, "session occupée")
	if evs := events(t, <-first); types(evs) != "text,usage,done" {
		t.Fatalf("première génération : %s", types(evs))
	}
	if evs := events(t, serve(h, chatReq(msg("après")))); types(evs) != "text,usage,done" {
		t.Fatalf("session non libérée : %s", types(evs))
	}
}

func TestStaticPages(t *testing.T) {
	h := New(Options{})
	want, _ := staticFS.ReadFile("static/index.html")
	for _, p := range []string{"/", "/static/index.html"} {
		rec := serve(h, httptest.NewRequest(http.MethodGet, p, nil))
		if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || ct != "text/html; charset=utf-8" || rec.Body.String() != string(want) {
			t.Fatalf("GET %s : %d (%s)", p, rec.Code, ct)
		}
	}
	if regexp.MustCompile(`src\s*=\s*["']?https?://`).Match(want) {
		t.Fatal("index.html référence une URL externe en src")
	}
	if rec := serve(h, httptest.NewRequest(http.MethodGet, "/static/absent.js", nil)); rec.Code != 404 {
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
