package soul

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/scrypt"

	"github.com/Tough-Respawn/go-loom/internal/memory"
)

// WEB-44 : mêmes scores et estimations que le zxcvbn 4.5.0 de Loom (valeurs relevées
// avec son Python le 2026-11-29).
func TestCheckMatchesLoomZxcvbn(t *testing.T) {
	for _, c := range []struct {
		pass    string
		score   int
		display string
	}{
		{"azerty", 0, "less than a second"},
		{"password", 0, "less than a second"},
		{"Tr0ub4dour&3", 2, "32 minutes"},
		{"correct horse battery staple", 4, "centuries"},
		{"motdepasse123", 1, "1 minute"},
		{"Loom2026!", 3, "1 day"},
		{"qwertyuiop1", 1, "1 second"},
		{"x", 0, "less than a second"},
	} {
		got := Check(c.pass)
		if got.Score != c.score || got.Display != c.display || got.OK != (c.score >= 3) {
			t.Errorf("%q : %+v, attendu score %d %q", c.pass, got, c.score, c.display)
		}
	}
	if got := Check(""); got != (Strength{}) {
		t.Errorf("vide : %+v", got)
	}
}

func TestDisplayTime(t *testing.T) {
	for secs, want := range map[float64]string{0.5: "less than a second", 1: "1 second", 2.5: "2 seconds", 59: "59 seconds",
		90: "2 minutes", 3600: "1 hour", 86400 * 2: "2 days", 86400 * 31 * 3: "3 months", 86400 * 31 * 12 * 5: "5 years",
		86400 * 31 * 12 * 100: "centuries"} {
		if got := displayTime(secs); got != want {
			t.Errorf("%v s : %q, attendu %q", secs, got, want)
		}
	}
}

func TestGenerate(t *testing.T) {
	p := Generate()
	parts := strings.Split(p, "-")
	if len(parts) != 5 || !Check(p).OK || Generate() == p {
		t.Fatalf("phrase : %q", p)
	}
	words := map[string]bool{}
	for _, w := range wordlist() {
		words[w] = true
	}
	for _, w := range parts {
		if !words[w] {
			t.Fatalf("mot hors liste : %q", w)
		}
	}
	if len(wordlist()) != 15552 {
		t.Fatalf("listes : %d mots", len(wordlist()))
	}
}

func fixture(t *testing.T) Paths {
	t.Helper()
	root := t.TempDir()
	p := Paths{
		SessionsRoot: filepath.Join(root, "var", "sessions"), MemoryDB: filepath.Join(root, "var", "memory", "memory.db"),
		IdentityDir: filepath.Join(root, "var", "identity"), LearnedSkills: filepath.Join(root, "var", "skills_learned"),
		UserSkills: filepath.Join(root, "var", "skills_user"),
	}
	write(t, filepath.Join(p.SessionsRoot, "aaaaaaaaaaaa", "session.json"), `{"id":"aaaaaaaaaaaa","updated_at":"2026-11-29T10:00:00+00:00"}`)
	write(t, filepath.Join(p.SessionsRoot, "aaaaaaaaaaaa", "timeline.jsonl"), `{"event":"user","data":{"content":"x"}}`+"\n")
	write(t, filepath.Join(p.SessionsRoot, "aaaaaaaaaaaa", "debug.log"), "journal machine")
	write(t, filepath.Join(p.IdentityDir, "SOUL.md"), "Je suis Loom.")
	write(t, filepath.Join(p.LearnedSkills, "pytest", "SKILL.md"), "---\nname: pytest\n---\ncorps")
	write(t, filepath.Join(p.UserSkills, "perso", "SKILL.md"), "perso")
	write(t, filepath.Join(root, "var", "remote_models.json"), `{"glm":{"api_key":"sk-secret-123"}}`)
	mem, err := memory.Open("local", p.MemoryDB)
	if err != nil {
		t.Fatal(err)
	}
	mem.Remember("le port de prod est 8443", "episodic", "reflect")
	mem.Close()
	return p
}

// cheap abaisse le coût scrypt le temps d'un test qui ne vérifie pas le format ;
// TestExportFormat garde le coût de production (déchiffrement indépendant à 2^17).
func cheap(t *testing.T) {
	old := scryptN
	scryptN = 1 << 10
	t.Cleanup(func() { scryptN = old })
}

