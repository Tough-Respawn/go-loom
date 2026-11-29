package web

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

//go:embed static
var staticFS embed.FS

// onlyThought est émis quand le tour n'a produit aucun texte de réponse (WEB-12).
const onlyThought = "(le modèle a seulement réfléchi \u2014 augmente max_tokens)"

// session est une conversation en mémoire. Ses champs hors busy ne sont touchés que
// par la requête qui a pris busy.
type session struct {
	id      string
	modelID string
	tools   *tools.Registry
	history []map[string]any
	busy    bool
}

type server struct {
	o   Options
	mux *http.ServeMux

	mu       sync.Mutex
	sessions map[string]*session
	focus    string
}

// New construit le serveur HTTP (07-api-web.md).
func New(o Options) http.Handler {
	if o.Log == nil {
		o.Log = os.Stderr
	}
	s := &server{o: o, mux: http.NewServeMux(), sessions: map[string]*session{}}
	s.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { serveStatic(w, r, "index.html") })
	s.mux.HandleFunc("GET /static/{path...}", func(w http.ResponseWriter, r *http.Request) { serveStatic(w, r, r.PathValue("path")) })
	s.mux.HandleFunc("POST /chat", s.chat)
	return s
}

// ServeHTTP refuse un hôte qui n'est pas la boucle locale (WEB-60), puis applique la
// garde CSRF à tout POST avant la route (WEB-05).
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

// chat joue un tour et le diffuse en SSE (WEB-09, WEB-10, WEB-12).
func (s *server) chat(w http.ResponseWriter, r *http.Request) {
	msg := strings.TrimSpace(r.PostFormValue("message"))
	if msg == "" || utf8.RuneCountInString(msg) > 5000 {
		plain(w, http.StatusBadRequest, "message invalide")
		return
	}
	sess, code, why := s.acquire(r.PostFormValue("session_id"))
	if sess == nil {
		plain(w, code, why)
		return
	}
	defer s.release(sess)

	m := s.model(sess.modelID)
	sess.modelID = m.ID
	system := s.o.PromptLocal
	if m.Strong {
		system = s.o.PromptStrong
	}
	a := &agent.Agent{Client: m.Client, Model: m.Name, MaxTokens: m.MaxTokens, Extra: m.Extra,
		Tools: sess.tools, System: system, MaxIters: s.o.MaxIters}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	rc.Flush()
	sawText := false
	send := func(e agent.Event) {
		sawText = sawText || e.Type == "text"
		w.Write(frame(e))
		rc.Flush()
	}

	history, _, err := a.Turn(r.Context(), sess.history, msg, send)
	sess.history = history
	switch {
	case r.Context().Err() != nil:
		// client parti : le tour est annulé, rien à émettre
	case err != nil:
		fmt.Fprintf(s.o.Log, "chat: session %s, modèle %s : %v\n", sess.id, m.ID, err)
		send(agent.Event{Type: "error", Fields: map[string]any{"message": "erreur interne"}})
	default:
		if !sawText {
			send(agent.Event{Type: "text", Fields: map[string]any{"text": onlyThought}})
		}
		send(agent.Event{Type: "done"})
	}
}

// acquire résout la session cible, la rend focus et la réserve (WEB-28).
func (s *server) acquire(id string) (*session, int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sess *session
	switch {
	case id != "":
		if sess = s.sessions[id]; sess == nil {
			return nil, http.StatusNotFound, "session introuvable"
		}
	case s.focus != "":
		sess = s.sessions[s.focus]
	default:
		b := make([]byte, 6)
		rand.Read(b)
		sess = &session{id: hex.EncodeToString(b), modelID: s.o.DefaultModel, tools: s.o.NewTools()}
		s.sessions[sess.id] = sess
	}
	s.focus = sess.id
	if sess.busy {
		// ponytail: 429 direct ; la file de notes (WEB-24, 202 puis 429 si pleine) viendra plus tard.
		return nil, http.StatusTooManyRequests, "session occupée"
	}
	sess.busy = true
	return sess, 0, ""
}

func (s *server) release(sess *session) {
	s.mu.Lock()
	sess.busy = false
	s.mu.Unlock()
}

// model rend le modèle d'id donné, sinon le premier du catalogue (WEB-09).
func (s *server) model(id string) Model {
	for _, m := range s.o.Models {
		if m.ID == id {
			return m
		}
	}
	return s.o.Models[0]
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

// serveStatic sert un fichier embarqué, charset forcé (WEB-07, WEB-59).
func serveStatic(w http.ResponseWriter, r *http.Request, name string) {
	b, err := staticFS.ReadFile("static/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := mime.TypeByExtension(path.Ext(name))
	if ct == "" {
		ct = http.DetectContentType(b)
	}
	w.Header().Set("Content-Type", withCharset(ct))
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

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
