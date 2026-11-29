package web

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/Tough-Respawn/go-loom/internal/soul"
)

// SoulOptions sont les racines de l'Âme qui ne figurent pas déjà dans Options
// (sessions, identité, skills appris) (WEB-45, WEB-46).
type SoulOptions struct {
	MemoryDB      string // base épisodique, `var/memory/memory.db`
	UserSkillsDir string // skills utilisateur, `var/skills_user`
}

func (s *server) ameRoutes() {
	m := s.mux
	m.HandleFunc("GET /soul/sessions", s.soulSessions)
	m.HandleFunc("POST /soul/passphrase/check", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, soul.Check(r.PostFormValue("passphrase")))
	})
	m.HandleFunc("POST /soul/passphrase/generate", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"passphrase": soul.Generate()})
	})
	m.HandleFunc("POST /soul/export", s.soulExport)
	m.HandleFunc("POST /soul/import", s.soulImport)
}

func (s *server) soulPaths() soul.Paths {
	identity := filepath.Join("var", "identity")
	if s.o.IdentitySoul != "" {
		identity = filepath.Dir(s.o.IdentitySoul)
	}
	return soul.Paths{SessionsRoot: s.o.SessionsDir, MemoryDB: s.o.MemoryDB, IdentityDir: identity,
		LearnedSkills: s.o.LearnedSkillsDir, UserSkills: s.o.UserSkillsDir}
}

// soulSessions : sessions proposées à l'export (WEB-30).
func (s *server) soulSessions(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	for _, m := range s.store.List() {
		out = append(out, map[string]any{"id": m.ID, "title": m.Title, "updated_at": m.UpdatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

// soulExport écrit l'archive chiffrée dans un dossier de la machine (WEB-45).
func (s *server) soulExport(w http.ResponseWriter, r *http.Request) {
	pass := r.PostFormValue("passphrase")
	if !soul.Check(pass).OK {
		jsonError(w, http.StatusBadRequest, "passphrase trop faible (score zxcvbn < 3)")
		return
	}
	recap, err := soul.Export(s.soulPaths(), strings.Split(r.PostFormValue("session_ids"), ","), r.PostFormValue("dest_dir"), pass)
	if err != nil {
		var ue *soul.Error
		if !errors.As(err, &ue) {
			err = errors.New("écriture impossible : " + err.Error())
		}
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logf("soul.export sessions=%d path=%q", recap.Sessions, recap.Path)
	writeJSON(w, http.StatusOK, recap)
}

// soulImport fusionne un .soul sans perte. Tout l'import tient le verrou des sessions :
// refus si une session génère, aucune génération ne démarre pendant la fusion, puis
// les sessions en mémoire sont relues du disque, sinon leur prochaine sauvegarde
// écraserait les données importées (WEB-46).
func (s *server) soulImport(w http.ResponseWriter, r *http.Request) {
	file, pass := r.PostFormValue("file"), r.PostFormValue("passphrase")
	s.mu.Lock()
	defer s.mu.Unlock()
	var held []*live
	defer func() {
		for _, l := range held {
			l.unlock()
		}
	}()
	for _, l := range s.live {
		if !l.tryLock() {
			jsonError(w, http.StatusConflict, "génération en cours — réessaie quand les sessions sont au repos")
			return
		}
		held = append(held, l)
	}
	report, err := soul.Import(s.soulPaths(), file, pass)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.live = map[string]*live{} // relues du disque au prochain accès
	s.logf("soul.import ajoutees=%d remplacees=%d", report.Sessions.Added, report.Sessions.Replaced)
	writeJSON(w, http.StatusOK, map[string]any{"report": report.JSON()})
}