func write(t *testing.T, path, s string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// openIndependent déchiffre avec la formule de la spec, sans passer par le paquet.
func openIndependent(t *testing.T, blob []byte, pass string) map[string][]byte {
	t.Helper()
	salt, nonce, ct := blob[9:25], blob[25:37], blob[37:]
	key, err := scrypt.Key([]byte(pass), salt, 1<<17, 8, 1, 32)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, ct, []byte("LOOMSOUL1"))
	if err != nil {
		t.Fatalf("déchiffrement indépendant : %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		out[h.Name] = b
	}
	return out
}

// WEB-45 : format binaire, contenu strict, aucun secret.
func TestExportFormat(t *testing.T) {
	p := fixture(t)
	dest := t.TempDir()
	pass := Generate()
	recap, err := Export(p, []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb"}, dest, pass)
	if err != nil {
		t.Fatal(err)
	}
	if recap.Sessions != 1 || !strings.HasPrefix(filepath.Base(recap.Path), "ame-loom-") || !strings.HasSuffix(recap.Path, ".soul") {
		t.Fatalf("récap : %+v", recap)
	}
	blob, _ := os.ReadFile(recap.Path)
	if !bytes.HasPrefix(blob, []byte("LOOMSOUL1")) || int64(len(blob)) != recap.Size {
		t.Fatalf("en-tête : %q", blob[:9])
	}
	files := openIndependent(t, blob, pass)
	var names []string
	for n, b := range files {
		names = append(names, n)
		if bytes.Contains(b, []byte("sk-secret-123")) {
			t.Fatalf("clé d'API dans %s", n)
		}
	}
	for _, want := range []string{"manifest.json", "sessions/aaaaaaaaaaaa/session.json", "sessions/aaaaaaaaaaaa/timeline.jsonl",
		"memory/memory.db", "identity/SOUL.md", "skills_learned/pytest/SKILL.md", "skills_user/perso/SKILL.md"} {
		if files[want] == nil {
			t.Errorf("membre absent : %s (%v)", want, names)
		}
	}
	if files["sessions/aaaaaaaaaaaa/debug.log"] != nil {
		t.Error("journal machine exporté")
	}
	var man map[string]any
	json.Unmarshal(files["manifest.json"], &man)
	counts := man["counts"].(map[string]any)
	if man["version"] != 1.0 || man["sessions"].([]any)[0] != "aaaaaaaaaaaa" || counts["skills"] != 2.0 || counts["memoire"] != 1.0 || counts["identite"] != 1.0 {
		t.Fatalf("manifeste : %v", man)
	}
	again, _ := Export(p, []string{"aaaaaaaaaaaa"}, dest, pass)
	if !strings.HasSuffix(again.Path, "-2.soul") {
		t.Fatalf("second export : %s", again.Path)
	}
	if _, err := Export(p, nil, filepath.Join(dest, "absent"), pass); err == nil || !strings.HasPrefix(err.Error(), "dossier de destination introuvable") {
		t.Fatalf("dossier absent : %v", err)
	}
}

// WEB-46 : fusion sans perte, réimport idempotent, refus avant toute écriture.
func TestImportMerge(t *testing.T) {
	cheap(t)
	src := fixture(t)
	pass := Generate()
	recap, err := Export(src, []string{"aaaaaaaaaaaa"}, t.TempDir(), pass)
	if err != nil {
		t.Fatal(err)
	}

	dst := fixture(t) // même session, modifiée localement après l'export
	write(t, filepath.Join(dst.SessionsRoot, "aaaaaaaaaaaa", "session.json"), `{"id":"aaaaaaaaaaaa","updated_at":"2026-11-30T10:00:00+00:00","local":1}`)
	write(t, filepath.Join(dst.IdentityDir, "SOUL.md"), "Autre âme.")
	write(t, filepath.Join(dst.LearnedSkills, "pytest", "SKILL.md"), "divergent")
	db0, _ := os.ReadFile(src.MemoryDB) // même épisode des deux côtés, à l'identique
	os.WriteFile(dst.MemoryDB, db0, 0o644)
	mem, _ := memory.Open("local", dst.MemoryDB)
	mem.Remember("épisode local", "episodic", "")
	mem.Close()

	if _, err := Import(dst, recap.Path, "mauvaise phrase"); err == nil || err.Error() != "passphrase incorrecte ou fichier corrompu" {
		t.Fatalf("mauvaise phrase : %v", err)
	}
	rep, err := Import(dst, recap.Path, pass)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sessions.Ignored != 1 || rep.Sessions.Added != 0 {
		t.Fatalf("sessions : %+v", rep.Sessions)
	}
	if b, _ := os.ReadFile(filepath.Join(dst.SessionsRoot, "aaaaaaaaaaaa", "session.json")); !bytes.Contains(b, []byte(`"local":1`)) {
		t.Fatal("modification locale écrasée")
	}
	if rep.Identity.Beside != 1 || rep.Learned.Renamed != 1 || rep.User.Ignored != 1 || rep.Memory.Added != 0 || rep.Memory.Ignored != 1 {
		t.Fatalf("rapport : %+v", rep)
	}
	day := rep.Manifest.Date[:10]
	if b, _ := os.ReadFile(filepath.Join(dst.IdentityDir, "SOUL.imported-"+day+".md")); string(b) != "Je suis Loom." {
		t.Fatalf("copie à côté : %q", b)
	}
	if _, err := os.Stat(filepath.Join(dst.LearnedSkills, "pytest-importe", "SKILL.md")); err != nil {
		t.Fatal("skill divergent non renommé")
	}
	rep2, err := Import(dst, recap.Path, pass)
	if err != nil || rep2.Learned.Renamed != 0 || rep2.Identity.Beside != 0 {
		t.Fatalf("réimport : %+v %v", rep2, err)
	}
	if _, err := os.Stat(filepath.Join(dst.LearnedSkills, "pytest-importe-2")); !os.IsNotExist(err) {
		t.Fatal("réimport non idempotent")
	}

	// Machine vierge : tout est posé, la base arrive entière.
	empty := Paths{SessionsRoot: filepath.Join(t.TempDir(), "s"), MemoryDB: filepath.Join(t.TempDir(), "m", "memory.db"),
		IdentityDir: filepath.Join(t.TempDir(), "i"), LearnedSkills: filepath.Join(t.TempDir(), "l"), UserSkills: filepath.Join(t.TempDir(), "u")}
	rep3, err := Import(empty, recap.Path, pass)
	if err != nil || rep3.Sessions.Added != 1 || rep3.Memory.Added != 1 || rep3.Identity.Placed != 1 || rep3.Learned.Added != 1 {
		t.Fatalf("machine vierge : %+v %v", rep3, err)
	}
	db, _ := sql.Open("sqlite", empty.MemoryDB)
	defer db.Close()
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM episodes_fts WHERE episodes_fts MATCH '"8443"'`).Scan(&n)
	if n != 1 {
		t.Fatalf("index plein texte : %d", n)
	}
}

// WEB-46 : session plus récente dans l'archive, timeline absente supprimée.
func TestImportReplacesOlderSession(t *testing.T) {
	cheap(t)
	src := fixture(t)
	os.Remove(filepath.Join(src.SessionsRoot, "aaaaaaaaaaaa", "timeline.jsonl"))
	write(t, filepath.Join(src.SessionsRoot, "aaaaaaaaaaaa", "session.json"), `{"id":"aaaaaaaaaaaa","updated_at":"2026-12-01T10:00:00+00:00","v":2}`)
	pass := Generate()
	recap, _ := Export(src, []string{"aaaaaaaaaaaa"}, t.TempDir(), pass)
	dst := fixture(t)
	rep, err := Import(dst, recap.Path, pass)
	if err != nil || rep.Sessions.Replaced != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if _, err := os.Stat(filepath.Join(dst.SessionsRoot, "aaaaaaaaaaaa", "timeline.jsonl")); !os.IsNotExist(err) {
		t.Fatal("timeline périmée gardée")
	}
}

func TestImportRejects(t *testing.T) {
	cheap(t)
	p := fixture(t)
	dir := t.TempDir()
	if _, err := Import(p, filepath.Join(dir, "absent.soul"), "x"); err == nil || !strings.HasPrefix(err.Error(), "fichier introuvable") {
		t.Fatalf("absent : %v", err)
	}
	short := filepath.Join(dir, "court.soul")
	os.WriteFile(short, []byte("LOOMSOUL1abc"), 0o644)
	if _, err := Import(p, short, "x"); err == nil || err.Error() != "fichier .soul invalide ou tronqué" {
		t.Fatalf("tronqué : %v", err)
	}
	// Archive hostile : chemin hors racine, refusée sans rien écrire.
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{"manifest.json": `{"version":1}`, "../evil.txt": "x"} {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	pass := "phrase-de-test-assez-longue"
	blob, err := encrypt(tgz.Bytes(), pass)
	if err != nil {
		t.Fatal(err)
	}
	hostile := filepath.Join(dir, "h.soul")
	os.WriteFile(hostile, blob, 0o644)
	_, err = Import(p, hostile, pass)
	var ue *Error
	if err == nil || !errors.As(err, &ue) {
		t.Fatalf("archive hostile : %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(p.SessionsRoot), "evil.txt")); !os.IsNotExist(err) {
		t.Fatal("fichier écrit hors racine")
	}
}
