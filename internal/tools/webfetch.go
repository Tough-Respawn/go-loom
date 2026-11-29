package tools

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/markusmobius/go-trafilatura"
	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/html"
	"golang.org/x/net/http2"

	"github.com/Tough-Respawn/go-loom/internal/netguard"
)

// WebConfig : table [web_search] (CFG-10, CFG-19) et accès réseau des outils web.
type WebConfig struct {
	Backend         string // auto | searxng | tavily | ddgs
	SearxngURL      string
	TavilyKey       string
	MaxResults      int
	HTTPTimeout     time.Duration // par opération (connexion, chaque lecture)
	FetchPages      bool
	MaxCharsPerPage int
	FetchMaxBytes   int
	FetchTotal      time.Duration // lecture complète d'un corps

	Net *netguard.Guard // nil = DNS et pile réseau du système
	// EnsureSearxng relance l'instance gérée injoignable (MOD-45) ; nil = jamais.
	EnsureSearxng func(url string) bool
	// Points d'accès des moteurs ; remplacés par les tests.
	TavilyURL, DDGURL string

	roots *x509.CertPool // nil = magasin du système ; remplacé par les tests TLS
}

// DefaultWebConfig rend les défauts de Loom (`loom/tools/web.py:70-79`, config livrée
// `fetch_pages = false`) et ceux de CFG-19.
func DefaultWebConfig() WebConfig {
	return WebConfig{
		Backend: "auto", MaxResults: 5, HTTPTimeout: 6 * time.Second, MaxCharsPerPage: 4000,
		FetchMaxBytes: 5_000_000, FetchTotal: 60 * time.Second,
		TavilyURL: "https://api.tavily.com/search", DDGURL: "https://html.duckduckgo.com/html/",
	}
}

const loomUA = "Loom/1.0 (local assistant)"

// chromeHeaders accompagnent l'empreinte TLS de Chrome (utls) : un User-Agent Loom
// sur une empreinte Chrome trahirait le client.
var chromeHeaders = [][2]string{
	{"User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"},
	{"Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8"},
	{"Accept-Language", "en-US,en;q=0.9"},
	{"Accept-Encoding", "gzip"},
}

type page struct {
	status int
	reason string
	header http.Header
	body   []byte
}

// readTimeoutConn borne chaque lecture : le délai par opération de Loom (httpx).
type readTimeoutConn struct {
	net.Conn
	d time.Duration
}

func (c readTimeoutConn) Read(b []byte) (int, error) {
	c.SetReadDeadline(time.Now().Add(c.d))
	return c.Conn.Read(b)
}

type totalTimeout struct{ msg string }

func (e totalTimeout) Error() string { return e.msg }
func (totalTimeout) Timeout() bool   { return true }
func (totalTimeout) Temporary() bool { return false }

// readBounded lit au plus max octets ; au-delà du délai total, erreur de délai (un
// serveur qui distille un octet à la fois ne déclenche jamais le délai par lecture).
func readBounded(r io.Reader, max int, total time.Duration) ([]byte, error) {
	deadline := time.Now().Add(total)
	var buf []byte
	chunk := make([]byte, 32<<10)
	for len(buf) < max {
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(buf) < max && time.Now().After(deadline) {
			return nil, totalTimeout{fmt.Sprintf("délai total de %.0f s dépassé pendant la lecture", total.Seconds())}
		}
	}
	return buf[:min(len(buf), max)], nil
}

