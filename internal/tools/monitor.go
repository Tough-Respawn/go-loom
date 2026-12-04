package tools

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/permissions"
)

// MonitorEvent est un lot de lignes stdout (ou la fin) d'un monitor, à injecter par la
// boucle comme faux appel d'outil (OUT-31, AGT-31).
type MonitorEvent struct {
	ID, MonitorID, Description, Text string
	ModelContent                     string // vu par le modèle, encadré comme donnée externe (SEC-15)
	Final                            bool
}

// MonitorHub tient les monitors et leur file d'événements, par session
// (`loom/tools/monitor.py:44-285`).
type MonitorHub struct {
	LogsDir      string               // stderr de chaque monitor : <LogsDir>/<id>.log
	Notify       func(session string) // appelé après chaque événement mis en file ; nil = rien
	BatchGap     time.Duration        // lot coupé après ce silence (0,2 s)
	MaxLines     int                  // ou à ce nombre de lignes (100)
	MaxPerMinute int                  // au-delà, monitor tué : trop bavard (30)
	MaxPending   int                  // file par session, le plus ancien tombe (100)

	mu       sync.Mutex
	monitors map[string]map[string]*monitorProc
	events   map[string][]MonitorEvent
}

type monitorProc struct {
	id, session, command, description, log, workspace string
	timeout                                           time.Duration
	persistent                                        bool
	cmd                                               *exec.Cmd
	started                                           time.Time
	stopped, running                                  atomic.Bool
	done                                              chan struct{} // fermé quand le lecteur a récolté le processus
}

// NewMonitorHub crée le registre des monitors avec les valeurs de Loom.
func NewMonitorHub(logsDir string) *MonitorHub {
	return &MonitorHub{LogsDir: logsDir, BatchGap: 200 * time.Millisecond, MaxLines: 100, MaxPerMinute: 30, MaxPending: 100,
		monitors: map[string]map[string]*monitorProc{}, events: map[string][]MonitorEvent{}}
}

func randomHex(n int) string {
	b := make([]byte, (n+1)/2)
	rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

func (h *MonitorHub) push(m *monitorProc, text string, final bool) {
	h.mu.Lock()
	q := append(h.events[m.session], MonitorEvent{ID: randomHex(12), MonitorID: m.id, Description: m.description, Text: text, Final: final})
	if len(q) > h.MaxPending {
		q = q[len(q)-h.MaxPending:]
	}
	h.events[m.session] = q
	h.mu.Unlock()
	if h.Notify != nil {
		h.Notify(m.session)
	}
}

// Drain vide la file d'une session ; chaque événement porte son contenu pour le modèle.
func (h *MonitorHub) Drain(session string) []MonitorEvent {
	h.mu.Lock()
	evs := h.events[session]
	delete(h.events, session)
	h.mu.Unlock()
	for i, e := range evs {
		evs[i].ModelContent = Untrusted("événement du monitor « "+e.Description+" » :\n"+e.Text, "stdout du monitor "+e.MonitorID)
	}
	return evs
}

func (h *MonitorHub) start(session, command, description, workspace string, timeout time.Duration, persistent, offline bool) (*monitorProc, error) {
	if session == "" {
		return nil, Errorf("session absente : impossible de rattacher le monitor")
	}
	if permissions.HardDenied(command, nil) {
		return nil, Errorf("commande interdite par la politique de sécurité")
	}
	id := randomHex(10)
	if err := os.MkdirAll(h.LogsDir, 0o755); err != nil {
		return nil, Errorf("impossible de lancer le monitor : %v", err)
	}
	log := filepath.Join(h.LogsDir, id+".log")
	stderr, err := os.Create(log)
	if err != nil {
		return nil, Errorf("impossible de lancer le monitor : %v", err)
	}
	defer stderr.Close()
	argv := DetectShell().Argv(command)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stderr = workspace, childEnv(offline), stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = startTied(cmd) // meurt avec go-loom, même tué de force (DEP-02)
	}
	if err != nil {
		return nil, Errorf("impossible de lancer le monitor : %v", err)
	}
	m := &monitorProc{id: id, session: session, command: command, description: description, log: log, workspace: workspace,
		timeout: timeout, persistent: persistent, cmd: cmd, started: time.Now(), done: make(chan struct{})}
	m.running.Store(true)
	h.mu.Lock()
	if h.monitors[session] == nil {
		h.monitors[session] = map[string]*monitorProc{}
	}
	h.monitors[session][id] = m
	h.mu.Unlock()
	go h.read(m, stdout)
	return m, nil
}

