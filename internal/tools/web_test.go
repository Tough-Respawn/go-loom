package tools

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/netguard"
)

// fakeNet : faux résolveur du banc (SEC-11) et connexions dirigées vers le serveur
// local du test ; la garde reste active et juge l'adresse rendue par le résolveur.
type fakeNet struct {
	mu    sync.Mutex
	dials []string
}

func (f *fakeNet) dialed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.dials...)
}

var fakeDNS = map[string]string{
	"site.test":   "93.184.216.34",
	"example.com": "93.184.216.34",
	"nat.test":    "64:ff9b::8c52:7904",
	"nat-lo.test": "64:ff9b::7f00:1",
}

func newWeb(t *testing.T, h http.Handler, useTLS bool, h2 ...bool) (WebConfig, *fakeNet) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = len(h2) > 0 && h2[0]
	if useTLS {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	fn := &fakeNet{}
	cfg := DefaultWebConfig()
	cfg.HTTPTimeout = 2 * time.Second
	cfg.Net = &netguard.Guard{
		Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			ip, ok := fakeDNS[host]
			if !ok {
				return nil, errors.New("no such host")
			}
			return []netip.Addr{netip.MustParseAddr(ip)}, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			fn.mu.Lock()
			fn.dials = append(fn.dials, addr)
			fn.mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	}
	if useTLS {
		cfg.roots = x509.NewCertPool()
		cfg.roots.AddCert(srv.Certificate())
	}
	return cfg, fn
}

func notice(source string) string { return Untrusted("", source) }

func TestFetchURLParamsPinnedOnPublicName(t *testing.T) {
	var gotHost, gotQuery string
	cfg, fn := newWeb(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotQuery = r.Host, r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":1}`)
	}), true)
	r := NewRegistry(FetchURL(cfg))
	got := r.Run("fetch_url", map[string]any{"url": "example.com/items", "params": map[string]any{"filters": map[string]any{"size": 50}}})
	want := `{"ok":1}` + notice("page web https://example.com/items?filters=%7B%22size%22%3A50%7D")
	if got != want {
		t.Fatalf("got %q", got)
	}
	if gotHost != "example.com" || gotQuery != "filters=%7B%22size%22%3A50%7D" {
		t.Fatalf("requête reçue : host=%q query=%q", gotHost, gotQuery)
	}
	if d := fn.dialed(); len(d) != 1 || d[0] != "93.184.216.34:443" {
		t.Fatalf("connexion non épinglée sur l'adresse validée : %v", d)
	}
}

func TestFetchURLBatch(t *testing.T) {
	cfg, _ := newWeb(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[1,2]`)
	}), true)
	r := NewRegistry(FetchURL(cfg))
	got := r.Run("fetch_url", map[string]any{"urls": []any{"https://example.com", "https://nexiste-pas.invalid"}})
	want := "===== https://example.com =====\n[1,2]" + notice("page web https://example.com") +
		"\n\n===== https://nexiste-pas.invalid =====\nerreur: hôte introuvable : nexiste-pas.invalid"
	if got != want {
		t.Fatalf("got %q", got)
	}
	got = r.Run("fetch_url", map[string]any{"urls": []any{"https://nexiste-pas.invalid"}})
	if !strings.HasPrefix(got, "erreur: aucune des 1 pages n'a pu être lue :\n===== https://nexiste-pas.invalid =====\nerreur: ") {
		t.Fatalf("lot en échec : %q", got)
	}
	cases := map[string]map[string]any{
		"erreur: argument 'url' manquant":                   {},
		"erreur: seuls http:// et https:// sont supportés":  {"url": "ftp://x.test/a"},
		"erreur: 'params' doit être un objet {clé: valeur}": {"url": "x.test", "params": "a=b"},
		"erreur: 'urls' est vide":                           {"urls": []any{" ", ""}},
	}
	for want, args := range cases {
		if got := r.Run("fetch_url", args); got != want {
			t.Errorf("%v: got %q want %q", args, got, want)
		}
	}
}

func TestFetchBoundedBodyAndBlockPage(t *testing.T) {
	cfg, _ := newWeb(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `"`+strings.Repeat("a", 2998)+`"`)
		case "/blocked":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><title>Un instant</title></head><body><p>Verify you are human by completing the action below.</p></body></html>`)
		case "/long.json":
			fmt.Fprint(w, "["+strings.Repeat("1,", 3000)+"1]")
		}
	}), false)
	cfg.FetchMaxBytes = 1000
	r := NewRegistry(FetchURL(cfg))
	got := r.Run("fetch_url", map[string]any{"url": "http://site.test/data.json"})
	body := strings.TrimSuffix(got, notice("page web http://site.test/data.json"))
	if body == got || len([]rune(body)) != 1000 || strings.Contains(body, "...[tronqué]") {
		t.Fatalf("corps borné : %d caractères, %q", len([]rune(body)), got[:80])
	}
	cfg.FetchMaxBytes = 5_000_000
	r = NewRegistry(FetchURL(cfg))
	got = r.Run("fetch_url", map[string]any{"url": "http://site.test/long.json"})
	if !strings.HasPrefix(got, "[1,1,") || !strings.Contains(got, "\n...[tronqué]"+notice("page web http://site.test/long.json")) ||
		len([]rune(strings.SplitN(got, "\n...[tronqué]", 2)[0])) != 4000 {
		t.Fatalf("JSON tronqué à 4000 : %q", got)
	}
	got = r.Run("fetch_url", map[string]any{"url": "http://site.test/blocked"})
	want := "erreur: page de blocage sur http://site.test/blocked (« verify you are human ») : le site exige un vrai " +
		"navigateur ou une vérification, contenu inaccessible à un outil ; cherche une autre source"
	if got != want {
		t.Fatalf("got %q", got)
	}
}

