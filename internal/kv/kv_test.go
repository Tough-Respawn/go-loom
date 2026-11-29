package kv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer imite les routes de slot de llama-server.
type fakeServer struct {
	*httptest.Server
	mu      sync.Mutex
	calls   []string // "POST /slots/0?action=save {"filename":...}"
	save    func(w http.ResponseWriter)
	restore func(w http.ResponseWriter)
	nPrompt int // n_prompt_tokens du slot 0 dans GET /slots
	hang    chan struct{}
}

func newFake(t *testing.T) *fakeServer {
	f := &fakeServer{hang: make(chan struct{}), nPrompt: 100}
	f.save = func(w http.ResponseWriter) {
		fmt.Fprint(w, `{"id_slot":0,"filename":"turnend.kv","n_saved":42,"n_written":1000}`)
	}
	f.restore = func(w http.ResponseWriter) {
		fmt.Fprint(w, `{"id_slot":0,"filename":"turnend.kv","n_restored":42,"n_read":1000}`)
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
		save, restore, n := f.save, f.restore, f.nPrompt
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/slots/0" && r.URL.Query().Get("action") == "save":
			save(w)
		case r.URL.Path == "/slots/0" && r.URL.Query().Get("action") == "restore":
			restore(w)
		case r.URL.Path == "/slots" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `[{"id":0,"n_prompt_tokens":%d},{"id":1,"n_prompt_tokens":5}]`, n)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() { close(f.hang); f.Close() })
	return f
}

func (f *fakeServer) slotCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.Contains(c, "action=") {
			out = append(out, c)
		}
	}
	return out
}

type logLine struct {
	event  string
	fields map[string]any
}

func newCache(t *testing.T, f *fakeServer) (*Cache, *[]logLine, *strings.Builder) {
	var mu sync.Mutex
	var lines []logLine
	console := &strings.Builder{}
	c := &Cache{Root: f.URL, Dir: t.TempDir(), Timeout: 300 * time.Millisecond, Console: console,
		Log: func(event string, kv ...any) {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			mu.Lock()
			lines = append(lines, logLine{event, m})
			mu.Unlock()
		}}
	return c, &lines, console
}

func last(lines *[]logLine) map[string]any {
	l := *lines
	if len(l) == 0 {
		return nil
	}
	return l[len(l)-1].fields
}

// CTX-20 : slots d'un modèle et slot annexe.
func TestSlots(t *testing.T) {
	for _, c := range []struct {
		par, want int
		iso       bool
	}{{1, 1, false}, {0, 1, false}, {1, 2, true}, {3, 3, false}, {3, 3, true}} {
		if got := Slots(c.par, c.iso); got != c.want {
			t.Errorf("Slots(%d, %v) = %d", c.par, c.iso, got)
		}
	}
	if Annex(1) != 0 || Annex(2) != 1 {
		t.Fatal("slot annexe")
	}
}

// CTX-22 : réglages livrés, save et restore refusés et journalisés, aucune requête.
func TestRefusedByDefault(t *testing.T) {
	f := newFake(t)
	c, lines, _ := newCache(t, f)
	if c.Save(context.Background(), "m", "turnend.kv", "s1") {
		t.Fatal("save accepté sans slot_kv ni hot_resume")
	}
	if l := last(lines); l["resultat"] != "refuse_desactive" || l["action"] != "save" || l["fichier"] != "turnend.kv" || l["model"] != "m" {
		t.Fatalf("journal : %v", l)
	}
	if c.Restore(context.Background(), "m", "turnend.kv", false) {
		t.Fatal("restore accepté")
	}
	if l := last(lines); l["resultat"] != "refuse_slot_kv_off" {
		t.Fatalf("journal : %v", l)
	}
	if n := len(f.slotCalls()); n != 0 {
		t.Fatalf("%d requêtes de slot", n)
	}
}

// Le journal porté par le contexte (celui de la session) prime sur Cache.Log.
func TestLogFromContext(t *testing.T) {
	f := newFake(t)
	c, lines, _ := newCache(t, f)
	var got []string
	ctx := WithLog(context.Background(), func(event string, kv ...any) { got = append(got, event) })
	c.Save(ctx, "m", "turnend.kv", "")
	if len(got) != 1 || got[0] != "slot.action" || len(*lines) != 0 {
		t.Fatalf("journal de contexte %v, journal global %v", got, *lines)
	}
}

