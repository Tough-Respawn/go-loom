package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/session"
)

//go:embed static
var staticFS embed.FS

// live est une session chargée en mémoire : une seule instance par id.
type live struct {
	id  string
	gen chan struct{} // verrou de génération, une place (WEB-22)

	mu     sync.Mutex // protège les champs ci-dessous et toute écriture de s
	s      *session.Session
	notes  []session.Note
	stop   bool               // STOP demandé pour la génération en cours (WEB-25)
	cancel context.CancelFunc // coupe l'appel modèle en cours
	active bool               // un flux est ouvert (WEB-32)
	// refocus : la note de recentrage a été traitée (CTX-10, état de session de la boucle).
	refocus bool
}

func (l *live) tryLock() bool {
	select {
	case l.gen <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l *live) lockWithin(d time.Duration) bool {
	select {
	case l.gen <- struct{}{}:
		return true
	case <-time.After(d):
		return false
	}
}

func (l *live) unlock() { <-l.gen }

// push met une note en file ; rend la taille de la file, ou -1 si elle est pleine.
func (l *live) push(n session.Note, limit int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.notes) >= limit {
		return -1
	}
	l.notes = append(l.notes, n)
	return len(l.notes)
}

// drain vide la file de notes.
func (l *live) drain() []session.Note {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.notes
	l.notes = nil
	return n
}

func (l *live) stopped() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stop
}

// setCancel enregistre la coupure de l'appel en cours ; un STOP déjà demandé coupe
// aussitôt.
func (l *live) setCancel(c context.CancelFunc) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cancel = c
	if l.stop {
		c()
	}
}

type server struct {
	o     Options
	mux   *http.ServeMux
	store *session.Store
	bg    sync.WaitGroup // tâches de fond (titre, réflexion)
	logMu sync.Mutex

	mu      sync.Mutex
	live    map[string]*live
	focus   string
	pending map[string]chan bool // confirmations d'outil en attente (WEB-18)
	thinks  map[string]bool      // modèles qui raisonnent malgré la consigne (AGT-35)

	machine machine
	cache   cacheState // cache KV local et fenêtres des fournisseurs (cache.go)

	catMu sync.RWMutex // catalogue s.o.Models, modifiable à chaud
	admin adminState   // panneaux modèles et calibration (models.go)
}

// New construit le serveur HTTP (07-api-web.md).
func New(o Options) http.Handler {
	if o.Log == nil {
		o.Log = os.Stderr
	}
	if o.NotesCap == 0 {
		o.NotesCap = 10
	}
	if o.InterruptWait == 0 {
		o.InterruptWait = 15 * time.Second
	}
	if o.ConfirmTimeout == 0 {
		o.ConfirmTimeout = 300 * time.Second
	}
	if o.IdentityMaxTokens == 0 {
		o.IdentityMaxTokens = 1200
	}
	if o.ProjectMaxTokens == 0 {
		o.ProjectMaxTokens = 600
	}
	if o.SessionsDir == "" {
		o.SessionsDir = filepath.Join("var", "sessions")
	}
	if abs, err := filepath.Abs(o.SessionsDir); err == nil {
		o.SessionsDir = abs
	}
	if o.Workspace == "" {
		o.Workspace = "."
	}
	s := &server{o: o, mux: http.NewServeMux(), store: &session.Store{Root: o.SessionsDir},
		live: map[string]*live{}, pending: map[string]chan bool{}, thinks: map[string]bool{}}
	s.routes()
	s.mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) { serveStatic(w, r, "favicon.svg") })
	s.ameRoutes()
	s.startCache()
	s.extRoutes()
	return s
}

// pageCSP interdit au navigateur tout chargement hors de Loom : une image Markdown
// écrite par le modèle ne peut plus exfiltrer (WEB-06). Inline et eval restent permis.
const pageCSP = "default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob:; font-src 'self' data:; media-src 'self' data: blob:; connect-src 'self'; " +
	"frame-src 'self' blob: data:; object-src 'none'; base-uri 'self'; form-action 'self'"

// ServeHTTP pose la CSP de page, qu'une route plus stricte remplace par Set (WEB-06,
// WEB-08), refuse un hôte qui n'est pas la boucle locale (WEB-60), puis applique la
// garde CSRF à tout POST avant la route (WEB-05).
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", pageCSP)
	if !loopbackHost(r.Host) {
		plain(w, http.StatusForbidden, "hôte refusé")
		return
	}
	if site := r.Header.Get("Sec-Fetch-Site"); r.Method == http.MethodPost && (site == "cross-site" || site == "same-site") {
		plain(w, http.StatusForbidden, "requête cross-origin refusée (CSRF)")
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *server) logf(format string, a ...any) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	fmt.Fprintf(s.o.Log, format+"\n", a...)
}