// Texte attendu : `trafilatura.extract(html)` de Loom (trafilatura 2.0.0) sur la même
// page, relevé le 2026-11-29 ; une ligne par bloc, puces « - », lignes de tableau « | ».
func TestExtractTextMatchesTrafilatura(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("testdata", "article.html"))
	if err != nil {
		t.Fatal(err)
	}
	want := "Réussir son compost en ville\nLe compost urbain réduit d'un tiers le volume de la poubelle. Il demande peu de place et un peu de régularité, surtout au début.\nLe matériel\nUn bac fermé de 300 litres suffit pour un foyer de quatre personnes. On le pose sur la terre, jamais sur du béton.\n- un bac en bois ou en plastique recyclé\n- une fourche pour aérer\n- un seau de cuisine avec couvercle\nLes erreurs fréquentes\nTrop de déchets verts rendent le compost humide et odorant. Il faut équilibrer avec des matières sèches : carton, feuilles mortes, sciure.\n| Vert | épluchures |\n| Brun | carton |\nAu bout de six à neuf mois, le compost est mûr : il sent la terre de forêt et ne contient plus de morceaux reconnaissables."
	if got := extractText(page); got != want {
		t.Fatalf("got %q", got)
	}
}

func TestFetchSSRFGuard(t *testing.T) {
	var hits []string
	var mu sync.Mutex
	cfg, fn := newWeb(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Host+r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, "http://127.0.0.1:8000/", http.StatusFound)
			return
		}
		if r.URL.Path == "/hop" {
			http.Redirect(w, r, "/data", http.StatusMovedPermanently)
			return
		}
		fmt.Fprint(w, `{"v":1}`)
	}), false)
	r := NewRegistry(FetchURL(cfg))
	cases := map[string]string{
		"http://127.0.0.1:8000/":     "erreur: hôte interdit (adresse interne/privée : 127.0.0.1)",
		"http://nat-lo.test/":        "erreur: hôte interdit (adresse interne/privée : 64:ff9b::7f00:1)",
		"http://redir.test.invalid/": "erreur: hôte introuvable : redir.test.invalid",
		"http://site.test/redir":     "page indisponible (hors-ligne) ou sans contenu extractible",
	}
	for u, want := range cases {
		if got := r.Run("fetch_url", map[string]any{"url": u}); got != want {
			t.Errorf("%s: got %q want %q", u, got, want)
		}
	}
	for _, d := range fn.dialed() {
		if !strings.HasPrefix(d, "93.184.216.34:") {
			t.Fatalf("connexion vers une adresse non validée : %v", fn.dialed())
		}
	}
	if got := r.Run("fetch_url", map[string]any{"url": "http://nat.test/"}); !strings.HasPrefix(got, `{"v":1}`) {
		t.Fatalf("NAT64 public refusé : %q", got)
	}
	if got := r.Run("fetch_url", map[string]any{"url": "http://site.test/hop"}); !strings.HasPrefix(got, `{"v":1}`) {
		t.Fatalf("redirection publique non suivie : %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(hits, ",") != "site.test/redir,nat.test/,site.test/hop,site.test/data" {
		t.Fatalf("requêtes reçues : %v", hits)
	}
}

