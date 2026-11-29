package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

type hit struct{ title, url, snippet string }

// searchUnavailable : la recherche n'a pas eu lieu (réseau, moteurs bloqués), ce n'est
// pas « aucun résultat » (`loom/tools/web.py:308-310`).
type searchUnavailable struct{ msg string }

func (e *searchUnavailable) Error() string { return e.msg }

type enginesFailed struct{ msg string }

func (e *enginesFailed) Error() string { return e.msg }

type httpStatusError struct{ code int }

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.code) }

// errName nomme une erreur comme le nom de classe httpx que Loom affiche.
func errName(err error) string {
	var hs *httpStatusError
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	var ne net.Error
	var op *net.OpError
	switch {
	case errors.As(err, &hs):
		return "HTTPStatusError"
	case errors.As(err, &se), errors.As(err, &te):
		return "JSONDecodeError"
	case errors.As(err, &ne) && ne.Timeout():
		if errors.As(err, &op) && op.Op == "dial" {
			return "ConnectTimeout"
		}
		return "ReadTimeout"
	}
	return "ConnectError"
}

// isNetErr : connexion ou délai (ConnectError, TimeoutException de Loom).
func isNetErr(err error) bool {
	var op *net.OpError
	var ne net.Error
	return errors.As(err, &op) || (errors.As(err, &ne) && ne.Timeout())
}

// netUnavailable : un backend injoignable rend une recherche impossible ; toute autre
// erreur remonte telle quelle (erreur inattendue).
func netUnavailable(err error) error {
	if isNetErr(err) {
		return &searchUnavailable{fmt.Sprintf("réseau injoignable (%s)", errName(err))}
	}
	return err
}

func (c *WebConfig) getJSON(req *http.Request, out any) error {
	p, err := c.do(req, netip.Addr{}, false)
	if err != nil {
		return err
	}
	if p.status < 200 || p.status >= 300 {
		return &httpStatusError{p.status}
	}
	return json.Unmarshal(p.body, out)
}

type apiResults struct {
	Results []struct {
		Title   string `json:"title"`
		URL     string `json:"url"`
		Content string `json:"content"`
	} `json:"results"`
	Unresponsive [][]any `json:"unresponsive_engines"`
}

func (a *apiResults) hits(max int) []hit {
	var out []hit
	for _, r := range a.Results[:min(len(a.Results), max)] {
		out = append(out, hit{r.Title, r.URL, r.Content})
	}
	return out
}

func (c *WebConfig) searxng(query string) ([]hit, error) {
	u := strings.TrimRight(c.SearxngURL, "/") + "/search?" + url.Values{"q": {query}, "format": {"json"}}.Encode()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	var data apiResults
	if err := c.getJSON(req, &data); err != nil {
		return nil, err
	}
	out := data.hits(c.MaxResults)
	if len(out) == 0 && len(data.Unresponsive) > 0 {
		// Vécu 2026-10-17 : HTTP 200, zéro résultat, tous les moteurs en CAPTCHA ou 429.
		parts := make([]string, len(data.Unresponsive))
		for i, e := range data.Unresponsive {
			if len(e) >= 2 {
				parts[i] = fmt.Sprintf("%v : %v", e[0], e[1])
			}
		}
		return nil, &enginesFailed{strings.Join(parts, ", ")}
	}
	return out, nil
}

func (c *WebConfig) searxngOrRestart(query string) ([]hit, error) {
	out, err := c.searxng(query)
	if isNetErr(err) && c.EnsureSearxng != nil && c.EnsureSearxng(c.SearxngURL) {
		return c.searxng(query)
	}
	return out, err
}

