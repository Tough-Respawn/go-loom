package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
	"github.com/Tough-Respawn/go-loom/internal/sysmon"
)

// adminServer : serveur avec administration branchée sur une racine temporaire.
func adminServer(t *testing.T, calibrate func(config.Local, bool, func(string)) ([]string, func() error, error), add func(string) Wizard) (http.Handler, string) {
	t.Helper()
	fake := fakellm.Start()
	t.Cleanup(fake.Close)
	o := testOptions(t, fake)
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "config"), 0o755)
	os.WriteFile(filepath.Join(root, "config", "local.toml"), []byte("[server]\nport = 1\n"), 0o644)
	dir := filepath.Join(root, "models", "local", "text", "local")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte("# garde\nrepo = \"r\"\nfilename = \"l.gguf\"\nn_layers = 4\nsize_mb = 1\n"), 0o644)
	load := func() (*config.Config, error) { return config.Load(root) }
	cfg, err := load()
	if err != nil {
		t.Fatal(err)
	}
	base := o.Models
	catalogue := func(c *config.Config) []Model {
		out := []Model{base[0], base[1]}
		for _, r := range c.Remotes {
			out = append(out, Model{ID: r.ID, Name: r.Model, Client: base[1].Client})
		}
		return out
	}
	o.Models = catalogue(cfg)
	mgr := runtime.New(root, cfg.Server, cfg.Locals)
	o.Admin = &Admin{Root: root, Manager: mgr, Monitor: sysmon.New(func() int { return 0 }), Config: cfg, Load: load, Catalogue: catalogue, Calibrate: calibrate, Add: add}
	return New(o), root
}

// WEB-13, MOD-26 : la notice de chargement porte le rang courant de serve.log ; le bloc
// terminal ne relit que les lignes écrites après elle, pas le journal du lancement passé.
func TestLoadNoticeSeqFollowsServeLog(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"r"}})
	defer fake.Close()
	o, ready := cacheOptions(t, fake)
	ready.Store(false) // pas d'amorçage : seul le tour appelle Ensure
	root := t.TempDir()
	logPath := filepath.Join(root, "var", "logs", "serve.log")
	os.MkdirAll(filepath.Dir(logPath), 0o755)
	os.WriteFile(logPath, []byte("ancien 1\nancien 2\n"), 0o644)
	o.Admin = &Admin{Root: root}
	o.Ensure = func(ctx context.Context, id string, notice func(string)) error {
		notice("Lancement")
		f, _ := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString("load_tensors\n")
		f.Close()
		notice("prêt")
		return nil
	}
	h := New(o)
	t.Cleanup(func() { waitBackground(h) })
	newSession(t, h, url.Values{"model": {"local"}})
	ch := stream(t, livePost(t, httptestServer(t, h), "/chat", url.Values{"message": {"go"}}))
	first, _ := until(t, ch, "notice")
	second, _ := until(t, ch, "notice")
	drainAll(ch)
	if first["seq"] != 2.0 || second["seq"] != 3.0 {
		t.Fatalf("seq : %v puis %v", first["seq"], second["seq"])
	}
}

// WEB-09 (écart avec Loom) : modèle de la session retiré du catalogue, jamais de bascule
// silencieuse vers un distant (l'historique partirait chez un autre fournisseur) ; un
// catalogue vide refuse le tour au lieu de paniquer.
func TestChatRefusesSilentSwitchToRemote(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"r"}})
	defer fake.Close()
	o := testOptions(t, fake)
	local, fort := o.Models[0], o.Models[1]
	h := New(o)
	t.Cleanup(func() { waitBackground(h) })
	newSession(t, h, url.Values{"model": {"local"}})
	srv := h.(*server)
	srv.setCatalogue([]Model{fort})
	if rec := post(h, "/chat", msg("bonjour")); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "« local »") {
		t.Fatalf("bascule vers un distant : %d %q", rec.Code, rec.Body.String())
	}
	srv.setCatalogue(nil)
	if rec := post(h, "/chat", msg("bonjour")); rec.Code != http.StatusConflict {
		t.Fatalf("catalogue vide : %d %q", rec.Code, rec.Body.String())
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("%d requête(s) envoyée(s) au modèle", n)
	}
	local.ID = "local-2" // un autre local : rien ne sort de la machine, bascule admise
	srv.setCatalogue([]Model{local, fort})
	if rec := post(h, "/chat", msg("bonjour")); rec.Code != http.StatusOK {
		t.Fatalf("bascule vers un local : %d %q", rec.Code, rec.Body.String())
	}
}

