package session

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var isoRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\+00:00$`)

func newStore(t *testing.T) *Store {
	t.Helper()
	return &Store{Root: filepath.Join(t.TempDir(), "var", "sessions")}
}

// WEB-35, MEM-05, MEM-06 : dossier de 12 hex, session.json aux clés attendues.
func TestCreateWritesSessionJSON(t *testing.T) {
	st := newStore(t)
	c := NewConversation()
	c.SystemPrompt, c.Model, c.ActiveTools = "BASE", "m", []string{"read_file"}
	s, err := st.Create("C:/p", "", c)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidID(s.ID) || s.Title != "Nouvelle session" {
		t.Fatalf("session : %+v", s)
	}
	raw, err := os.ReadFile(filepath.Join(st.Root, s.ID, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("\n  \"title\": \"Nouvelle session\"")) {
		t.Fatalf("JSON non indenté de 2 : %s", raw)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "title", "workspace", "created_at", "updated_at", "conversation"} {
		if _, ok := top[k]; !ok {
			t.Errorf("clé %s absente", k)
		}
	}
	if !isoRe.MatchString(top["updated_at"].(string)) {
		t.Errorf("updated_at : %v", top["updated_at"])
	}
	conv := top["conversation"].(map[string]any)
	for _, k := range []string{"system_prompt", "messages", "active_tools", "deferred_loaded", "model", "thinking",
		"local_only", "todos", "notes", "goal", "wizard", "frozen_prompt", "disabled_skills", "skill_overrides",
		"tokens_in", "tokens_out", "tokens_cached", "cost_usd", "api_calls", "context_tokens"} {
		if _, ok := conv[k]; !ok {
			t.Errorf("conversation.%s absente", k)
		}
	}
	if conv["thinking"] != true || conv["local_only"] != false || conv["frozen_prompt"] != nil {
		t.Errorf("défauts : %v", conv)
	}
	if m, ok := conv["messages"].([]any); !ok || len(m) != 0 {
		t.Errorf("messages doit valoir [] : %v", conv["messages"])
	}
	if st.Active() != s.ID {
		t.Errorf("créer doit focaliser : %q", st.Active())
	}
}

// MEM-06 : lecture tolérante d'un session.json minimal ; le dossier fait foi pour l'id.
func TestLoadTolerant(t *testing.T) {
	st := newStore(t)
	id := "0123456789ab"
	os.MkdirAll(filepath.Join(st.Root, id), 0o755)
	os.WriteFile(filepath.Join(st.Root, id, "session.json"), []byte(`{"id": "ffffffffffff"}`), 0o644)
	s := st.Load(id)
	if s == nil {
		t.Fatal("session non chargée")
	}
	if s.ID != id || !s.Conv.Thinking || s.Conv.LocalOnly || s.Conv.TokensIn != 0 || s.Conv.Messages == nil {
		t.Fatalf("défauts : %+v", s.Conv)
	}
	if list := st.List(); len(list) != 1 || list[0].ID != id {
		t.Fatalf("liste : %+v", list)
	}
}

// MEM-05 : un id non conforme n'atteint jamais le disque.
func TestInvalidIDsRejected(t *testing.T) {
	st := newStore(t)
	outside := filepath.Join(filepath.Dir(st.Root), "x")
	os.MkdirAll(outside, 0o755)
	os.WriteFile(filepath.Join(outside, "session.json"), []byte(`{"id":"x"}`), 0o644)
	for _, id := range []string{"../x", "", "ABCDEF012345", "0123456789abc", `..\x`} {
		if st.Load(id) != nil {
			t.Errorf("Load(%q) a lu hors racine", id)
		}
		st.Delete(id)
		if len(st.Timeline(id)) != 0 {
			t.Errorf("Timeline(%q)", id)
		}
		if _, err := st.Export(id); err == nil {
			t.Errorf("Export(%q) accepté", id)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("dossier hors racine supprimé")
	}
}

// MEM-07 : journal en ajout seul, ligne tronquée ignorée, effacé par ClearTimeline.
func TestTimeline(t *testing.T) {
	st := newStore(t)
	s, _ := st.Create(".", "", Conversation{})
	st.Append(s.ID, "user", map[string]any{"content": "é <a>"})
	st.Append(s.ID, "text", map[string]any{"text": "ok"})
	f, _ := os.OpenFile(filepath.Join(st.Root, s.ID, "timeline.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"event": "text", "da`)
	f.Close()
	raw, _ := os.ReadFile(filepath.Join(st.Root, s.ID, "timeline.jsonl"))
	if !strings.Contains(string(raw), `"é <a>"`) {
		t.Fatalf("échappement : %s", raw)
	}
	evs := st.Timeline(s.ID)
	if len(evs) != 2 || evs[0].Event != "user" || evs[1].Data["text"] != "ok" {
		t.Fatalf("relecture : %+v", evs)
	}
	st.ClearTimeline(s.ID)
	if _, err := os.Stat(filepath.Join(st.Root, s.ID, "timeline.jsonl")); !os.IsNotExist(err) {
		t.Fatal("timeline non effacée")
	}
}

