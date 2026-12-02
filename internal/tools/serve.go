package tools

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/permissions"
)

// Servers suit les serveurs laissés vivants par serve_and_check, pour tout go-loom
// (OUT-35, `loom/tools/browser.py:36-128`).
type Servers struct {
	TTL  time.Duration // au-delà, tué au prochain appel (900 s)
	mu   sync.Mutex
	seq  int
	live []*liveServer // ordre de démarrage
}

type liveServer struct {
	id, url, log string
	cmd          *exec.Cmd
	logf         *os.File
	started      time.Time
	done         chan struct{}
}

// NewServers crée le registre des serveurs (TTL de Loom : 15 min).
func NewServers() *Servers { return &Servers{TTL: 900 * time.Second} }

func (l *liveServer) alive() bool {
	select {
	case <-l.done:
		return false
	default:
		return true
	}
}

// kill tue l'arbre du serveur et efface son journal.
func (l *liveServer) kill() {
	killTree(l.cmd)
	select {
	case <-l.done:
	case <-time.After(5 * time.Second):
	}
	l.logf.Close()
	os.Remove(l.log)
}

// take retire les serveurs choisis du registre (sous verrou) ; l'appelant les tue.
func (s *Servers) take(pick func(*liveServer) bool) []*liveServer {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keep, out []*liveServer
	for _, l := range s.live {
		if pick(l) {
			out = append(out, l)
		} else {
			keep = append(keep, l)
		}
	}
	s.live = keep
	return out
}

// StopAll tue tous les serveurs suivis (arrêt de go-loom).
func (s *Servers) StopAll() {
	for _, l := range s.take(func(*liveServer) bool { return true }) {
		l.kill()
	}
}

func (s *Servers) stop(id string) string {
	if id == "" {
		gone := s.take(func(*liveServer) bool { return true })
		if len(gone) == 0 {
			return "aucun serveur actif à arrêter."
		}
		for _, l := range gone {
			l.kill()
		}
		return fmt.Sprintf("%d serveur(s) arrêté(s).", len(gone))
	}
	gone := s.take(func(l *liveServer) bool { return l.id == id })
	if len(gone) == 0 {
		s.mu.Lock()
		var ids []string
		for _, l := range s.live {
			ids = append(ids, l.id)
		}
		s.mu.Unlock()
		active := strings.Join(ids, ", ")
		if active == "" {
			active = "(aucun)"
		}
		return fmt.Sprintf("aucun serveur suivi « %s ». Serveurs actifs : %s", id, active)
	}
	gone[0].kill()
	return fmt.Sprintf("serveur %s (%s) arrêté.", id, gone[0].url)
}

func aliveHint(id string) string {
	return "[serveur TOUJOURS ACTIF - id=" + id + "] Il reste lance : teste d'AUTRES pages de ce " +
		"serveur avec check_page (ou re-appelle serve_and_check sur une " +
		"autre url du meme site, sans relancer). QUAND TU AS TA REPONSE, ferme-le avec " +
		"serve_and_check(action='stop', id='" + id + "'). Ne lance JAMAIS un serveur toi-meme via " +
		"Start-Process / start / Invoke-Item (ca ouvre le .ps1 dans un éditeur et ne survit " +
		"pas) : serve_and_check s'occupe du cycle de vie."
}

func portOpen(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// ServeAndCheck rend serve_and_check (OUT-35).
func ServeAndCheck(workspace string, srv *Servers, o BrowserOptions) Spec {
	return Spec{
		Name: "serve_and_check",
		Description: "Runs a local server to prove a SERVER-backed app (Next.js, Vite, " +
			"Flask...) works: action='start' launches `command` in the background, " +
			"waits for `url`, loads it headless (console errors, elements, text) and " +
			"LEAVES THE SERVER ALIVE for further check_page calls; action='stop' " +
			"(+id) closes it WHEN YOU HAVE YOUR ANSWER. run_shell kills servers at " +
			"its timeout and Start-Process doesn't survive: always use this tool. " +
			"Static .html -> check_page.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":          map[string]any{"type": "string", "enum": []any{"start", "stop"}, "description": "'start' (default) starts+checks+leaves alive; 'stop' closes."},
				"id":              map[string]any{"type": "string", "description": "Server to stop (returned by 'start'); absent = all."},
				"command":         map[string]any{"type": "string", "description": "Start command (e.g. 'npm run dev -- --port 3000')."},
				"url":             map[string]any{"type": "string", "description": "http(s):// URL where to reach the server."},
				"cwd":             map[string]any{"type": "string", "description": "Run directory (default: the working directory)."},
				"wait_selector":   map[string]any{"type": "string", "description": "CSS selector to wait for before reading the page (optional)."},
				"count_selectors": map[string]any{"type": "string", "description": "CSS selectors to count, comma-separated (e.g. '.card,nav')."},
				"ready_timeout":   map[string]any{"type": "integer", "description": "Max seconds to wait for the port to respond (default 45, max 120)."},
			},
			"required": []any{},
		},
		Run: func(args map[string]any) (string, error) { return serveAndCheck(workspace, srv, o, args) },
	}
}