// WEB-49 : le test d'un distant ne réutilise la clé enregistrée que vers son propre
// base_url ; un autre base_url avec le même id ne la reçoit jamais (fuite de clé).
func TestRemoteTestKeepsKeyOnItsBaseURL(t *testing.T) {
	auth := func() (*httptest.Server, *string) {
		got := new(string)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*got = r.Header.Get("Authorization")
			w.Write([]byte(`{"choices":[]}`))
		}))
		t.Cleanup(srv.Close)
		return srv, got
	}
	own, ownAuth := auth()
	other, otherAuth := auth()
	h, _ := adminServer(t, nil, nil)
	if rec := postJSON(h, "/models/remote", `{"id": "t1", "base_url": "`+own.URL+`/", "model": "m", "api_key": "sk-abcd1234"}`); rec.Code != 200 {
		t.Fatalf("création : %d %s", rec.Code, rec.Body)
	}
	postJSON(h, "/models/remote/test", `{"id": "t1", "base_url": "`+other.URL+`", "model": "m"}`)
	if *otherAuth != "" {
		t.Fatalf("clé envoyée à un autre base_url : %q", *otherAuth)
	}
	postJSON(h, "/models/remote/test", `{"id": "t1", "base_url": "`+own.URL+`", "model": "m"}`)
	if *ownAuth != "Bearer sk-abcd1234" {
		t.Fatalf("clé non reprise vers son base_url : %q", *ownAuth)
	}
}

