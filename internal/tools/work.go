package tools

import (
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"
)

// Work : mémoire de travail d'une session, persistée par l'appelant dans session.json
// (clés `todos` et `notes`, MEM-06). Absente des sous-agents.
type Work struct {
	Todos []Todo   `json:"todos"`
	Notes []string `json:"notes"`
}

// EditWork applique fn à la mémoire de travail d'une session : la couche web la lit et
// la réécrit dans la conversation sous le verrou de la session (MEM-06).
type EditWork func(fn func(*Work))

// Edit est l'EditWork d'une mémoire tenue en mémoire seule (tests, amorçage).
func (w *Work) Edit(fn func(*Work)) { fn(w) }

// Todo : une tâche du plan (OUT-43).
type Todo struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

var todoMark = map[string]string{"pending": "[ ]", "in_progress": "[~]", "done": "[x]"}

// todoAliases : synonymes acceptés après normalisation (`loom/tools/todo.py:23-30`).
var todoAliases = map[string]any{
	"completed": "done", "complete": "done", "finished": "done", "finish": "done",
	"fini": "done", "termine": "done", "terminé": "done", "ok": "done", "closed": "done",
	"todo": "pending", "to_do": "pending", "not_started": "pending", "new": "pending",
	"a_faire": "pending", "à_faire": "pending", "open": "pending", "backlog": "pending",
	"doing": "in_progress", "wip": "in_progress", "active": "in_progress",
	"started": "in_progress", "en_cours": "in_progress", "progress": "in_progress",
}

func renderTodos(items []Todo) string {
	if len(items) == 0 {
		return "(aucune tâche)"
	}
	done := 0
	for _, t := range items {
		if t.Status == "done" {
			done++
		}
	}
	lines := []string{fmt.Sprintf("Plan (%d/%d fait) :", done, len(items))}
	for _, t := range items {
		lines = append(lines, todoMark[t.Status]+" "+t.Content)
	}
	return strings.Join(lines, "\n")
}

// ManageTodos rend l'outil manage_todos (OUT-43) : remplace le plan en entier.
func ManageTodos(edit EditWork) Spec {
	return Spec{
		Name: "manage_todos",
		Description: "Your plan for a multi-step request: post it, then re-emit the FULL list " +
			"at every progress step with statuses updated — in_progress BEFORE " +
			"starting a step, done once verified. External memory: it keeps track, " +
			"not your head.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"todos": map[string]any{
					"type":        "array",
					"description": "The FULL, up-to-date task list.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"content": map[string]any{"type": "string", "description": "Task label."},
							"status": map[string]any{
								"type":        "string",
								"enum":        []any{"pending", "in_progress", "done"},
								"description": "Task status.",
							},
						},
						"required": []any{"content", "status"},
					},
				},
			},
			"required": []any{"todos"},
		},
		Run: func(args map[string]any) (string, error) {
			todos, ok := args["todos"].([]any)
			if !ok {
				return "", Errorf("argument 'todos' : une liste de tâches est attendue")
			}
			if len(todos) > 30 {
				return "", Errorf("trop de tâches (%d) : garde un plan court (<= 30)", len(todos))
			}
			clean := []Todo{}
			for _, raw := range todos {
				item, ok := raw.(map[string]any)
				if !ok {
					return "", Errorf("chaque tâche doit être un objet {content, status}")
				}
				content := strArg(item, "content")
				if content == "" {
					return "", Errorf("chaque tâche doit avoir un 'content' non vide")
				}
				status := strArg(item, "status")
				if status == "" {
					status = "pending"
				}
				status, _ = coerceEnum(status, []any{"pending", "in_progress", "done"}, todoAliases).(string)
				if todoMark[status] == "" {
					return "", Errorf("statut invalide '%s' : pending | in_progress | done", status)
				}
				clean = append(clean, Todo{content, status})
			}
			edit(func(w *Work) { w.Todos = clean })
			return renderTodos(clean), nil
		},
	}
}

func renderNotes(notes []string) string {
	if len(notes) == 0 {
		return "(aucune note)"
	}
	lines := []string{fmt.Sprintf("Notes (%d) :", len(notes))}
	for i, n := range notes {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, n))
	}
	return strings.Join(lines, "\n")
}

// truthy : bool() de Python.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	f, _, ok := number(v)
	return !ok || f != 0
}

// AppendOnlyNotes restreint write_note à l'ajout : l'ouvrier écrit dans les notes de la
// session parente et ne doit jamais les effacer (EXT-30) ; replace sort du schéma.
func AppendOnlyNotes(s Spec) Spec {
	params := maps.Clone(s.Parameters)
	props := maps.Clone(params["properties"].(map[string]any))
	delete(props, "replace")
	params["properties"] = props
	s.Parameters = params
	s.Description = strings.Replace(s.Description, " replace=true starts clean.", " Appends only (the notes belong to the parent session).", 1)
	run := s.Run
	s.Run = func(args map[string]any) (string, error) {
		if truthy(args["replace"]) {
			return "", Errorf("sous-agent : tu ajoutes aux notes de la session, tu ne peux pas les remplacer. Réémets sans replace")
		}
		return run(args)
	}
	return s
}