// CTX-22 : sauvegarde de reprise, repli sur la route directe, métadonnées écrites.
func TestSaveWritesMeta(t *testing.T) {
	f := newFake(t)
	c, lines, _ := newCache(t, f)
	c.HotResume = true
	if !c.Save(context.Background(), "m", "turnend.kv", "s1") {
		t.Fatal("save refusé")
	}
	calls := f.slotCalls()
	if len(calls) != 2 || calls[0] != `POST /upstream/m/slots/0?action=save {"filename":"turnend.kv"}` ||
		calls[1] != `POST /slots/0?action=save {"filename":"turnend.kv"}` {
		t.Fatalf("requêtes : %v", calls)
	}
	var meta map[string]string
	b, _ := os.ReadFile(filepath.Join(c.Dir, "turnend.kv.meta.json"))
	if json.Unmarshal(b, &meta); meta["model"] != "m" || meta["session"] != "s1" {
		t.Fatalf("métadonnées : %s", b)
	}
	if l := last(lines); l["resultat"] != "ok" || l["n_saved"] != int64(42) || l["n_written"] != int64(1000) || l["force"] != false {
		t.Fatalf("journal : %v", l)
	}
}

// CTX-22 : un save vide invalide les métadonnées.
func TestEmptySaveInvalidatesMeta(t *testing.T) {
	f := newFake(t)
	c, lines, _ := newCache(t, f)
	c.HotResume = true
	os.WriteFile(filepath.Join(c.Dir, "turnend.kv.meta.json"), []byte(`{"model":"m","session":"s1"}`), 0o644)
	f.save = func(w http.ResponseWriter) { fmt.Fprint(w, `{"n_saved":0}`) }
	if c.Save(context.Background(), "m", "turnend.kv", "s1") {
		t.Fatal("save vide accepté")
	}
	if _, err := os.Stat(filepath.Join(c.Dir, "turnend.kv.meta.json")); !os.IsNotExist(err) {
		t.Fatal("métadonnées gardées après un save vide")
	}
	if l := last(lines); l["resultat"] != "echec" {
		t.Fatalf("journal : %v", l)
	}
	f.restore = func(w http.ResponseWriter) { fmt.Fprint(w, `{"n_restored":0}`) }
	c.SlotKV = true
	if c.Restore(context.Background(), "m", "turnend.kv", false) {
		t.Fatal("restore vide accepté")
	}
}

// CTX-23 : un save qui pend coupe save et restore jusqu'au redémarrage.
func TestBreakerOnHang(t *testing.T) {
	f := newFake(t)
	c, lines, console := newCache(t, f)
	c.HotResume = true
	f.save = func(w http.ResponseWriter) { <-f.hang }
	start := time.Now()
	if c.Save(context.Background(), "m", "turnend.kv", "s1") {
		t.Fatal("save qui pend accepté")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("délai non borné : %v", d)
	}
	if !strings.HasPrefix(console.String(), "[slot] save/restore KV désactivé pour m (hang serveur)") {
		t.Fatalf("console : %q", console.String())
	}
	before := len(f.slotCalls())
	c.Save(context.Background(), "m", "turnend.kv", "s1")
	c.Restore(context.Background(), "m", "turnend.kv", true)
	if len(f.slotCalls()) != before {
		t.Fatal("requête de slot après le disjoncteur")
	}
	if l := last(lines); l["resultat"] != "refuse_disjoncteur" {
		t.Fatalf("journal : %v", l)
	}
}

// CTX-23 : 501 (mmproj) coupe aussi, avec le début du corps de réponse.
func TestBreakerOn501(t *testing.T) {
	f := newFake(t)
	c, _, console := newCache(t, f)
	c.SlotKV = true
	f.restore = func(w http.ResponseWriter) {
		http.Error(w, `{"error":{"message":"This feature is not supported by multimodal"}}`, http.StatusNotImplemented)
	}
	c.Restore(context.Background(), "m", "turnend.kv", false)
	if !strings.Contains(console.String(), "(501 : mmproj (multimodal) chargé") || !strings.Contains(console.String(), "not supported by multimodal") {
		t.Fatalf("console : %q", console.String())
	}
	if c.Save(context.Background(), "m", "x.kv", "") {
		t.Fatal("save après 501")
	}
}