func TestFetchHTTPErrorsAndChromeRetry(t *testing.T) {
	var uas []string
	var mu sync.Mutex
	cfg, _ := newWeb(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uas = append(uas, r.URL.Path+" "+r.UserAgent())
		mu.Unlock()
		switch r.URL.Path {
		case "/antibot":
			if !strings.Contains(r.UserAgent(), "Chrome/") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			fmt.Fprint(w, `{"passe":true}`)
		case "/wall":
			w.WriteHeader(http.StatusForbidden)
		case "/missing":
			http.NotFound(w, r)
		case "/auth":
			w.Header().Set("WWW-Authenticate", `Captcha realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}), true)
	r := NewRegistry(FetchURL(cfg))
	if got := r.Run("fetch_url", map[string]any{"url": "https://example.com/antibot"}); !strings.HasPrefix(got, `{"passe":true}`) {
		t.Fatalf("repli empreinte navigateur : %q", got)
	}
	mu.Lock()
	if len(uas) != 2 || !strings.HasPrefix(uas[0], "/antibot Loom/1.0 (local assistant)") || !strings.Contains(uas[1], "Chrome/") {
		t.Fatalf("tentatives : %v", uas)
	}
	mu.Unlock()
	cases := map[string]string{
		"https://example.com/missing": "erreur: erreur HTTP 404 (Not Found) sur https://example.com/missing",
		"https://example.com/wall": "erreur: erreur HTTP 403 (Forbidden) sur https://example.com/wall : refusé par un anti-bot, " +
			"même avec l'empreinte d'un navigateur ; la page exige un vrai navigateur (JavaScript), cherche une autre source",
		"https://example.com/auth": "erreur: erreur HTTP 401 (Unauthorized) sur https://example.com/auth : le site exige un captcha, " +
			"page inaccessible à un outil ; cherche une autre source",
	}
	for u, want := range cases {
		if got := r.Run("fetch_url", map[string]any{"url": u}); got != want {
			t.Errorf("%s: got %q want %q", u, got, want)
		}
	}
	if got := r.Run("fetch_url", map[string]any{"url": "https://example.com/antibot", "impersonate": "chrome"}); !strings.HasPrefix(got, `{"passe":true}`) {
		t.Fatalf("impersonate explicite : %q", got)
	}
}

func TestFetchChromeRetryOverHTTP2(t *testing.T) {
	var protos []int
	var mu sync.Mutex
	cfg, _ := newWeb(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		protos = append(protos, r.ProtoMajor)
		mu.Unlock()
		if !strings.Contains(r.UserAgent(), "Chrome/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"h2":true}`)
	}), true, true)
	got := NewRegistry(FetchURL(cfg)).Run("fetch_url", map[string]any{"url": "https://example.com/x"})
	mu.Lock()
	defer mu.Unlock()
	if !strings.HasPrefix(got, `{"h2":true}`) || len(protos) != 2 || protos[1] != 2 {
		t.Fatalf("got %q, protocoles %v", got, protos)
	}
}

func TestFetchTotalReadTimeout(t *testing.T) {
	cfg, _ := newWeb(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		for i := 0; i < 200; i++ {
			if _, err := w.Write([]byte("[")); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}), false)
	cfg.FetchTotal = 150 * time.Millisecond
	r := NewRegistry(FetchURL(cfg))
	start := time.Now()
	got := r.Run("fetch_url", map[string]any{"url": "http://site.test/slow"})
	if got != "page indisponible (hors-ligne) ou sans contenu extractible" || time.Since(start) > 2*time.Second {
		t.Fatalf("délai total : %q en %v", got, time.Since(start))
	}
}

func searxng(t *testing.T, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("format") != "json" || r.URL.Query().Get("q") == "" {
			http.Error(w, "bad", 400)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func ddg(t *testing.T, html string, code int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.FormValue("q") == "" {
			http.Error(w, "bad", 400)
			return
		}
		w.WriteHeader(code)
		fmt.Fprint(w, html)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

const ddgPage = `<html><body>
<div class="result results_links web-result"><h2 class="result__title"><a rel="nofollow" class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F&amp;rut=abc">The Go <b>docs</b></a></h2>
<a class="result__snippet" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F">Official <b>Go</b> documentation.</a></div>
<div class="result results_links web-result"><h2 class="result__title"><a class="result__a" href="https://pkg.go.dev/">Packages</a></h2>
<a class="result__snippet">Find packages.</a></div>
</body></html>`

func TestWebSearchSearxngFormat(t *testing.T) {
	cfg := DefaultWebConfig()
	cfg.SearxngURL = searxng(t, `{"results":[{"title":"A","url":"https://a.test/","content":"extrait A"},{"title":"B","url":"https://b.test/","content":""}]}`)
	got := NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "go"})
	want := "Résultats pour : go\n\n[1] A\nhttps://a.test/\nextrait A\n\n[2] B\nhttps://b.test/" + notice("recherche web : go")
	if got != want {
		t.Fatalf("got %q", got)
	}
	cfg.SearxngURL = searxng(t, `{"results":[]}`)
	if got := NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "rien"}); got != "aucun résultat pour : rien" {
		t.Fatalf("zéro résultat : %q", got)
	}
}