// Sous Windows, une sauvegarde pendant qu'un autre lit session.json ne doit pas se
// perdre (constaté au banc e2e : rename refusé, titre jamais écrit).
// Sous Windows, ouvrir session.json pendant son remplacement échoue un instant : la
// session ne doit pas disparaître de Load ni de la liste (constaté au banc web).
func TestLoadWhileSaving(t *testing.T) {
	st := newStore(t)
	s, _ := st.Create(".", "", NewConversation())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			st.Save(s)
		}
	}()
	for i := 0; i < 300; i++ {
		if st.Load(s.ID) == nil {
			t.Fatalf("lecture %d : session absente pendant une sauvegarde", i)
		}
	}
	<-done
}

func TestSaveWhileReading(t *testing.T) {
	st := newStore(t)
	s, _ := st.Create(".", "", NewConversation())
	path := filepath.Join(st.Root, s.ID, "session.json")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 300; i++ {
			os.ReadFile(path)
		}
	}()
	for i := 0; i < 100; i++ {
		s.Title = "t" + strconv.Itoa(i)
		if err := st.Save(s); err != nil {
			t.Fatalf("sauvegarde %d : %v", i, err)
		}
	}
	<-done
	if st.Load(s.ID).Title != "t99" {
		t.Fatal("dernière sauvegarde perdue")
	}
}

// MEM-09 : reset garde id, titre, dossier, modèle, outils, thinking.
func TestReset(t *testing.T) {
	c := Conversation{Messages: []map[string]any{{"role": "user", "content": "x"}}, Model: "m", ActiveTools: []string{"a"},
		Thinking: false, Goal: "g", TokensIn: 9, FrozenPrompt: &Frozen{Text: "t"}, Todos: []any{1}, Notes: []any{"n"}}
	c.Reset()
	if len(c.Messages) != 0 || c.Goal != "" || c.TokensIn != 0 || c.FrozenPrompt != nil || len(c.Todos) != 0 ||
		len(c.Notes) != 0 || c.Model != "m" || len(c.ActiveTools) != 1 || c.Thinking {
		t.Fatalf("reset : %+v", c)
	}
}