// get rend la session d'id donné, chargée au besoin ; nil si l'id est invalide ou la
// session absente.
func (s *server) get(id string) *live {
	if !session.ValidID(id) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.live[id]; l != nil {
		return l
	}
	sess := s.store.Load(id)
	if sess == nil {
		return nil
	}
	l := &live{id: id, gen: make(chan struct{}, 1), s: sess}
	s.live[id] = l
	return l
}

func (s *server) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.live, id)
	if s.focus == id {
		s.focus = ""
	}
}

func (s *server) setFocus(id string) {
	s.mu.Lock()
	s.focus = id
	s.mu.Unlock()
}

// focused rend la session focus : en mémoire, sinon pointée par `<sessions>/active`.
// Sans elle, create en crée une (WEB-28) ; un GET ne crée jamais rien (« GET avec
// effets de bord », À ne pas reproduire).
func (s *server) focused(create bool) *live {
	s.mu.Lock()
	id := s.focus
	s.mu.Unlock()
	if id == "" {
		id = s.store.Active()
	}
	if l := s.get(id); l != nil {
		s.setFocus(l.id)
		return l
	}
	if !create {
		return nil
	}
	l, err := s.create(s.o.Workspace, "", "")
	if err != nil {
		s.logf("session: création impossible : %v", err)
		return nil
	}
	return l
}

// create crée une session et la rend focus (WEB-29).
func (s *server) create(workspace, title, model string) (*live, error) {
	c := session.NewConversation()
	c.SystemPrompt = s.o.PromptLocal
	c.ActiveTools = append([]string{}, s.o.Enabled...)
	c.Model = s.defaultModel()
	if model != "" && s.known(model) {
		c.Model = model
	}
	sess, err := s.store.Create(workspace, title, c)
	if err != nil {
		return nil, err
	}
	l := &live{id: sess.ID, gen: make(chan struct{}, 1), s: sess}
	s.mu.Lock()
	s.live[sess.ID] = l
	s.focus = sess.ID
	s.mu.Unlock()
	return l, nil
}

func (s *server) known(id string) bool {
	for _, m := range s.catalogue() {
		if m.ID == id {
			return true
		}
	}
	_, media := s.mediaModel(id)
	return media
}

// defaultModel : dernier modèle choisi s'il est encore connu, sinon `[chat]
// default_model`, sinon le premier du catalogue (WEB-29).
func (s *server) defaultModel() string {
	for _, id := range []string{s.store.LastModel(), s.o.DefaultModel} {
		if id != "" && s.known(id) {
			return id
		}
	}
	if cat := s.catalogue(); len(cat) > 0 {
		return cat[0].ID
	}
	return ""
}

// model rend le modèle d'id donné, sinon le premier du catalogue (WEB-09).
func (s *server) model(id string) Model {
	cat := s.catalogue()
	for _, m := range cat {
		if m.ID == id {
			return m
		}
	}
	if len(cat) == 0 {
		return Model{}
	}
	return cat[0]
}

// catalogue rend le catalogue du sélecteur ; il change à chaud (WEB-48, WEB-49).
func (s *server) catalogue() []Model {
	s.catMu.RLock()
	defer s.catMu.RUnlock()
	return s.o.Models
}

// setCatalogue remplace le catalogue (modèle ajouté, édité ou supprimé).
func (s *server) setCatalogue(models []Model) {
	s.catMu.Lock()
	s.o.Models = models
	s.catMu.Unlock()
}

// kind rend le type d'un modèle pour l'interface (WEB-29).
func (s *server) kind(id string) string {
	for _, m := range s.catalogue() {
		if m.ID == id && !m.Local {
			return "remote"
		}
	}
	if mm, ok := s.mediaModel(id); ok {
		return mm.Kind // image ou video
	}
	return "local"
}

// save écrit la session ; l.mu doit être tenu. Une session supprimée n'est jamais
// recréée.
func (s *server) save(l *live) {
	if err := s.store.Save(l.s); err != nil && s.store.Exists(l.id) {
		s.logf("session %s : sauvegarde impossible : %v", l.id, err)
	}
}

// update applique fn à la session et la sauvegarde, sous son verrou de données.
func (s *server) update(l *live, fn func(*session.Session)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fn(l.s)
	s.save(l)
}

func (s *server) row(l *live) map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	return map[string]any{"id": l.id, "title": l.s.Title, "workspace": l.s.Workspace, "model": l.s.Conv.Model,
		"kind": s.kind(l.s.Conv.Model), "updated_at": l.s.UpdatedAt}
}

