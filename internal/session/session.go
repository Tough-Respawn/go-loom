// Package session porte les sessions sur disque : un dossier par session sous la racine
// des sessions, avec son contexte (session.json) et son journal d'affichage
// (timeline.jsonl) (WEB-35, MEM-05 à MEM-09).
package session

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var idRe = regexp.MustCompile(`^[0-9a-f]{12}$`)

// ValidID dit si id est un identifiant de session : tout autre id est refusé avant
// tout accès disque (MEM-05).
func ValidID(id string) bool { return idRe.MatchString(id) }

// Frozen est le prompt système figé d'une session (CTX-18, WEB-38).
type Frozen struct {
	Key       string `json:"key"`
	Text      string `json:"text"`
	Strong    bool   `json:"strong"`
	Workspace string `json:"workspace"`
	Build     string `json:"build"`
}

// Conversation est le contexte maigre d'une session (MEM-06). Lecture tolérante : une
// clé absente garde sa valeur par défaut.
type Conversation struct {
	SystemPrompt   string            `json:"system_prompt"`
	Messages       []map[string]any  `json:"messages"`
	ActiveTools    []string          `json:"active_tools"`
	DeferredLoaded []string          `json:"deferred_loaded"`
	Model          string            `json:"model"`
	Thinking       bool              `json:"thinking"`
	LocalOnly      bool              `json:"local_only"`
	Todos          []any             `json:"todos"`
	Notes          []any             `json:"notes"`
	Goal           string            `json:"goal"`
	Wizard         any               `json:"wizard"`
	FrozenPrompt   *Frozen           `json:"frozen_prompt"`
	DisabledSkills []string          `json:"disabled_skills"`
	SkillOverrides map[string]string `json:"skill_overrides"`
	TokensIn       int               `json:"tokens_in"`
	TokensOut      int               `json:"tokens_out"`
	TokensCached   int               `json:"tokens_cached"`
	CostUSD        float64           `json:"cost_usd"`
	APICalls       int               `json:"api_calls"`
	ContextTokens  int               `json:"context_tokens"`
}

// Reset repart d'un fil vierge ; id, titre, dossier, modèle, outils et thinking restent
// (MEM-09).
func (c *Conversation) Reset() {
	c.Messages, c.Todos, c.Notes, c.DeferredLoaded = nil, nil, nil, nil
	c.Goal, c.Wizard, c.FrozenPrompt = "", nil, nil
	c.TokensIn, c.TokensOut, c.TokensCached, c.CostUSD, c.APICalls, c.ContextTokens = 0, 0, 0, 0, 0, 0
	c.normalize()
}

// AddUsage cumule un appel modèle ; prix en dollars par million de tokens, un prix de
// cache nul vaut le prix d'entrée (`loom/agent/conversation.py:47`).
func (c *Conversation) AddUsage(prompt, completion, cached int, in, out, inCached float64) {
	cached = min(cached, prompt)
	c.TokensIn += prompt
	c.TokensOut += completion
	c.TokensCached += cached
	c.APICalls++
	c.ContextTokens = prompt
	if inCached <= 0 {
		inCached = in
	}
	c.CostUSD += float64(prompt-cached)/1e6*in + float64(cached)/1e6*inCached + float64(completion)/1e6*out
}

// AddSubUsage cumule l'appel d'un sous-agent : totaux et coût, jamais la jauge, son
// prompt n'est pas le contexte du fil principal (CTX-28).
func (c *Conversation) AddSubUsage(prompt, completion, cached int, in, out, inCached float64) {
	gauge := c.ContextTokens
	c.AddUsage(prompt, completion, cached, in, out, inCached)
	c.ContextTokens = gauge
}

// normalize remplace les listes nulles par des listes vides : le JSON écrit porte `[]`.
func (c *Conversation) normalize() {
	if c.Messages == nil {
		c.Messages = []map[string]any{}
	}
	for _, l := range []*[]string{&c.ActiveTools, &c.DeferredLoaded, &c.DisabledSkills} {
		if *l == nil {
			*l = []string{}
		}
	}
	if c.Todos == nil {
		c.Todos = []any{}
	}
	if c.Notes == nil {
		c.Notes = []any{}
	}
	if c.SkillOverrides == nil {
		c.SkillOverrides = map[string]string{}
	}
}

// Session est une session chargée.
type Session struct {
	ID        string       `json:"id"`
	Title     string       `json:"title"`
	Workspace string       `json:"workspace"`
	CreatedAt string       `json:"created_at"`
	UpdatedAt string       `json:"updated_at"`
	Conv      Conversation `json:"conversation"`
}