// CTX-24 : reprise à chaud sur slot froid, une fois par période froide.
func TestHotResume(t *testing.T) {
	f := newFake(t)
	c, _, _ := newCache(t, f)
	c.HotResume = true
	ctx := context.Background()
	if c.HotResumeTry(ctx, "m", "s1") {
		t.Fatal("reprise sans métadonnées")
	}
	c.MarkAllCold()
	if !c.Save(ctx, "m", "turnend.kv", "s1") { // fin de tour : slot chaud, métadonnées
		t.Fatal("save")
	}
	restores := func() int {
		n := 0
		for _, call := range f.slotCalls() {
			if strings.Contains(call, "action=restore") {
				n++
			}
		}
		return n
	}
	if c.HotResumeTry(ctx, "m", "s1") || restores() != 0 {
		t.Fatal("slot chaud vérifié : aucune restauration attendue")
	}
	f.mu.Lock()
	f.nPrompt = 0 // serveur relancé : slot 0 vide
	f.mu.Unlock()
	if !c.HotResumeTry(ctx, "m", "s1") || restores() != 2 { // route upstream puis directe
		t.Fatalf("reprise attendue : %v", f.slotCalls())
	}
	f.mu.Lock()
	f.nPrompt = 100 // l'amorçage qui suit la reprise a laissé une tâche dans le slot
	f.mu.Unlock()
	if c.HotResumeTry(ctx, "m", "s1") || restores() != 2 {
		t.Fatal("slot réchauffé : aucune nouvelle restauration attendue")
	}
	c.MarkAllCold()
	if c.HotResumeTry(ctx, "m", "autre-session") {
		t.Fatal("reprise d'une autre session")
	}
	c.MarkAllCold()
	c.Hybrid = func(id string) bool { return id == "m" }
	if c.HotResumeTry(ctx, "m", "s1") {
		t.Fatal("hybride sans restore_safe repris")
	}
	c.MarkAllCold()
	c.RestoreSafe = true
	if !c.HotResumeTry(ctx, "m", "s1") {
		t.Fatal("hybride avec restore_safe non repris")
	}
}

// CTX-24 : changement de modèle local, l'ancien devient froid.
func TestHotResumeModelSwitch(t *testing.T) {
	f := newFake(t)
	c, _, _ := newCache(t, f)
	c.HotResume = true
	ctx := context.Background()
	c.Save(ctx, "a", "turnend.kv", "s1")
	c.HotResumeTry(ctx, "b", "s1") // bascule vers b : a refroidit
	f.mu.Lock()
	f.nPrompt = 100
	f.mu.Unlock()
	os.WriteFile(filepath.Join(c.Dir, "turnend.kv.meta.json"), []byte(`{"model":"a","session":"s1"}`), 0o644)
	if !c.HotResumeTry(ctx, "a", "s1") {
		t.Fatal("retour sur a : reprise attendue malgré un slot 0 occupé par b")
	}
}

// CTX-24 : une connexion refusée ne consomme pas l'essai.
func TestHotResumeUnreachableKeepsTry(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close() // personne n'écoute
	c := &Cache{Root: "http://" + addr, Dir: t.TempDir(), HotResume: true, Timeout: 300 * time.Millisecond, Log: func(string, ...any) {}}
	os.WriteFile(filepath.Join(c.Dir, "turnend.kv.meta.json"), []byte(`{"model":"m","session":"s1"}`), 0o644)
	if c.HotResumeTry(context.Background(), "m", "s1") {
		t.Fatal("reprise sur un serveur muet")
	}
	c.mu.Lock()
	warm := c.warm["m"]
	c.mu.Unlock()
	if warm {
		t.Fatal("essai décompté alors que la connexion a été refusée")
	}
}
