package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/media"
)

// webComfy : faux ComfyUI qui rend un PNG pour tout prompt_id et note ce qu'il reçoit.
type webComfy struct {
	srv     *httptest.Server
	dir     string
	mu      sync.Mutex
	graphs  []string
	uploads []string
	frees   []map[string]any
}

func newWebComfy(t *testing.T) *webComfy {
	c := &webComfy{dir: t.TempDir()}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /system_stats", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{}`) })
	mux.HandleFunc("POST /upload/image", func(w http.ResponseWriter, r *http.Request) {
		_, hdr, _ := r.FormFile("image")
		c.mu.Lock()
		c.uploads = append(c.uploads, hdr.Filename)
		c.mu.Unlock()
		fmt.Fprintf(w, `{"name":%q}`, hdr.Filename)
	})
	mux.HandleFunc("POST /prompt", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.graphs = append(c.graphs, string(b))
		c.mu.Unlock()
		fmt.Fprint(w, `{"prompt_id":"p1"}`)
	})
	mux.HandleFunc("GET /history/{id}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"p1":{"status":{"status_str":"success"},"outputs":{"9":{"images":[{"filename":"loom_00001_.png","subfolder":"","type":"output"}]}}}}`)
	})
	mux.HandleFunc("GET /view", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("\x89PNG\r\n\x1a\nfake")) })
	mux.HandleFunc("POST /free", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		c.mu.Lock()
		c.frees = append(c.frees, body)
		c.mu.Unlock()
	})
	c.srv = httptest.NewServer(mux)
	t.Cleanup(c.srv.Close)
	return c
}

func (c *webComfy) engine() *media.Comfy {
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(c.srv.URL, "http://"))
	p, _ := strconv.Atoi(port)
	return &media.Comfy{Dir: c.dir, Port: p, PollEvery: 5 * time.Millisecond}
}

func (c *webComfy) lastGraph() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.graphs) == 0 {
		return ""
	}
	return c.graphs[len(c.graphs)-1]
}

const testWorkflow = `{"6":{"inputs":{"text":"{PROMPT}"}},"3":{"inputs":{"seed":"{SEED}","width":"{WIDTH}","height":"{HEIGHT}"}}}`

// mediaOptions : un modèle image `sdxl` servi par le faux ComfyUI.
func mediaOptions(t *testing.T, fake *fakellm.Server, comfy *webComfy, workflow, refiner string) (Options, *int) {
	o := testOptions(t, fake)
	wf := filepath.Join(t.TempDir(), "workflow.json")
	os.WriteFile(wf, []byte(workflow), 0o644)
	unloads := 0
	mo := &MediaOptions{
		RefinePrompt: "REFINE",
		UnloadLocal:  func() bool { unloads++; return true },
	}
	mo.Add(MediaModel{
		Media:  config.Media{ID: "sdxl", Kind: "image", Workflow: wf, Width: 1024, Height: 1024, Timeout: 5, Refiner: refiner, RefineHints: "Prose."},
		Engine: comfy.engine(),
	})
	o.Media = mo
	return o, &unloads
}

func newImageSession(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := post(h, "/session/new", url.Values{"model": {"sdxl"}})
	if rec.Code != 200 {
		t.Fatalf("session/new : %d %s", rec.Code, rec.Body)
	}
	return focusID(h)
}