// Meta est une ligne de la liste des sessions.
type Meta struct {
	ID, Title, Workspace, UpdatedAt, Model string
}

// Event est une ligne de timeline.jsonl (MEM-07).
type Event struct {
	Event string         `json:"event"`
	Data  map[string]any `json:"data"`
}

// Store persiste les sessions sous Root (`var/sessions` par défaut).
type Store struct{ Root string }

// NowISO rend l'horodatage ISO 8601 UTC à la seconde (`loom/utils.py:18`).
func NowISO() string { return time.Now().UTC().Format("2006-01-02T15:04:05+00:00") }

func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Dir rend le dossier d'une session (sans valider l'id : réservé aux ids déjà validés).
func (st *Store) Dir(id string) string { return filepath.Join(st.Root, id) }

// dir rend le dossier d'un id non fiable, ou "" s'il n'est pas conforme.
func (st *Store) dir(id string) string {
	if !ValidID(id) {
		return ""
	}
	return st.Dir(id)
}

// Exists dit si la session a encore son dossier (une suppression a pu passer).
func (st *Store) Exists(id string) bool {
	d := st.dir(id)
	if d == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(d, "session.json"))
	return err == nil
}

// Create crée une session titrée `title` (défaut « Nouvelle session ») et la focalise.
func (st *Store) Create(workspace, title string, c Conversation) (*Session, error) {
	if title == "" {
		title = "Nouvelle session"
	}
	now := NowISO()
	s := &Session{ID: newID(), Title: title, Workspace: workspace, CreatedAt: now, UpdatedAt: now, Conv: c}
	if err := os.MkdirAll(st.Dir(s.ID), 0o755); err != nil {
		return nil, err
	}
	if err := st.Save(s); err != nil {
		return nil, err
	}
	st.SetActive(s.ID)
	return s, nil
}

// NewConversation rend une conversation aux défauts de Loom (thinking actif).
func NewConversation() Conversation {
	c := Conversation{Thinking: true}
	c.normalize()
	return c
}

// Load charge une session ; nil si l'id est invalide, la session absente ou son JSON
// illisible. Le nom du dossier fait foi pour l'id.
func (st *Store) Load(id string) *Session {
	d := st.dir(id)
	if d == "" {
		return nil
	}
	raw, err := ReadRetry(filepath.Join(d, "session.json"))
	if err != nil {
		return nil
	}
	s, err := decode(raw)
	if err != nil {
		return nil
	}
	s.ID = id
	return s
}

func decode(raw []byte) (*Session, error) {
	s := &Session{Workspace: ".", Conv: Conversation{Thinking: true}}
	if err := json.Unmarshal(raw, s); err != nil {
		return nil, err
	}
	s.Conv.normalize()
	return s, nil
}

// Save écrit session.json de façon atomique (temporaire au nom unique, puis
// remplacement) et met à jour updated_at. Échoue si le dossier a été supprimé, pour
// qu'une sauvegarde en vol ne recrée pas une session supprimée.
func (st *Store) Save(s *Session) error {
	d := st.dir(s.ID)
	if d == "" {
		return errors.New("id de session invalide : " + s.ID)
	}
	s.UpdatedAt = NowISO()
	s.Conv.normalize()
	return atomicWrite(filepath.Join(d, "session.json"), marshal(s, "  "))
}

// marshal sérialise sans échapper < > & ni les non-ASCII, comme json.dumps de Loom
// avec ensure_ascii=False.
func marshal(v any, indent string) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		panic(err) // types du paquet : toujours sérialisables
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func atomicWrite(path string, data []byte) error { return WriteAtomic(path, data) }

