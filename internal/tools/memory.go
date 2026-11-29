package tools

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/memory"
)

// IdentityPaths : fichiers d'identité ([memory] memory_md_path, user_path, soul_path).
type IdentityPaths struct{ Memory, User, Soul string }

// Remember rend l'outil remember (OUT-45).
func Remember(store *memory.Store, paths IdentityPaths) Spec {
	return Spec{
		Name: "remember",
		Description: "Banks a durable, high-value fact into persistent memory (survives the " +
			"session). kind: episodic (lesson, retrieved via recall) | memory " +
			"(project/environment fact) | profile (user) | soul (your persona). " +
			"Write the dense LESSON, not the raw log.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string", "description": "The fact to memorize (dense summary)."},
				"kind": map[string]any{
					"type": "string",
					"enum": []any{"episodic", "memory", "profile", "soul"},
					"x_aliases": map[string]any{
						"fact": "memory", "note": "memory", "general": "memory", "info": "memory",
						"user": "profile", "persona": "soul", "identity": "soul", "self": "soul",
						"lesson": "episodic", "observation": "episodic", "event": "episodic", "episode": "episodic",
					},
					"description": "Where to file it: episodic (store) | memory | profile | soul.",
				},
			},
			"required": []any{"text"},
		},
		Run: func(args map[string]any) (string, error) {
			text := strArg(args, "text")
			if text == "" {
				return "", Errorf("argument 'text' : un contenu non vide est attendu")
			}
			kind := strings.ToLower(strArg(args, "kind"))
			if kind == "" {
				kind = "episodic"
			}
			path := map[string]string{"memory": paths.Memory, "profile": paths.User, "soul": paths.Soul}[kind]
			switch {
			case kind == "episodic":
				store.Remember(text, "episodic", "remember")
				return "mémorisé (épisode cherchable via recall).", nil
			case path == "":
				return "", Errorf("kind invalide : attendu 'episodic' | 'memory' | 'profile' | 'soul'.")
			}
			if err := memory.AppendUnique(path, text); err != nil {
				return "", err
			}
			return fmt.Sprintf("consigné dans %s (mémoire durable always-on).", kind), nil
		},
	}
}

// Summarizer condense les souvenirs rappelés ; "" ou une erreur = rendu brut.
type Summarizer func(query string, hits []memory.Hit) (string, error)

// Recall rend l'outil recall (OUT-45). summarize : nil = rendu brut toujours (session
// privée, ou `[memory] recall_summarize = false`) ; sinon appliqué à partir de
// threshold résultats.
func Recall(store *memory.Store, summarize Summarizer, threshold int) Spec {
	return Spec{
		Name: "recall",
		Description: "Queries your persistent memory (episodes from past sessions) via full-text " +
			"search. Use it when a task feels familiar: you may have a memorized lesson " +
			"or procedure. Argument: query (keywords).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Keywords for what you are looking for."},
				"k":     map[string]any{"type": "integer", "description": "Number of memories (default 5, max 10)."},
			},
			"required": []any{"query"},
		},
		Run: func(args map[string]any) (string, error) {
			query := strArg(args, "query")
			if query == "" {
				return "", Errorf("argument 'query' : décris ce que tu cherches en mémoire")
			}
			k := int64(5)
			if truthy(args["k"]) {
				n, err := pyIntArg(args["k"])
				if err != nil {
					return "", err
				}
				k = n
			}
			hits := store.Recall(query, int(max(1, min(k, 10))))
			if len(hits) == 0 {
				return "(aucun souvenir pertinent)", nil
			}
			if summarize != nil && len(hits) >= threshold {
				// Un résumeur peut rendre du vide (vécu 2026-08-10) ou échouer : repli brut.
				if s, err := summarize(query, hits); err == nil && strings.TrimFunc(s, unicode.IsSpace) != "" {
					return s, nil
				}
			}
			var out []string
			total := 0
			for _, h := range hits {
				line := "- " + h.Text
				if h.Source != "" {
					line += "  [" + h.Source + "]"
				}
				n := len([]rune(line))
				if total+n > 1500 {
					break
				}
				out = append(out, line)
				total += n
			}
			return "Souvenirs pertinents :\n" + strings.Join(out, "\n"), nil
		},
	}
}

// RecallSummarizer rend le résumeur de Loom (`loom/web/__main__.py:80-100`) : un appel
// modèle de 300 jetons, sans outils. extra : champs du corps qui coupent le thinking
// du modèle choisi (dépend du modèle).
func RecallSummarizer(client *llm.Client, model string, extra map[string]any) Summarizer {
	return func(query string, hits []memory.Hit) (string, error) {
		lines := make([]string, len(hits))
		for i, h := range hits {
			lines[i] = "- " + h.Text
		}
		prompt := "Question : " + query + "\n\nSouvenirs bruts :\n" + strings.Join(lines, "\n") + "\n\n" +
			"Condense ces souvenirs en une synthèse dense et fidèle (3-5 lignes max), " +
			"centrée sur la question. Cite les faits utiles, ignore le bruit."
		res, err := client.Stream(context.Background(), llm.Request{
			Model: model, MaxTokens: 300, Extra: extra,
			Messages: []map[string]any{
				{"role": "system", "content": "Tu condenses des souvenirs en une note dense."},
				{"role": "user", "content": prompt},
			},
		}, nil)
		if err != nil {
			return "", err
		}
		if out := strings.TrimFunc(res.Text, unicode.IsSpace); out != "" {
			return "Synthèse mémoire :\n" + out, nil
		}
		return "", nil
	}
}