func serveAndCheck(workspace string, srv *Servers, o BrowserOptions, args map[string]any) (string, error) {
	for _, l := range srv.take(func(l *liveServer) bool { return time.Since(l.started) > srv.TTL }) {
		l.kill() // filet : serveurs oubliés
	}
	action := strings.ToLower(strArg(args, "action"))
	if action == "stop" {
		return srv.stop(strArg(args, "id")), nil
	}
	command := strArg(args, "command")
	if command == "" {
		return "", Errorf("argument 'command' manquant (commande qui démarre le serveur, ex. " +
			"'npm run dev -- --port 3000'). Pour ARRETER un serveur, action='stop' (+ id).")
	}
	target := strArg(args, "url")
	if target == "" {
		return "", Errorf("argument 'url' manquant (URL du serveur a vérifier, ex. 'http://127.0.0.1:3000')")
	}
	if low := strings.ToLower(target); !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return "", Errorf("'url' doit etre une URL http(s):// du serveur local")
	}
	if permissions.HardDenied(command, nil) {
		return "", Errorf("commande interdite par la politique de securite")
	}
	// localhost -> 127.0.0.1 : pas de faux négatif entre écoute IPv4 et IPv6.
	u, err := browserURL(workspace, strings.ReplaceAll(target, "://localhost", "://127.0.0.1"), o)
	if err != nil {
		return "", err
	}
	parsed, _ := url.Parse(u)
	host, port := parsed.Hostname(), parsed.Port()
	if host == "" {
		host = "127.0.0.1"
	}
	if port == "" {
		port = map[bool]string{true: "443", false: "80"}[parsed.Scheme == "https"]
	}
	addr := net.JoinHostPort(host, port)
	workdir := workspace
	if cwd := strArg(args, "cwd"); cwd != "" {
		if workdir, err = resolvePath(workspace, cwd); err != nil {
			return "", err
		}
	}
	if info, err := os.Stat(workdir); err != nil || !info.IsDir() {
		return "", Errorf("dossier de travail introuvable : %s", workdir)
	}
	ready := 45
	if n, ok := intArg(args["ready_timeout"]); ok && n != 0 {
		ready = n
	}
	ready = max(5, min(ready, 120))
	waitSel, counts := strArg(args, "wait_selector"), splitSelectors(strArg(args, "count_selectors"))

	srv.mu.Lock()
	var existing *liveServer
	for _, l := range srv.live {
		if l.url == u && l.alive() {
			existing = l
		}
	}
	srv.mu.Unlock()
	if existing != nil {
		report, err := renderPage(u, waitSel, counts, o)
		if err != nil {
			return "", err
		}
		return Untrusted(fmt.Sprintf("serveur deja actif (id=%s) sur %s - verification :\n%s\n\n%s", existing.id, u, report, aliveHint(existing.id)), "page "+u), nil
	}
	if portOpen(addr) {
		return "", Errorf("le port %s est déjà occupé par un autre processus (ancien serveur "+
			"encore vivant ?) : arrête-le, ou lance sur un autre port et passe l'url "+
			"correspondante.", port)
	}

	logf, err := os.CreateTemp("", "loom-serve-*.log")
	if err != nil {
		return "", err
	}
	argv := DetectShell().Argv(command)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = workdir, childEnv(o.Offline), logf, logf
	if err := startTied(cmd); err != nil { // meurt avec go-loom, même tué de force (DEP-02)
		logf.Close()
		os.Remove(logf.Name())
		return "", Errorf("impossible de lancer le serveur : %v", err)
	}
	l := &liveServer{url: u, log: logf.Name(), cmd: cmd, logf: logf, started: time.Now(), done: make(chan struct{})}
	go func() { waitTree(cmd); close(l.done) }()
	handedOff := false
	defer func() {
		if !handedOff {
			l.kill()
		}
	}()

	up := false
	for deadline := time.Now().Add(time.Duration(ready) * time.Second); time.Now().Before(deadline); {
		if !l.alive() {
			break
		}
		if portOpen(addr) {
			up = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if up {
		report, err := renderPage(u, waitSel, counts, o)
		if err != nil {
			return "", err
		}
		srv.mu.Lock()
		srv.seq++
		l.id = "srv" + strconv.Itoa(srv.seq)
		srv.live = append(srv.live, l)
		srv.mu.Unlock()
		handedOff = true
		return Untrusted(fmt.Sprintf("serveur démarre, port %s prêt - verification de %s :\n%s\n\n%s", port, u, report, aliveHint(l.id)), "page "+u), nil
	}
	diag := fmt.Sprintf("le port %s n'a pas repondu en %ds. Verifie que la "+
		"commande démarre bien un serveur sur CE port (option --port), ou augmente "+
		"ready_timeout.", addr, ready)
	if !l.alive() {
		diag = fmt.Sprintf("le serveur s'est ARRETE tout seul (exit %d) avant "+
			"d'ecouter sur %s - démarrage en echec.", cmd.ProcessState.ExitCode(), addr)
	}
	data, _ := os.ReadFile(l.log)
	tail := strings.Trim(textOut(data), "\n")
	if r := []rune(tail); len(r) > 1200 {
		tail = string(r[len(r)-1200:])
	}
	tail = redact(tail, workspace)
	if tail == "" {
		tail = "(aucune sortie)"
	}
	return Untrusted(fmt.Sprintf("serve_and_check : %s\n--- sortie serveur ---\n%s", diag, tail), "page "+u), nil
}