func TestImageModelGeneratesThroughChat(t *testing.T) { // WEB-21, MOD-41
	fake := fakellm.Start(fakellm.Reply{Text: []string{"jamais appelé"}})
	defer fake.Close()
	comfy := newWebComfy(t)
	o, unloads := mediaOptions(t, fake, comfy, testWorkflow, "")
	h := New(o)
	sid := newImageSession(t, h)
	evs := events(t, post(h, "/chat", url.Values{"message": {"un chat"}, "session_id": {sid}}))
	var labels []string
	for _, e := range evs {
		if e["type"] == "status" {
			labels = append(labels, e["label"].(string))
		}
	}
	if strings.Join(labels, "|") != "préparation du moteur image…|génération de l'image…|" || evs[len(evs)-1]["type"] != "status" || find(evs, "done") != nil {
		t.Fatalf("phases : %v", evs)
	}
	text := find(evs, "text")["text"].(string)
	gen := filepath.Join(o.SessionsDir, sid, "generated")
	files, _ := filepath.Glob(filepath.Join(gen, "loom_*.png"))
	if len(files) != 1 {
		t.Fatalf("fichier généré : %v", files)
	}
	name := filepath.Base(files[0])
	want := "![un chat](/genimg/" + sid + "/" + name + ")\n\nImage écrite : `" + files[0] + "`"
	if text != want {
		t.Fatalf("texte :\n got %q\nwant %q", text, want)
	}
	if g := comfy.lastGraph(); !strings.Contains(g, `"un chat"`) || strings.Contains(g, "{SEED}") || !strings.Contains(g, `"width":1024`) {
		t.Fatalf("graphe : %s", g)
	}
	if *unloads != 1 || len(fake.Requests()) != 0 {
		t.Fatalf("déchargement %d, requêtes modèle %d", *unloads, len(fake.Requests()))
	}
	rec := get(h, "/genimg/"+sid+"/"+name)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("GET média : %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	msgs := messages(t, o, sid)
	if len(msgs) != 2 || msgs[0]["content"] != "un chat" || msgs[1]["content"] != want {
		t.Fatalf("session.json : %v", msgs)
	}
	events(t, post(h, "/fork", url.Values{"user_index": {"0"}, "message": {"un chat"}, "session_id": {sid}}))
	if msgs = messages(t, o, sid); len(msgs) != 2 || msgs[0]["content"] != "un chat" || userLines(t, h, sid) != "un chat" {
		t.Fatalf("image relancée : %v", msgs)
	}
	if reason, _ := h.(*server).machine.state(); reason != "" {
		t.Fatalf("verrou machine tenu après la génération : %q", reason)
	}
	if row := decodeJSON(t, get(h, "/sessions")); !strings.Contains(fmt.Sprint(row), "kind:image") {
		t.Fatalf("kind image absent : %v", row)
	}
}

func TestImageRefinerFormatAndPhoto(t *testing.T) { // MOD-42
	fake := fakellm.Start(fakellm.Reply{Text: []string{"  \"a red fox   [format: portrait]\" "}})
	defer fake.Close()
	comfy := newWebComfy(t)
	o, _ := mediaOptions(t, fake, comfy, testWorkflow, "local")
	h := New(o)
	sid := newImageSession(t, h)
	evs := events(t, post(h, "/chat", url.Values{"message": {"un renard roux"}, "session_id": {sid}}))
	if g := comfy.lastGraph(); !strings.Contains(g, `"a red fox"`) || !strings.Contains(g, `"width":832`) || !strings.Contains(g, `"height":1216`) {
		t.Fatalf("graphe : %s", g)
	}
	if !strings.Contains(fmt.Sprint(evs), "affinage du prompt (local)…") ||
		!strings.HasSuffix(find(evs, "text")["text"].(string), "\n\nPrompt affiné (local) : `a red fox`") {
		t.Fatalf("flux : %v", evs)
	}
	req := fake.Requests()[0].Body
	msgs := req["messages"].([]any)
	sys := msgs[0].(map[string]any)["content"].(string)
	kw, _ := req["chat_template_kwargs"].(map[string]any)
	if sys != "REFINE\n\nTARGET-MODEL RULES (override the above when they conflict):\nProse." || req["max_tokens"] != 512.0 ||
		kw["enable_thinking"] != false || msgs[1].(map[string]any)["content"] != "un renard roux" {
		t.Fatalf("requête d'affinage : %v", req)
	}

	// Photo citée : retirée du texte, envoyée à ComfyUI, consigne d'édition au raffineur.
	photo := filepath.Join(t.TempDir(), "moi.jpg")
	os.WriteFile(photo, []byte("JPEG"), 0o644)
	edit := `{"1":{"inputs":{"image":"{IMAGE}","text":"{PROMPT}"}}}`
	os.WriteFile(o.Media.List()[0].Workflow, []byte(edit), 0o644)
	post(h, "/chat", url.Values{"message": {`"` + photo + `" mets-la en noir et blanc`}, "session_id": {sid}})
	user := fake.Requests()[1].Body["messages"].([]any)[1].(map[string]any)["content"]
	if user != "[An input photo is attached; write an EDIT instruction: what to change, what must stay identical.] mets-la en noir et blanc" ||
		len(comfy.uploads) != 1 || comfy.uploads[0] != "moi.jpg" {
		t.Fatalf("édition : %q, uploads %v", user, comfy.uploads)
	}
}

func TestImageRefinerFailureAndPrivateRemote(t *testing.T) { // MOD-42, WEB-21
	fake := fakellm.Start(fakellm.Reply{Status: 500, Body: "boom"})
	defer fake.Close()
	comfy := newWebComfy(t)
	o, _ := mediaOptions(t, fake, comfy, testWorkflow, "local")
	h := New(o)
	sid := newImageSession(t, h)
	evs := events(t, post(h, "/chat", url.Values{"message": {"un chat"}, "session_id": {sid}}))
	n := find(evs, "notice")
	if n == nil || n["text"] != "affinage indisponible — prompt envoyé tel quel." || !strings.Contains(comfy.lastGraph(), `"un chat"`) {
		t.Fatalf("échec d'affinage : %v", evs)
	}
	// Session privée : un raffineur distant est sauté, rien ne sort.
	o2, _ := mediaOptions(t, fake, comfy, testWorkflow, "fort")
	h2 := New(o2)
	sid2 := newImageSession(t, h2)
	post(h2, "/local_only", url.Values{"local_only": {"1"}, "session_id": {sid2}})
	before := len(fake.Requests())
	evs = events(t, post(h2, "/chat", url.Values{"message": {"un chien"}, "session_id": {sid2}}))
	if len(fake.Requests()) != before || strings.Contains(fmt.Sprint(evs), "affinage") || !strings.Contains(comfy.lastGraph(), `"un chien"`) {
		t.Fatalf("raffineur distant en session privée : %v", evs)
	}
}

func TestImageEngineMissingIsShownInThread(t *testing.T) { // MOD-40
	fake := fakellm.Start(fakellm.Reply{Text: []string{"x"}})
	defer fake.Close()
	o, _ := mediaOptions(t, fake, newWebComfy(t), testWorkflow, "")
	dir := t.TempDir()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	m := o.Media.List()[0]
	m.Engine = &media.Comfy{Dir: dir, Port: port}
	o.Media.Add(m)
	h := New(o)
	sid := newImageSession(t, h)
	evs := events(t, post(h, "/chat", url.Values{"message": {"un chat"}, "session_id": {sid}}))
	text := find(evs, "text")["text"].(string)
	if text != "[génération d'image interrompue : ComfyUI introuvable ("+m.Engine.Python()+") — vérifie comfy_dir dans model.toml.]" ||
		evs[len(evs)-1]["label"] != "" {
		t.Fatalf("flux : %v", evs)
	}
}

func TestLocalTurnFreesImageEngines(t *testing.T) { // MOD-43
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	comfy := newWebComfy(t)
	for _, c := range []struct {
		ram, size  int
		freeMemory bool
		notice     bool
	}{{16000, 20000, true, true}, {30000, 20000, false, false}, {64000, 0, true, true}} { // taille inconnue : cache vidé
		o, _ := mediaOptions(t, fake, comfy, testWorkflow, "")
		o.Media.RAMAvailableMB = func() int { return c.ram }
		o.Media.LocalSizeMB = func(id string) int { return map[string]int{"local": c.size}[id] }
		h := New(o)
		comfy.frees = nil
		evs := events(t, post(h, "/chat", msg("bonjour")))
		if len(comfy.frees) != 1 || comfy.frees[0]["free_memory"] != c.freeMemory || comfy.frees[0]["unload_models"] != true {
			t.Fatalf("RAM %d : free %v", c.ram, comfy.frees)
		}
		got := strings.Contains(fmt.Sprint(evs), "moteur image déchargé de la RAM (insuffisante pour garder LLM + cache image ensemble) : la prochaine image repaiera le chargement disque.")
		if got != c.notice {
			t.Fatalf("RAM %d : notice %v, flux %v", c.ram, got, evs)
		}
	}
}

func TestGenimgRoutes(t *testing.T) { // WEB-08
	fake := fakellm.Start(fakellm.Reply{Text: []string{"x"}})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	legacy := filepath.Join(filepath.Dir(o.SessionsDir), "generated")
	os.MkdirAll(legacy, 0o755)
	os.WriteFile(filepath.Join(legacy, "vieux.png"), []byte("png"), 0o644)
	wantText(t, get(h, "/genimg/xyz/a.png"), 404, "session invalide")
	if rec := get(h, "/genimg/..%5C..%5Cx/a.png"); rec.Code != 404 {
		t.Fatalf("traversée : %d", rec.Code)
	}
	if rec := get(h, "/genimg/0123456789ab/..%5C..%5Csession.json"); rec.Code != 404 {
		t.Fatalf("nom hors du dossier : %d", rec.Code)
	}
	if rec := get(h, "/genimg/vieux.png"); rec.Code != 200 || rec.Body.String() != "png" {
		t.Fatalf("emplacement hérité : %d", rec.Code)
	}
}

func TestModelsFragmentListsMedia(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"x"}})
	defer fake.Close()
	o, _ := mediaOptions(t, fake, newWebComfy(t), testWorkflow, "")
	o.Media.Add(MediaModel{Media: config.Media{ID: "wan", Kind: "video", Description: "clip"}})
	h := New(o)
	frag := h.(*server).modelsFragment("sdxl")
	if !strings.Contains(frag, `<option value="local">local</option><option class="opt-image" value="sdxl" selected title="">sdxl</option><option class="opt-video" value="wan" title="clip">wan</option></optgroup>`) {
		t.Fatalf("sélecteur : %s", frag)
	}
}
