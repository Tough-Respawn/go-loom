package config

import (
	"errors"
	"fmt"
	"strings"
)

// MCPServer est une table `[[mcp_servers]]` activée (EXT-21, CFG-11, `loom/config.py:335-360`).
type MCPServer struct {
	Name, Transport, Command string
	Args                     []string
	Env                      map[string]string
	URL                      string            // transport http
	Headers                  map[string]string // transport http
	TimeoutS                 float64           // défaut 10.0, plancher 0.1
	Trusted                  bool              // danger_override = false
}

// parseMCP valide les serveurs MCP ; une faute empêche le démarrage. Un serveur `http`
// activé est gardé : le hub le signale indisponible au catalogue (EXT-28, CFG-11).
func parseMCP(v any) ([]MCPServer, error) {
	list, _ := v.([]map[string]any)
	seen := map[string]bool{}
	var out []MCPServer
	for _, t := range list {
		name := text(t["name"])
		if name == "" {
			return nil, errors.New("mcp_servers: champ 'name' obligatoire")
		}
		if seen[name] {
			return nil, errors.New("mcp_servers: chaque 'name' doit être unique")
		}
		seen[name] = true
		transport := strings.ToLower(strings.TrimSpace(textOr(t["transport"], "stdio")))
		switch {
		case transport != "stdio" && transport != "http":
			return nil, fmt.Errorf("serveur MCP '%s' : transport attendu 'stdio' ou 'http'", name)
		case transport == "stdio" && text(t["command"]) == "":
			return nil, fmt.Errorf("serveur MCP '%s' : champ 'command' obligatoire", name)
		case transport == "http" && text(t["url"]) == "":
			return nil, fmt.Errorf("serveur MCP '%s' : champ 'url' obligatoire", name)
		}
		if !boolOr(t["enabled"], true) {
			continue
		}
		s := MCPServer{Name: name, Transport: transport, Command: text(t["command"]), Args: strs(t["args"]),
			Env: map[string]string{}, URL: text(t["url"]), Headers: map[string]string{}, TimeoutS: 10}
		for k, val := range table(t, "env") {
			s.Env[k] = fmt.Sprint(val)
		}
		for k, val := range table(t, "headers") {
			s.Headers[k] = fmt.Sprint(val)
		}
		switch n := t["timeout_s"].(type) {
		case float64:
			s.TimeoutS = n
		case int64:
			s.TimeoutS = float64(n)
		}
		s.TimeoutS = max(s.TimeoutS, 0.1)
		s.Trusted = t["danger_override"] == false
		out = append(out, s)
	}
	return out, nil
}