// ReadRetry lit un fichier ; sous Windows, une lecture pendant son remplacement par
// WriteAtomic échoue (fichier pris par un autre processus) : elle est retentée.
// ponytail: même plafond que WriteAtomic, 50 essais espacés de 10 ms.
func ReadRetry(path string) ([]byte, error) {
	for i := 0; ; i++ {
		b, err := os.ReadFile(path)
		if err == nil || errors.Is(err, fs.ErrNotExist) || i == 49 {
			return b, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// WriteAtomic écrit un fichier via un temporaire au nom unique puis un remplacement.
// Sous Windows, remplacer un fichier qu'un autre lit échoue : le remplacement est
// retenté brièvement au lieu de perdre l'écriture.
// ponytail: 50 essais espacés de 10 ms ; un lecteur qui garde le fichier ouvert plus
// longtemps fait encore échouer l'écriture.
func WriteAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	for i := 0; err == nil; i++ {
		err = os.Rename(f.Name(), path)
		if err == nil || i == 49 {
			break
		}
		if _, statErr := os.Stat(filepath.Dir(path)); statErr != nil {
			break // dossier supprimé : inutile d'insister
		}
		time.Sleep(10 * time.Millisecond)
		err = nil
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// List rend les sessions triées par updated_at décroissant, puis par date d'écriture de
// session.json (updated_at est à la seconde) ; JSON illisible ignoré.
func (st *Store) List() []Meta {
	entries, _ := os.ReadDir(st.Root)
	var out []Meta
	written := map[string]time.Time{}
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		s := st.Load(e.Name())
		if s == nil {
			continue
		}
		if info, err := os.Stat(filepath.Join(st.Dir(s.ID), "session.json")); err == nil {
			written[s.ID] = info.ModTime()
		}
		out = append(out, Meta{ID: s.ID, Title: s.Title, Workspace: s.Workspace, UpdatedAt: s.UpdatedAt, Model: s.Conv.Model})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return written[out[i].ID].After(written[out[j].ID])
	})
	return out
}

// Delete supprime le dossier d'une session et le pointeur `active` qui la désigne.
func (st *Store) Delete(id string) {
	d := st.dir(id)
	if d == "" {
		return
	}
	os.RemoveAll(d)
	if st.Active() == id {
		os.Remove(filepath.Join(st.Root, "active"))
	}
}

// Active rend l'id pointé par `<racine>/active`, vide s'il manque.
func (st *Store) Active() string {
	b, _ := os.ReadFile(filepath.Join(st.Root, "active"))
	return strings.TrimSpace(string(b))
}

// SetActive met à jour le pointeur `<racine>/active`.
func (st *Store) SetActive(id string) {
	os.MkdirAll(st.Root, 0o755)
	atomicWrite(filepath.Join(st.Root, "active"), []byte(id))
}

// LastModel rend `<racine>/../last_model`, dernier modèle choisi (WEB-29).
func (st *Store) LastModel() string {
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(st.Root), "last_model"))
	return strings.TrimSpace(string(b))
}

// SetLastModel mémorise le modèle choisi ; best-effort.
func (st *Store) SetLastModel(m string) {
	if m = strings.TrimSpace(m); m == "" {
		return
	}
	os.MkdirAll(filepath.Dir(st.Root), 0o755)
	atomicWrite(filepath.Join(filepath.Dir(st.Root), "last_model"), []byte(m))
}

func (st *Store) timelineFile(id string) string { return filepath.Join(st.Dir(id), "timeline.jsonl") }

// Append ajoute un événement au journal d'affichage, écrit aussitôt ; best-effort.
func (st *Store) Append(id, event string, data map[string]any) {
	d := st.dir(id)
	if d == "" {
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	f, err := os.OpenFile(st.timelineFile(id), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(marshal(Event{event, data}, ""), '\n'))
}

// Timeline relit le journal ; lignes vides ou illisibles ignorées.
func (st *Store) Timeline(id string) []Event {
	d := st.dir(id)
	if d == "" {
		return nil
	}
	f, err := os.Open(st.timelineFile(id))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		var e Event
		if json.Unmarshal(bytes.TrimSpace(sc.Bytes()), &e) == nil && e.Event != "" {
			if e.Data == nil {
				e.Data = map[string]any{}
			}
			out = append(out, e)
		}
	}
	return out
}

// CutTimeline coupe le journal juste après l'événement `user` qui en précède after
// autres, et rend cet événement ; compté depuis la fin, le rang survit à une compaction.
// Introuvable : journal intact.
func (st *Store) CutTimeline(id string, after int) Event {
	if st.dir(id) == "" {
		return Event{}
	}
	raw, _ := os.ReadFile(st.timelineFile(id))
	for end := len(raw); end > 0; {
		start := bytes.LastIndexByte(raw[:end-1], '\n') + 1
		var e Event
		if json.Unmarshal(raw[start:end], &e) == nil && e.Event == "user" {
			if after == 0 {
				os.Truncate(st.timelineFile(id), int64(end))
				return e
			}
			after--
		}
		end = start
	}
	return Event{}
}

// HasTimeline dit si le journal contient au moins un événement.
func (st *Store) HasTimeline(id string) bool { return len(st.Timeline(id)) > 0 }

// ClearTimeline efface le journal (reset).
func (st *Store) ClearTimeline(id string) {
	if st.dir(id) != "" {
		os.Remove(st.timelineFile(id))
	}
}