// do envoie req sans suivre de redirection ; corps lu en flux et borné (OUT-38). pin :
// adresse validée où se connecter, Host et SNI d'origine conservés (SEC-12) ; zéro =
// point d'accès configuré, hors garde. chrome : empreinte TLS de navigateur.
func (c *WebConfig) do(req *http.Request, pin netip.Addr, chrome bool) (*page, error) {
	dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
		var conn net.Conn
		var err error
		if pin.IsValid() {
			_, port, _ := net.SplitHostPort(addr)
			conn, err = c.Net.DialContext(ctx, "tcp", net.JoinHostPort(pin.String(), port))
		} else {
			d := net.Dialer{Timeout: c.HTTPTimeout}
			conn, err = d.DialContext(ctx, "tcp", addr)
		}
		if err != nil {
			return nil, err
		}
		return readTimeoutConn{conn, c.HTTPTimeout}, nil
	}
	var rt http.RoundTripper
	if chrome {
		for _, h := range chromeHeaders {
			req.Header.Set(h[0], h[1])
		}
		rt = &chromeTransport{dial: dial, roots: c.roots, timeout: c.HTTPTimeout}
	} else {
		if req.Header.Get("User-Agent") == "" {
			req.Header.Set("User-Agent", loomUA)
		}
		rt = &http.Transport{
			DialContext: dial, TLSClientConfig: &tls.Config{RootCAs: c.roots},
			TLSHandshakeTimeout: c.HTTPTimeout, ResponseHeaderTimeout: c.HTTPTimeout, DisableKeepAlives: true,
		}
	}
	client := &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body io.Reader = resp.Body
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		body = gz
	}
	b, err := readBounded(body, c.FetchMaxBytes, c.FetchTotal)
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)))
	return &page{status: resp.StatusCode, reason: reason, header: resp.Header, body: b}, nil
}

// chromeTransport envoie une requête avec l'empreinte TLS de Chrome (utls), en HTTP/2
// si le serveur le choisit, sinon en HTTP/1.1.
// ponytail: empreinte TLS seulement ; l'empreinte HTTP/2 (SETTINGS, ordre des
// en-têtes) reste celle de Go. À compléter si un anti-bot réel la vérifie.
type chromeTransport struct {
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	roots   *x509.CertPool
	timeout time.Duration
}

type closeBoth struct {
	io.ReadCloser
	c io.Closer
}

func (b closeBoth) Close() error { b.ReadCloser.Close(); return b.c.Close() }

func (t *chromeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host, port := req.URL.Hostname(), req.URL.Port()
	if port == "" {
		port = map[string]string{"https": "443"}[req.URL.Scheme]
		if port == "" {
			port = "80"
		}
	}
	conn, err := t.dial(req.Context(), "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme == "https" {
		uc := utls.UClient(conn, &utls.Config{ServerName: host, RootCAs: t.roots}, utls.HelloChrome_Auto)
		ctx, cancel := context.WithTimeout(req.Context(), t.timeout)
		err := uc.HandshakeContext(ctx)
		cancel()
		if err != nil {
			conn.Close()
			return nil, err
		}
		if uc.ConnectionState().NegotiatedProtocol == "h2" {
			cc, err := (&http2.Transport{}).NewClientConn(uc)
			if err != nil {
				uc.Close()
				return nil, err
			}
			resp, err := cc.RoundTrip(req)
			if err != nil {
				cc.Close()
				return nil, err
			}
			resp.Body = closeBoth{resp.Body, cc}
			return resp, nil
		}
		conn = uc
	}
	r := req.Clone(req.Context())
	r.Close = true
	if err := r.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), r)
	if err != nil {
		conn.Close()
		return nil, err
	}
	resp.Body = closeBoth{resp.Body, conn}
	return resp, nil
}