func (c *WebConfig) tavily(query string) ([]hit, error) {
	body, _ := json.Marshal(map[string]any{"api_key": c.TavilyKey, "query": query, "max_results": c.MaxResults})
	req, err := http.NewRequest(http.MethodPost, c.TavilyURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var data apiResults
	if err := c.getJSON(req, &data); err != nil {
		return nil, err
	}
	return data.hits(c.MaxResults), nil
}

// ddgs interroge la page HTML de DuckDuckGo, avec l'empreinte d'un navigateur.
// ponytail: un seul moteur (DuckDuckGo HTML) là où la lib `ddgs` de Loom en agrège
// plusieurs ; en ajouter un si DuckDuckGo bloque en usage réel.
func (c *WebConfig) ddgs(query string) ([]hit, error) {
	req, err := http.NewRequest(http.MethodPost, c.DDGURL, strings.NewReader(url.Values{"q": {query}}.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	p, err := c.do(req, netip.Addr{}, true)
	if err != nil {
		return nil, err
	}
	if p.status != http.StatusOK {
		return nil, fmt.Errorf("DuckDuckGo HTTP %d", p.status)
	}
	doc, err := html.Parse(bytes.NewReader(p.body))
	if err != nil {
		return nil, err
	}
	var out []hit
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if len(out) > c.MaxResults || n.Type == html.ElementNode && classHas(n, "result--ad") {
			return
		}
		if n.Type == html.ElementNode && classHas(n, "result__a") {
			if href := ddgTarget(attr(n, "href")); href != "" && !strings.Contains(href, "duckduckgo.com/y.js") {
				out = append(out, hit{title: nodeText(n), url: href})
			}
			return
		}
		if n.Type == html.ElementNode && classHas(n, "result__snippet") && len(out) > 0 {
			out[len(out)-1].snippet = nodeText(n)
			return
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(doc)
	return out[:min(len(out), c.MaxResults)], nil
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func classHas(n *html.Node, class string) bool {
	for _, c := range strings.Fields(attr(n, "class")) {
		if c == class {
			return true
		}
	}
	return false
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var rec func(*html.Node)
	rec = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			rec(ch)
		}
	}
	rec(n)
	return strings.Join(strings.Fields(b.String()), " ")
}

// ddgTarget rend l'URL réelle d'un lien de résultat (redirection `/l/?uddg=`).
func ddgTarget(href string) string {
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if t := u.Query().Get("uddg"); t != "" && strings.HasSuffix(u.Host, "duckduckgo.com") {
		return t
	}
	return href
}

func (c *WebConfig) backend() string {
	switch {
	case c.Backend != "auto":
		return c.Backend
	case c.SearxngURL != "":
		return "searxng"
	case c.TavilyKey != "":
		return "tavily"
	}
	return "ddgs"
}

// search applique OUT-36 : en mode auto, un SearXNG en échec passe la main à DDGS et
// notes reçoit la cause ; une recherche qui n'a pas pu avoir lieu rend searchUnavailable.
func (c *WebConfig) search(query string, notes *[]string) ([]hit, error) {
	switch c.backend() {
	case "searxng":
		out, err := c.searxngOrRestart(query)
		if err == nil {
			return out, nil
		}
		var ef *enginesFailed
		isEF := errors.As(err, &ef)
		if c.Backend != "auto" {
			if isEF {
				return nil, &searchUnavailable{fmt.Sprintf("aucun moteur de SearXNG n'a pu chercher (%s)", ef.msg)}
			}
			return nil, netUnavailable(err)
		}
		failure := fmt.Sprintf("SearXNG en échec (%s)", errName(err))
		if isEF {
			failure = fmt.Sprintf("moteurs de SearXNG en échec (%s)", ef.msg)
		}
		res, derr := c.ddgs(query)
		if derr != nil {
			return nil, &searchUnavailable{fmt.Sprintf("%s ; repli DDGS en échec (%s)", failure, derr)}
		}
		if len(res) == 0 {
			return nil, &searchUnavailable{failure + " ; repli DDGS sans résultat"}
		}
		*notes = append(*notes, fmt.Sprintf("(résultats du repli DDGS : %s)", failure))
		return res, nil
	case "tavily":
		out, err := c.tavily(query)
		return out, netUnavailable(err)
	}
	out, err := c.ddgs(query)
	if err != nil && !isNetErr(err) {
		// Écart assumé : Loom rend ici « erreur inattendue » ; un refus de DuckDuckGo
		// (202 anti-robot) est une recherche qui n'a pas eu lieu.
		return nil, &searchUnavailable{fmt.Sprintf("DDGS en échec (%s)", err)}
	}
	return out, netUnavailable(err)
}

func (c *WebConfig) formatResults(query string, results []hit) string {
	lines := []string{"Résultats pour : " + query, ""}
	for i, r := range results {
		lines = append(lines, fmt.Sprintf("[%d] %s", i+1, r.title), r.url)
		body := r.snippet
		if c.FetchPages && r.url != "" {
			body, _ = c.fetchPage(r.url, r.snippet, false, false)
		}
		if body != "" {
			lines = append(lines, body)
		}
		lines = append(lines, "")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), " \t\n\r")
}

// WebSearch rend l'outil web_search (OUT-36).
func WebSearch(cfg WebConfig) Spec {
	return Spec{
		Name: "web_search",
		Description: "Searches the web for up-to-date information and returns the top " +
			"results (title, URL, snippet). An error means the search itself " +
			"failed (network, every engine blocked): that is NOT an absence of " +
			"results, so do not conclude the information does not exist.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Natural-language search query."},
			},
			"required": []any{"query"},
		},
		Run: func(args map[string]any) (string, error) {
			query := strArg(args, "query")
			if query == "" {
				return "", Errorf("argument 'query' manquant")
			}
			var notes []string
			results, err := cfg.search(query, &notes)
			var su *searchUnavailable
			if errors.As(err, &su) {
				return "", Errorf("recherche impossible : %s. Ce n'est pas « aucun résultat » : "+
					"réessaie plus tard, ou lis directement une source connue avec fetch_url", su.msg)
			}
			if err != nil {
				return "", err
			}
			if len(results) == 0 {
				return "aucun résultat pour : " + query, nil
			}
			text := cfg.formatResults(query, results)
			return Untrusted(strings.Join(append(notes, text), "\n"), "recherche web : "+query), nil
		},
	}
}
