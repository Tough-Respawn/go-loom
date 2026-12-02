package tools

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestBrowserTarget(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "secrets.txt"), "x")
	write(t, filepath.Join(root, "index.html"), "x")
	notWeb := "check_page ne rend que des pages web (.html/.htm/.xhtml/.svg). Pour lire un autre fichier, utilise read_file (texte, pdf/xlsx/docx inclus)."
	o := BrowserOptions{}
	cases := []struct{ target, want, err string }{
		{"secrets.txt", "", notWeb},
		{"file:///C:/x/notes.txt", "", notWeb},
		{"localhost:5173", "http://localhost:5173", ""},
		{"127.0.0.1:8765/app", "http://127.0.0.1:8765/app", ""},
		{"dir/nope.html", "", "fichier introuvable : dir/nope.html"},
		{"http://169.254.169.254/latest", "", "url refusee : hote interdit (adresse speciale : 169.254.169.254)"},
		{"http://192.168.1.10/", "http://192.168.1.10/", ""},
		{"file:///C:/x/page.HTM", "file:///C:/x/page.HTM", ""},
	}
	for _, c := range cases {
		got, err := browserURL(root, c.target, o)
		if c.err != "" {
			if err == nil || err.Error() != c.err {
				t.Errorf("%s : erreur %v, attendu %q", c.target, err, c.err)
			}
		} else if err != nil || got != c.want {
			t.Errorf("%s : %q %v", c.target, got, err)
		}
	}
	if got, err := browserURL(root, "index.html", o); err != nil || !strings.HasPrefix(got, "file:///") || !strings.HasSuffix(got, "/index.html") {
		t.Errorf("fichier local : %q %v", got, err)
	}
	private := "session privée : rien ne sort de la machine. Seuls un fichier local ou un serveur sur cette machine (localhost, 127.0.0.1) peuvent être ouverts."
	off := BrowserOptions{Offline: true}
	for _, u := range []string{"http://192.168.1.10/", "http://a@127.0.0.1/", "http://127.0.0.2/", "https://example.com/"} {
		if _, err := browserURL(root, u, off); err == nil || err.Error() != private {
			t.Errorf("privé %s : %v", u, err)
		}
	}
	// Antislash : Go refuse l'URL dès la garde (Python la jugeait locale, puis la session privée la refusait).
	if _, err := browserURL(root, `http://evil.com\@127.0.0.1/`, off); err == nil {
		t.Error("antislash accepté")
	}
	if _, err := browserURL(root, "http://localhost:8765/", off); err != nil {
		t.Errorf("privé localhost : %v", err)
	}
}

func needBrowser(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("navigateur : lent")
	}
	exe := DrivableBrowser()
	if exe == "" {
		t.Skip("aucun navigateur pilotable sur la machine (absent, ou bloqué par une stratégie d'entreprise)")
	}
	t.Logf("navigateur : %s", exe)
}

func servePage(t *testing.T, html string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, html)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCheckPageRendersLocalFileAndServer(t *testing.T) {
	needBrowser(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "index.html"), `<html><head><title>Grille</title></head><body>`+
		`<div class="cell">1</div><div class="cell">2</div><div class="cell">3</div><script>undefinedFn()</script></body></html>`)
	r := NewRegistry(CheckPage(root, BrowserOptions{}))
	got := r.Run("check_page", map[string]any{"url": "index.html", "count_selectors": ".cell"})
	fileURL, _ := browserURL(root, "index.html", BrowserOptions{})
	body, ok := strings.CutSuffix(got, Untrusted("", "page "+fileURL))
	if !ok {
		t.Fatalf("cadre : %q", got)
	}
	lines := strings.Split(body, "\n")
	if len(lines) != 5 || lines[0] != "page : 'Grille' ("+fileURL+")" || lines[1] != "console : 1 erreur(s), 0 warning(s)" ||
		!strings.HasPrefix(lines[2], "  [erreur] ") || !strings.Contains(lines[2], "undefinedFn") ||
		lines[3] != "éléments : .cell x3" || lines[4] != "texte visible : 1 2 3" {
		t.Fatalf("rapport :\n%s", body)
	}

	srv := servePage(t, `<html><head><title>OK</title></head><body><p id="x">salut   le
		monde</p><script>console.warn("attention")</script></body></html>`, nil)
	got = r.Run("check_page", map[string]any{"url": srv.URL})
	want := "page : 'OK' (" + srv.URL + ")\nconsole : 0 erreur(s), 1 warning(s)\ntexte visible : salut le monde\n" +
		"(aucune erreur console - la page s'est chargée et exécutée)"
	if !strings.HasPrefix(got, want+"\n\n[FRONTIÈRE DE CONFIANCE") {
		t.Fatalf("serveur :\n%s", got)
	}
	got = r.Run("check_page", map[string]any{"url": srv.URL, "wait_selector": "#nope", "count_selectors": "p, ##bad"})
	if !strings.Contains(got, "\néléments : p x1\n") || !strings.Contains(got, "\nDIAGNOSTIC : wait_selector « #nope » jamais apparu en 5s : "+
		"l'élément attendu n'existe pas (ou tarde/est mal orthographié). | sélecteur(s) invalide(s) ignoré(s) : ##bad\n") {
		t.Fatalf("diagnostics :\n%s", got)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + ln.Addr().String() + "/"
	ln.Close()
	got = r.Run("check_page", map[string]any{"url": dead})
	if !strings.HasPrefix(got, "page : ("+dead+")\nconsole : 0 erreur(s), 0 warning(s)\nDIAGNOSTIC : echec du chargement : ") {
		t.Fatalf("injoignable :\n%s", got)
	}
}