func isTLSVerifyError(err error) bool {
	var cv *tls.CertificateVerificationError
	var ua x509.UnknownAuthorityError
	var he x509.HostnameError
	var ci x509.CertificateInvalidError
	if errors.As(err, &cv) || errors.As(err, &ua) || errors.As(err, &he) || errors.As(err, &ci) {
		return true
	}
	s := err.Error()
	for _, m := range []string{"certificate signed by unknown authority", "certificate verify failed", "x509:"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// tlsHint : `loom/utils.py:79-85` (variante magasin du système, celui qu'utilise Go).
const tlsHint = "Vérification TLS échouée : probablement un proxy d'entreprise à " +
	"inspection TLS. Loom vérifie déjà via le magasin de certificats du " +
	"système ; si l'erreur persiste, installe le certificat racine du proxy " +
	"dans le magasin de l'OS (demande à l'IT), ou pointe la variable " +
	"d'environnement SSL_CERT_FILE vers le bundle PEM de l'entreprise."

// statusHint : ce que le modèle doit conclure d'un refus (`loom/tools/web.py:446-459`).
func statusHint(code int, h http.Header) string {
	switch code {
	case 401:
		if strings.Contains(strings.ToLower(h.Get("WWW-Authenticate")), "captcha") {
			return " : le site exige un captcha, page inaccessible à un outil ; cherche une autre source"
		}
		return " : authentification requise (clé ou compte), inaccessible sans identifiants"
	case 403:
		return " : refusé par un anti-bot, même avec l'empreinte d'un navigateur ; la page " +
			"exige un vrai navigateur (JavaScript), cherche une autre source"
	case 429:
		return " : le site limite le nombre de requêtes ; réessaie plus tard ou cherche une autre source"
	}
	return ""
}

// blockMarkers : pages servies en 200 qui ne sont pas le contenu (`web.py:465-470`).
var blockMarkers = []string{
	"javascript is disabled", "enable javascript", "activez javascript",
	"javascript est désactivé", "verify you are human", "are you a robot",
	"unusual traffic", "checking your browser", "captcha", "access denied",
}

func blockMarker(text string) string {
	if len([]rune(text)) > 1500 {
		return ""
	}
	low := strings.ToLower(text)
	for _, m := range blockMarkers {
		if strings.Contains(low, m) {
			return m
		}
	}
	return ""
}

// truncate coupe à max caractères avec un marqueur explicite.
func truncate(text string, max int) string {
	if r := []rune(text); len(r) > max {
		return string(r[:max]) + "\n...[tronqué]"
	}
	return text
}

// extractText rend le texte principal d'une page HTML, commentaires compris, comme
// `trafilatura.extract(html)` aux réglages par défaut (repli activé).
func extractText(body []byte) string {
	res, err := trafilatura.Extract(bytes.NewReader(body), trafilatura.Options{
		EnableFallback: true, HtmlDateMode: trafilatura.Disabled,
	})
	if err != nil || res == nil {
		return ""
	}
	text := blockText(res.ContentNode)
	if comments := blockText(res.CommentsNode); comments != "" {
		text = strings.TrimSpace(text + "\n" + comments)
	}
	return text
}

var blockTags = map[string]bool{
	"p": true, "div": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "table": true, "blockquote": true, "pre": true, "section": true,
	"article": true, "figure": true, "dl": true, "dt": true, "dd": true, "hr": true,
}

// blockText rend le texte d'un nœud extrait comme la sortie texte de trafilatura : une
// ligne par bloc, « - » devant un élément de liste, « | a | b | » par ligne de tableau,
// espaces compactés, lignes vides retirées.
func blockText(n *html.Node) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*html.Node)
	children := func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk = func(n *html.Node) {
		switch {
		case n.Type == html.TextNode:
			b.WriteString(n.Data)
			return
		case n.Type != html.ElementNode:
			children(n)
			return
		}
		switch n.Data {
		case "br":
			b.WriteString("\n")
		case "li":
			b.WriteString("\n- ")
			children(n)
			b.WriteString("\n")
		case "tr":
			b.WriteString("\n|")
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && (c.Data == "td" || c.Data == "th") {
					b.WriteString(" " + strings.Join(strings.Fields(nodeText(c)), " ") + " |")
				}
			}
			b.WriteString("\n")
		default:
			if blockTags[n.Data] {
				b.WriteString("\n")
			}
			children(n)
			if blockTags[n.Data] {
				b.WriteString("\n")
			}
		}
	}
	walk(n)
	var lines []string
	for _, l := range strings.Split(b.String(), "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

// fetchPage récupère une page et en extrait le texte (OUT-38, SEC-12). Tout échec rend
// snippet, sauf explicit (fetch_url) : URL initiale refusée, statut HTTP >= 400, page de
// blocage et échec TLS deviennent des erreurs.
func (c *WebConfig) fetchPage(rawURL, snippet string, explicit, chrome bool) (string, error) {
	ctx := context.Background()
	for hop := 0; hop < 5; hop++ {
		pin, reason := c.Net.Web(ctx, rawURL)
		if reason != "" {
			if explicit && hop == 0 {
				return "", Errorf("%s", reason)
			}
			return snippet, nil
		}
		get := func() (*page, error) {
			req, err := http.NewRequest(http.MethodGet, rawURL, nil)
			if err != nil {
				return nil, err
			}
			return c.do(req, pin, chrome)
		}
		p, err := get()
		if err == nil && p.status == 403 && !chrome {
			chrome = true // gardée pour les sauts suivants
			p, err = get()
		}
		if err != nil {
			if explicit && isTLSVerifyError(err) {
				return "", Errorf("échec TLS sur %s — %s", rawURL, tlsHint)
			}
			return snippet, nil
		}
		switch p.status {
		case 301, 302, 303, 307, 308:
			if loc := p.header.Get("Location"); loc != "" {
				base, _ := url.Parse(rawURL)
				next, err := base.Parse(loc)
				if err != nil {
					return snippet, nil
				}
				rawURL = next.String()
				continue
			}
		}
		if p.status >= 400 {
			if explicit {
				return "", Errorf("erreur HTTP %d (%s) sur %s%s", p.status, p.reason, rawURL, statusHint(p.status, p.header))
			}
			return snippet, nil
		}
		text := string([]rune(string(p.body))) // octets invalides -> U+FFFD, comme errors="replace"
		trimmed := strings.TrimLeftFunc(text, func(r rune) bool { return strings.ContainsRune(" \t\n\r\v\f", r) })
		if strings.Contains(strings.ToLower(p.header.Get("Content-Type")), "json") ||
			strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return truncate(text, c.MaxCharsPerPage), nil
		}
		text = extractText(p.body)
		if text == "" {
			return snippet, nil
		}
		if m := blockMarker(text); m != "" {
			if explicit {
				return "", Errorf("page de blocage sur %s (« %s ») : le site exige un vrai "+
					"navigateur ou une vérification, contenu inaccessible à un outil ; "+
					"cherche une autre source", rawURL, m)
			}
			return snippet, nil
		}
		return truncate(text, c.MaxCharsPerPage), nil
	}
	return snippet, nil // trop de redirections
}