// WEB-36, MEM-08 : export exact, puis import sous un id neuf.
func TestExportImport(t *testing.T) {
	st := newStore(t)
	s, _ := st.Create(".", "Mon budget 2027 !", Conversation{Model: "m", Messages: []map[string]any{{"role": "user", "content": "x"}}})
	st.Save(s)
	st.Append(s.ID, "user", map[string]any{"content": "x"})
	st.Append(s.ID, "tool_call", map[string]any{"id": "c1", "name": "read_file"})
	st.Append(s.ID, "tool_result", map[string]any{"id": "c1", "name": "read_file", "ok": true, "in_full": "a.txt", "out_full": "con```tenu"})
	st.Append(s.ID, "text", map[string]any{"text": "ok"})
	os.WriteFile(filepath.Join(st.Root, s.ID, "debug.log"), []byte("secret"), 0o644)
	data, err := st.Export(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range z.File {
		names = append(names, f.Name)
		if f.Method != zip.Deflate {
			t.Errorf("%s non compressé", f.Name)
		}
	}
	if strings.Join(names, ",") != "loom-session.json,session.json,timeline.jsonl,journal.md" {
		t.Fatalf("membres : %v", names)
	}
	if Slug("Mon budget 2027 !") != "Mon-budget-2027" || Slug("...") != "session" {
		t.Fatalf("slug : %q", Slug("Mon budget 2027 !"))
	}

	imp, err := st.Import(data, func(string) bool { return false }, "defaut")
	if err != nil {
		t.Fatal(err)
	}
	if imp.ID == s.ID || imp.Conv.Model != "defaut" || len(imp.Conv.Messages) != 1 || st.Active() != imp.ID {
		t.Fatalf("import : %+v", imp)
	}
	if len(st.Timeline(imp.ID)) != 4 {
		t.Fatalf("timeline importée : %+v", st.Timeline(imp.ID))
	}
}

func TestImportRejects(t *testing.T) {
	st := newStore(t)
	mk := func(files map[string]string, declared uint64) []byte {
		if declared > 0 {
			return forgeSize(t, files, declared)
		}
		var b bytes.Buffer
		w := zip.NewWriter(&b)
		for name, body := range files {
			fw, _ := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
			fw.Write([]byte(body))
		}
		w.Close()
		return b.Bytes()
	}
	cases := map[string][]byte{
		"archive illisible":                     []byte("pas un zip"),
		"archive sans session.json":             mk(map[string]string{"x.txt": "x"}, 0),
		"session.json illisible dans l'archive": mk(map[string]string{"session.json": "[1]"}, 0),
		"archive anormalement grosse":           mk(map[string]string{"session.json": "{}"}, 300<<20),
	}
	for want, data := range cases {
		_, err := st.Import(data, nil, "")
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s : %v", want, err)
		}
	}
}

// forgeSize écrit un zip dont l'entrée déclare `size` octets décompressés.
func forgeSize(t *testing.T, files map[string]string, size uint64) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for name, body := range files {
		fw, err := w.CreateRaw(&zip.FileHeader{Name: name, Method: zip.Store,
			CompressedSize64: uint64(len(body)), UncompressedSize64: size, CRC32: 0})
		if err != nil {
			t.Fatal(err)
		}
		fw.Write([]byte(body))
	}
	w.Close()
	return b.Bytes()
}

func TestLastModel(t *testing.T) {
	st := newStore(t)
	if st.LastModel() != "" {
		t.Fatal("last_model inattendu")
	}
	st.SetLastModel("glm")
	if st.LastModel() != "glm" {
		t.Fatal("last_model non relu")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(st.Root), "last_model")); err != nil {
		t.Fatal("last_model hors de <racine>/..")
	}
}

// SEC-20 : le drapeau privé suit le contexte, y compris dans un contexte dérivé.
func TestPrivateContext(t *testing.T) {
	ctx := WithPrivate(context.Background(), true)
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	err := CheckRemote(child, "glm")
	want := "session privée : le modèle « glm » est distant, rien ne doit sortir de la machine. Choisis un modèle local."
	if err == nil || err.Error() != want {
		t.Fatalf("refus : %v", err)
	}
	if CheckRemote(context.Background(), "glm") != nil || Private(WithPrivate(context.Background(), false)) {
		t.Fatal("contexte normal refusé")
	}
}

// MEM-08 : journal lisible bâti sur les événements persistés.
func TestTranscript(t *testing.T) {
	md := Transcript([]Event{
		{Event: "user", Data: map[string]any{"content": "fais"}},
		{Event: "reasoning", Data: map[string]any{"text": "secret"}},
		{Event: "tool_call", Data: map[string]any{"id": "c1", "name": "run_shell"}},
		{Event: "tool_result", Data: map[string]any{"id": "c1", "name": "run_shell", "ok": false, "in_full": "ls", "out_full": "a````b"}},
		{Event: "text", Data: map[string]any{"text": "fi"}},
		{Event: "text", Data: map[string]any{"text": "ni"}},
		{Event: "tool_call", Data: map[string]any{"id": "c2", "name": "read_file"}},
	})
	for _, want := range []string{"# Journal de session", "## Demande\n\n```\nfais\n```", "## Outil : run_shell (échec de l\u2019appel)",
		"Sortie enregistrée :\n\n`````\na````b\n`````", "## Réponse\n\nfini\n", "Outil read_file : aucun résultat enregistré"} {
		if !strings.Contains(md, want) {
			t.Errorf("journal sans %q :\n%s", want, md)
		}
	}
	if strings.Contains(md, "secret") {
		t.Error("raisonnement dans le journal")
	}
}
