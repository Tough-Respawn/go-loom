package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/llm"
)

// described rend les paramètres de GET /config par « section.clé », et l'ordre des sections.
func described(t *testing.T, h http.Handler) (map[string]map[string]any, []string) {
	t.Helper()
	rec := get(h, "/config")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /config : %d %s", rec.Code, rec.Body.String())
	}
	params := map[string]map[string]any{}
	var order []string
	for _, s := range decodeJSON(t, rec)["sections"].([]any) {
		sec := s.(map[string]any)
		order = append(order, sec["section"].(string))
		for _, p := range sec["params"].([]any) {
			pm := p.(map[string]any)
			params[pm["section"].(string)+"."+pm["key"].(string)] = pm
		}
	}
	return params, order
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// CFG-13 : valeur effective, provenance, réglages repliés ; jamais une clé en clair.
func TestConfigDescribe(t *testing.T) {
	h, root := adminServer(t, nil, nil)
	os.WriteFile(config.LocalPath(root), []byte("[server]\nport = 8081\n[web_search]\ntavily_api_key = \"sk-1234567890\"\n"), 0o644)
	if body := get(h, "/config").Body.String(); strings.Contains(body, "sk-1234567890") {
		t.Fatalf("clé en clair : %s", body)
	}
	params, order := described(t, h)
	if strings.Join(order, ",") != "server,override,chat,tools,memory,web_search,permissions" || len(params) != 33 {
		t.Fatalf("sections %v, %d paramètres", order, len(params))
	}
	if p := params["server.port"]; p["value"] != 8081.0 || p["source"] != "systeme" || p["advanced"] != true || p["layer"] != "systeme" ||
		p["type"] != "int" || p["applies"] != "restart" || p["label"] == "" || p["help"] == "" {
		t.Fatalf("server.port : %v", p)
	}
	if p := params["server.context"]; p["value"] != 16384.0 || p["source"] != "commun" || p["advanced"] != false {
		t.Fatalf("server.context : %v", p)
	}
	if p := params["override.threads"]; p["value"] != nil || p["source"] != "defaut" {
		t.Fatalf("override.threads : %v", p)
	}
	if p := params["web_search.max_results"]; p["value"] != 5.0 || p["source"] != "commun" {
		t.Fatalf("web_search.max_results : %v", p)
	}
	if p := params["web_search.tavily_api_key"]; p["type"] != "secret" || p["value"] != "…7890" || p["source"] != "systeme" {
		t.Fatalf("clé Tavily : %v", p)
	}
	if p := params["permissions.mode"]; p["value"] != "allow" || p["type"] != "select" || len(p["options"].([]any)) != 4 || p["applies"] != "live" {
		t.Fatalf("permissions.mode : %v", p)
	}
	for _, dead := range []string{"server.swap_bin", "chat.context_token_budget", "web_search.enabled"} {
		if params[dead] != nil {
			t.Fatalf("%s n'a aucun effet dans go-loom : %v", dead, params[dead])
		}
	}
}

// CFG-14, CFG-15 : écriture dans local.toml, commentaires gardés ; valeur vide ou reset =
// clé retirée, la valeur commune revient.
func TestConfigSetAndReset(t *testing.T) {
	h, root := adminServer(t, nil, nil)
	path := config.LocalPath(root)
	os.WriteFile(path, []byte("# garde-moi\n[server]\nport = 1\n"), 0o644)
	r := postJSON(h, "/config/set", `{"section": "override", "key": "threads", "value": "6"}`)
	if out := decodeJSON(t, r); r.Code != 200 || out["ok"] != true || out["source"] != "systeme" {
		t.Fatalf("set : %d %v", r.Code, out)
	}
	if f := readFile(t, path); !strings.Contains(f, "[override]\nthreads = 6") || !strings.HasPrefix(f, "# garde-moi\n") {
		t.Fatalf("local.toml :\n%s", f)
	}
	if r = postJSON(h, "/config/set", `{"section": "override", "key": "threads", "value": ""}`); r.Code != 200 || strings.Contains(readFile(t, path), "threads") {
		t.Fatalf("valeur vide : %d\n%s", r.Code, readFile(t, path))
	}
	if r = postJSON(h, "/config/set", `{"section": "chat", "key": "keepwarm_enabled", "value": "Yes"}`); r.Code != 200 || !strings.Contains(readFile(t, path), "keepwarm_enabled = true") {
		t.Fatalf("booléen : %d\n%s", r.Code, readFile(t, path))
	}
	postJSON(h, "/config/set", `{"section": "chat", "key": "max_tokens", "value": 4096}`)
	if !strings.Contains(readFile(t, path), "max_tokens = 4096") {
		t.Fatalf("entier JSON :\n%s", readFile(t, path))
	}
	r = postJSON(h, "/config/reset", `{"section": "chat", "key": "max_tokens"}`)
	if out := decodeJSON(t, r); r.Code != 200 || out["ok"] != true || out["source"] != "commun" || strings.Contains(readFile(t, path), "max_tokens") {
		t.Fatalf("reset : %d %v\n%s", r.Code, out, readFile(t, path))
	}
	if out := decodeJSON(t, postJSON(h, "/config/reset", `{"section": "override", "key": "threads"}`)); out["source"] != "defaut" {
		t.Fatalf("reset sans valeur commune : %v", out)
	}
	if p, _ := described(t, h); p["chat.keepwarm_enabled"]["source"] != "systeme" || p["chat.max_tokens"]["source"] != "commun" {
		t.Fatalf("provenances : %v %v", p["chat.keepwarm_enabled"], p["chat.max_tokens"])
	}
}

