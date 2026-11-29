// Package soul porte l'Âme : export et import chiffrés de l'état portable (sessions,
// mémoire, identité, skills), sans aucun secret (WEB-44 à WEB-46, `loom/web/soul.py`).
// Un fichier .soul = `LOOMSOUL1` + sel + nonce + tar.gz chiffré AES-256-GCM, clé
// dérivée de la phrase de passe par scrypt.
package soul

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/trustelem/zxcvbn"
	"golang.org/x/crypto/scrypt"
	_ "modernc.org/sqlite"

	"github.com/Tough-Respawn/go-loom/internal/session"
)

const magic = "LOOMSOUL1"

// Coût scrypt : chaque essai hors ligne coûte ~100 ms ; ne pas le réduire.
const scryptR, scryptP = 8, 1

// scryptN vaut 2^17 en production ; seuls les tests du paquet qui ne vérifient pas le
// format l'abaissent (règle 8 de la spec), pour ne pas charger la machine du banc.
var scryptN = 1 << 17

var (
	//go:embed diceware_fr.txt
	dicewareFR string
	//go:embed diceware_en.txt
	dicewareEN string
)

var identityFiles = []string{"SOUL.md", "USER.md", "MEMORY.md"}

// sessionFiles : jamais debug.log ni serve.log.
var sessionFiles = []string{"session.json", "timeline.jsonl"}

// Error est une erreur montrable telle quelle à l'utilisateur.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func fail(format string, a ...any) error { return &Error{fmt.Sprintf(format, a...)} }

// Strength est l'évaluation zxcvbn d'une phrase de passe (WEB-44).
type Strength struct {
	Score   int    `json:"score"`
	OK      bool   `json:"ok"`
	Display string `json:"crack_display"`
}

// Check évalue une phrase : score zxcvbn, ok à partir de 3, temps de cassage estimé
// à 10^4 essais par seconde (hachage lent hors ligne).
func Check(pass string) Strength {
	if pass == "" {
		return Strength{}
	}
	r := zxcvbn.PasswordStrength(pass, nil)
	return Strength{Score: r.Score, OK: r.Score >= 3, Display: displayTime(r.Guesses / 1e4)}
}

// displayTime reprend display_time de zxcvbn (arrondi au pair, comme round de Python).
func displayTime(seconds float64) string {
	const minute, hour, day = 60.0, 3600.0, 86400.0
	const month, year = day * 31, day * 31 * 12
	units := []struct {
		limit, div float64
		name       string
	}{{minute, 1, "second"}, {hour, minute, "minute"}, {day, hour, "hour"}, {month, day, "day"},
		{year, month, "month"}, {year * 100, year, "year"}}
	if seconds < 1 {
		return "less than a second"
	}
	for _, u := range units {
		if seconds < u.limit {
			n := math.RoundToEven(seconds / u.div)
			s := fmt.Sprintf("%d %s", int64(n), u.name)
			if n != 1 {
				s += "s"
			}
			return s
		}
	}
	return "centuries"
}

var words = sync.OnceValue(func() []string {
	return append(strings.Fields(dicewareFR), strings.Fields(dicewareEN)...)
})

// wordlist : listes diceware française (mbelivo, 5 dés) et anglaise (EFF) fusionnées.
func wordlist() []string { return words() }

// Generate tire 5 mots au hasard cryptographique, joints par `-`.
func Generate() string {
	w := wordlist()
	out := make([]string, 5)
	for i := range out {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(w))))
		if err != nil {
			panic(err) // source d'aléa du système indisponible
		}
		out[i] = w[n.Int64()]
	}
	return strings.Join(out, "-")
}