// UI-61, WEB-49 : la clé d'un fournisseur du catalogue vient de sa variable, et ne part que
// vers son adresse, sur demande ; la variable, le contexte, la vision et les prix suivent le
// modèle à l'enregistrement, sans écraser un réglage.
func TestRemoteProviderCatalogue(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api.json" {
			fmt.Fprintf(w, `{"t": {"name": "Test", "api": "http://%s/v1", "env": ["LOOM_TEST_PROVIDER_API_KEY"], "models": {
				"alpha": {"tool_call": true, "modalities": {"input": ["text", "image"], "output": ["text"]}, "limit": {"context": 64000}, "cost": {"input": 1.5, "output": 6}}}}}`, r.Host)
			return
		}
		auth = append(auth, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		w.Write([]byte(`{"data":[{"id":"zeta"},{"id":"alpha"}]}`))
	}))
	defer srv.Close()
	t.Setenv("LOOM_CATALOG_URL", srv.URL+"/api.json")
	t.Setenv("LOOM_TEST_PROVIDER_API_KEY", "sk-env-5678")
	h, root := adminServer(t, nil, nil)

	rec := get(h, "/models/providers")
	if strings.Contains(rec.Body.String(), "sk-env-5678") {
		t.Fatalf("valeur de la variable exposée : %s", rec.Body)
	}
	var got struct {
		Providers []map[string]any
		Warning   string
	}
	json.Unmarshal(rec.Body.Bytes(), &got)
	last := got.Providers[len(got.Providers)-1]
	if got.Warning != "" || last["id"] != "t" || last["key_env"] != "LOOM_TEST_PROVIDER_API_KEY" || last["key_set"] != true || last["approved"] != false || last["models"] != 1.0 {
		t.Fatalf("catalogue : %q %v", got.Warning, last)
	}
	if b := get(h, "/models/providers/t").Body.String(); !strings.Contains(b, `"id":"alpha","context":64000`) {
		t.Fatalf("modèles du catalogue : %s", b)
	}
	if rec := get(h, "/models/providers/inconnu"); rec.Code != http.StatusNotFound {
		t.Fatalf("fournisseur inconnu : %d", rec.Code)
	}
	if len(auth) != 0 {
		t.Fatalf("fournisseur appelé sans demande : %q", auth)
	}

	// Adresse donnée par un tiers : ni liste, ni essai, ni distant avant l'accord.
	for route, body := range map[string]string{
		"/models/remote/list": `{"base_url": "` + srv.URL + `/v1/"}`,
		"/models/remote/test": `{"base_url": "` + srv.URL + `/v1", "model": "alpha", "api_key": "sk-collee"}`,
		"/models/remote":      `{"id": "p1", "base_url": "` + srv.URL + `/v1", "model": "alpha"}`,
	} {
		rec := postJSON(h, route, body)
		c, _ := decodeJSON(t, rec)["confirm"].(map[string]any)
		if rec.Code != http.StatusConflict || c["provider"] != "t" || c["base_url"] != srv.URL+"/v1" || c["domain"] != "127.0.0.1" {
			t.Fatalf("%s sans accord : %d %s", route, rec.Code, rec.Body)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "models", "remote", "p1")); err == nil || len(auth) != 0 {
		t.Fatalf("clé ou distant parti sans accord : %q", auth)
	}
	approve := func(base, env string) int {
		return postJSON(h, "/models/providers/approve", `{"provider": "t", "base_url": "`+base+`", "key_env": "`+env+`"}`).Code
	}
	if approve("https://autre.example/v1", "LOOM_TEST_PROVIDER_API_KEY") != http.StatusConflict || approve(srv.URL+"/v1", "PATH_KEY") != http.StatusConflict {
		t.Fatal("accord enregistré pour un couple absent du catalogue")
	}
	if approve(srv.URL+"/v1", "LOOM_TEST_PROVIDER_API_KEY") != 200 {
		t.Fatal("accord refusé")
	}
	// L'accord vaut pour la variable, pas pour une clé collée.
	if rec := postJSON(h, "/models/remote/list", `{"base_url": "`+srv.URL+`/v1", "api_key": "sk-collee"}`); rec.Code != http.StatusConflict {
		t.Fatalf("clé collée sans accord : %d", rec.Code)
	}

	list := decodeJSON(t, postJSON(h, "/models/remote/list", `{"base_url": "`+srv.URL+`/v1/"}`))
	if list["ok"] != true || strings.Join(toStrings(list["models"]), ",") != "alpha,zeta" {
		t.Fatalf("liste : %v", list)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, "AUTRE "+r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer other.Close()
	if l := decodeJSON(t, postJSON(h, "/models/remote/list", `{"base_url": "`+other.URL+`/v1", "provider": "t", "api_key_env": "LOOM_TEST_PROVIDER_API_KEY"}`)); l["ok"] != false {
		t.Fatalf("liste en échec : %v", l)
	}
	if want := []string{"GET /v1/models Bearer sk-env-5678", "AUTRE "}; strings.Join(auth, "|") != strings.Join(want, "|") {
		t.Fatalf("en-têtes : %q, attendu %q", auth, want)
	}

	save := func(body string) string {
		t.Helper()
		if rec := postJSON(h, "/models/remote", body); rec.Code != 200 {
			t.Fatalf("enregistrement : %d %s", rec.Code, rec.Body)
		}
		b, _ := os.ReadFile(filepath.Join(root, "models", "remote", "p1", "model.toml"))
		return string(b)
	}
	has := func(toml string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(toml, w) {
				t.Fatalf("model.toml sans %q :\n%s", w, toml)
			}
		}
	}
	toml := save(`{"id": "p1", "base_url": "` + srv.URL + `/v1", "model": "alpha"}`)
	has(toml, `api_key_env = "LOOM_TEST_PROVIDER_API_KEY"`, "context = 64000", "vision = true", "price_in = 1.5", "price_out = 6.0")
	if strings.Contains(toml, "sk-env") || strings.Contains(toml, "price_cached") {
		t.Fatalf("model.toml : %s", toml)
	}
	if m, _ := h.(*server).remoteDef("p1"); m.APIKey != "sk-env-5678" {
		t.Fatalf("clé du distant monté : %q", m.APIKey)
	}
	// Réglage à la main gardé quand ni le modèle ni l'adresse ne changent.
	has(save(`{"id": "p1", "base_url": "`+srv.URL+`/v1", "model": "alpha", "context": 32000}`), "context = 32000", "price_in = 1.5")
	if approve(srv.URL+"/v1", "") != 200 {
		t.Fatal("accord refusé")
	}
	// Clé collée puis autre hôte : ni la clé, ni la variable, ni les prix ne suivent.
	has(save(`{"id": "p1", "base_url": "`+srv.URL+`/v1", "model": "alpha", "api_key": "sk-collee"}`), "sk-collee")
	toml = save(`{"id": "p1", "base_url": "` + other.URL + `/v1", "model": "alpha"}`)
	if m, _ := h.(*server).remoteDef("p1"); m.APIKey != "" || strings.Contains(toml, "sk-collee") || strings.Contains(toml, "price_in") {
		t.Fatalf("la clé ou le prix suit vers une autre adresse : %q\n%s", m.APIKey, toml)
	}
	// Adresse saisie : la fiche vient du fournisseur nommé, jamais sa clé.
	toml = save(`{"id": "p1", "base_url": "` + other.URL + `/v2", "model": "alpha", "provider": "t"}`)
	has(toml, "price_in = 1.5")
	if strings.Contains(toml, "api_key") {
		t.Fatalf("clé rattachée à une adresse saisie :\n%s", toml)
	}
}

