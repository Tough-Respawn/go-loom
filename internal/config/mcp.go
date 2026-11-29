package config

import (
	"errors"
	"fmt"
)

// MCPServer est une table `[[mcp_servers]]` activée (EXT-21, `loom/config.py:335-345`).
type MCPServer struct {
	Name, Command string
	Args          []string
	Env           map[string]string
	TimeoutS      float64 // défaut 10.0, plancher 0.1
	Trusted       bool    // danger_override = false
}

// parseMCP valide les serveurs MCP ; une faute empêche le démarrage. Le transport
// `http` est refusé tant qu'il n'est pas porté (EXT-28 : jamais un simple avertissement).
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
		transport := textOr(t["transport"], "stdio")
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
		if transport == "http" {
			return nil, fmt.Errorf("serveur MCP '%s' : transport 'http' pas encore disponible dans go-loom (utilise stdio ou enabled = false)", name)
		}
		s := MCPServer{Name: name, Command: text(t["command"]), Args: strs(t["args"]), Env: map[string]string{}, TimeoutS: 10}
		for k, val := range table(t, "env") {
			s.Env[k] = fmt.Sprint(val)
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