// WEB-56 : erreurs ; le fichier reste intact.
func TestConfigErrors(t *testing.T) {
	h, root := adminServer(t, nil, nil)
	path := config.LocalPath(root)
	before := readFile(t, path)
	for _, c := range []struct{ route, body, want string }{
		{"/config/set", `{}`, "section et key requis"},
		{"/config/reset", `{"section": "chat"}`, "section et key requis"},
		{"/config/set", `pas du JSON`, "section et key requis"},
		{"/config/set", `{"section": "chat", "key": "nope", "value": 1}`, "paramètre inconnu: chat.nope"},
		{"/config/set", `{"section": "chat", "key": "max_retries", "value": "abc"}`, "chat.max_retries"},
		{"/config/set", `{"section": "chat", "key": "max_tokens", "value": 4.5}`, "chat.max_tokens"},
		{"/config/set", `{"section": "permissions", "key": "mode", "value": "nimporte"}`, "permissions.mode"},
	} {
		r := postJSON(h, c.route, c.body)
		if out := decodeJSON(t, r); r.Code != http.StatusBadRequest || !strings.Contains(out["error"].(string), c.want) {
			t.Fatalf("%s %s : %d %v", c.route, c.body, r.Code, out)
		}
	}
	if readFile(t, path) != before {
		t.Fatalf("fichier modifié :\n%s", readFile(t, path))
	}
	os.WriteFile(path, []byte("[server\n"), 0o644)
	if r := postJSON(h, "/config/set", `{"section": "chat", "key": "max_tokens", "value": 1}`); r.Code != http.StatusBadRequest || readFile(t, path) != "[server\n" {
		t.Fatalf("local.toml illisible : %d %s", r.Code, readFile(t, path))
	}
	if r := get(h, "/config"); r.Code != http.StatusInternalServerError {
		t.Fatalf("GET /config sur un TOML illisible : %d", r.Code)
	}
	fake := fakellm.Start()
	defer fake.Close()
	bare := New(testOptions(t, fake)) // sans administration : aucun chemin de config
	for _, r := range []*httptest.ResponseRecorder{get(bare, "/config"), get(bare, "/config/effective"),
		postJSON(bare, "/config/set", `{"section": "chat", "key": "max_tokens", "value": 1}`), postJSON(bare, "/config/reset", `{}`)} {
		if out := decodeJSON(t, r); r.Code != http.StatusInternalServerError || out["error"] != "chemins de config indisponibles" {
			t.Fatalf("sans chemins : %d %v", r.Code, out)
		}
	}
}

// WEB-56, CFG-16 : relu sans redémarrage ; la requête locale suivante porte le nouveau
// plafond, la réflexion suit son réglage.
func TestConfigHotReload(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	h, _ := adminServer(t, nil, nil)
	c := &llm.Client{BaseURL: fake.URL}
	h.(*server).o.Admin.Catalogue = func(cfg *config.Config) []Model { // comme main.go : max_tokens des locaux
		return []Model{{ID: "local", Name: "fake-local", Client: c, Local: true, Slots: 1, Context: 32768, MaxTokens: cfg.MaxTokens}}
	}
	for _, body := range []string{
		`{"section": "chat", "key": "keepwarm_interval", "value": 300}`,
		`{"section": "chat", "key": "max_tokens", "value": 4096}`,
		`{"section": "permissions", "key": "mode", "value": "ask"}`,
		`{"section": "chat", "key": "reflect_enabled", "value": false}`,
	} {
		if r := postJSON(h, "/config/set", body); r.Code != 200 {
			t.Fatalf("%s : %d %s", body, r.Code, r.Body.String())
		}
	}
	eff := decodeJSON(t, get(h, "/config/effective"))
	if eff["keepwarm_interval"] != 300.0 || eff["max_tokens"] != 4096.0 || eff["permission_mode"] != "ask" || eff["reflect_enabled"] != false ||
		eff["keep_recent"] != 6.0 || eff["identity_max_tokens"] != 1200.0 || eff["project_memory_max_tokens"] != 600.0 ||
		eff["reflect_min_actions"] != 1.0 || eff["keepwarm_enabled"] != true || len(eff) != 9 {
		t.Fatalf("effective : %v", eff)
	}
	newSession(t, h, url.Values{"model": {"local"}, "title": {"t"}})
	events(t, serve(h, chatReq(msg("bonjour"))))
	waitBackground(h)
	if reqs := fake.Requests(); len(reqs) != 1 || reqs[0].Body["max_tokens"] != 4096.0 {
		t.Fatalf("requêtes sans réflexion : %v", reqs)
	}
	postJSON(h, "/config/set", `{"section": "chat", "key": "reflect_min_actions", "value": 0}`)
	postJSON(h, "/config/set", `{"section": "chat", "key": "reflect_enabled", "value": true}`)
	events(t, serve(h, chatReq(msg("encore"))))
	waitBackground(h)
	if n := len(fake.Requests()); n != 3 {
		t.Fatalf("réflexion relue à chaud : %d requêtes, attendu 3 (tour, tour, réflexion)", n)
	}
}