// UI-61 : ce que le fournisseur publie prime sur le catalogue ; l'essai d'un modèle qui
// refuse max_tokens est repris avec max_completion_tokens.
func TestRemoteLiveFactsAndTrial(t *testing.T) {
	var limits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api.json":
			fmt.Fprintf(w, `{"t": {"name": "Test", "api": "http://%s/v1", "env": [], "models": {
				"m": {"modalities": {"input": ["text"], "output": ["text"]}, "limit": {"context": 1000}, "cost": {"input": 9, "output": 9, "cache_read": 9}}}}}`, r.Host)
		case "/v1/models":
			w.Write([]byte(`{"data":[{"id":"m","context_length":64000,"architecture":{"input_modalities":["text","image"]},"pricing":{"prompt":"0.0000006","completion":"0.000003"}}]}`))
		default:
			b, _ := io.ReadAll(r.Body)
			if strings.Contains(string(b), `"max_tokens"`) {
				limits = append(limits, "max_tokens")
				http.Error(w, `{"error":"Unsupported parameter: 'max_tokens'"}`, http.StatusBadRequest)
				return
			}
			limits = append(limits, "max_completion_tokens")
			w.Write([]byte(`{"choices":[]}`))
		}
	}))
	defer srv.Close()
	t.Setenv("LOOM_CATALOG_URL", srv.URL+"/api.json")
	h, root := adminServer(t, nil, nil)
	get(h, "/models/providers")
	if r := decodeJSON(t, postJSON(h, "/models/remote/test", `{"base_url": "`+srv.URL+`/v1", "model": "m"}`)); r["ok"] != true || strings.Join(limits, ",") != "max_tokens,max_completion_tokens" {
		t.Fatalf("essai : %v %v", r, limits)
	}
	if rec := postJSON(h, "/models/remote", `{"id": "p1", "base_url": "`+srv.URL+`/v1", "model": "m"}`); rec.Code != 200 {
		t.Fatalf("création : %d %s", rec.Code, rec.Body)
	}
	b, _ := os.ReadFile(filepath.Join(root, "models", "remote", "p1", "model.toml"))
	for _, want := range []string{"context = 64000", "vision = true", "price_in = 0.6", "price_out = 3.0"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("model.toml sans %q :\n%s", want, b)
		}
	}
	if strings.Contains(string(b), "price_cached") {
		t.Errorf("prix du cache repris d'une autre source :\n%s", b)
	}
}

