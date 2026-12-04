package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"

	"github.com/Tough-Respawn/go-loom/internal/netguard"
)

// BrowserOptions règle les outils navigateur (OUT-32 à OUT-35).
type BrowserOptions struct {
	Guard    *netguard.Guard // garde anti-SSRF navigateur (SEC-13) ; nil = DNS du système
	Offline  bool            // session privée : la machine seulement (SEC-24)
	ExecPath string          // navigateur imposé ; vide = premier pilotable détecté (DrivableBrowser)
}

const (
	notWebMsg = "check_page ne rend que des pages web (.html/.htm/.xhtml/.svg). Pour lire un autre " +
		"fichier, utilise read_file (texte, pdf/xlsx/docx inclus)."
	privateURLMsg = "session privée : rien ne sort de la machine. Seuls un fichier local ou un serveur " +
		"sur cette machine (localhost, 127.0.0.1) peuvent être ouverts."
	// Loom disait comment installer Playwright ; go-loom pilote le Chrome ou l'Edge installé.
	browserHint = "navigateur introuvable : check_page et serve_and_check pilotent Google Chrome, Chromium, " +
		"Microsoft Edge ou Brave sans fenêtre. Installe-en un (Windows : `winget install Google.Chrome` ; Linux : paquet " +
		"chromium ; macOS : `brew install --cask google-chrome`), puis relance."
	blockedHint = "navigateur non pilotable : une stratégie d'entreprise (RemoteDebuggingAllowed = 0) interdit de " +
		"piloter les navigateurs installés. check_page et serve_and_check ont besoin d'un Chromium sans cette " +
		"stratégie, par exemple Brave (`winget install Brave.Brave`)."
)

var (
	webExt   = set(".html", ".htm", ".xhtml", ".svg")
	ipv4Host = regexp.MustCompile(`^\d{1,3}(\.\d{1,3}){3}(:\d+)?$`)
	dnsHost  = regexp.MustCompile(`(?i)^[a-z0-9-]+(\.[a-z0-9-]+)+(:\d+)?$`)
)

// looksLikeHost : localhost, IPv4 ou domaine à points, port optionnel (OUT-32).
func looksLikeHost(target string) bool {
	first, _, _ := strings.Cut(target, "/")
	low := strings.ToLower(first)
	return low == "localhost" || strings.HasPrefix(low, "localhost:") || ipv4Host.MatchString(first) || dnsHost.MatchString(first)
}

