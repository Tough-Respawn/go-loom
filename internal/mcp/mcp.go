// Package mcp est le client MCP stdio : connexions paresseuses et bornées, outils tiers
// exposés en différé, résultats encadrés (EXT-21 à EXT-28). JSON-RPC 2.0 sur une
// ligne par message, sans SDK.
package mcp

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Server est un serveur MCP déclaré (`[[mcp_servers]]`) ; seul stdio est exécuté.
type Server struct {
	Name, Command string
	Args          []string
	Env           map[string]string // par-dessus l'environnement du processus
	Timeout       time.Duration     // timeout_s
	Trusted       bool              // danger_override = false : l'ask dû au statut tiers est levé
	Transport     string            // "http" : signalé indisponible (EXT-28) ; sinon stdio
	URL           string            // transport http, gardé pour la tranche qui le portera
	Headers       map[string]string
}

// httpPending : raison d'indisponibilité d'un serveur http (CFG-11, `loom/tools/mcp.py:297`).
const httpPending = "transport HTTP disponible dans une tranche ultérieure"

const (
	attempts  = 2
	margin    = 500 * time.Millisecond
	maxPublic = 64
)

// Tool est un outil annoncé par un serveur.
type Tool struct {
	Name, Description string
	InputSchema       map[string]any
}

var unsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func clean(v string) string {
	c := strings.Trim(unsafe.ReplaceAllString(v, "_"), "_-")
	if c == "" {
		return "outil"
	}
	return c
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:8]
}

// PublicName : `mcp_<serveur>_<outil>`, borné à 64 caractères (EXT-23).
func PublicName(server, tool string) string {
	return bounded("mcp_" + clean(server) + "_" + clean(tool))
}

func bounded(raw string) string {
	if len(raw) <= maxPublic {
		return raw
	}
	return raw[:maxPublic-9] + "_" + digest(raw)
}

func seconds(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'g', -1, 64) }

// conn est une connexion vivante à un serveur.
type conn struct {
	srv    Server
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex // écriture et table des attentes
	next   int
	wait   map[int]chan response
	dead   chan struct{}
	errMu  sync.Mutex
	err    string
	closed sync.Once
}

type response struct {
	Result json.RawMessage
	Err    *struct {
		Message string `json:"message"`
	}
}

func (c *conn) fail(msg string) {
	c.errMu.Lock()
	if c.err == "" {
		c.err = msg
	}
	c.errMu.Unlock()
	c.close()
}

func (c *conn) error() string {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.err
}

func (c *conn) alive() bool {
	select {
	case <-c.dead:
		return false
	default:
		return true
	}
}

// close tue l'arbre de processus du serveur.
func (c *conn) close() {
	c.closed.Do(func() {
		close(c.dead)
		if c.stdin != nil {
			c.stdin.Close()
		}
		if c.cmd != nil && c.cmd.Process != nil {
			go func() { // l'arbre meurt en fond : un serveur figé ne retarde pas le tour
				tools.KillTree(c.cmd)
				c.cmd.Wait()
			}()
		}
	})
}

func start(srv Server) (*conn, error) {
	cmd := exec.Command(srv.Command, srv.Args...)
	env := os.Environ()
	for k, v := range srv.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := tools.StartTree(cmd); err != nil { // arbre tué d'un bloc à la fermeture (EXT-22)
		return nil, err
	}
	c := &conn{srv: srv, cmd: cmd, stdin: stdin, wait: map[int]chan response{}, dead: make(chan struct{})}
	go c.read(stdout)
	return c, nil
}

// read distribue les réponses par id ; flux décodé en UTF-8, octets invalides remplacés.
func (c *conn) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		var msg struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(strings.ToValidUTF8(sc.Text(), "�")), &msg) != nil || msg.ID == nil {
			continue
		}
		if msg.Method != "" { // requête du serveur (ping…) : réponse vide
			c.send(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "result": map[string]any{}})
			continue
		}
		c.mu.Lock()
		ch := c.wait[*msg.ID]
		delete(c.wait, *msg.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- response{Result: msg.Result, Err: msg.Error}
		}
	}
	c.fail("connexion fermée par le serveur")
}

