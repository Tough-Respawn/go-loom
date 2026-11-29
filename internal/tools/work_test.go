package tools

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCurrentDate(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 11, 29, 10, 30, 0, 0, time.Local) }
	r := NewRegistry(CurrentDate(now))
	head := "Now: Sunday 2026-11-29, 10:30 (local time, ISO week 48)\nYesterday: 2026-11-28 | Tomorrow: 2026-11-30"
	cases := map[string]map[string]any{
		head + "\nToday -3 day(s) = Thursday 2026-11-26\nFrom today until Friday 2026-12-25 = 26 day(s)": {"plus_days": -3, "until": "2026-12-25"},
		head + "\nToday +40 day(s) = Friday 2027-01-08":                                                  {"plus_days": "40"},
		head: {},
		"erreur: plus_days invalide : invalid literal for int() with base 10: 'x'":       {"plus_days": "x"},
		"erreur: `until` invalide : '2026-13-01' (format attendu YYYY-MM-DD)":            {"until": "2026-13-01"},
		"erreur: plus_days invalide : days=1000000000; must have magnitude <= 999999999": {"plus_days": 1000000000},
	}
	for want, args := range cases {
		if got := r.Run("current_date", args); got != want {
			t.Errorf("%v:\n got %q\nwant %q", args, got, want)
		}
	}
}

func TestManageTodos(t *testing.T) {
	w := &Work{}
	r := NewRegistry(ManageTodos(w.Edit))
	got := r.Run("manage_todos", map[string]any{"todos": []any{
		map[string]any{"content": "A", "status": "completed"},
		map[string]any{"content": " B ", "status": "wip"},
		map[string]any{"content": "C", "status": "À faire"},
	}})
	if got != "Plan (1/3 fait) :\n[x] A\n[~] B\n[ ] C" {
		t.Fatalf("got %q", got)
	}
	// Persisté dans session.json (clé `todos`, MEM-06) : forme stable.
	b, _ := json.Marshal(w.Todos)
	if string(b) != `[{"content":"A","status":"done"},{"content":"B","status":"in_progress"},{"content":"C","status":"pending"}]` {
		t.Fatalf("json : %s", b)
	}
	many := make([]any, 31)
	for i := range many {
		many[i] = map[string]any{"content": "x", "status": "pending"}
	}
	cases := map[string]any{
		"(aucune tâche)": []any{},
		"erreur: trop de tâches (31) : garde un plan court (<= 30)":       many,
		"erreur: chaque tâche doit être un objet {content, status}":       []any{"x"},
		"erreur: chaque tâche doit avoir un 'content' non vide":           []any{map[string]any{"content": " "}},
		"erreur: statut invalide 'bloqué' : pending | in_progress | done": []any{map[string]any{"content": "a", "status": "bloqué"}},
		"Plan (0/1 fait) :\n[ ] a":                                        []any{map[string]any{"content": "a"}},
	}
	for want, todos := range cases {
		if got := r.Run("manage_todos", map[string]any{"todos": todos}); got != want {
			t.Errorf("%v:\n got %q\nwant %q", todos, got, want)
		}
	}
}

// EXT-30 : un ouvrier écrit dans les notes de la session parente en ajout seul ; il ne
// peut pas les remplacer (replace absent du schéma et refusé).
func TestAppendOnlyNotes(t *testing.T) {
	w := &Work{Notes: []string{"a", "b"}}
	s := AppendOnlyNotes(WriteNote(w.Edit))
	if _, ok := s.Parameters["properties"].(map[string]any)["replace"]; ok {
		t.Fatal("replace encore dans le schéma de l'ouvrier")
	}
	if _, ok := WriteNote(w.Edit).Parameters["properties"].(map[string]any)["replace"]; !ok {
		t.Fatal("schéma du fil principal modifié")
	}
	if _, err := s.Run(map[string]any{"note": "seule", "replace": true}); err == nil || len(w.Notes) != 2 {
		t.Fatalf("replace accepté : err=%v notes=%v", err, w.Notes)
	}
	if out, err := s.Run(map[string]any{"note": "c"}); err != nil || len(w.Notes) != 3 {
		t.Fatalf("ajout : %q %v", out, err)
	}
}

func TestNotes(t *testing.T) {
	w := &Work{}
	r := NewRegistry(WriteNote(w.Edit), ReadNote(w.Edit))
	if got := r.Run("read_note", map[string]any{}); got != "(aucune note)" {
		t.Fatalf("vide : %q", got)
	}
	r.Run("write_note", map[string]any{"note": "port=8765"})
	if got := r.Run("read_note", map[string]any{}); got != "Notes (1) :\n1. port=8765" {
		t.Fatalf("got %q", got)
	}
	if got := r.Run("write_note", map[string]any{"note": "b"}); got != "Notes (2) :\n1. port=8765\n2. b" {
		t.Fatalf("ajout : %q", got)
	}
	if got := r.Run("write_note", map[string]any{"note": "synthèse", "replace": "true"}); got != "Notes (1) :\n1. synthèse" {
		t.Fatalf("replace : %q", got)
	}
	long := strings.Repeat("é", 4001)
	if got := r.Run("write_note", map[string]any{"note": long}); got != "erreur: note trop longue (4001 car., max 4000) : résume l'essentiel (chemins, valeurs, décisions), pas le contenu brut" {
		t.Fatalf("longue : %q", got)
	}
	for i := 0; i < 49; i++ {
		r.Run("write_note", map[string]any{"note": "n"})
	}
	if got := r.Run("write_note", map[string]any{"note": "de trop"}); got != "erreur: trop de notes (50, max 50) : relis-les (read_note) et réécris une synthèse avec replace=true" {
		t.Fatalf("plafond : %q", got)
	}
}
