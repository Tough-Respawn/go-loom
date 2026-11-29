// Package web sert l'interface et l'API HTTP (07-api-web.md).
package web

import (
	"context"
	"io"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/skills"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// Model est un modèle du catalogue, prêt à interroger.
type Model struct {
	ID        string         // id affiché (nom du dossier du modèle)
	Name      string         // id côté fournisseur (champ "model" du corps de requête)
	Client    *llm.Client    // client OpenAI-compatible configuré
	MaxTokens int            // 0 = aucun plafond envoyé
	Strong    bool           // palier fort : prompt allégé (CTX-14)
	Extra     map[string]any // extra_body (modèles locaux, AGT-01)
	Local     bool           // servi sur la machine : verrou machine (WEB-23), titre sur slot annexe
	Vision    bool           // reçoit les images jointes en ligne (WEB-14)
	Slots     int            // slots du serveur local ; 2 ou plus = slot annexe 1 (AGT-35, MEM-03)
	Context   int            // fenêtre déclarée, dénominateur de la jauge (totals)
	// ThinkingParam : distant qui accepte chat_template_kwargs (enable_thinking_param, MOD-33).
	ThinkingParam bool
	// Prix en dollars par million de tokens (totals.cost_usd) ; cache nul = prix d'entrée.
	PriceIn, PriceOut, PriceCached float64
}

// ToolEnv est ce que les outils d'une session doivent connaître pour un tour.
type ToolEnv struct {
	SessionID string
	Workspace string   // dossier de travail courant de la session
	Scratch   string   // bac à sable de la session
	Active    []string // outils actifs de la session, dans l'ordre d'annonce
	Private   bool     // session privée : outils sortants retirés (SEC-21 à SEC-24)
	Vision    bool     // le modèle du tour voit les images : read_image armé (OUT-20)
	// Skills de la session (use_skill ne voit que les actifs, overrides appliqués, EXT-04).
	DisabledSkills []string
	SkillOverrides map[string]string
	Model          string // id du modèle du tour : repli final de la délégation (MOD-38)
	// Work : todos et notes de la session, lus et écrits dans session.json (MEM-06) ;
	// nil hors d'un tour (amorçage du cache : schémas seulement).
	Work tools.EditWork
}

// Options configure le serveur.
type Options struct {
	Models       []Model                       // catalogue ; le premier sert de repli
	DefaultModel string                        // id ; vide = premier du catalogue
	NewTools     func(ToolEnv) *tools.Registry // outils armés pour un tour
	Available    []string                      // outils proposés par /tools ; vide = Enabled
	Enabled      []string                      // outils actifs d'une session neuve ([tools] enabled)
	PromptLocal  string                        // prompt de base d'un modèle non fort (copié dans la session)
	PromptStrong string                        // prompt de base d'un modèle fort
	SystemBlock  string                        // bloc Système (OS et shell) partagé avec run_shell
	MaxIters     int                           // filet anti-emballement (AGT-05)
	Log          io.Writer                     // traces côté serveur (WEB-12)

	SessionsDir string // racine des sessions, `var/sessions` (WEB-35)
	Workspace   string // racine de travail : défaut des sessions, adoption par nom (WEB-15)

	// Skills rend le catalogue des skills actifs pour le prompt ; SkillNames, tous les
	// noms connus (/skills). Nil : aucun skill.
	Skills     func(disabled []string, overrides map[string]string) string
	SkillNames func() []string
	SkillStore *skills.Store // routes /skill* (WEB-57) ; nil = aucune

	// Identité (CTX-16, MEM-01) et fiche projet (CTX-17). Budgets, réflexion et KeepRecent :
	// valeurs de départ, relues à chaud après chaque rechargement de la config (WEB-56).
	IdentitySoul, IdentityUser, IdentityMemory string
	IdentityMaxTokens, ProjectMaxTokens        int
	KeepRecent                                 int // messages intacts au résumé (CTX-08) ; 0 = 6

	// Réflexion post-tour (MEM-03, MEM-04). Remember écrit un épisode dans la mémoire
	// épisodique (MEM-02) ; nil : épisodes ignorés.
	Reflect           bool
	ReflectMinActions int
	ReflectPrompt     string
	LearnedSkillsDir  string
	Remember          func(text, source string) error

	NotesCap       int           // file de notes par session (WEB-24), défaut 10
	InterruptWait  time.Duration // attente du verrou après STOP (WEB-25), défaut 15 s
	ConfirmTimeout time.Duration // délai d'une confirmation d'outil (WEB-18), défaut 300 s

	// Ensure démarre ou bascule le serveur local du modèle avant un tour (WEB-13) ;
	// chaque notice devient un événement `notice`. nil : rien n'est démarré.
	Ensure func(ctx context.Context, modelID string, notice func(text string)) error
	// PickFolder ouvre le sélecteur de dossier natif et rend le chemin choisi, "" sur
	// annulation (WEB-58) ; nil : celui de l'OS.
	PickFolder func(ctx context.Context) (string, error)
	// Permission décide chaque appel d'outil (SEC-02) ; nil : tout est permis.
	Permission func(name string, args map[string]any) agent.Decision
	// Admin branche les routes des modèles et de la machine (WEB-47 à WEB-52, models.go) ;
	// nil : routes absentes.
	Admin *Admin
	// StayAwake empêche la veille pendant un tour et rend la fonction qui la libère (MOD-47).
	StayAwake func() (release func())
	// MonitorEvents vide les événements monitor en attente d'une session (AGT-31).
	MonitorEvents func(sessionID string) []agent.MonitorEvent
	// Media : modèles image et vidéo (WEB-21, MOD-39 à MOD-44) ; nil = aucun.
	Media *MediaOptions

	// Points d'accroche d'autres domaines ; nil = sans effet.
	StopMonitors    func(sessionID string) // arrête les moniteurs d'une session (reset, suppression)
	CancelSubagents func(sessionID string) // STOP : annule les sous-agents de la session
	// CancelSubagent demande l'arrêt d'un seul sous-agent (WEB-27) : "cancelling" ou "unknown".
	CancelSubagent func(sessionID, agentID string) string
	// Compact réduit l'historique sans appel modèle (CTX-11) ; rend les messages et les
	// tokens libérés estimés.
	Compact func(messages []map[string]any, system string, targetChars int) ([]map[string]any, int)

	SoulOptions  // Âme (ame.go)
	CacheOptions // cache KV local et maintien au chaud (cache.go)
}