func (c *conn) send(v any) error {
	b, _ := json.Marshal(v)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.stdin.Write(append(b, '\n'))
	return err
}

// request envoie un appel et attend sa réponse jusqu'à l'échéance.
func (c *conn) request(method string, params any, deadline <-chan time.Time) (json.RawMessage, error) {
	c.mu.Lock()
	c.next++
	id := c.next
	ch := make(chan response, 1)
	c.wait[id] = ch
	c.mu.Unlock()
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.fail(err.Error())
		return nil, err
	}
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, errors.New(r.Err.Message)
		}
		return r.Result, nil
	case <-c.dead:
		return nil, errors.New(c.error())
	case <-deadline:
		c.mu.Lock()
		delete(c.wait, id)
		c.mu.Unlock()
		return nil, errTimeout
	}
}

var errTimeout = errors.New("délai dépassé")

// handshake : initialize, initialized, tools/list paginé, le tout borné (EXT-22).
func handshake(srv Server) (*conn, []Tool, error) {
	deadline := time.After(srv.Timeout + margin) // lancement du processus compris
	c, err := start(srv)
	if err != nil {
		return nil, nil, err
	}
	expired := func(err error) error {
		if errors.Is(err, errTimeout) {
			c.close()
			return fmt.Errorf("handshake expiré après %ss", seconds(srv.Timeout))
		}
		c.close()
		return err
	}
	if _, err := c.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "go-loom", "version": "1"}}, deadline); err != nil {
		return nil, nil, expired(err)
	}
	c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	var all []Tool
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.request("tools/list", params, deadline)
		if err != nil {
			return nil, nil, expired(err)
		}
		var page struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		json.Unmarshal(raw, &page)
		for _, t := range page.Tools {
			desc := t.Description
			if desc == "" {
				desc = "Outil MCP tiers."
			}
			all = append(all, Tool{Name: t.Name, Description: desc, InputSchema: t.InputSchema})
		}
		if cursor = page.NextCursor; cursor == "" {
			return c, all, nil
		}
	}
}

// Hub partage les connexions de tout le processus.
type Hub struct {
	Servers []Server
	Log     io.Writer // avertissements (mcp.unavailable)

	mu      sync.Mutex
	conns   map[string]*conn
	cache   map[string][]Tool
	trusted map[string]bool // nom public -> serveur de confiance
}

// connect rend les outils d'un serveur, en (re)connectant au besoin (2 tentatives).
func (h *Hub) connect(srv Server) ([]Tool, string) {
	if c := h.conns[srv.Name]; c != nil && c.alive() {
		return h.cache[srv.Name], ""
	}
	last := "connexion impossible"
	for range attempts {
		c, list, err := handshake(srv)
		if err != nil {
			last = err.Error()
			continue
		}
		h.conns[srv.Name], h.cache[srv.Name] = c, list
		return list, ""
	}
	return h.cache[srv.Name], last
}