func gcmFor(pass string, salt []byte) (cipher.AEAD, error) {
	key, err := scrypt.Key([]byte(pass), salt, scryptN, scryptR, scryptP, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func encrypt(data []byte, pass string) ([]byte, error) {
	salt, nonce := make([]byte, 16), make([]byte, 12)
	rand.Read(salt)
	rand.Read(nonce)
	gcm, err := gcmFor(pass, salt)
	if err != nil {
		return nil, err
	}
	out := append([]byte(magic), salt...)
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, data, []byte(magic)), nil
}

func decrypt(blob []byte, pass string) ([]byte, error) {
	head := len(magic) + 16 + 12
	if len(blob) < head+16 || !bytes.HasPrefix(blob, []byte(magic)) {
		return nil, fail("fichier .soul invalide ou tronqué")
	}
	gcm, err := gcmFor(pass, blob[len(magic):len(magic)+16])
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, blob[len(magic)+16:head], blob[head:], []byte(magic))
	if err != nil {
		return nil, fail("passphrase incorrecte ou fichier corrompu")
	}
	return plain, nil
}

// Paths sont les racines de l'état portable, toujours données par l'appelant.
type Paths struct {
	SessionsRoot, MemoryDB, IdentityDir, LearnedSkills, UserSkills string
}

// Recap résume un export (réponse de POST /soul/export).
type Recap struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Sessions int    `json:"sessions"`
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// Export écrit `ame-loom-<date>.soul` (puis `-2`, `-3`...) dans destDir (WEB-45).
func Export(p Paths, ids []string, destDir, pass string) (Recap, error) {
	if st, err := os.Stat(destDir); err != nil || !st.IsDir() {
		return Recap{}, fail("dossier de destination introuvable : %s", destDir)
	}
	day := session.NowISO()[:10]
	out := filepath.Join(destDir, "ame-loom-"+day+".soul")
	for n := 2; exists(out); n++ {
		out = filepath.Join(destDir, fmt.Sprintf("ame-loom-%s-%d.soul", day, n))
	}
	var kept []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); session.ValidID(id) && exists(filepath.Join(p.SessionsRoot, id, "session.json")) {
			kept = append(kept, id)
		}
	}
	archive, err := buildArchive(p, kept)
	if err != nil {
		return Recap{}, err
	}
	blob, err := encrypt(archive, pass)
	if err != nil {
		return Recap{}, err
	}
	if err := os.WriteFile(out, blob, 0o600); err != nil {
		return Recap{}, fail("écriture impossible : %v", err)
	}
	return Recap{Path: out, Size: int64(len(blob)), Sessions: len(kept)}, nil
}

