package session

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// MaxImport borne la taille d'une archive importée, reçue comme décompressée (WEB-37).
const MaxImport = 200 << 20

// Export rend l'archive portable d'une session : métadonnées de format, session.json,
// timeline.jsonl s'il existe, journal.md ; jamais les journaux machine (WEB-36, MEM-08).
func (st *Store) Export(id string) ([]byte, error) {
	d := st.dir(id)
	if d == "" {
		return nil, errors.New("session inconnue")
	}
	sess, err := os.ReadFile(filepath.Join(d, "session.json"))
	if err != nil {
		return nil, errors.New("session inconnue")
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	add := func(name string, data []byte) error {
		w, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err == nil {
			_, err = w.Write(data)
		}
		return err
	}
	meta := marshal(map[string]any{"format": "loom-session", "version": 1, "exported_at": NowISO()}, "")
	err = errors.Join(add("loom-session.json", meta), add("session.json", sess))
	if tl, rerr := os.ReadFile(st.timelineFile(id)); rerr == nil {
		err = errors.Join(err, add("timeline.jsonl", tl))
	}
	err = errors.Join(err, add("journal.md", []byte(Transcript(st.Timeline(id)))), z.Close())
	if err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Import recrée une session depuis un export, sous un id neuf, et la focalise. Seuls
// session.json et timeline.jsonl sont lus ; aucun chemin de l'archive n'est suivi. Un
// modèle inconnu (known rend faux) est remplacé par def (WEB-37, MEM-08).
func (st *Store) Import(data []byte, known func(string) bool, def string) (*Session, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("archive illisible — un export .zip de Loom est attendu")
	}
	var total uint64
	files := map[string]*zip.File{}
	for _, f := range z.File {
		total += f.UncompressedSize64
		files[f.Name] = f
	}
	if total > MaxImport {
		return nil, errors.New("archive anormalement grosse — import refusé")
	}
	if files["session.json"] == nil {
		return nil, errors.New("archive sans session.json — ce n'est pas un export de session Loom")
	}
	raw, err := readMember(files["session.json"])
	var s *Session
	if err == nil {
		s, err = decode(raw)
	}
	if err != nil {
		return nil, errors.New("session.json illisible dans l'archive")
	}
	s.ID = newID()
	if known != nil && !known(s.Conv.Model) {
		s.Conv.Model = def
	}
	if err := os.MkdirAll(st.Dir(s.ID), 0o755); err != nil {
		return nil, err
	}
	if err := st.Save(s); err != nil {
		return nil, err
	}
	if f := files["timeline.jsonl"]; f != nil {
		if tl, err := readMember(f); err == nil {
			os.WriteFile(st.timelineFile(s.ID), tl, 0o644)
		}
	}
	st.SetActive(s.ID)
	return s, nil
}

// readMember lit un membre sans dépasser la borne d'import, quelle que soit la taille
// qu'il déclare.
func readMember(f *zip.File) ([]byte, error) {
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, MaxImport+1))
	if err == nil && len(b) > MaxImport {
		err = errors.New("membre trop gros")
	}
	return b, err
}

var slugRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Slug rend le titre utilisable dans un nom de fichier d'export (WEB-36).
func Slug(title string) string {
	s := strings.Trim(slugRe.ReplaceAllString(title, "-"), "-.")
	if len(s) > 40 {
		s = s[:40] // ASCII seulement après remplacement : coupe sûre
	}
	if s == "" {
		return "session"
	}
	return s
}

var backticks = regexp.MustCompile("`+")

// Transcript rend le journal Markdown des preuves d'exécution, bâti sur les seuls
// événements persistés (MEM-08, `loom/agent/transcript.py:9`).
func Transcript(events []Event) string {
	var out strings.Builder
	out.WriteString("# Journal de session\n\nEntrées et sorties enregistrées des outils. " +
		"Un appel réussi ne garantit pas que la tâche demandée soit accomplie.\n")
	var text strings.Builder
	type call struct{ id, name string }
	var pending []call
	flush := func() {
		if text.Len() > 0 {
			out.WriteString("\n## Réponse\n\n" + text.String() + "\n")
			text.Reset()
		}
	}
	block := func(v any) string {
		s, ok := v.(string)
		if !ok {
			s = string(marshal(v, "  "))
		}
		n := 3
		for _, m := range backticks.FindAllString(s, -1) {
			n = max(n, len(m)+1)
		}
		fence := strings.Repeat("`", n)
		return "\n" + fence + "\n" + s + "\n" + fence + "\n"
	}
	for _, e := range events {
		d := e.Data
		switch e.Event {
		case "text":
			text.WriteString(str(d["text"]))
			continue
		case "reasoning":
			continue
		}
		flush()
		switch e.Event {
		case "user":
			out.WriteString("\n## Demande\n" + block(or(d["content"], "")))
		case "harness":
			out.WriteString("\n## Relance du harnais\n" + block(or(d["text"], "")))
		case "tool_call":
			pending = append(pending, call{fmt.Sprint(d["id"]), fmt.Sprint(or(d["name"], "?"))})
		case "tool_result":
			for i, c := range pending {
				if c.id == fmt.Sprint(d["id"]) {
					pending = append(pending[:i], pending[i+1:]...)
					break
				}
			}
			status := "échec de l’appel"
			if d["ok"] == true {
				status = "succès de l’appel"
			}
			out.WriteString(fmt.Sprintf("\n## Outil : %v (%s)\n", or(d["name"], "?"), status))
			in, ok := d["in_full"]
			if !ok {
				in = firstTruthy(d["cmd"], d["path"], "non enregistrée")
			}
			out.WriteString("\nEntrée :\n" + block(in))
			output, ok := d["out_full"]
			if !ok {
				if output, ok = d["detail"]; !ok {
					output = or(d["preview"], "non enregistrée")
				}
			}
			out.WriteString("\nSortie enregistrée :\n" + block(output))
		}
	}
	flush()
	for _, c := range pending {
		out.WriteString("\nOutil " + c.name + " : aucun résultat enregistré (en cours ou interrompu).\n")
	}
	return out.String()
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// or rend v, ou def si la clé était absente (nil), comme dict.get(k, def).
func or(v, def any) any {
	if v == nil {
		return def
	}
	return v
}

// firstTruthy rend la première valeur non vide, comme `a or b or c` en Python.
func firstTruthy(vs ...any) any {
	for _, v := range vs {
		if v != nil && v != "" {
			return v
		}
	}
	return vs[len(vs)-1]
}