// WriteNote rend l'outil write_note (OUT-44).
func WriteNote(edit EditWork) Spec {
	return Spec{
		Name: "write_note",
		Description: "Saves a durable session note (paths, key values, decisions, progress). " +
			"Tool results get cleared when the context fills — notes survive: record " +
			"the datum the moment you get it, re-read with read_note. A SUMMARY, not " +
			"a file dump. replace=true starts clean.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"note": map[string]any{"type": "string", "description": "The note content (concise summary)."},
				"replace": map[string]any{
					"type": "boolean",
					"description": "If true, clears the existing notes and starts from this one. " +
						"Default false (appends).",
				},
			},
			"required": []any{"note"},
		},
		Run: func(args map[string]any) (string, error) {
			note := strArg(args, "note")
			if note == "" {
				return "", Errorf("argument 'note' : un texte non vide est attendu")
			}
			if n := len([]rune(note)); n > 4000 {
				return "", Errorf("note trop longue (%d car., max 4000) : "+
					"résume l'essentiel (chemins, valeurs, décisions), pas le contenu brut", n)
			}
			var out string
			var err error
			edit(func(w *Work) {
				switch {
				case truthy(args["replace"]):
					w.Notes = []string{note}
				case len(w.Notes) >= 50:
					err = Errorf("trop de notes (%d, max 50) : "+
						"relis-les (read_note) et réécris une synthèse avec replace=true", len(w.Notes))
					return
				default:
					w.Notes = append(w.Notes, note)
				}
				out = renderNotes(w.Notes)
			})
			return out, err
		},
	}
}

// ReadNote rend l'outil read_note (OUT-44).
func ReadNote(edit EditWork) Spec {
	return Spec{
		Name: "read_note",
		Description: "Re-reads your session notes (durable memory written with write_note). " +
			"A reflex to have when you pick the thread back up or suspect you've " +
			"forgotten something: your notes survive context purging, tool results " +
			"don't. Cheaper than re-reading a file.",
		Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
		Run: func(map[string]any) (out string, err error) {
			edit(func(w *Work) { out = renderNotes(w.Notes) })
			return out, nil
		},
	}
}

// pyIntArg : int() de Python sur un argument (entier, flottant tronqué, chaîne).
func pyIntArg(v any) (int64, error) {
	if s, ok := v.(string); ok {
		i, err := strconv.ParseInt(trimPy(s), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid literal for int() with base 10: %s", pyStrRepr(s))
		}
		return i, nil
	}
	if b, ok := v.(bool); ok {
		if b {
			return 1, nil
		}
		return 0, nil
	}
	f, _, ok := number(v)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("int() argument must be a string or a real number")
	}
	return int64(f), nil
}

func civil(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func dayLine(t time.Time) string { return t.Weekday().String() + " " + t.Format("2006-01-02") }

// CurrentDate rend l'outil current_date (OUT-42) ; now = horloge (time.Now hors tests).
func CurrentDate(now func() time.Time) Spec {
	return Spec{
		Name: "current_date",
		Description: "Returns the REAL current date and local time — call it before answering " +
			"anything involving today or a relative date; NEVER guess dates from " +
			"training data. `plus_days` gives the date N days away; `until` counts " +
			"days to a YYYY-MM-DD.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"plus_days": map[string]any{"type": "integer", "description": "Date N days from today (negative = past)."},
				"until":     map[string]any{"type": "string", "description": "Count days from today to this YYYY-MM-DD."},
			},
		},
		Run: func(args map[string]any) (string, error) {
			t := now()
			today := civil(t)
			_, week := today.ISOWeek()
			lines := []string{
				fmt.Sprintf("Now: %s, %s (local time, ISO week %d)", dayLine(today), t.Format("15:04"), week),
				fmt.Sprintf("Yesterday: %s | Tomorrow: %s", today.AddDate(0, 0, -1).Format("2006-01-02"), today.AddDate(0, 0, 1).Format("2006-01-02")),
			}
			if v := args["plus_days"]; v != nil {
				n, err := pyIntArg(v)
				if err == nil && (n > 999999999 || n < -999999999) {
					err = fmt.Errorf("days=%d; must have magnitude <= 999999999", n)
				}
				target := today.AddDate(0, 0, int(n))
				if err == nil && (target.Year() < 1 || target.Year() > 9999) {
					err = fmt.Errorf("date value out of range")
				}
				if err != nil {
					return "", Errorf("plus_days invalide : %s", err)
				}
				lines = append(lines, fmt.Sprintf("Today %+d day(s) = %s", n, dayLine(target)))
			}
			if raw, _ := args["until"].(string); raw != "" {
				s := trimPy(raw)
				target, err := time.Parse("2006-01-02", s)
				if err != nil {
					target, err = time.Parse("20060102", s)
				}
				if err != nil {
					return "", Errorf("`until` invalide : %s (format attendu YYYY-MM-DD)", pyStrRepr(raw))
				}
				days := int(target.Sub(today).Hours() / 24)
				lines = append(lines, fmt.Sprintf("From today until %s = %d day(s)", dayLine(target), days))
			}
			return strings.Join(lines, "\n"), nil
		},
	}
}