// MOD-21 : une écriture de [server] reconfigure le serveur local sans redémarrage (la
// config rechargée est celle que reload passe à Manager.Configure).
func TestConfigServerSectionReconfigures(t *testing.T) {
	h, _ := adminServer(t, nil, nil)
	if r := postJSON(h, "/config/set", `{"section": "server", "key": "context", "value": 16384}`); r.Code != 200 {
		t.Fatalf("set : %d %s", r.Code, r.Body.String())
	}
	if c := h.(*server).cfg().Server.Context; c != 16384 {
		t.Fatalf("serveur local non reconfiguré : context %d", c)
	}
}

// WEB-05, WEB-60 : garde CSRF et hôte de boucle locale avant les routes de config.
func TestConfigWritesGuarded(t *testing.T) {
	h, root := adminServer(t, nil, nil)
	before := readFile(t, config.LocalPath(root))
	body := `{"section": "chat", "key": "max_tokens", "value": 1}`
	cross := httptest.NewRequest(http.MethodPost, "/config/set", strings.NewReader(body))
	cross.Header.Set("Sec-Fetch-Site", "cross-site")
	rebind := httptest.NewRequest(http.MethodPost, "/config/reset", strings.NewReader(`{"section": "server", "key": "port"}`))
	rebind.Host = "evil.test:8000"
	for _, req := range []*http.Request{cross, rebind} {
		if r := serve(h, req); r.Code != http.StatusForbidden {
			t.Fatalf("%s %s : %d", req.Host, req.URL.Path, r.Code)
		}
	}
	if readFile(t, config.LocalPath(root)) != before {
		t.Fatal("local.toml modifié malgré la garde")
	}
}

// CFG-15 : une valeur qui empêcherait go-loom de redémarrer, ou absurde, est refusée
// sans rien écrire ; une chaîne vide vaut réinitialisation, quel que soit le type.
func TestConfigSetBoundsAndEmpty(t *testing.T) {
	h, root := adminServer(t, nil, nil)
	before := readFile(t, config.LocalPath(root))
	for _, body := range []string{
		`{"section": "chat", "key": "web_port", "value": 70000}`,
		`{"section": "server", "key": "port", "value": 0}`,
		`{"section": "chat", "key": "max_tokens", "value": 0}`,
		`{"section": "chat", "key": "keepwarm_interval", "value": 5}`,
		`{"section": "override", "key": "threads", "value": -2}`,
	} {
		if rec := postJSON(h, "/config/set", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s : %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if readFile(t, config.LocalPath(root)) != before {
		t.Fatal("local.toml modifié par une valeur refusée")
	}
	postJSON(h, "/config/set", `{"section": "server", "key": "bin", "value": "C:/x/llama-server.exe"}`)
	if rec := postJSON(h, "/config/set", `{"section": "server", "key": "bin", "value": "  "}`); rec.Code != 200 {
		t.Fatalf("bin vide : %d %s", rec.Code, rec.Body.String())
	}
	if p, _ := described(t, h); p["server.bin"]["source"] != "commun" || p["server.bin"]["value"] != "llama-server" {
		t.Fatalf("bin vide non réinitialisé : %v", p["server.bin"])
	}
}

// server.port est `restart` : écrit dans local.toml, mais le processus garde le port du
// démarrage (clients locaux et cache KV le visent jusqu'au redémarrage).
func TestConfigServerPortWaitsRestart(t *testing.T) {
	h, root := adminServer(t, nil, nil)
	srv := h.(*server)
	url0 := srv.o.Admin.Manager.URL()
	if rec := postJSON(h, "/config/set", `{"section": "server", "key": "port", "value": 18999}`); rec.Code != 200 {
		t.Fatalf("set : %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(readFile(t, config.LocalPath(root)), "18999") {
		t.Fatal("port non écrit dans local.toml")
	}
	if got := srv.o.Admin.Manager.URL(); got != url0 || srv.cfg().Server.Port == 18999 {
		t.Fatalf("port appliqué à chaud : %s (avant %s)", got, url0)
	}
}