const stepsPage = `<html><body>
<button id="b" onclick="this.classList.toggle('on')">B</button>
<input id="i" oninput="document.getElementById('out').textContent=this.value.toUpperCase()">
<div id="out"></div>
<div id="menu" oncontextmenu="event.preventDefault();this.classList.add('r')">M</div>
<div id="h" onmouseover="this.classList.add('hov')">H</div>
<div id="d" ondblclick="this.classList.add('dbl')">D</div>
<span class="item">a</span><span class="item">b</span>
</body></html>`

func step(op, sel string, expect map[string]any) map[string]any {
	s := map[string]any{"op": op, "selector": sel}
	if expect != nil {
		s["expect"] = expect
	}
	return s
}

func TestCheckPageSteps(t *testing.T) {
	needBrowser(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "p.html"), stepsPage)
	r := NewRegistry(CheckPage(root, BrowserOptions{}))
	typing := step("type", "#i", map[string]any{"selector": "#out", "check": "text", "value": "abc"})
	typing["text"] = "abc"
	all := []any{
		step("click", "#b", map[string]any{"selector": "#b", "check": "class", "value": "on"}),
		typing,
		step("rightclick", "#menu", map[string]any{"selector": "#menu", "check": "class", "value": "r"}),
		step("hover", "#h", map[string]any{"selector": "#h", "check": "class", "value": "hov"}),
		step("dblclick", "#d", map[string]any{"selector": "#d", "check": "class", "value": "dbl"}),
		step("none", "", map[string]any{"selector": ".item", "check": "count", "value": "2", "cmp": "eq"}),
		step("none", "", map[string]any{"selector": "#ghost", "check": "absent"}),
	}
	got := r.Run("check_page", map[string]any{"url": "p.html", "steps": all})
	fileURL, _ := browserURL(root, "p.html", BrowserOptions{})
	want := "page : " + fileURL + "\nconsole : 0 erreur(s)\n" +
		"  etape 1 [ok] click #b -> #b classes=['on']\n" +
		"  etape 2 [ok] type #i -> #out texte~'ABC'\n" +
		"  etape 3 [ok] rightclick #menu -> #menu classes=['r']\n" +
		"  etape 4 [ok] hover #h -> #h classes=['hov']\n" +
		"  etape 5 [ok] dblclick #d -> #d classes=['dbl']\n" +
		"  etape 6 [ok] none  -> .item x2 (attendu eq 2)\n" +
		"  etape 7 [ok] none  -> #ghost absent\n" +
		"VERDICT : toutes les actions passent, 0 erreur"
	if got != Untrusted(want, "page "+fileURL) {
		t.Fatalf("got\n%s", got)
	}

	got = r.Run("check_page", map[string]any{"url": "p.html", "steps": []any{step("click", "#b", nil)}})
	if !strings.Contains(got, "  etape 1 [ok] click #b -> (aucune post-condition)\nNOTE : preuve vide : aucune etape n'a de post-condition reelle (expect)\n"+
		"VERDICT : preuve INSUFFISANTE - ajoute un `expect` testable (selector + check) sur au moins une etape pour prouver le comportement") {
		t.Fatalf("sans post-condition :\n%s", got)
	}
	got = r.Run("check_page", map[string]any{"url": "p.html", "steps": []any{
		step("click", "#absent", nil),
		step("none", "", map[string]any{"selector": ".item", "check": "count", "value": "x"}),
		step("none", "", map[string]any{"selector": "#b", "check": "class", "value": "on"}),
	}})
	if !strings.Contains(got, "  etape 1 [ECHEC] click #absent -> action 'click' echouee : ") ||
		!strings.Contains(got, "  etape 2 [ECHEC] none  -> .item count : 'value' doit etre un entier (recu 'x')\n") ||
		!strings.Contains(got, "  etape 3 [ECHEC] none  -> #b classes=[]\n") ||
		!strings.Contains(got, "VERDICT : au moins une action/post-condition echoue") {
		t.Fatalf("échecs :\n%s", got)
	}
	if got := r.Run("check_page", map[string]any{"url": "nope/x.html", "steps": []any{step("none", "", nil)}}); !strings.HasPrefix(got, "page : nope/x.html\nerreur: fichier introuvable : nope/x.html\nconsole : 0 erreur(s)\n") {
		t.Fatalf("cible invalide :\n%s", got)
	}
}

func TestCheckPageMissingBrowserAndPrivateSession(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a.html"), "<p>a</p>")
	r := NewRegistry(CheckPage(root, BrowserOptions{ExecPath: filepath.Join(root, "absent", "chrome.exe")}))
	got := r.Run("check_page", map[string]any{"url": "a.html"})
	if !strings.HasPrefix(got, "erreur: navigateur introuvable : ") || strings.Contains(got, "goroutine") {
		t.Fatalf("navigateur absent : %q", got)
	}

	needBrowser(t)
	var outside atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Skip("127.0.0.2 indisponible")
	}
	ext := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { outside.Add(1) })}}
	ext.Start()
	defer ext.Close()
	u, _ := url.Parse(ext.URL)
	local := servePage(t, `<html><head><title>Privé</title></head><body>ok<img src="http://`+u.Host+`/x.png"><script src="http://`+u.Host+`/a.js"></script></body></html>`, nil)
	priv := NewRegistry(CheckPage(root, BrowserOptions{Offline: true}))
	got = priv.Run("check_page", map[string]any{"url": strings.Replace(local.URL, "127.0.0.1", "localhost", 1)})
	if !strings.HasPrefix(got, "page : 'Privé' (") || outside.Load() != 0 {
		t.Fatalf("session privée : %d requête(s) sorties\n%s", outside.Load(), got)
	}
}