// read coupe stdout en lots et pousse les événements, puis l'événement final.
func (h *MonitorHub) read(m *monitorProc, stdout io.Reader) {
	lines := make(chan string)
	go func() {
		br := bufio.NewReader(stdout)
		for {
			line, err := br.ReadString('\n')
			if line != "" {
				lines <- strings.TrimRight(textOut([]byte(line)), "\r\n")
			}
			if err != nil {
				close(lines)
				return
			}
		}
	}()
	var batch []string
	var stamps []time.Time // lots émis dans la dernière minute
	var last time.Time
	timedOut, chatty := false, false
	// emit pousse un lot ; false si le monitor doit s'arrêter (arrêt demandé, trop bavard).
	emit := func() bool {
		if len(batch) == 0 {
			return true
		}
		defer func() { batch = nil }()
		if m.stopped.Load() {
			return false
		}
		now := time.Now()
		for len(stamps) > 0 && now.Sub(stamps[0]) >= time.Minute {
			stamps = stamps[1:]
		}
		if len(stamps) >= h.MaxPerMinute {
			chatty = true
			killTree(m.cmd)
			h.push(m, "monitor arrêté : trop bavard, resserre ton filtre", true)
			return false
		}
		stamps = append(stamps, now)
		body := redact(strings.Join(batch, "\n"), m.workspace)
		if len([]rune(body)) > 8000 {
			body = trunc(body, 8000) + "\n...[lot tronqué]"
		}
		h.push(m, body, false)
		return true
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
loop:
	for {
		if !m.persistent && !timedOut && time.Since(m.started) >= m.timeout {
			timedOut = true
			killTree(m.cmd)
		}
		select {
		case line, ok := <-lines:
			if !ok {
				break loop
			}
			now := time.Now()
			if len(batch) > 0 && now.Sub(last) >= h.BatchGap && !emit() {
				break loop
			}
			batch, last = append(batch, line), now
			if len(batch) >= h.MaxLines && !emit() {
				break loop
			}
		case <-tick.C:
			if len(batch) > 0 && time.Since(last) >= h.BatchGap && !emit() {
				break loop
			}
		}
	}
	if !chatty {
		emit()
	}
	go func() { // vide le tube si on est sorti avant la fin (arrêt, trop bavard)
		for range lines {
		}
	}()
	done := make(chan struct{})
	go func() { waitTree(m.cmd); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		killTree(m.cmd)
		<-done
	}
	m.running.Store(false)
	code := m.cmd.ProcessState.ExitCode()
	switch {
	case timedOut && !chatty:
		h.push(m, fmt.Sprintf("monitor arrêté : timeout de %ds atteint", int(m.timeout.Seconds())), true)
	case !m.stopped.Load() && !chatty && code != 0:
		h.push(m, fmt.Sprintf("monitor terminé en erreur (exit %d) ; stderr disponible dans %s", code, m.log), true)
	}
	h.mu.Lock()
	delete(h.monitors[m.session], m.id)
	h.mu.Unlock()
	close(m.done)
}

func (h *MonitorHub) stop(session, id string) bool {
	h.mu.Lock()
	m := h.monitors[session][id]
	h.mu.Unlock()
	if m == nil {
		return false
	}
	m.stopped.Store(true)
	if m.running.Load() {
		killTree(m.cmd)
	}
	return true
}

// StopSession tue les monitors d'une session, attend leur fin (5 s max chacun) et jette
// ses événements en attente (réinitialisation, suppression) ; rend le nombre arrêté.
func (h *MonitorHub) StopSession(session string) int {
	h.mu.Lock()
	var mons []*monitorProc
	for _, m := range h.monitors[session] {
		mons = append(mons, m)
	}
	h.mu.Unlock()
	for _, m := range mons {
		h.stop(session, m.id)
	}
	for _, m := range mons {
		select {
		case <-m.done:
		case <-time.After(5 * time.Second):
		}
	}
	h.mu.Lock()
	delete(h.events, session)
	h.mu.Unlock()
	return len(mons)
}

// StopAll tue tous les monitors (arrêt de go-loom).
func (h *MonitorHub) StopAll() {
	h.mu.Lock()
	var sessions []string
	for s := range h.monitors {
		sessions = append(sessions, s)
	}
	h.mu.Unlock()
	for _, s := range sessions {
		h.StopSession(s)
	}
}

func (h *MonitorHub) list(session string) string {
	type entry struct {
		ID          string `json:"id"`
		Description string `json:"description"`
		Command     string `json:"command"`
		Persistent  bool   `json:"persistent"`
		Running     bool   `json:"running"`
		StderrLog   string `json:"stderr_log"`
	}
	h.mu.Lock()
	var mons []*monitorProc
	for _, m := range h.monitors[session] {
		mons = append(mons, m)
	}
	h.mu.Unlock()
	sort.Slice(mons, func(i, j int) bool { return mons[i].started.Before(mons[j].started) })
	out := []entry{}
	for _, m := range mons {
		out = append(out, entry{m.id, m.description, m.command, m.persistent, m.running.Load(), m.log})
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	enc.Encode(out)
	return strings.TrimRight(b.String(), "\n")
}

// Tool rend l'outil monitor lié à une session (OUT-31) ; `offline` : session privée,
// la commande surveillée reçoit le proxy mort (SEC-23).
func (h *MonitorHub) Tool(session, workspace string, offline bool) Spec {
	return Spec{
		Name: "monitor",
		Description: "Surveille une commande en arrière-plan : chaque ligne stdout devient un " +
			"événement dans la conversation. Actions: start, list, stop. Pour une seule " +
			"notification attendue, utilise run_shell, pas monitor. Chaque étage d'un pipe " +
			"doit flusher (ex. grep --line-buffered). Le filtre doit couvrir les états " +
			"d'échec, pas seulement le succès : le silence ressemble à « toujours en cours ». " +
			"Un monitor trop bavard est arrêté automatiquement. stderr va dans un fichier " +
			"de log et n'est jamais injecté.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":      map[string]any{"type": "string", "enum": []any{"start", "list", "stop"}},
				"command":     map[string]any{"type": "string", "description": "Commande à surveiller."},
				"description": map[string]any{"type": "string", "description": "Libellé affiché dans chaque événement."},
				"monitor_id":  map[string]any{"type": "string", "description": "Identifiant requis pour stop."},
				"timeout_s":   map[string]any{"type": "integer", "default": 300, "minimum": 1, "maximum": 3600},
				"persistent": map[string]any{"type": "boolean", "default": false,
					"description": "Si vrai, reste actif jusqu'à la fin de la session."},
			},
			"required": []any{"action"},
		},
		Run: func(args map[string]any) (string, error) {
			switch args["action"] {
			case "list":
				return h.list(session), nil
			case "stop":
				id := strArg(args, "monitor_id")
				if id == "" {
					return "", Errorf("'monitor_id' manquant pour action='stop'")
				}
				if !h.stop(session, id) {
					return "", Errorf("monitor inconnu ou déjà terminé : %s", id)
				}
				return fmt.Sprintf("monitor %s arrêté (process et descendance tués)", id), nil
			case "start":
			default:
				return "", Errorf("action attendue : start, list ou stop")
			}
			command, description := strArg(args, "command"), strArg(args, "description")
			if command == "" {
				return "", Errorf("'command' manquant pour action='start'")
			}
			if description == "" {
				return "", Errorf("'description' manquante pour action='start'")
			}
			timeout := 300
			if n, ok := intArg(args["timeout_s"]); ok {
				timeout = max(1, min(n, 3600))
			}
			persistent, _ := args["persistent"].(bool)
			m, err := h.start(session, command, description, workspace, time.Duration(timeout)*time.Second, persistent, offline)
			if err != nil {
				return "", err
			}
			duration := fmt.Sprintf("%ds max", timeout)
			if persistent {
				duration = "durée de la session"
			}
			return fmt.Sprintf("monitor démarré : id=%s, %s. stderr: %s. Les lignes stdout seront injectées en événements.", m.id, duration, m.log), nil
		},
	}
}
