package config

import "strings"

// Provider : un fournisseur OpenAI-compatible du catalogue intégré (UI-61). Sans clé
// collée, sa clé vient de la variable KeyEnv, et ne part que vers BaseURL.
type Provider struct {
	ID, Label, BaseURL, KeyEnv string
}

// Providers : adresses et variables relevées sur la documentation officielle de chaque
// fournisseur le 2026-12-21. Une adresse par fournisseur : la clé se retrouve par
// l'adresse, deux entrées ne la partagent pas. Absent, faute d'adresse fixe documentée :
// Alibaba Model Studio (adresse propre à chaque espace de travail).
var Providers = []Provider{
	{"openai", "OpenAI", "https://api.openai.com/v1", "OPENAI_API_KEY"},
	{"anthropic", "Anthropic", "https://api.anthropic.com/v1", "ANTHROPIC_API_KEY"},
	{"gemini", "Google Gemini", "https://generativelanguage.googleapis.com/v1beta/openai", "GEMINI_API_KEY"},
	{"mistral", "Mistral", "https://api.mistral.ai/v1", "MISTRAL_API_KEY"},
	{"deepseek", "DeepSeek", "https://api.deepseek.com", "DEEPSEEK_API_KEY"},
	{"qwen-token-plan", "Qwen Token Plan (équipe)", "https://token-plan.maas.qwencloudapi.com/compatible-mode/v1", "QWENCLOUD_TOKEN_PLAN_TEAM_API_KEY"},
	{"moonshot", "Kimi (Moonshot)", "https://api.moonshot.ai/v1", "MOONSHOT_API_KEY"},
	{"xai", "xAI (Grok)", "https://api.grok.com/v1", "XAI_API_KEY"},
	{"groq", "Groq", "https://api.groq.com/openai/v1", "GROQ_API_KEY"},
	{"openrouter", "OpenRouter", "https://openrouter.ai/api/v1", "OPENROUTER_API_KEY"},
}

// ProviderAt rend le fournisseur dont l'adresse est base (espaces et `/` finaux ignorés).
func ProviderAt(base string) (Provider, bool) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	for _, p := range Providers {
		if base != "" && strings.TrimRight(p.BaseURL, "/") == base {
			return p, true
		}
	}
	return Provider{}, false
}