// buildArchive rend le tar.gz clair ; liste d'inclusion stricte : ni journaux, ni
// clés d'API, ni configuration n'ont de chemin d'entrée.
func buildArchive(p Paths, ids []string) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	addFile := func(name, src string) error {
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return add(name, data)
	}
	counts := map[string]int{"sessions": 0, "skills": 0, "identite": 0, "memoire": 0}
	exported := []string{}
	for _, id := range ids {
		for _, f := range sessionFiles {
			if src := filepath.Join(p.SessionsRoot, id, f); exists(src) {
				if err := addFile("sessions/"+id+"/"+f, src); err != nil {
					return nil, err
				}
			}
		}
		exported = append(exported, id)
		counts["sessions"]++
	}
	if exists(p.MemoryDB) {
		snap, err := snapshot(p.MemoryDB)
		if err != nil {
			return nil, fail("mémoire illisible (%v) — export annulé", err)
		}
		if err := add("memory/memory.db", snap); err != nil {
			return nil, err
		}
		counts["memoire"] = 1
	}
	for _, f := range identityFiles {
		if src := filepath.Join(p.IdentityDir, f); exists(src) {
			if err := addFile("identity/"+f, src); err != nil {
				return nil, err
			}
			counts["identite"]++
		}
	}
	for _, kind := range []struct{ name, root string }{{"skills_learned", p.LearnedSkills}, {"skills_user", p.UserSkills}} {
		for _, skill := range subdirs(kind.root) {
			files, err := tree(filepath.Join(kind.root, skill))
			if err != nil {
				return nil, err
			}
			for _, rel := range files {
				if err := addFile(kind.name+"/"+skill+"/"+rel, filepath.Join(kind.root, skill, filepath.FromSlash(rel))); err != nil {
					return nil, err
				}
			}
			counts["skills"]++
		}
	}
	host, _ := os.Hostname()
	man, _ := json.MarshalIndent(map[string]any{"version": 1, "date": session.NowISO(), "machine": host,
		"sessions": exported, "counts": counts}, "", "  ")
	if err := add("manifest.json", man); err != nil {
		return nil, err
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// snapshot rend une copie cohérente de la base SQLite, même pendant une écriture.
func snapshot(db string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "loom-soul-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	snap := filepath.Join(dir, "memory.db")
	con, err := sql.Open("sqlite", sqliteDSN(db, true))
	if err != nil {
		return nil, err
	}
	_, err = con.Exec("VACUUM INTO ?", snap)
	con.Close()
	if err != nil {
		return nil, err
	}
	return os.ReadFile(snap)
}

func sqliteDSN(path string, readOnly bool) string {
	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(5000)"
	if readOnly {
		dsn += "&mode=ro"
	}
	return dsn
}

func subdirs(root string) []string {
	entries, _ := os.ReadDir(root)
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

// tree rend les fichiers ordinaires d'un dossier, chemins relatifs en `/`, triés.
func tree(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// Counts est un compteur du rapport d'import.
type Counts struct{ Added, Ignored, Replaced, Placed, Beside, Renamed int }

// Report est le rapport d'une fusion (WEB-46).
type Report struct {
	Manifest                                  struct{ Date, Machine string }
	Sessions, Memory, Identity, Learned, User Counts
}

// JSON rend le rapport avec les clés de Loom.
func (r Report) JSON() map[string]any {
	skills := func(c Counts) map[string]int {
		return map[string]int{"ajoutes": c.Added, "ignores": c.Ignored, "renommes": c.Renamed}
	}
	return map[string]any{
		"manifest":       map[string]string{"date": r.Manifest.Date, "machine": r.Manifest.Machine},
		"sessions":       map[string]int{"ajoutees": r.Sessions.Added, "ignorees": r.Sessions.Ignored, "remplacees": r.Sessions.Replaced},
		"memoire":        map[string]int{"ajoutes": r.Memory.Added, "ignores": r.Memory.Ignored},
		"identite":       map[string]int{"poses": r.Identity.Placed, "copies_a_cote": r.Identity.Beside},
		"skills_learned": skills(r.Learned), "skills_user": skills(r.User),
	}
}

// Import déchiffre un .soul et le fusionne sans jamais supprimer une donnée plus
// récente. Toute erreur de déchiffrement ou d'archive survient avant la moindre
// écriture (WEB-46).
func Import(p Paths, file, pass string) (Report, error) {
	var rep Report
	if st, err := os.Stat(file); err != nil || !st.Mode().IsRegular() {
		return rep, fail("fichier introuvable : %s", file)
	}
	blob, err := os.ReadFile(file)
	if err != nil {
		return rep, fail("fichier introuvable : %s", file)
	}
	plain, err := decrypt(blob, pass)
	if err != nil {
		return rep, err
	}
	tmp, err := os.MkdirTemp("", "loom-soul-*")
	if err != nil {
		return rep, err
	}
	defer os.RemoveAll(tmp)
	if err := extract(plain, tmp); err != nil {
		return rep, fail("archive illisible : %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(tmp, "manifest.json"))
	if err != nil {
		return rep, fail("archive sans manifest — pas un fichier .soul")
	}
	var man map[string]any
	if json.Unmarshal(raw, &man) != nil || man["version"] != 1.0 {
		return rep, fail("version d'archive inconnue : %v", man["version"])
	}
	rep.Manifest.Date, _ = man["date"].(string)
	rep.Manifest.Machine, _ = man["machine"].(string)
	day := "inconnu"
	if len(rep.Manifest.Date) >= 10 {
		day = rep.Manifest.Date[:10]
	}
	arcDB := filepath.Join(tmp, "memory", "memory.db")
	if exists(arcDB) {
		if err := checkEpisodes(arcDB); err != nil {
			return rep, fail("mémoire de l'archive illisible (%v) — import annulé, rien n'a été touché", err)
		}
	}
	err = errors.Join(
		mergeSessions(filepath.Join(tmp, "sessions"), p.SessionsRoot, &rep.Sessions),
		mergeMemory(arcDB, p.MemoryDB, &rep.Memory),
		mergeIdentity(filepath.Join(tmp, "identity"), p.IdentityDir, day, &rep.Identity),
		mergeSkills(filepath.Join(tmp, "skills_learned"), p.LearnedSkills, &rep.Learned),
		mergeSkills(filepath.Join(tmp, "skills_user"), p.UserSkills, &rep.User),
	)
	if err != nil {
		return rep, fail("fusion interrompue (%v) — l'import peut être partiel, relance-le une fois la cause "+
			"corrigée (un ré-import est sans danger)", err)
	}
	return rep, nil
}

// extract écrit l'archive sous dir ; chemins hors racine, absolus et liens refusés.
func extract(tgz []byte, dir string) error {
	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(strings.ReplaceAll(h.Name, `\`, "/"))
		switch {
		case h.Typeflag == tar.TypeDir:
			continue
		case h.Typeflag != tar.TypeReg || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") ||
			strings.Contains(name, ":") || !filepath.IsLocal(filepath.FromSlash(name)):
			return fmt.Errorf("membre refusé : %s", h.Name)
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		f, err := os.Create(dst)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}

func checkEpisodes(db string) error {
	con, err := sql.Open("sqlite", sqliteDSN(db, true))
	if err != nil {
		return err
	}
	defer con.Close()
	rows, err := con.Query("SELECT ts, kind, source, text FROM episodes LIMIT 1")
	if err != nil {
		return err
	}
	return rows.Close()
}

func updatedAt(sessionJSON string) string {
	var s struct {
		UpdatedAt string `json:"updated_at"`
	}
	b, _ := os.ReadFile(sessionJSON)
	json.Unmarshal(b, &s)
	return s.UpdatedAt
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(dst), 0o755)
	}
	if err == nil {
		err = os.WriteFile(dst, b, 0o644)
	}
	return err
}

// mergeSessions : absente ajoutée, plus récente dans l'archive remplacée (sa timeline
// absente supprimée), sinon ignorée ; un dossier au nom non conforme est ignoré.
func mergeSessions(src, dst string, c *Counts) error {
	for _, id := range subdirs(src) {
		if !session.ValidID(id) {
			continue
		}
		target := filepath.Join(dst, id)
		switch {
		case !exists(target):
			c.Added++
		case updatedAt(filepath.Join(src, id, "session.json")) > updatedAt(filepath.Join(target, "session.json")):
			c.Replaced++
		default:
			c.Ignored++
			continue
		}
		for _, f := range sessionFiles {
			from, to := filepath.Join(src, id, f), filepath.Join(target, f)
			var err error
			if exists(from) {
				err = copyFile(from, to)
			} else if exists(to) {
				err = os.Remove(to)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// mergeMemory : base absente copiée entière, sinon chaque épisode ajouté s'il n'existe
// pas déjà à l'identique (ts, kind, source, text).
func mergeMemory(src, dst string, c *Counts) error {
	if !exists(src) {
		return nil
	}
	if !exists(dst) {
		if err := copyFile(src, dst); err != nil {
			return err
		}
		con, err := sql.Open("sqlite", sqliteDSN(dst, false))
		if err != nil {
			return err
		}
		defer con.Close()
		return con.QueryRow("SELECT COUNT(*) FROM episodes").Scan(&c.Added)
	}
	from, err := sql.Open("sqlite", sqliteDSN(src, true))
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := sql.Open("sqlite", sqliteDSN(dst, false))
	if err != nil {
		return err
	}
	defer to.Close()
	rows, err := from.Query("SELECT ts, kind, source, text FROM episodes ORDER BY id")
	if err != nil {
		return err
	}
	type episode struct{ ts, kind, source, text string }
	var eps []episode
	for rows.Next() {
		var e episode
		if err := rows.Scan(&e.ts, &e.kind, &e.source, &e.text); err != nil {
			rows.Close()
			return err
		}
		eps = append(eps, e)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, e := range eps {
		var one int
		err := to.QueryRow("SELECT 1 FROM episodes WHERE ts=? AND kind=? AND source=? AND text=? LIMIT 1",
			e.ts, e.kind, e.source, e.text).Scan(&one)
		switch {
		case err == nil:
			c.Ignored++
		case errors.Is(err, sql.ErrNoRows):
			if _, err := to.Exec("INSERT INTO episodes (ts, kind, source, text) VALUES (?, ?, ?, ?)", e.ts, e.kind, e.source, e.text); err != nil {
				return err
			}
			c.Added++
		default:
			return err
		}
	}
	return nil
}

// mergeIdentity : fichier absent posé ; contenu différent copié à côté.
func mergeIdentity(src, dst, day string, c *Counts) error {
	for _, f := range identityFiles {
		data, err := os.ReadFile(filepath.Join(src, f))
		if err != nil {
			continue
		}
		target := filepath.Join(dst, f)
		cur, err := os.ReadFile(target)
		switch {
		case err != nil:
			if err := copyFile(filepath.Join(src, f), target); err != nil {
				return err
			}
			c.Placed++
		case !bytes.Equal(cur, data):
			side := filepath.Join(dst, strings.TrimSuffix(f, ".md")+".imported-"+day+".md")
			if old, err := os.ReadFile(side); err == nil && bytes.Equal(old, data) {
				continue
			}
			if err := os.WriteFile(side, data, 0o644); err != nil {
				return err
			}
			c.Beside++
		}
	}
	return nil
}

// digest : empreinte SHA-256 des chemins relatifs et contenus d'un skill.
func digest(root string) (string, error) {
	files, err := tree(root)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, rel := range files {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		h.Write([]byte(rel))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyTree(src, dst string) error {
	files, err := tree(src)
	for _, rel := range files {
		if err == nil {
			err = copyFile(filepath.Join(src, filepath.FromSlash(rel)), filepath.Join(dst, filepath.FromSlash(rel)))
		}
	}
	return err
}

// mergeSkills : absent copié ; identique ignoré ; divergent copié sous `<nom>-importe`,
// `-importe-2`... sauf si une de ces copies est déjà identique (réimport idempotent).
func mergeSkills(src, dst string, c *Counts) error {
	for _, name := range subdirs(src) {
		from, target := filepath.Join(src, name), filepath.Join(dst, name)
		if !exists(target) {
			if err := copyTree(from, target); err != nil {
				return err
			}
			c.Added++
			continue
		}
		want, err := digest(from)
		if err != nil {
			return err
		}
		if d, err := digest(target); err != nil {
			return err
		} else if d == want {
			c.Ignored++
			continue
		}
		alt := filepath.Join(dst, name+"-importe")
		for n := 2; exists(alt); n++ {
			if d, err := digest(alt); err == nil && d == want {
				break
			}
			alt = filepath.Join(dst, fmt.Sprintf("%s-importe-%d", name, n))
		}
		if exists(alt) {
			c.Ignored++
			continue
		}
		if err := copyTree(from, alt); err != nil {
			return err
		}
		c.Renamed++
	}
	return nil
}
