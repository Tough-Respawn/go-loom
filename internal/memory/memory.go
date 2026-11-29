// Package memory porte la mémoire persistante : épisodes cherchables en SQLite plein
// texte (MEM-02) et fichiers d'identité SOUL, USER, MEMORY (MEM-01).
package memory

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	_ "modernc.org/sqlite"
)

// schema : même format que `loom/memory/local.py:19-39` (table, index FTS5, déclencheurs).
const schema = `
CREATE TABLE IF NOT EXISTS episodes (
    id     INTEGER PRIMARY KEY,
    ts     TEXT NOT NULL,
    kind   TEXT NOT NULL DEFAULT 'episodic',
    source TEXT NOT NULL DEFAULT '',
    text   TEXT NOT NULL
);
CREATE VIRTUAL TABLE IF NOT EXISTS episodes_fts
    USING fts5(text, content='episodes', content_rowid='id');
CREATE TRIGGER IF NOT EXISTS episodes_ai AFTER INSERT ON episodes BEGIN
    INSERT INTO episodes_fts(rowid, text) VALUES (new.id, new.text);
END;
CREATE TRIGGER IF NOT EXISTS episodes_ad AFTER DELETE ON episodes BEGIN
    INSERT INTO episodes_fts(episodes_fts, rowid, text) VALUES ('delete', old.id, old.text);
END;
CREATE TRIGGER IF NOT EXISTS episodes_au AFTER UPDATE ON episodes BEGIN
    INSERT INTO episodes_fts(episodes_fts, rowid, text) VALUES ('delete', old.id, old.text);
    INSERT INTO episodes_fts(rowid, text) VALUES (new.id, new.text);
END;
`

// Hit est un épisode retrouvé par Recall.
type Hit struct {
	Text, Kind, Source string
	Score              float64
}

// Store est la base épisodique locale.
type Store struct{ db *sql.DB }

// Open ouvre (ou crée) la base du fournisseur ; seul `local` existe.
func Open(provider, dbPath string) (*Store, error) {
	switch provider {
	case "local":
	case "mem0", "supermemory", "redis":
		return nil, fmt.Errorf("provider mémoire '%s' non implémenté en v1 (Loom reste offline). Seul 'local' est disponible.", provider)
	default:
		return nil, fmt.Errorf("provider mémoire inconnu : '%s' (attendu : 'local').", provider)
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // ponytail: une connexion, écritures sérialisées ; suffit à un utilisateur
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close ferme la base.
func (s *Store) Close() error { return s.db.Close() }

// Remember range un épisode : texte nettoyé, 4000 caractères au plus, vide ignoré ;
// une erreur SQLite est journalisée, jamais remontée (le tour continue).
func (s *Store) Remember(text, kind, source string) {
	r := []rune(strings.TrimFunc(text, unicode.IsSpace))
	if len(r) == 0 {
		return
	}
	if len(r) > 4000 {
		r = r[:4000]
	}
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000000-07:00")
	if _, err := s.db.Exec("INSERT INTO episodes(ts, kind, source, text) VALUES (?, ?, ?, ?)", ts, kind, source, string(r)); err != nil {
		log.Printf("SQLite error: %v", err)
	}
}

var word = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// ftsQuery guillemette chaque mot et les joint par OR : AND, OR, NOT, NEAR deviennent
// des littéraux et ne font plus planter MATCH (`loom/memory/local.py:45-50`).
func ftsQuery(q string) string {
	toks := word.FindAllString(q, -1)
	if len(toks) == 0 {
		return `""`
	}
	for i, t := range toks {
		toks[i] = `"` + t + `"`
	}
	return strings.Join(toks, " OR ")
}

// Recall rend les k épisodes les plus pertinents (bm25) ; erreur SQLite : aucun.
func (s *Store) Recall(query string, k int) []Hit {
	rows, err := s.db.Query("SELECT e.text, e.kind, e.source, bm25(episodes_fts) AS score "+
		"FROM episodes_fts JOIN episodes e ON e.id = episodes_fts.rowid "+
		"WHERE episodes_fts MATCH ? ORDER BY score LIMIT ?", ftsQuery(query), k)
	if err != nil {
		log.Printf("SQLite error: %v", err)
		return nil
	}
	defer rows.Close()
	var out []Hit
	for rows.Next() {
		var h Hit
		if rows.Scan(&h.Text, &h.Kind, &h.Source, &h.Score) == nil {
			out = append(out, h)
		}
	}
	return out
}

// AppendUnique ajoute une ligne à un fichier d'identité si aucune ligne identique (bords
// nettoyés) n'existe ; écriture atomique, fichier créé au besoin (MEM-01).
func AppendUnique(path, line string) error {
	line = strings.TrimFunc(line, unicode.IsSpace)
	if line == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	existing := strings.TrimFunc(string(data), unicode.IsSpace)
	for _, l := range strings.Split(existing, "\n") {
		if strings.TrimFunc(l, unicode.IsSpace) == line {
			return nil
		}
	}
	body := line
	if existing != "" {
		body = existing + "\n" + line
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(body + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}