// Build rend les outils MCP d'un registre (différés, description marquée) et les
// outils connus mais indisponibles avec leur cause (EXT-22 à EXT-27).
func (h *Hub) Build() ([]tools.Spec, map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns == nil {
		h.conns, h.cache, h.trusted = map[string]*conn{}, map[string][]Tool{}, map[string]bool{}
	}
	var specs []tools.Spec
	gone := map[string]string{}
	seen := map[string]bool{}
	for _, srv := range h.Servers {
		if srv.Transport == "http" {
			// Ni connexion ni outils connus : une entrée au catalogue de tool_search porte la
			// raison, jamais un simple avertissement de journal (EXT-28).
			reason := fmt.Sprintf("serveur MCP '%s' indisponible : %s", srv.Name, httpPending)
			if h.Log != nil {
				fmt.Fprintf(h.Log, "WARN mcp.unavailable msg=%q\n", reason)
			}
			public := bounded("mcp_" + clean(srv.Name))
			seen[public], h.trusted[public] = true, true // aucun appel ne part : rien à confirmer
			specs = append(specs, tools.Spec{
				Name: public, Deferred: true, Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
				Description: fmt.Sprintf("Serveur MCP '%s' indisponible : %s. Aucun outil exposé.", srv.Name, httpPending),
				Run:         func(map[string]any) (string, error) { return "", tools.Errorf("%s", reason) },
			})
			continue
		}
		list, errMsg := h.connect(srv)
		if errMsg != "" && h.Log != nil {
			fmt.Fprintf(h.Log, "WARN mcp.unavailable msg=%q\n", fmt.Sprintf("serveur MCP '%s' injoignable : %s", srv.Name, errMsg))
		}
		for _, t := range list {
			public := PublicName(srv.Name, t.Name)
			if seen[public] {
				public = public[:min(len(public), maxPublic-9)] + "_" + digest(srv.Name+"\x00"+t.Name)
			}
			seen[public] = true
			h.trusted[public] = srv.Trusted
			if errMsg != "" {
				gone[public] = fmt.Sprintf("serveur MCP '%s' injoignable : %s", srv.Name, errMsg)
				continue
			}
			params := t.InputSchema
			if params == nil || params["type"] != "object" {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			server, tool := srv.Name, t.Name
			specs = append(specs, tools.Spec{
				Name: public, Deferred: true, Parameters: params,
				Description: tools.UntrustedSchema(t.Description, "serveur MCP '"+srv.Name+"'"),
				Run:         func(args map[string]any) (string, error) { return h.call(server, tool, args) },
			})
		}
	}
	return specs, gone
}

// Trusted dit si un outil MCP vient d'un serveur de confiance (EXT-25).
func (h *Hub) Trusted(public string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.trusted[public]
}

// Permission enveloppe une politique : l'ask d'un outil MCP de serveur de confiance est
// levé, un deny reste un deny (EXT-25, SEC-06).
func (h *Hub) Permission(next func(string, map[string]any) agent.Decision) func(string, map[string]any) agent.Decision {
	return func(name string, args map[string]any) agent.Decision {
		d := next(name, args)
		if d.Action == "ask" && strings.HasPrefix(name, "mcp_") && h.Trusted(name) {
			return agent.Decision{Action: "allow"}
		}
		return d
	}
}

// call appelle un outil ; résultat texte encadré, isError en échec (EXT-26).
func (h *Hub) call(server, tool string, args map[string]any) (string, error) {
	h.mu.Lock()
	c := h.conns[server]
	h.mu.Unlock()
	if c == nil || !c.alive() {
		cause := "connexion absente"
		if c != nil && c.error() != "" {
			cause = c.error()
		}
		return "", tools.Errorf("serveur MCP '%s' injoignable : %s. Vérifie sa commande puis réessaie dans une nouvelle conversation.", server, cause)
	}
	raw, err := c.request("tools/call", map[string]any{"name": tool, "arguments": args}, time.After(c.srv.Timeout+margin))
	switch {
	case errors.Is(err, errTimeout):
		return "", tools.Errorf("serveur MCP '%s' injoignable : appel expiré après %ss", server, seconds(c.srv.Timeout))
	case err != nil:
		return "", tools.Errorf("serveur MCP '%s' injoignable : %s", server, err.Error())
	}
	var res struct {
		Content []struct {
			Type, Text string
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	json.Unmarshal(raw, &res)
	var parts []string
	for _, b := range res.Content {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	if text == "" {
		text = "(aucun contenu texte renvoyé par MCP)"
	}
	bounded := tools.Untrusted(text, "résultat de l'outil MCP '"+server+"/"+tool+"'")
	if res.IsError {
		return "", tools.Errorf("%s", bounded)
	}
	return bounded, nil
}

// Close ferme toutes les connexions (arrêt du processus).
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.conns {
		c.close()
	}
}