var schemeRe = regexp.MustCompile(`(?i)^([a-z][a-z0-9+.-]*)://`)

func normalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", Errorf("argument 'url' manquant")
	}
	m := schemeRe.FindStringSubmatch(raw)
	if m == nil {
		return "https://" + raw, nil
	}
	if s := strings.ToLower(m[1]); s != "http" && s != "https" {
		return "", Errorf("seuls http:// et https:// sont supportés")
	}
	return raw, nil
}

// queryValue rend une valeur de `params` comme `urlencode` de Loom : objets et listes
// en JSON compact, scalaires sous leur forme texte Python.
func queryValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return "None"
	case map[string]any, []any:
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.Encode(t)
		return strings.TrimSuffix(b.String(), "\n")
	}
	if s, ok := scalarString(v); ok {
		return s
	}
	return fmt.Sprint(v)
}

func (c *WebConfig) fetchOne(raw string, params any, chrome bool) (string, error) {
	u, err := normalizeURL(raw)
	if err != nil {
		return "", err
	}
	if params != nil {
		m, ok := params.(map[string]any)
		if !ok {
			return "", Errorf("'params' doit être un objet {clé: valeur}")
		}
		if len(m) > 0 {
			// ponytail: clés triées ; l'ordre d'origine est perdu au décodage des arguments.
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var q []string
			for _, k := range keys {
				q = append(q, url.QueryEscape(k)+"="+url.QueryEscape(queryValue(m[k])))
			}
			sep := "?"
			if strings.Contains(u, "?") {
				sep = "&"
			}
			u += sep + strings.Join(q, "&")
		}
	}
	text, err := c.fetchPage(u, "", true, chrome)
	if err != nil {
		return "", err
	}
	if text == "" {
		return "page indisponible (hors-ligne) ou sans contenu extractible", nil
	}
	return Untrusted(text, "page web "+u), nil
}