// UI-61 : l'identité du destinataire vient de son certificat et du registre des domaines,
// sans qu'aucune clé ne parte.
func TestProviderIdentity(t *testing.T) {
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/deepseek.com" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"events":[{"eventAction":"expiration","eventDate":"2030-01-01T00:00:00Z"},{"eventAction":"registration","eventDate":"2000-08-13T10:00:00Z"}]}`))
	}))
	defer reg.Close()
	saved := rdapURL
	t.Cleanup(func() { rdapURL = saved })
	rdapURL = reg.URL + "/"
	if d := domainOf("https://api.deepseek.com/v1"); d != "deepseek.com" || createdOn(t.Context(), d) != "2000-08-13" {
		t.Fatalf("domaine %q", d)
	}
	if domainOf("https://deepseek.com.evil.co.uk/v1") != "evil.co.uk" || domainOf("http://127.0.0.1:1/v1") != "127.0.0.1" {
		t.Fatal("domaine enregistré mal lu")
	}
	if createdOn(t.Context(), "inconnu.example") != "" {
		t.Fatal("date inventée")
	}
	fake := httptest.NewTLSServer(http.NotFoundHandler()) // certificat signé par personne
	defer fake.Close()
	if ok, _, fail := certOf(t.Context(), fake.URL); ok || fail == "" {
		t.Fatal("certificat non reconnu accepté")
	}
}

