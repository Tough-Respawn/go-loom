package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/kv"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// cacheOptions : runtime local attaché, cache KV piloté par kv.Cache vers le faux
// serveur ; ready dit si le serveur local tourne (amorçages qui ne démarrent rien).
func cacheOptions(t *testing.T, fake *fakellm.Server) (Options, *atomic.Bool) {
	o := testOptions(t, fake)
	ready := &atomic.Bool{}
	ready.Store(true)
	o.LocalReady = ready.Load
	o.Slots = &kv.Cache{Root: strings.TrimSuffix(fake.URL, "/v1"), Dir: t.TempDir(), Timeout: 2 * time.Second}
	return o, ready
}

var regexpLine = regexp.MustCompile(`(?m)^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z \[DEBUG\] maint\.start `)

func httptestServer(t *testing.T, h http.Handler) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func debugLog(t *testing.T, o Options, id string) string {
	b, _ := os.ReadFile(filepath.Join(o.SessionsDir, id, "debug.log"))
	return string(b)
}

// primes rend les requêtes d'amorçage (max_tokens 1) reçues par le faux modèle.
func primes(fake *fakellm.Server) []fakellm.Request {
	var out []fakellm.Request
	for _, r := range fake.Requests() {
		if r.Body["max_tokens"] == 1.0 {
			out = append(out, r)
		}
	}
	return out
}

func messagesJSON(r fakellm.Request, drop int) string {
	ms := r.Body["messages"].([]any)
	b, _ := json.Marshal(ms[:len(ms)-drop])
	return string(b)
}

// slotRoutes répond aux routes de slot llama.cpp et note chaque appel.
type slotRoutes struct {
	mu      sync.Mutex
	calls   []string
	delay   time.Duration
	nPrompt int
}

func (s *slotRoutes) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.calls = append(s.calls, r.Method+" "+r.URL.RequestURI())
	delay, n := s.delay, s.nPrompt
	s.mu.Unlock()
	switch {
	case r.URL.Path == "/slots/0" && r.URL.Query().Get("action") == "save":
		time.Sleep(delay)
		fmt.Fprint(w, `{"n_saved":120,"n_written":4096}`)
	case r.URL.Path == "/slots/0" && r.URL.Query().Get("action") == "restore":
		fmt.Fprint(w, `{"n_restored":120,"n_read":4096}`)
	case r.URL.Path == "/slots":
		fmt.Fprintf(w, `[{"id":0,"n_prompt_tokens":%d}]`, n)
	default:
		http.NotFound(w, r)
	}
}

func (s *slotRoutes) seen(sub string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

// CTX-20 : slot explicite pour chaque requête locale, jamais pour un distant.
func TestPinnedSlots(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}}, fakellm.Reply{Text: []string{"Titre"}})
	defer fake.Close()
	o := testOptions(t, fake)
	o.Models[0].Slots = 2
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	events(t, serve(h, chatReq(msg("bonjour"))))
	waitBackground(h)
	reqs := fake.Requests()
	if reqs[0].Body["id_slot"] != 0.0 || reqs[1].Body["id_slot"] != 1.0 {
		t.Fatalf("slots tour %v, titre %v", reqs[0].Body["id_slot"], reqs[1].Body["id_slot"])
	}
	o2 := testOptions(t, fake)
	o2.DefaultModel = "fort"
	h2 := New(o2)
	t.Cleanup(func() { waitBackground(h2) })
	events(t, serve(h2, chatReq(msg("bonjour"))))
	waitBackground(h2)
	for _, r := range fake.Requests()[2:] {
		if _, ok := r.Body["id_slot"]; ok {
			t.Fatalf("id_slot vers un distant : %v", r.Body)
		}
	}
}