// FetchURL rend l'outil fetch_url (OUT-37).
func FetchURL(cfg WebConfig) Spec {
	return Spec{
		Name: "fetch_url",
		Description: "Fetches and returns the TEXT content of a specific URL (web page, " +
			"online doc, JSON API). Use it when you ALREADY have the URL. For an " +
			"API with query parameters, pass them via `params` (the tool " +
			"URL-encodes them; object/array values are JSON-serialized). Pass " +
			"`urls` (a list) to fetch many pages CONCURRENTLY in one call. An " +
			"HTTP 403 from an anti-bot is retried automatically with a real browser " +
			"TLS fingerprint; an error that remains means the page is unreachable " +
			"for a tool: look for another source instead of retrying it.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{"type": "string", "description": "Full URL to read (http:// or https://)."},
				"urls": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "string"},
					"description": "Optional list of URLs to fetch CONCURRENTLY (max 12) " +
						"instead of `url` — one labelled block per URL in the result.",
				},
				"params": map[string]any{
					"type": "object",
					"description": "Optional query parameters as an object; values may be " +
						"objects/arrays (JSON-encoded). Each top-level key becomes " +
						"ONE query parameter: an API expecting a single JSON-valued " +
						"parameter (?filters={...}) needs the whole object NESTED " +
						`under that key — params={"filters": {"size": 50, ...}} — ` +
						"never its keys spread flat (most APIs silently ignore " +
						"unknown parameters).",
				},
				"impersonate": map[string]any{
					"type": "string",
					"description": `Optional: "chrome" to use a browser TLS fingerprint ` +
						"(curl_cffi) from the first request, for a site known to " +
						"block plain clients (SeLoger, Leboncoin). Otherwise a 403 " +
						"already triggers it automatically.",
				},
			},
			"required": []any{},
		},
		Run: func(args map[string]any) (string, error) {
			// ponytail: toute valeur non vide vaut "chrome", seule empreinte embarquée.
			chrome := strArg(args, "impersonate") != ""
			raw, has := args["urls"]
			if has && raw != nil && raw != "" {
				list, ok := raw.([]any)
				if !ok {
					return "", Errorf("'urls' doit être une liste d'URLs")
				}
				var urls []string
				for _, u := range list {
					if s := strings.TrimSpace(fmt.Sprint(u)); s != "" && len(urls) < 12 {
						urls = append(urls, fmt.Sprint(u))
					}
				}
				if len(list) > 0 && len(urls) == 0 {
					return "", Errorf("'urls' est vide")
				}
				if len(urls) > 0 {
					return cfg.fetchMany(urls, chrome)
				}
			}
			u, _ := args["url"].(string)
			return cfg.fetchOne(u, args["params"], chrome)
		},
	}
}

func (c *WebConfig) fetchMany(urls []string, chrome bool) (string, error) {
	results := make([]string, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Go(func() {
			text, err := c.fetchOne(u, nil, chrome)
			if err != nil {
				text = "erreur: " + err.Error()
			}
			results[i] = text
		})
	}
	wg.Wait()
	blocks := make([]string, len(urls))
	allFailed := true
	for i, u := range urls {
		blocks[i] = "===== " + u + " =====\n" + results[i]
		allFailed = allFailed && strings.HasPrefix(results[i], "erreur:")
	}
	text := strings.Join(blocks, "\n\n")
	if allFailed {
		return "", Errorf("aucune des %d pages n'a pu être lue :\n%s", len(urls), text)
	}
	return text, nil
}