// totals rend les compteurs d'une conversation et la fenêtre de son modèle (WEB-11) ;
// le verrou de données de sa session doit être tenu.
func (s *server) totals(c *session.Conversation) map[string]any {
	pct := 0
	if c.TokensIn > 0 {
		pct = int(float64(c.TokensCached)/float64(c.TokensIn)*100 + 0.5)
	}
	m := s.model(c.Model)
	window, source := m.Context, "config"
	if m.Local {
		source = "local"
	} else if w := s.cachedWindow(m.ID); w > 0 {
		window, source = w, "provider" // publiée par le fournisseur (CTX-29)
	}
	return map[string]any{
		"tokens_in": c.TokensIn, "tokens_out": c.TokensOut, "tokens_cached": c.TokensCached, "cache_pct": pct,
		"cost_usd": float64(int64(c.CostUSD*1e4+0.5)) / 1e4, "api_calls": c.APICalls, "context_tokens": c.ContextTokens,
		"context_window": window, "context_source": source,
	}
}

// machine est le verrou du modèle local, toutes sessions confondues (WEB-23).
type machine struct {
	mu     sync.Mutex
	held   bool
	reason string
	abort  func() // préemption d'un amorçage ou d'une maintenance
}

func (m *machine) try(reason string, abort func()) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.held {
		return false
	}
	m.held, m.reason, m.abort = true, reason, abort
	return true
}

func (m *machine) release() {
	m.mu.Lock()
	m.held, m.reason, m.abort = false, "", nil
	m.mu.Unlock()
}

func (m *machine) state() (string, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reason, m.abort
}

// acquireMachine prend le verrou local pour une génération ; un amorçage ou une
// maintenance en cours est préempté, une vraie génération est attendue et le flux le
// dit une fois (WEB-23). Faux si ctx se termine avant.
func (s *server) acquireMachine(ctx context.Context, write func(agent.Event)) bool {
	return s.acquireMachineAs(ctx, write, "génération")
}

// acquireMachineAs prend le verrou local pour la raison donnée (`génération`, `image`).
func (s *server) acquireMachineAs(ctx context.Context, write func(agent.Event), why string) bool {
	toldAbort, toldBusy := false, false
	for !s.machine.try(why, nil) {
		reason, abort := s.machine.state()
		switch {
		case (reason == "prime" || reason == "keepwarm" || reason == "maintenance") && abort != nil:
			abort()
			if !toldAbort {
				toldAbort = true
				write(agent.Event{Type: "notice", Fields: map[string]any{"text": "préparation du contexte déjà commencée : ta réponse reprend là où elle en était."}})
			}
		case reason != "" && !toldBusy && !toldAbort:
			toldBusy = true
			write(agent.Event{Type: "notice", Fields: map[string]any{"text": busyNotice(reason)}})
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
	return true
}

// busyNotice dit la vraie raison de l'attente (`loom/web/routes/helpers.py:227`).
func busyNotice(reason string) string {
	if reason == "image" {
		return "machine occupée par une génération d'image — mise en file derrière elle."
	}
	return "modèle local occupé : une autre session génère déjà sur la machine — " +
		"mise en file (le parallèle réel n'existe qu'avec un modèle distant)."
}

// frame rend la trame SSE d'un événement, `type` en tête (WEB-10).
func frame(e agent.Event) []byte {
	out := append([]byte(`data: {"type":`), encode(e.Type)...)
	if len(e.Fields) > 0 {
		out = append(append(out, ','), encode(e.Fields)[1:]...)
	} else {
		out = append(out, '}')
	}
	return append(out, "\n\n"...)
}

// encode sérialise sans échapper < > & ; les non-ASCII restent en clair (WEB-10).
func encode(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err) // champs d'événement : toujours sérialisables
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// loopbackHost dit si l'en-tête Host désigne la boucle locale. Un domaine tiers résolu
// vers 127.0.0.1 (DNS rebinding) garde son nom dans Host et passe la garde CSRF, car
// ses requêtes sont « same-origin » pour le navigateur.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func plain(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	io.WriteString(w, msg)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	w.Write(encode(v))
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

// serveStatic sert un fichier embarqué, charset forcé (WEB-07, WEB-59).
func serveStatic(w http.ResponseWriter, r *http.Request, name string) {
	b, err := staticFS.ReadFile("static/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := staticTypes[path.Ext(name)]
	if ct == "" {
		ct = mime.TypeByExtension(path.Ext(name))
	}
	if ct == "" {
		ct = http.DetectContentType(b)
	}
	w.Header().Set("Content-Type", withCharset(ct))
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

// staticTypes fixe le type des statiques de l'interface : le registre Windows peut
// associer .js à text/plain, ce que le navigateur refuse pour un module ES.
var staticTypes = map[string]string{".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".html": "text/html"}

// withCharset ajoute `; charset=utf-8` à un type textuel qui n'en déclare pas (WEB-07).
func withCharset(ct string) string {
	l := strings.ToLower(ct)
	if strings.Contains(l, "charset=") {
		return ct
	}
	if strings.HasPrefix(l, "text/") || strings.Contains(l, "javascript") || strings.Contains(l, "json") || strings.Contains(l, "xml") {
		return ct + "; charset=utf-8"
	}
	return ct
}