// WEB-49 : une adresse à trous ou sans hôte est refusée avant tout appel ou écriture.
func TestRemoteRejectsBadURL(t *testing.T) {
	h, root := adminServer(t, nil, nil)
	for _, u := range []string{"https://${COMPTE}.example/v1", "api.example/v1", "ftp://x/v1", "https://a b/v1"} {
		body := `{"id": "p1", "model": "m", "base_url": "` + u + `"}`
		for _, route := range []string{"/models/remote/test", "/models/remote/list", "/models/remote"} {
			if rec := postJSON(h, route, body); rec.Code != http.StatusBadRequest {
				t.Errorf("%s %s : %d %s", route, u, rec.Code, rec.Body)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, "models", "remote", "p1")); err == nil {
		t.Error("distant écrit malgré l'adresse refusée")
	}
}

func del(h http.Handler, path string) *httptest.ResponseRecorder {
	return serve(h, httptest.NewRequest(http.MethodDelete, path, nil))
}

func postJSON(h http.Handler, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return serve(h, req)
}

func TestAdminMachineAndMonitor(t *testing.T) { // WEB-51, WEB-52
	h, root := adminServer(t, nil, nil)
	st := decodeJSON(t, get(h, "/machine_state"))
	if st["reachable"] != false || st["managed"] != false || st["mode"] != "home" || st["model"] != "local" {
		t.Fatalf("état : %v", st)
	}
	if r := decodeJSON(t, post(h, "/machine/server/stop", nil)); r["ok"] != false {
		t.Fatalf("stop sans serveur : %v", r)
	}
	if r := decodeJSON(t, post(h, "/machine/unload", nil)); r["ok"] != true {
		t.Fatalf("unload : %v", r)
	}
	logs := decodeJSON(t, get(h, "/server/log?since=abc"))
	if logs["seq"] != 0.0 || len(logs["lines"].([]any)) != 0 {
		t.Fatalf("journal absent : %v", logs)
	}
	os.MkdirAll(filepath.Join(root, "var", "logs"), 0o755)
	os.WriteFile(filepath.Join(root, "var", "logs", "serve.log"), []byte("[loom] Lancement : x\n\n0.01.139.576 I load_tensors: loading model tensors\r\nfin\n"), 0o644)
	logs = decodeJSON(t, get(h, "/server/log?since=1"))
	if logs["seq"] != 3.0 || strings.Join(toStrings(logs["lines"]), "|") != "load_tensors: loading model tensors|fin" {
		t.Fatalf("journal : %v", logs)
	}
	mon := decodeJSON(t, get(h, "/sysmon"))
	for _, k := range []string{"cpu", "ram", "gpu", "available", "downloads"} {
		if _, ok := mon[k]; !ok {
			t.Fatalf("/sysmon sans %s : %v", k, mon)
		}
	}
	if up := decodeJSON(t, get(h, "/llama/update")); up["notice"] != nil {
		t.Fatalf("veille : %v", up)
	}
}

func toStrings(v any) []string {
	var out []string
	l, _ := v.([]any) // absent : liste vide, l'échec reste lisible
	for _, x := range l {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

func TestAdminRemotesHotMount(t *testing.T) { // WEB-49, WEB-48, MOD-37
	h, root := adminServer(t, nil, nil)
	rec := postJSON(h, "/models/remote", `{"id": "t1", "base_url": "http://127.0.0.1:9/v1/", "model": "m", "api_key": "sk-abcd1234"}`)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "sk-abcd1234") {
		t.Fatalf("création : %d %s", rec.Code, rec.Body)
	}
	cfgRec := get(h, "/models/config")
	if strings.Contains(cfgRec.Body.String(), "sk-abcd1234") {
		t.Fatalf("clé exposée : %s", cfgRec.Body)
	}
	var cfg struct{ Remotes []map[string]any }
	json.Unmarshal(cfgRec.Body.Bytes(), &cfg)
	if len(cfg.Remotes) != 1 || cfg.Remotes[0]["base_url"] != "http://127.0.0.1:9/v1" || cfg.Remotes[0]["has_key"] != true || cfg.Remotes[0]["key_hint"] != "…1234" {
		t.Fatalf("distants : %v", cfg.Remotes)
	}
	if h.(*server).model("t1").ID != "t1" {
		t.Fatal("distant non monté au sélecteur sans redémarrage")
	}
	if _, err := os.Stat(filepath.Join(root, "models", "remote", "t1", "model.toml")); err != nil {
		t.Fatal(err)
	}
	if rec := postJSON(h, "/models/remote", `{"id": ".x", "base_url": "u", "model": "m"}`); rec.Code != 400 {
		t.Fatalf("id invalide : %d", rec.Code)
	}
	if rec := postJSON(h, "/models/remote", `{"id": "local", "base_url": "u", "model": "m"}`); rec.Code != 400 {
		t.Fatalf("id local : %d", rec.Code)
	}
	if !strings.Contains(get(h, "/models/removable").Body.String(), `"t1"`) {
		t.Fatal("distant absent des supprimables")
	}
	if rec := del(h, "/models/installed/t1"); rec.Code != 200 || decodeJSON(t, rec)["ok"] != true {
		t.Fatalf("suppression : %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(get(h, "/models/config").Body.String(), `"t1"`) || h.(*server).model("t1").ID == "t1" {
		t.Fatal("distant encore présent")
	}
	if rec := del(h, "/models/remote/inconnu"); rec.Code != 404 {
		t.Fatalf("distant inconnu : %d", rec.Code)
	}
	if rec := del(h, "/models/installed/inconnu"); rec.Code != 404 {
		t.Fatalf("modèle inconnu : %d", rec.Code)
	}
}

// MOD-07 : les modèles image et vidéo sont listés supprimables ; seule leur définition part.
// WEB-48 : `label` décrit le modèle sans répéter l'id, libellé humain du model.toml en tête.
func TestRemovableListsImageAndVideo(t *testing.T) {
	h, root := adminServer(t, nil, nil)
	for kind, id := range map[string]string{"image": "sdxl", "video": "wan"} {
		dir := filepath.Join(root, "models", "local", kind, id)
		os.MkdirAll(dir, 0o755)
		toml := "label = \"SDXL Base (image)\"\n"
		if kind == "video" {
			toml = "" // sans label : l'id tient lieu de libellé, pas répété
		}
		os.WriteFile(filepath.Join(dir, "model.toml"), []byte(toml), 0o644)
		os.WriteFile(filepath.Join(dir, "workflow.json"), []byte("{}"), 0o644)
	}
	if err := h.(*server).reload(); err != nil {
		t.Fatal(err)
	}
	var body struct{ Models []map[string]any }
	json.Unmarshal(get(h, "/models/removable").Body.Bytes(), &body)
	got := map[string]map[string]any{}
	for _, m := range body.Models {
		got[m["id"].(string)] = m
	}
	img, vid := got["sdxl"], got["wan"]
	if img["kind"] != "image" || img["label"] != "SDXL Base (image), ComfyUI, définition seule" || img["busy"] != false {
		t.Fatalf("image : %v", body.Models)
	}
	if vid["kind"] != "video" || vid["label"] != "video (ComfyUI), définition seule" {
		t.Fatalf("vidéo : %v", body.Models)
	}
	if rec := del(h, "/models/installed/sdxl"); rec.Code != 200 {
		t.Fatalf("suppression : %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(root, "models", "local", "image", "sdxl")); err == nil {
		t.Fatal("définition encore présente")
	}
}

func TestAdminLocalSet(t *testing.T) { // WEB-50, MOD-25
	h, root := adminServer(t, nil, nil)
	if rec := postJSON(h, "/models/local/set", `{"id": "local", "key": "ubatch", "value": "512"}`); rec.Code != 200 || decodeJSON(t, rec)["applies"] != "model-reload" {
		t.Fatalf("réglage : %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(get(h, "/models/local").Body.String(), `"ubatch":512`) {
		t.Fatalf("relecture : %s", get(h, "/models/local").Body)
	}
	b, _ := os.ReadFile(filepath.Join(root, "models", "local", "text", "local", "model.toml"))
	if !strings.HasPrefix(string(b), "# garde\n") || !strings.Contains(string(b), "ubatch = 512") {
		t.Fatalf("model.toml : %s", b)
	}
	if rec := postJSON(h, "/models/local/set", `{"id": "local", "key": "threads", "value": "4"}`); rec.Code != 400 {
		t.Fatalf("champ non éditable : %d", rec.Code)
	}
	if rec := postJSON(h, "/models/local/set", `{"id": "absent", "key": "ubatch", "value": "4"}`); rec.Code != 404 {
		t.Fatalf("modèle inconnu : %d", rec.Code)
	}
	postJSON(h, "/models/local/set", `{"id": "local", "key": "ubatch", "value": null}`)
	if b, _ := os.ReadFile(filepath.Join(root, "models", "local", "text", "local", "model.toml")); strings.Contains(string(b), "ubatch") {
		t.Fatalf("clé non retirée : %s", b)
	}
}

func TestAdminRebenchPanel(t *testing.T) { // WEB-47, CAL-49, CAL-50
	release := make(chan bool)
	applied := 0
	var modes []bool // full par lancement
	h, _ := adminServer(t, func(m config.Local, full bool, say func(string)) ([]string, func() error, error) {
		modes = append(modes, full)
		say("pente : chargement à ctx=8192…")
		<-release
		return []string{"contexte 8192 → 16384 (amélioration)"}, func() error { applied++; return nil }, nil
	}, nil)
	if r := decodeJSON(t, post(h, "/models/rebench", msg("/rebench"))); !strings.Contains(r["reply"].(string), "local") || !strings.Contains(r["reply"].(string), "complet") || r["active"] != true {
		t.Fatalf("liste : %v", r)
	}
	if r := decodeJSON(t, post(h, "/models/rebench", msg("/rebench fort"))); !strings.Contains(r["reply"].(string), "LOCAUX") {
		t.Fatalf("modèle distant : %v", r)
	}
	if rec := post(h, "/models/rebench", msg("bonjour")); rec.Code != 409 {
		t.Fatalf("panneau fermé : %d", rec.Code)
	}
	// Par défaut le mode rapide ; « complet » demande la calibration complète.
	if r := decodeJSON(t, post(h, "/models/rebench", msg("/rebench local complet"))); !strings.Contains(r["reply"].(string), "complète") {
		t.Fatalf("confirmation du mode complet : %v", r)
	}
	if r := decodeJSON(t, post(h, "/models/rebench", msg("/rebench local"))); !strings.Contains(r["reply"].(string), "rapide") {
		t.Fatalf("confirmation du mode rapide : %v", r)
	}
	r := decodeJSON(t, post(h, "/models/rebench", msg("oui")))
	if r["busy"] != true {
		t.Fatalf("lancement : %v", r)
	}
	if rec := post(h, "/models/rebench", msg("/rebench local")); rec.Code != 409 || !strings.Contains(rec.Body.String(), "déjà en cours") {
		t.Fatalf("seconde calibration : %d %s", rec.Code, rec.Body)
	}
	release <- true
	deadline := time.Now().Add(5 * time.Second)
	for decodeJSON(t, get(h, "/models/rebench"))["busy"] == true && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	snap := decodeJSON(t, get(h, "/models/rebench"))
	if !strings.Contains(snap["reply"].(string), "16384") || len(snap["log"].([]any)) == 0 || snap["secret"] != false {
		t.Fatalf("verdict : %v", snap)
	}
	post(h, "/models/rebench", msg("non"))
	if applied != 0 {
		t.Fatal("appliqué sans « oui »")
	}
	post(h, "/models/rebench", msg("/rebench local complet"))
	post(h, "/models/rebench", msg("oui"))
	release <- true
	for decodeJSON(t, get(h, "/models/rebench"))["busy"] == true {
		time.Sleep(20 * time.Millisecond)
	}
	if r := decodeJSON(t, post(h, "/models/rebench", msg("oui"))); applied != 1 || r["models_changed"] != true {
		t.Fatalf("application : %d %v", applied, r)
	}
	if !slices.Equal(modes, []bool{false, true}) {
		t.Fatalf("modes lancés (full) : %v, attendus rapide puis complet", modes)
	}
}

type fakeWizard struct {
	steps   []string
	mounted atomic.Bool // téléchargement fini, signalé une fois
}

func (f *fakeWizard) Step(m string) (string, []string, bool, bool, bool) {
	f.steps = append(f.steps, m)
	return "Local ou distant ?", []string{"local", "distant"}, false, false, false
}
func (f *fakeWizard) Status() (bool, string, bool) { return false, "", f.mounted.Swap(false) }

// UI-60 : un modèle installé pendant que l'onglet était fermé apparaît à la réouverture.
func TestFinishedDownloadMountedWithoutPanel(t *testing.T) {
	wz := &fakeWizard{}
	h, root := adminServer(t, nil, func(string) Wizard { return wz })
	sid := decodeJSON(t, post(h, "/session/new", nil))["id"].(string)
	post(h, "/models/add", map[string][]string{"session_id": {sid}, "message": {"/add-model"}})
	dir := filepath.Join(root, "models", "remote", "nouveau")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "model.toml"), []byte("base_url = \"http://127.0.0.1:1\"\nmodel = \"n\"\n"), 0o644)
	if strings.Contains(get(h, "/models/config").Body.String(), "nouveau") {
		t.Fatal("modèle listé avant la fin du téléchargement")
	}
	wz.mounted.Store(true)
	if body := get(h, "/models/config").Body.String(); !strings.Contains(body, "nouveau") {
		t.Fatalf("modèle installé absent de la liste : %s", body)
	}
}

func TestAdminAddPanel(t *testing.T) { // WEB-47
	h, _ := adminServer(t, nil, func(string) Wizard { return &fakeWizard{} })
	sid := decodeJSON(t, post(h, "/session/new", nil))["id"].(string)
	if rec := post(h, "/models/add", map[string][]string{"session_id": {sid}, "message": {"bonjour"}}); rec.Code != 409 {
		t.Fatalf("panneau fermé : %d %s", rec.Code, rec.Body)
	}
	r := decodeJSON(t, post(h, "/models/add", map[string][]string{"session_id": {sid}, "message": {"/add-model"}}))
	if r["active"] != true || r["reply"] != "Local ou distant ?" {
		t.Fatalf("ouverture : %v", r)
	}
	if rec := post(h, "/models/add", map[string][]string{"session_id": {"absente"}, "message": {"/add-model"}}); rec.Code != 404 {
		t.Fatalf("session inconnue : %d", rec.Code)
	}
	if rec := post(h, "/models/add", map[string][]string{"session_id": {sid}, "message": {"/rebench"}}); rec.Code != 400 {
		t.Fatalf("commande d'un autre panneau : %d", rec.Code)
	}
}