func TestWebSearchEnginesBlockedFallsBackToDDGS(t *testing.T) {
	cfg := DefaultWebConfig()
	cfg.SearxngURL = searxng(t, `{"results":[],"unresponsive_engines":[["google","CAPTCHA"]]}`)
	cfg.DDGURL = ddg(t, "anomaly", http.StatusForbidden)
	got := NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "x"})
	if !strings.HasPrefix(got, "erreur: recherche impossible : moteurs de SearXNG en échec (google : CAPTCHA) ; repli DDGS en échec (") ||
		!strings.HasSuffix(got, ". Ce n'est pas « aucun résultat » : réessaie plus tard, ou lis directement une source connue avec fetch_url") {
		t.Fatalf("got %q", got)
	}
	cfg.DDGURL = ddg(t, ddgPage, 200)
	got = NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "x"})
	want := "(résultats du repli DDGS : moteurs de SearXNG en échec (google : CAPTCHA))\nRésultats pour : x\n\n" +
		"[1] The Go docs\nhttps://go.dev/doc/\nOfficial Go documentation.\n\n[2] Packages\nhttps://pkg.go.dev/\nFind packages." +
		notice("recherche web : x")
	if got != want {
		t.Fatalf("got %q", got)
	}
	cfg.DDGURL = ddg(t, "<html></html>", 200)
	if got := NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "x"}); !strings.Contains(got, "; repli DDGS sans résultat. Ce n'est pas") {
		t.Fatalf("repli vide : %q", got)
	}
}

func TestWebSearchRestartsManagedSearxngOnce(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + ln.Addr().String()
	ln.Close()
	cfg := DefaultWebConfig()
	cfg.SearxngURL = dead
	calls := 0
	cfg.EnsureSearxng = func(u string) bool {
		calls++
		if u != dead {
			t.Errorf("url relancée : %s", u)
		}
		return false
	}
	cfg.DDGURL = ddg(t, ddgPage, 200)
	got := NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "x"})
	if calls != 1 || !strings.HasPrefix(got, "(résultats du repli DDGS : SearXNG en échec (ConnectError))\n") {
		t.Fatalf("calls=%d got %q", calls, got)
	}
}

func TestWebSearchForcedBackendAndUnavailable(t *testing.T) {
	cfg := DefaultWebConfig()
	cfg.Backend = "searxng"
	cfg.SearxngURL = searxng(t, `{"results":[],"unresponsive_engines":[["bing","timeout"]]}`)
	got := NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "x"})
	if got != "erreur: recherche impossible : aucun moteur de SearXNG n'a pu chercher (bing : timeout). Ce n'est pas « aucun résultat » : réessaie plus tard, ou lis directement une source connue avec fetch_url" {
		t.Fatalf("got %q", got)
	}
	cfg = DefaultWebConfig()
	cfg.Backend = "ddgs"
	// DuckDuckGo répond 202 (page anti-robot) : constaté en réel le 2026-11-29.
	cfg.DDGURL = ddg(t, "anomaly", http.StatusAccepted)
	got = NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "x"})
	if got != "erreur: recherche impossible : DDGS en échec (DuckDuckGo HTTP 202). Ce n'est pas « aucun résultat » : réessaie plus tard, ou lis directement une source connue avec fetch_url" {
		t.Fatalf("DDGS refusé : %q", got)
	}
	cfg.DDGURL = ddg(t, ddgPage, 200)
	cfg.MaxResults = 1
	got = NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "x"})
	if !strings.HasPrefix(got, "Résultats pour : x\n\n[1] The Go docs\n") || strings.Contains(got, "[2]") {
		t.Fatalf("max_results : %q", got)
	}
}

func TestWebSearchFetchPagesFallsBackToSnippet(t *testing.T) {
	cfg, _ := newWeb(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			fmt.Fprint(w, `{"page":"pleine"}`)
			return
		}
		w.WriteHeader(500)
	}), false)
	cfg.FetchPages = true
	cfg.SearxngURL = searxng(t, `{"results":[{"title":"A","url":"http://site.test/ok","content":"court"},{"title":"B","url":"http://site.test/ko","content":"extrait B"}]}`)
	got := NewRegistry(WebSearch(cfg)).Run("web_search", map[string]any{"query": "q"})
	want := "Résultats pour : q\n\n[1] A\nhttp://site.test/ok\n{\"page\":\"pleine\"}\n\n[2] B\nhttp://site.test/ko\nextrait B" + notice("recherche web : q")
	if got != want {
		t.Fatalf("got %q", got)
	}
}