// CTX-21, WEB-54 : maintenance après done (réglages livrés) : réflexion puis
// ré-amorçage du préfixe du prochain tour sur le slot 0.
func TestMaintenanceReprimes(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"path":"a.txt"}`}}}},
		fakellm.Reply{Text: []string{"lu"}},
		fakellm.Reply{Text: []string{"{}"}},
		fakellm.Reply{Text: []string{"x"}},
	)
	defer fake.Close()
	o, ready := cacheOptions(t, fake)
	o.Slots = &kv.Cache{Root: strings.TrimSuffix(fake.URL, "/v1"), Dir: t.TempDir()} // livré : ni slot_kv ni hot_resume
	o.Reflect, o.ReflectMinActions, o.ReflectPrompt = true, 1, "REFLECT"
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	ready.Store(false)                      // pas d'amorçage à la création : il consommerait une réponse scriptée
	id := newSession(t, h, url.Values{"title": {"t"}})["id"].(string)
	waitBackground(h)
	ready.Store(true)
	events(t, serve(h, chatReq(url.Values{"message": {"lis a.txt"}, "session_id": {id}})))
	waitBackground(h)
	reqs := fake.Requests()
	n := len(reqs)
	if n < 4 || system(reqs[n-2]) != "REFLECT" {
		t.Fatalf("réflexion attendue avant le ré-amorçage : %d requêtes", n)
	}
	prime := reqs[n-1]
	if prime.Body["max_tokens"] != 1.0 || prime.Body["id_slot"] != 0.0 {
		t.Fatalf("ré-amorçage : %v", prime.Body)
	}
	ms := prime.Body["messages"].([]any)
	if roles(sent(prime)) != "system,user,assistant,tool,assistant" || ms[4].(map[string]any)["content"] != "lu" || system(prime) != system(reqs[0]) {
		t.Fatalf("préfixe : %v", ms)
	}
	log := debugLog(t, o, id)
	order(t, log, "maint.start", "maint.step etape=verrou", "resultat=obtenu", "slot.action action=save", "resultat=refuse_desactive",
		"maint.step etape=sauvegarde", "maint.step etape=reflect", "maint.step etape=restauration", "resultat=pas_de_sauvegarde",
		"maint.step etape=reamorcage", "maint.end")
	order(t, log, "call.request purpose=turn", "call.request purpose=reflect", "call.request purpose=prime model=fake-local slot=0") // CTX-30
	if !regexpLine.MatchString(log) {
		t.Fatalf("format des lignes : %q", log)
	}
}

// WEB-54 : la sauvegarde du slot ne retarde pas done ; restauration au lieu du re-calcul.
func TestMaintenanceSaveRestore(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	slots := &slotRoutes{delay: 1500 * time.Millisecond, nPrompt: 10}
	fake.Other = slots.handler
	o, ready := cacheOptions(t, fake)
	o.Slots.SlotKV = true
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	srv := httptestServer(t, h)
	ready.Store(false)
	id := newSession(t, h, url.Values{"title": {"t"}})["id"].(string)
	waitBackground(h)
	ready.Store(true)
	resp := livePost(t, srv, "/chat", url.Values{"message": {"x"}, "session_id": {id}})
	ch := stream(t, resp)
	until(t, ch, "text")
	textAt := time.Now()
	until(t, ch, "done")
	if d := time.Since(textAt); d > time.Second {
		t.Fatalf("done %v après le dernier text : la sauvegarde retarde le tour", d)
	}
	waitBackground(h)
	log := debugLog(t, o, id)
	order(t, log, "maint.step etape=sauvegarde", "resultat=ok", "maint.step etape=restauration", "resultat=ok")
	if strings.Contains(log, "etape=reamorcage") || len(primes(fake)) != 0 {
		t.Fatalf("re-calcul alors que la restauration a réussi : %s", log)
	}
}

// WEB-53, CTX-25 : amorçage à l'activation, préfixe identique à celui du tour suivant.
func TestPrimeOnActivate(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"r"}})
	defer fake.Close()
	o, _ := cacheOptions(t, fake)
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	a := newSession(t, h, url.Values{"title": {"A"}})["id"].(string)
	waitBackground(h)
	events(t, serve(h, chatReq(url.Values{"message": {"premier"}, "session_id": {a}})))
	waitBackground(h)
	newSession(t, h, url.Values{"title": {"B"}})
	waitBackground(h)
	before := len(primes(fake))
	post(h, "/session/activate", url.Values{"id": {a}})
	waitBackground(h)
	ps := primes(fake)
	if len(ps) != before+1 {
		t.Fatalf("amorçages : %d puis %d", before, len(ps))
	}
	prime := ps[len(ps)-1]
	if prime.Body["id_slot"] != 0.0 || prime.Body["tools"] == nil {
		t.Fatalf("amorçage : %v", prime.Body)
	}
	events(t, serve(h, chatReq(url.Values{"message": {"second"}, "session_id": {a}})))
	reqs := fake.Requests()
	var turn fakellm.Request
	for _, r := range reqs {
		if r.Body["max_tokens"] != 1.0 {
			turn = r
		}
	}
	if messagesJSON(prime, 0) != messagesJSON(turn, 1) {
		t.Fatalf("préfixes différents :\n%s\n%s", messagesJSON(prime, 0), messagesJSON(turn, 1))
	}
	tb, _ := json.Marshal(turn.Body["tools"])
	pb, _ := json.Marshal(prime.Body["tools"])
	if string(tb) != string(pb) {
		t.Fatal("schémas d'outils différents")
	}
}

// WEB-53, CTX-25 : l'amorçage de fin de tour envoie exactement les outils du tour, même
// quand le registre dépend de la vision, des notes ou du modèle (vu en réel le 2026-11-30 :
// 27 outils au tour, 26 à l'amorçage, faute de vision : cache jeté à chaque tour).
func TestPrimeSendsTurnTools(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"r"}})
	defer fake.Close()
	o, _ := cacheOptions(t, fake)
	o.Models[0].Vision = true
	o.NewTools = func(env ToolEnv) *tools.Registry {
		specs := []tools.Spec{tools.ListDir(env.Workspace)}
		if env.Vision {
			specs = append(specs, tools.Spec{Name: "read_image", Description: "image", Parameters: map[string]any{"type": "object"},
				Run: func(map[string]any) (string, error) { return "", nil }})
		}
		if env.Work != nil {
			specs = append(specs, tools.WriteNote(env.Work))
		}
		specs = append(specs, tools.Spec{Name: "modele", Description: "modèle " + env.Model, Parameters: map[string]any{"type": "object"},
			Run: func(map[string]any) (string, error) { return "", nil }})
		return tools.NewRegistry(specs...)
	}
	h := New(o)
	t.Cleanup(func() { waitBackground(h) })
	newSession(t, h, url.Values{"model": {"local"}})
	waitBackground(h)
	events(t, serve(h, chatReq(msg("bonjour"))))
	waitBackground(h)
	var turn, prime fakellm.Request
	for _, r := range fake.Requests() {
		if r.Body["max_tokens"] == 1.0 {
			prime = r
		} else {
			turn = r
		}
	}
	if prime.Body == nil {
		t.Fatal("pas d'amorçage après le tour")
	}
	tb, _ := json.Marshal(turn.Body["tools"])
	pb, _ := json.Marshal(prime.Body["tools"])
	if string(tb) != string(pb) {
		t.Fatalf("outils différents :\ntour %s\namorçage %s", tb, pb)
	}
}

// CTX-25 : session vide, modèle local choisi : placeholder « . » ; serveur éteint ou
// modèle distant : aucun amorçage.
func TestPrimeEmptyAndSkips(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"r"}})
	defer fake.Close()
	o, _ := cacheOptions(t, fake)
	ensured := ""
	o.Ensure = func(ctx context.Context, id string, notice func(string)) error { ensured = id; return nil }
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	newSession(t, h, url.Values{"model": {"fort"}})
	waitBackground(h)
	if len(primes(fake)) != 0 {
		t.Fatal("amorçage d'un modèle distant")
	}
	post(h, "/model", url.Values{"model": {"local"}})
	waitBackground(h)
	ps := primes(fake)
	if len(ps) != 1 || ensured != "local" {
		t.Fatalf("amorçage après /model local : %d (Ensure %q)", len(ps), ensured)
	}
	ms := ps[0].Body["messages"].([]any)
	if len(ms) != 2 || ms[1].(map[string]any)["content"] != "." {
		t.Fatalf("placeholder : %v", ms)
	}
	o2, ready := cacheOptions(t, fake)
	ready.Store(false)
	h2 := New(o2)
	t.Cleanup(func() { waitBackground(h2) })
	newSession(t, h2, url.Values{"model": {"local"}})
	waitBackground(h2)
	if len(primes(fake)) != 1 {
		t.Fatal("amorçage avec le serveur éteint")
	}
}

// WEB-23, CAL-49 : choisir un modèle local pendant qu'une génération ou une calibration
// tient la machine ne relance pas le serveur (Ensure tuerait l'autre modèle en plein flux).
func TestPrimeLeavesBusyMachineAlone(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"r"}})
	defer fake.Close()
	o, _ := cacheOptions(t, fake)
	var ensured atomic.Int32
	o.Ensure = func(ctx context.Context, id string, notice func(string)) error { ensured.Add(1); return nil }
	h := New(o)
	t.Cleanup(func() { waitBackground(h) })
	newSession(t, h, url.Values{"model": {"fort"}})
	waitBackground(h)
	srv := h.(*server)
	if !srv.machine.try("calibration", nil) {
		t.Fatal("verrou machine déjà pris")
	}
	post(h, "/model", url.Values{"model": {"local"}})
	waitBackground(h)
	srv.machine.release()
	if n := ensured.Load(); n != 0 {
		t.Fatalf("Ensure appelé %d fois sous un verrou machine tenu", n)
	}
}

// CTX-26 : un message préempte l'amorçage en cours et le dit.
func TestPrimePreempted(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	var once sync.Once
	primeSeen := make(chan struct{})
	fake.Next = func(n int) fakellm.Reply {
		if n == 0 {
			once.Do(func() { close(primeSeen) })
			return fakellm.Reply{Text: []string{"."}, Delay: 20 * time.Second}
		}
		return fakellm.Reply{Text: []string{"réponse"}}
	}
	o, _ := cacheOptions(t, fake)
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	srv := httptestServer(t, h)
	newSession(t, h, url.Values{"model": {"local"}, "title": {"t"}}) // amorçage en fond
	select {
	case <-primeSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("pas d'amorçage")
	}
	start := time.Now()
	ch := stream(t, livePost(t, srv, "/chat", url.Values{"message": {"vite"}}))
	notice, _ := until(t, ch, "notice")
	if notice["text"] != "préparation du contexte déjà commencée : ta réponse reprend là où elle en était." {
		t.Fatalf("notice : %v", notice)
	}
	if text, _ := until(t, ch, "text"); text["text"] != "réponse" || time.Since(start) > 5*time.Second {
		t.Fatalf("tour retardé : %v (%v)", text, time.Since(start))
	}
	drainAll(ch)
}

// CTX-27, WEB-55, MOD-27 : maintien au chaud après une période d'inactivité.
func TestKeepWarm(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	o, ready := cacheOptions(t, fake)
	o.KeepWarm = func() (bool, time.Duration) { return true, 400 * time.Millisecond }
	o.KeepWarmStep = 100 * time.Millisecond
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	t.Cleanup(func() { h.(*server).stopCache(); waitBackground(h) })
	ready.Store(false) // pas d'amorçage à la création : aucune activité réelle
	id := newSession(t, h, url.Values{"title": {"t"}})["id"].(string)
	waitBackground(h)
	ready.Store(true)
	time.Sleep(600 * time.Millisecond)
	if len(primes(fake)) != 0 {
		t.Fatal("maintien au chaud avant toute activité réelle")
	}
	events(t, serve(h, chatReq(url.Values{"message": {"x"}, "session_id": {id}})))
	waitBackground(h)
	after := len(primes(fake)) // ré-amorçage de fin de tour
	eventually(t, "keepwarm.tick", func() bool { return strings.Contains(debugLog(t, o, id), "keepwarm.tick") })
	eventually(t, "requête de maintien au chaud", func() bool { return len(primes(fake)) > after })

	fake2 := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake2.Close()
	o2, _ := cacheOptions(t, fake2)
	o2.DefaultModel = "fort"
	o2.KeepWarm = o.KeepWarm
	o2.KeepWarmStep = o.KeepWarmStep
	h2 := New(o2)
	t.Cleanup(func() { waitBackground(h2) })
	t.Cleanup(func() { h2.(*server).stopCache(); waitBackground(h2) })
	events(t, serve(h2, chatReq(msg("x"))))
	waitBackground(h2)
	n := len(fake2.Requests())
	time.Sleep(time.Second)
	if len(fake2.Requests()) != n {
		t.Fatal("maintien au chaud d'un modèle distant")
	}
}

// CTX-24 : reprise à chaud au début d'un tour local sur slot froid.
func TestHotResumeAtTurnStart(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	slots := &slotRoutes{nPrompt: 0}
	fake.Other = slots.handler
	o, _ := cacheOptions(t, fake)
	o.Slots.HotResume = true
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	id := newSession(t, h, url.Values{"title": {"t"}})["id"].(string)
	waitBackground(h)
	os.WriteFile(filepath.Join(o.Slots.Dir, "turnend.kv.meta.json"), []byte(`{"model":"local","session":"`+id+`"}`), 0o644)
	o.Slots.MarkAllCold()
	events(t, serve(h, chatReq(url.Values{"message": {"x"}, "session_id": {id}})))
	if !slots.seen("/slots/0?action=restore") {
		t.Fatalf("aucune restauration : %v", slots.calls)
	}
}

// CTX-28 : coût et part de cache ; l'usage d'un sous-agent ne touche pas la jauge.
func TestUsageCost(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}, Usage: &fakellm.Usage{Prompt: 1000000, Completion: 100000, Total: 1100000, Cached: 500000}})
	defer fake.Close()
	o := testOptions(t, fake)
	o.Models[1].PriceIn, o.Models[1].PriceOut, o.Models[1].PriceCached = 1, 2, 0.2
	o.DefaultModel = "fort"
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	evs := events(t, serve(h, chatReq(url.Values{"message": {"x"}})))
	tot := find(evs, "totals")
	if tot["cost_usd"] != 0.8 || tot["cache_pct"] != 50.0 {
		t.Fatalf("totals : %v", tot)
	}
	waitBackground(h)
	l := h.(*server).focused(false)
	tr := &turn{s: h.(*server), l: l, m: o.Models[1], write: func(agent.Event) {}}
	tr.on(agent.Event{Type: "sub_usage", Fields: map[string]any{"prompt_tokens": 50, "completion_tokens": 5, "cached_tokens": 0}})
	l.mu.Lock()
	c := l.s.Conv
	l.mu.Unlock()
	if c.ContextTokens != 1000000 || c.APICalls != 2 || c.TokensIn != 1000050 || c.TokensOut != 100005 {
		t.Fatalf("usage de sous-agent : %+v", c)
	}
}

// windowModels sert la fenêtre publiée pour fake-fort.
func windowModels(n int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprintf(w, `{"data":[{"id":"fake-fort","context_length":%d}]}`, n)
		}
	}
}

// MOD-35 : la fenêtre publiée fixe aussi le seuil de compaction de la boucle, pas
// seulement la jauge. Déclarée 1 M, publiée 10 000 : le plus ancien des cinq gros
// résultats d'outil est allégé avant le second appel.
func TestProviderWindowDrivesCompaction(t *testing.T) {
	var calls []fakellm.Call
	for i := range 5 {
		calls = append(calls, fakellm.Call{ID: fmt.Sprint("c", i), Name: "read_file", Args: []string{fmt.Sprintf(`{"path":"big%d.txt"}`, i)}})
	}
	fake := fakellm.Start(fakellm.Reply{Calls: calls}, fakellm.Reply{Text: []string{"fin"}})
	defer fake.Close()
	fake.Other = windowModels(10000)
	o := testOptions(t, fake)
	o.Models[1].Context = 1_000_000
	o.DefaultModel = "fort"
	for i := range 5 {
		os.WriteFile(filepath.Join(o.Workspace, fmt.Sprintf("big%d.txt", i)), []byte(strings.Repeat("ligne de test\n", 250)), 0o644)
	}
	h := New(o)
	t.Cleanup(func() { waitBackground(h) })
	events(t, post(h, "/chat", msg("lis tout")))
	reqs := fake.Requests()
	if len(reqs) != 2 || !strings.Contains(fmt.Sprint(reqs[1].Body["messages"]), "[résultat d'outil ancien allégé") {
		t.Fatalf("pas de compaction sur la fenêtre publiée (%d requêtes)", len(reqs))
	}
}

// MOD-35 : la fenêtre en cache suit la route ; un distant édité à chaud vers un autre
// fournisseur est sondé de nouveau.
func TestProviderWindowFollowsRoute(t *testing.T) {
	a := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer a.Close()
	a.Other = windowModels(131072)
	b := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer b.Close()
	b.Other = windowModels(65536)
	o := testOptions(t, a)
	o.DefaultModel = "fort"
	h := New(o)
	t.Cleanup(func() { waitBackground(h) })
	srv := h.(*server)
	window := func() any {
		return find(events(t, post(h, "/chat", msg("x"))), "totals")["context_window"]
	}
	if w := window(); w != 131072.0 {
		t.Fatalf("route a : %v", w)
	}
	moved := srv.catalogue()[1]
	moved.Client = &llm.Client{BaseURL: b.URL}
	srv.setCatalogue([]Model{srv.catalogue()[0], moved})
	if w := window(); w != 65536.0 {
		t.Fatalf("route b : %v (fenêtre de l'ancienne route ?)", w)
	}
}

// CTX-29 : fenêtre publiée par le fournisseur, demandée une seule fois.
func TestProviderWindow(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	var mu sync.Mutex
	hits, auth := 0, ""
	fake.Other = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			mu.Lock()
			hits++
			auth = r.Header.Get("Authorization")
			mu.Unlock()
			fmt.Fprint(w, `{"data":[{"id":"autre","context_length":1},{"id":"fake-fort","context_length":131072}]}`)
		}
	}
	o := testOptions(t, fake)
	o.Models[1].Client.APIKey = "cle"
	o.Models[1].Context = 8192
	o.DefaultModel = "fort"
	h := New(o)
	t.Cleanup(func() { waitBackground(h) }) // maintenance de fin de tour encore en cours
	id := newSession(t, h, url.Values{"title": {"t"}})["id"].(string)
	for i := 0; i < 2; i++ {
		evs := events(t, serve(h, chatReq(url.Values{"message": {"x"}, "session_id": {id}})))
		if tot := find(evs, "totals"); tot["context_window"] != 131072.0 || tot["context_source"] != "provider" {
			t.Fatalf("totals : %v", tot)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 1 || auth != "Bearer cle" {
		t.Fatalf("/models : %d requêtes, %q", hits, auth)
	}
}

// CTX-30 : deux tours sans outil sur une session locale ; la call.request du 2e tour
// porte prefixe=ajout, et call.end reprend les timings llama-server.
func TestCallTracePrefix(t *testing.T) {
	timings := map[string]any{"cache_n": 0.0, "prompt_n": 40.0, "prompt_ms": 80.0, "predicted_n": 2.0, "predicted_ms": 10.0}
	fake := fakellm.Start(fakellm.Reply{Text: []string{"un"}, Timings: timings})
	defer fake.Close()
	o := testOptions(t, fake)
	h := New(o)
	t.Cleanup(func() { waitBackground(h) })
	id := newSession(t, h, url.Values{"title": {"t"}})["id"].(string)
	for _, m := range []string{"a", "b"} {
		events(t, serve(h, chatReq(url.Values{"message": {m}, "session_id": {id}})))
	}
	waitBackground(h)
	log := debugLog(t, o, id)
	order(t, log, "[DEBUG] call.request purpose=turn model=fake-local slot=0 msgs=2 prefixe=premier",
		"[DEBUG] call.end purpose=turn model=fake-local slot=0 issue=ok", "prefill_tok=40 prefill_tps=500.0",
		"[DEBUG] call.request purpose=turn model=fake-local slot=0 msgs=4 prefixe=ajout")
}
