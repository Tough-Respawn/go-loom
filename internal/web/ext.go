package web

// Routes des extensions : skills (WEB-57, EXT-06 à EXT-09).

import (
	"net/http"
	"slices"

	"github.com/Tough-Respawn/go-loom/internal/session"
	"github.com/Tough-Respawn/go-loom/internal/skills"
)

func (s *server) extRoutes() {
	m := s.mux
	m.HandleFunc("GET /skill", s.skillGet)
	m.HandleFunc("POST /skill/save", s.skillSave)
	m.HandleFunc("POST /skill/create", s.skillCreate)
	m.HandleFunc("POST /skill/delete", s.skillDelete)
	m.HandleFunc("POST /session/{sid}/subagent/{aid}/cancel", s.subagentCancel)
}

// subagentCancel arrête un seul sous-agent ; toujours 200 (WEB-27, EXT-42).
func (s *server) subagentCancel(w http.ResponseWriter, r *http.Request) {
	state := "unknown"
	if s.o.CancelSubagent != nil {
		state = s.o.CancelSubagent(r.PathValue("sid"), r.PathValue("aid"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": state})
}

// findSkill rend le skill de nom exact, ou répond 404.
func (s *server) findSkill(w http.ResponseWriter, name string) (skills.Skill, bool) {
	if s.o.SkillStore != nil {
		if sk, ok := s.o.SkillStore.Find(name); ok {
			return sk, true
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "skill inconnu : " + name})
	return skills.Skill{}, false
}

// skillGet montre l'override de session s'il masque le fichier (EXT-06). Un GET ne crée
// jamais de session.
func (s *server) skillGet(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	sk, ok := s.findSkill(w, name)
	if !ok {
		return
	}
	override, has := "", false
	if l := s.focused(false); l != nil {
		l.mu.Lock()
		override, has = l.s.Conv.SkillOverrides[name]
		l.mu.Unlock()
	}
	source := override
	if !has {
		source = s.o.SkillStore.Source(sk)
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": sk.Name, "description": sk.Description, "source": source,
		"has_override": has, "learned": sk.Learned, "editable_on_disk": sk.BaseDir != "", "origin": sk.Origin,
		"deletable": s.o.SkillStore.Deletable(sk)})
}

// skillSave : override de session, ou réécriture du SKILL.md qui efface l'override.
func (s *server) skillSave(w http.ResponseWriter, r *http.Request) {
	name, body, scope := r.PostFormValue("name"), r.PostFormValue("body"), r.PostFormValue("scope")
	sk, ok := s.findSkill(w, name)
	if !ok {
		return
	}
	l := s.focused(true)
	if scope == "global" {
		if err := s.o.SkillStore.SaveGlobal(sk, body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "écriture impossible : " + err.Error()})
			return
		}
		s.update(l, func(ss *session.Session) { delete(ss.Conv.SkillOverrides, name) })
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scope": "global"})
		return
	}
	s.update(l, func(ss *session.Session) {
		if ss.Conv.SkillOverrides == nil {
			ss.Conv.SkillOverrides = map[string]string{}
		}
		ss.Conv.SkillOverrides[name] = body
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scope": "session"})
}

func (s *server) skillCreate(w http.ResponseWriter, r *http.Request) {
	if s.o.SkillStore == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "création impossible : aucun dossier de skills"})
		return
	}
	slug, code, err := s.o.SkillStore.Create(r.PostFormValue("name"), r.PostFormValue("description"), r.PostFormValue("body"))
	if err != nil {
		writeJSON(w, code, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": slug})
}

// skillDelete : seuls les skills appris ou utilisateur ; override et désactivation de
// la session effacés après la suppression (EXT-09).
func (s *server) skillDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PostFormValue("name")
	sk, ok := s.findSkill(w, name)
	if !ok {
		return
	}
	if !s.o.SkillStore.Deletable(sk) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "seuls les skills appris ou ajoutés par l'utilisateur sont " +
			"supprimables (pour un skill du package ou d'un plugin : décoche-le)"})
		return
	}
	if err := s.o.SkillStore.Delete(sk); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "suppression impossible : " + err.Error()})
		return
	}
	s.update(s.focused(true), func(ss *session.Session) {
		delete(ss.Conv.SkillOverrides, name)
		ss.Conv.DisabledSkills = slices.DeleteFunc(ss.Conv.DisabledSkills, func(n string) bool { return n == name })
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