// isLocalURL : l'URL vise la machine, sans ambiguïté d'analyse (antislash,
// identifiants, hôte encodé refusés).
func isLocalURL(raw string) bool {
	if strings.Contains(raw, `\`) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || strings.ContainsAny(u.Host, "@%") || u.User != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// browserURL résout et valide la cible d'un outil navigateur (OUT-32, SEC-13, SEC-24).
func browserURL(root, target string, o BrowserOptions) (string, error) {
	target = strings.TrimSpace(target)
	low := strings.ToLower(target)
	var out string
	switch {
	case strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://"):
		if msg := o.Guard.Browser(context.Background(), target); msg != "" {
			return "", Errorf("%s", msg)
		}
		out = target
	case strings.HasPrefix(low, "file://"):
		u, err := url.Parse(target)
		if err != nil || !webExt[strings.ToLower(path.Ext(u.Path))] {
			return "", Errorf("%s", notWebMsg)
		}
		out = target
	default:
		p, err := resolvePath(root, target)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(p); err == nil {
			if !webExt[strings.ToLower(filepath.Ext(p))] {
				return "", Errorf("%s", notWebMsg)
			}
			slash := filepath.ToSlash(p)
			if !strings.HasPrefix(slash, "/") {
				slash = "/" + slash
			}
			return (&url.URL{Scheme: "file", Path: slash}).String(), nil
		}
		if looksLikeHost(target) {
			return browserURL(root, "http://"+target, o)
		}
		return "", Errorf("fichier introuvable : %s", target)
	}
	if o.Offline && strings.HasPrefix(strings.ToLower(out), "http") && !isLocalURL(out) {
		return "", Errorf("%s", privateURLMsg)
	}
	return out, nil
}

// FindBrowser cherche Chrome, Chromium ou Edge, sinon Brave (PATH puis emplacements
// standard) ; partagé avec la fenêtre d'application liée (WEB-02).
func FindBrowser() string {
	if c := browserCandidates(); len(c) > 0 {
		return c[0]
	}
	return ""
}

// browserFamilies : ordre de détection ; Brave vient après Chrome, Chromium et Edge.
var browserFamilies = []struct {
	names   []string // sur le PATH
	windows []string // sous ProgramFiles, ProgramFiles(x86) et LOCALAPPDATA
	darwin  []string
}{
	{[]string{"chrome", "google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "msedge", "microsoft-edge"},
		[]string{`Google\Chrome\Application\chrome.exe`, `Microsoft\Edge\Application\msedge.exe`},
		[]string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge", "/Applications/Chromium.app/Contents/MacOS/Chromium"}},
	{[]string{"brave", "brave-browser"},
		[]string{`BraveSoftware\Brave-Browser\Application\brave.exe`},
		[]string{"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser"}},
}

// browserCandidates : navigateurs présents sur la machine, dans l'ordre de détection.
func browserCandidates() []string {
	var out []string
	for _, f := range browserFamilies {
		for _, name := range f.names {
			if p, err := exec.LookPath(name); err == nil {
				out = append(out, p)
			}
		}
		var places []string
		switch runtime.GOOS {
		case "windows":
			for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
				if v := os.Getenv(env); v != "" {
					for _, rel := range f.windows {
						places = append(places, filepath.Join(v, rel))
					}
				}
			}
		case "darwin":
			places = f.darwin
		}
		for _, c := range places {
			if info, err := os.Stat(c); err == nil && !info.IsDir() {
				out = append(out, c)
			}
		}
	}
	return out
}

// DrivableBrowser : premier navigateur détecté que check_page peut piloter ; ceux dont une
// stratégie d'entreprise interdit le débogage à distance sont écartés (chromedp les
// attendrait sans fin).
func DrivableBrowser() string {
	for _, c := range browserCandidates() {
		if !debuggingBlocked(c) {
			return c
		}
	}
	return ""
}

// launchTimeout : délai de la première réponse du navigateur ; au-delà il est arrêté.
var launchTimeout = 30 * time.Second

// browser est un Chrome sans fenêtre, un par appel, avec sa console relevée.
type browser struct {
	ctx    context.Context
	cancel func()
	mu     sync.Mutex
	errs   []string
	warns  []string
}

// errLaunch : le navigateur existe mais n'a pas démarré.
var errLaunch = errors.New("lancement du navigateur")

func openBrowser(o BrowserOptions) (*browser, error) {
	exe := o.ExecPath
	if exe == "" {
		if exe = DrivableBrowser(); exe == "" && FindBrowser() != "" {
			return nil, Errorf("%s", blockedHint)
		}
	}
	if info, err := os.Stat(exe); exe == "" || err != nil || info.IsDir() {
		return nil, Errorf("%s", browserHint)
	}
	// Profil temporaire supprimé en fond : sous Windows, les processus enfants de Chrome
	// le verrouillent encore un moment après l'arrêt (5 s d'attente sinon). Les profils
	// de plus d'une heure (go-loom arrêté avant la suppression) sont balayés ici.
	stale, _ := filepath.Glob(filepath.Join(os.TempDir(), "go-loom-chrome-*"))
	for _, d := range stale {
		if info, err := os.Stat(d); err == nil && time.Since(info.ModTime()) > time.Hour {
			os.RemoveAll(d)
		}
	}
	profile, err := os.MkdirTemp("", "go-loom-chrome-")
	if err != nil {
		return nil, fmt.Errorf("%w : %v", errLaunch, err)
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(exe), chromedp.DisableGPU, chromedp.UserDataDir(profile))
	if o.Offline { // proxy mort, WebRTC forcé dans le proxy, pas de prélecture DNS (SEC-24)
		opts = append(opts, chromedp.ProxyServer(deadProxy), chromedp.Flag("proxy-bypass-list", "localhost,127.0.0.1,[::1]"),
			chromedp.Flag("force-webrtc-ip-handling-policy", "disable_non_proxied_udp"), chromedp.Flag("dns-prefetch-disable", true))
	}
	actx, acancel := chromedp.NewExecAllocator(context.Background(), opts...)
	bctx, bcancel := chromedp.NewContext(actx)
	b := &browser{ctx: bctx, cancel: func() {
		bcancel()
		acancel()
		go func() {
			for range 60 {
				if os.RemoveAll(profile) == nil {
					return
				}
				time.Sleep(500 * time.Millisecond)
			}
		}()
	}}
	// Premier échange borné : un navigateur qui ne répond pas (stratégie d'entreprise)
	// bloquerait l'outil, et le tour, sans fin. Pas de délai sur le contexte lui-même :
	// il porte le navigateur, qui serait arrêté avec lui.
	started := make(chan error, 1)
	go func() { started <- chromedp.Do(bctx) }()
	select {
	case err := <-started:
		if err != nil {
			b.cancel()
			return nil, fmt.Errorf("%w : %v", errLaunch, err)
		}
	case <-time.After(launchTimeout):
		b.cancel()
		return nil, fmt.Errorf("%w : %s n'a pas répondu en %s ; une stratégie d'entreprise (RemoteDebuggingAllowed) interdit peut-être de le piloter",
			errLaunch, filepath.Base(exe), launchTimeout)
	}
	msgs := chromedp.Console(bctx)
	go func() {
		for m, err := range msgs {
			if err != nil {
				return
			}
			if m.Source == "network" && strings.HasSuffix(strings.SplitN(m.URL, "?", 2)[0], "/favicon.ico") {
				continue // Chrome demande l'icône de lui-même ; Playwright ne le faisait pas
			}
			b.mu.Lock()
			switch m.Type {
			case chromedp.ConsoleError:
				b.errs = append(b.errs, m.Text)
			case chromedp.ConsoleException:
				b.errs = append(b.errs, m.Text) // ponytail: après les erreurs console qui suivent, pas en fin comme Loom
			case chromedp.ConsoleWarning:
				b.warns = append(b.warns, m.Text)
			}
			b.mu.Unlock()
		}
	}()
	if o.Offline { // chaque requête de la page, sur l'URL normalisée par Chromium
		paused := chromedp.Events(bctx, fetch.RequestPaused)
		if _, err := chromedp.Call(bctx, fetch.Enable, fetch.EnableParams{}); err != nil {
			b.cancel()
			return nil, fmt.Errorf("%w : %v", errLaunch, err)
		}
		go func() {
			for ev, err := range paused {
				if err != nil {
					return
				}
				go func(ev fetch.EventRequestPaused) {
					u := ev.Request.URL
					if strings.HasPrefix(u, "file:") || strings.HasPrefix(u, "data:") || strings.HasPrefix(u, "blob:") ||
						strings.HasPrefix(u, "about:") || isLocalURL(u) {
						chromedp.Call(bctx, fetch.ContinueRequest, fetch.ContinueRequestParams{RequestID: ev.RequestID})
					} else {
						chromedp.Call(bctx, fetch.FailRequest, fetch.FailRequestParams{RequestID: ev.RequestID, ErrorReason: network.ErrorReasonBlockedByClient})
					}
				}(ev)
			}
		}()
	}
	return b, nil
}

func (b *browser) do(d time.Duration, actions ...chromedp.Action[chromedp.Void]) error {
	ctx, cancel := context.WithTimeout(b.ctx, d)
	defer cancel()
	return chromedp.Do(ctx, actions...)
}

func run[T any](b *browser, d time.Duration, a chromedp.Action[T]) (T, error) {
	ctx, cancel := context.WithTimeout(b.ctx, d)
	defer cancel()
	return chromedp.Run(ctx, a)
}

func (b *browser) console() (errs, warns []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.errs...), append([]string(nil), b.warns...)
}

func jsString(s string) string {
	q, _ := json.Marshal(s)
	return string(q)
}

// pyRepr rend repr() d'une chaîne Python.
func pyRepr(s string) string {
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	var b strings.Builder
	b.WriteString(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case string(r) == q:
			b.WriteString(`\` + q)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String() + q
}

func splitSelectors(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// renderPage charge la page, exécute son JS et rend le rapport texte (OUT-33) ; seule
// l'absence de navigateur est une erreur, le reste est un diagnostic.
func renderPage(target, waitSel string, counts []string, o BrowserOptions) (string, error) {
	var title, text, note string
	var counted []string
	var errs, warns []string
	b, err := openBrowser(o)
	var te *Error
	switch {
	case errors.As(err, &te):
		return "", err
	case err != nil:
		note = "echec du chargement : " + trunc(err.Error(), 200)
	default:
		defer b.cancel()
		if err := b.do(15*time.Second, chromedp.Navigate(target)); errors.Is(err, context.DeadlineExceeded) {
			note = "chargement non termine en 15s -> script bloquant probable " +
				"(ex. boucle infinie a l'init). Desactive les scripts un par un pour " +
				"bisecter ; les erreurs console ci-dessus pointent souvent la cause."
		} else if err != nil {
			note = "echec du chargement : " + trunc(err.Error(), 200)
		} else {
			if waitSel != "" && b.do(5*time.Second, chromedp.WaitVisible(chromedp.CSS(waitSel))) != nil {
				note = fmt.Sprintf("wait_selector « %s » jamais apparu en 5s : "+
					"l'élément attendu n'existe pas (ou tarde/est mal orthographié).", waitSel)
			}
			time.Sleep(1200 * time.Millisecond) // JS d'init
			title, err = run(b, 5*time.Second, chromedp.Title())
			if err == nil {
				text, err = run(b, 5*time.Second, chromedp.Evaluate[string](`document.body ? document.body.innerText : ""`))
			}
			if err != nil {
				note = "lecture de la page interrompue : " + trunc(err.Error(), 120)
			}
			text = trunc(text, 2000)
			var bad []string
			for _, sel := range counts {
				n, err := run(b, 5*time.Second, chromedp.Evaluate[int](`document.querySelectorAll(`+jsString(sel)+`).length`))
				if err != nil {
					bad = append(bad, sel)
					continue
				}
				counted = append(counted, fmt.Sprintf("%s x%d", sel, n))
			}
			if len(bad) > 0 {
				if note != "" {
					note += " | "
				}
				note += "sélecteur(s) invalide(s) ignoré(s) : " + strings.Join(bad, ", ")
			}
		}
		errs, warns = b.console()
	}
	lines := []string{"page : (" + target + ")"}
	if title != "" {
		lines[0] = "page : " + pyRepr(title) + " (" + target + ")"
	}
	lines = append(lines, fmt.Sprintf("console : %d erreur(s), %d warning(s)", len(errs), len(warns)))
	for i, e := range errs {
		if i == 8 {
			break
		}
		lines = append(lines, "  [erreur] "+trunc(e, 200))
	}
	if len(counted) > 0 {
		lines = append(lines, "éléments : "+strings.Join(counted, " - "))
	}
	if visible := strings.Join(strings.Fields(text), " "); visible != "" {
		lines = append(lines, "texte visible : "+trunc(visible, 400))
	}
	if note != "" {
		lines = append(lines, "DIAGNOSTIC : "+note)
	} else if len(errs) == 0 {
		lines = append(lines, "(aucune erreur console - la page s'est chargée et exécutée)")
	}
	return strings.Join(lines, "\n"), nil
}

type stepResult struct {
	op, selector, observed string
	ok, asserted           bool
}

func str(v any) string {
	if v == nil {
		return "None"
	}
	if s, ok := v.(string); ok {
		return s
	}
	if s, ok := scalarString(v); ok {
		return s
	}
	return fmt.Sprint(v)
}

// expectInt reproduit int(value) de Python ; ok=false s'il échoue.
func expectInt(v any) (int, bool) {
	if s, ok := v.(string); ok {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		return n, err == nil
	}
	if b, ok := v.(bool); ok {
		if b {
			return 1, true
		}
		return 0, true
	}
	if f, _, ok := number(v); ok {
		return int(f), true
	}
	return 0, false
}

func reprValue(v any) string {
	if s, ok := v.(string); ok {
		return pyRepr(s)
	}
	return str(v)
}

// evalExpect évalue une post-condition DOM (`loom/tools/browser.py:766-799`).
func evalExpect(b *browser, expect map[string]any) (bool, string) {
	sel, check := strArg(expect, "selector"), strings.ToLower(strArg(expect, "check"))
	val := expect["value"]
	if sel == "" || check == "" {
		return true, "(aucune post-condition)"
	}
	if check == "count" {
		target, ok := expectInt(val)
		if !ok {
			return false, fmt.Sprintf("%s count : 'value' doit etre un entier (recu %s)", sel, reprValue(val))
		}
		n, err := run(b, 5*time.Second, chromedp.Evaluate[int](`document.querySelectorAll(`+jsString(sel)+`).length`))
		if err != nil {
			return false, "evaluation echouee : " + trunc(err.Error(), 120)
		}
		cmp := strings.ToLower(strArg(expect, "cmp"))
		if cmp == "" {
			cmp = "min"
		}
		ok = n >= target
		if cmp != "min" {
			ok = n == target
		}
		return ok, fmt.Sprintf("%s x%d (attendu %s %d)", sel, n, cmp, target)
	}
	raw, err := run(b, 5*time.Second, chromedp.Evaluate[string](`JSON.stringify((() => { const el = document.querySelector(`+jsString(sel)+
		`); return el === null ? null : {c: el.getAttribute("class") || "", t: el.innerText}; })())`))
	if err != nil {
		return false, "evaluation echouee : " + trunc(err.Error(), 120)
	}
	var el *struct{ C, T string }
	json.Unmarshal([]byte(raw), &el)
	switch {
	case check == "absent":
		if el == nil {
			return true, sel + " absent"
		}
		return false, sel + " present"
	case el == nil:
		return false, sel + " introuvable"
	case check == "class":
		classes := strings.Fields(el.C)
		reprs := make([]string, len(classes))
		found := false
		for i, c := range classes {
			reprs[i] = pyRepr(c)
			found = found || c == str(val)
		}
		return found, fmt.Sprintf("%s classes=[%s]", sel, strings.Join(reprs, ", "))
	case check == "text":
		return strings.Contains(strings.ToLower(el.T), strings.ToLower(str(val))), fmt.Sprintf("%s texte~%s", sel, pyRepr(trunc(el.T, 60)))
	}
	return false, fmt.Sprintf("check inconnu '%s'", check)
}

// centerOf rend le centre d'un élément dans la fenêtre, après défilement.
func centerOf(b *browser, sel string) (float64, float64, error) {
	if err := b.do(4*time.Second, chromedp.ScrollIntoView(chromedp.CSS(sel))); err != nil {
		return 0, 0, err
	}
	raw, err := run(b, 4*time.Second, chromedp.Evaluate[string](`JSON.stringify((() => { const r = document.querySelector(`+jsString(sel)+
		`).getBoundingClientRect(); return [r.left + r.width / 2, r.top + r.height / 2]; })())`))
	var xy [2]float64
	if err == nil {
		err = json.Unmarshal([]byte(raw), &xy)
	}
	return xy[0], xy[1], err
}

// runStep joue une action puis sa post-condition ; ne lève jamais.
func runStep(b *browser, step map[string]any) stepResult {
	op := strings.ToLower(strArg(step, "op"))
	if op == "" {
		op = "none"
	}
	sel := strArg(step, "selector")
	expect, _ := step["expect"].(map[string]any)
	res := stepResult{op: op, selector: sel, asserted: strArg(expect, "selector") != "" && strArg(expect, "check") != ""}
	css := chromedp.CSS(sel)
	var err error
	switch op {
	case "click":
		err = b.do(4*time.Second, chromedp.Click(css))
	case "rightclick":
		_, err = run(b, 4*time.Second, chromedp.QueryAfter(css, func(ctx context.Context, t *chromedp.Target, nodes []*chromedp.Node) (chromedp.Void, error) {
			return chromedp.MouseClickNode(nodes[0], chromedp.ButtonRight)(ctx, t)
		}, chromedp.NodeVisible))
	case "dblclick":
		err = b.do(4*time.Second, chromedp.DoubleClick(css))
	case "hover":
		var x, y float64
		if err = b.do(4*time.Second, chromedp.WaitVisible(css)); err == nil {
			if x, y, err = centerOf(b, sel); err == nil {
				err = b.do(4*time.Second, chromedp.MouseEvent(input.DispatchMouseEventTypeMouseMoved, x, y))
			}
		}
	case "type":
		text, _ := step["text"].(string)
		err = b.do(4*time.Second, chromedp.Clear(css), chromedp.SendKeys(css, text))
	case "none", "load":
	default:
		res.observed = fmt.Sprintf("op inconnu '%s'", op)
		return res
	}
	if err != nil {
		res.observed = fmt.Sprintf("action '%s' echouee : %s", op, trunc(err.Error(), 120))
		return res
	}
	time.Sleep(300 * time.Millisecond) // le JS réagit à l'action
	res.ok, res.observed = evalExpect(b, expect)
	return res
}

// interactiveReport joue `steps` et formate le rapport (OUT-34, `loom/tools/browser.py:308-338`).
func interactiveReport(root, target string, steps []any, o BrowserOptions) (string, error) {
	shown, errMsg, note := target, "", ""
	var errs []string
	var results []stepResult
	ok := false
	u, err := browserURL(root, target, o)
	if err != nil {
		errMsg = err.Error()
	} else {
		shown = u
		b, err := openBrowser(o)
		var te *Error
		switch {
		case errors.As(err, &te):
			errMsg = te.Msg
		case err != nil:
			errMsg = "echec du chargement : " + trunc(err.Error(), 200)
		default:
			defer b.cancel()
			if err := b.do(15*time.Second, chromedp.Navigate(u)); err != nil {
				errMsg = "echec du chargement : " + trunc(err.Error(), 200)
				break
			}
			time.Sleep(800 * time.Millisecond)
			asserted := 0
			for _, s := range steps {
				m, _ := s.(map[string]any)
				r := runStep(b, m)
				results = append(results, r)
				if r.asserted {
					asserted++
				}
			}
			errs, _ = b.console()
			allOK := len(results) > 0
			for _, r := range results {
				allOK = allOK && r.ok
			}
			ok = len(errs) == 0 && allOK && asserted > 0
			if asserted == 0 {
				note = "preuve vide : aucune etape n'a de post-condition reelle (expect)"
			}
		}
	}
	lines := []string{"page : " + shown}
	if errMsg != "" {
		lines = append(lines, "erreur: "+errMsg)
	}
	lines = append(lines, fmt.Sprintf("console : %d erreur(s)", min(len(errs), 8)))
	for i, e := range errs {
		if i == 5 {
			break
		}
		lines = append(lines, "  [erreur] "+trunc(e, 160))
	}
	for i, r := range results {
		mark := "ECHEC"
		if r.ok {
			mark = "ok"
		}
		lines = append(lines, fmt.Sprintf("  etape %d [%s] %s %s -> %s", i+1, mark, r.op, r.selector, r.observed))
	}
	if note != "" {
		lines = append(lines, "NOTE : "+note)
	}
	verdict := "au moins une action/post-condition echoue"
	if ok {
		verdict = "toutes les actions passent, 0 erreur"
	} else if note != "" {
		verdict = "preuve INSUFFISANTE - ajoute un `expect` testable (selector + check) sur " +
			"au moins une etape pour prouver le comportement"
	}
	lines = append(lines, "VERDICT : "+verdict)
	return Untrusted(strings.Join(lines, "\n"), "page "+shown), nil
}

// CheckPage rend check_page (OUT-32 à OUT-34).
func CheckPage(workspace string, o BrowserOptions) Spec {
	return Spec{
		Name: "check_page",
		Description: "Verifies a web page (http(s):// URL or local .html path) in a headless " +
			"browser: executes its JavaScript and returns console ERRORS, element " +
			"counts (count_selectors) and visible text. USE IT instead of assuming a " +
			"page works; rerun after fixes until 0 errors. Pass `steps` to also PROVE " +
			"interactions: each step plays a real action (click, rightclick, dblclick, " +
			"hover, type) and checks a DOM post-condition. For an app whose SERVER " +
			"isn't started yet (Next.js, Vite, Flask), use serve_and_check first.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{"type": "string", "description": "http(s):// URL or path to a .html file (relative to the working " +
					"directory or absolute)."},
				"wait_selector": map[string]any{"type": "string", "description": "CSS selector to wait for before reading the page (optional)."},
				"count_selectors": map[string]any{"type": "string", "description": "CSS selectors to count, comma-separated (e.g. " +
					"'.cell,.flag') - to verify that elements are actually rendered."},
				"steps": map[string]any{
					"type":        "array",
					"description": "Optional actions to play in order (proves the page is interactive, not just rendered).",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"op":       map[string]any{"type": "string", "enum": []any{"click", "rightclick", "dblclick", "hover", "type", "none"}},
							"selector": map[string]any{"type": "string", "description": "CSS target of the action."},
							"text":     map[string]any{"type": "string", "description": "Text to enter (op=type)."},
							"expect": map[string]any{
								"type":        "object",
								"description": "DOM post-condition after the action.",
								"properties": map[string]any{
									"selector": map[string]any{"type": "string"},
									"check":    map[string]any{"type": "string", "enum": []any{"count", "class", "text", "absent"}},
									"value":    map[string]any{"type": "string"},
									"cmp":      map[string]any{"type": "string", "enum": []any{"min", "eq"}},
								},
							},
						},
						"required": []any{"op"},
					},
				},
			},
			"required": []any{"url"},
		},
		Run: func(args map[string]any) (string, error) {
			target := strArg(args, "url")
			if target == "" {
				return "", Errorf("argument 'url' manquant (URL http(s):// OU chemin d'un fichier .html)")
			}
			if steps := args["steps"]; steps != nil {
				list, ok := steps.([]any)
				if !ok {
					return "", Errorf("'steps' doit être une liste d'actions {op, selector, expect}")
				}
				if len(list) > 0 {
					return interactiveReport(workspace, target, list, o)
				}
			}
			u, err := browserURL(workspace, target, o)
			if err != nil {
				return "", err
			}
			report, err := renderPage(u, strArg(args, "wait_selector"), splitSelectors(strArg(args, "count_selectors")), o)
			if err != nil {
				return "", err
			}
			return Untrusted(report, "page "+u), nil
		},
	}
}
