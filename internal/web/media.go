package web

import (
	"context"
	"errors"
	"fmt"
	"html"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/calltrace"
	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/media"
	"github.com/Tough-Respawn/go-loom/internal/session"
)

// MediaModel est un modèle image ou vidéo du sélecteur (MOD-39) et son moteur.
type MediaModel struct {
	config.Media
	Engine *media.Comfy
}

// MediaOptions branche la génération d'image et de vidéo (WEB-21, MOD-41 à MOD-43).
type MediaOptions struct {
	RefinePrompt   string              // image_refine.system.md
	UnloadLocal    func() bool         // décharge les modèles texte locaux avant diffusion (MOD-23)
	RAMAvailableMB func() int          // RAM disponible ; nil = cache image toujours vidé
	LocalSizeMB    func(id string) int // size_mb d'un modèle local ; nil = 0

	mu     sync.Mutex
	models []MediaModel
}

// Add monte un modèle à chaud, ou remplace celui de même id (MOD-44).
func (o *MediaOptions) Add(m MediaModel) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range o.models {
		if o.models[i].ID == m.ID {
			o.models[i] = m
			return
		}
	}
	o.models = append(o.models, m)
}

// List rend les modèles montés.
func (o *MediaOptions) List() []MediaModel {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]MediaModel(nil), o.models...)
}

func (s *server) mediaModel(id string) (MediaModel, bool) {
	for _, m := range s.o.Media.List() {
		if m.ID == id {
			return m, true
		}
	}
	return MediaModel{}, false
}

func (s *server) mediaRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /genimg/{sid}/{name}", s.genimg)
	m.HandleFunc("GET /genimg/{name}", s.genimgLegacy)
}

// serveIn sert name confiné au dossier root, type déduit de l'extension (WEB-08).
func serveIn(w http.ResponseWriter, r *http.Request, root, name string) {
	full := filepath.Join(root, filepath.FromSlash(name))
	if rel, err := filepath.Rel(root, full); err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if ct := mime.TypeByExtension(filepath.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Write(b)
}

func (s *server) genimg(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	if !session.ValidID(sid) {
		plain(w, http.StatusNotFound, "session invalide")
		return
	}
	serveIn(w, r, filepath.Join(s.store.Dir(sid), "generated"), r.PathValue("name"))
}

// genimgLegacy : emplacement hérité `var/generated/` (messages antérieurs au 2026-07-09).
func (s *server) genimgLegacy(w http.ResponseWriter, r *http.Request) {
	serveIn(w, r, filepath.Join(filepath.Dir(s.o.SessionsDir), "generated"), r.PathValue("name"))
}

// mediaOptionsHTML rend les options du sélecteur pour les modèles image puis vidéo.
func (s *server) mediaOptionsHTML(current string) []string {
	var images, videos []string
	for _, m := range s.o.Media.List() {
		sel := ""
		if m.ID == current {
			sel = " selected"
		}
		opt := fmt.Sprintf(`<option class="opt-%s" value="%s"%s title="%s">%s</option>`, m.Kind,
			html.EscapeString(m.ID), sel, html.EscapeString(m.Description), html.EscapeString(m.ID))
		if m.Kind == "video" {
			videos = append(videos, opt)
		} else {
			images = append(images, opt)
		}
	}
	return append(images, videos...)
}

var (
	quotedImage = regexp.MustCompile(`(?i)"([^"]+\.(?:png|jpe?g|webp|bmp))"`)
	absImage    = regexp.MustCompile(`(?i)[A-Za-z]:[\\/][^\s"']+\.(?:png|jpe?g|webp|bmp)`)
	formatTag   = regexp.MustCompile(`(?i)\[\s*format\s*:\s*([a-zà-ÿ -]+?)\s*\]\s*$`)
)

// sourceImage rend la première photo citée qui existe (entre guillemets, sinon chemin
// absolu Windows) et le message sans elle (MOD-41).
func sourceImage(message string) (string, string) {
	var cands []string
	for _, m := range quotedImage.FindAllStringSubmatch(message, -1) {
		cands = append(cands, m[1])
	}
	cands = append(cands, absImage.FindAllString(message, -1)...)
	for _, c := range cands {
		if fi, err := os.Stat(c); err == nil && fi.Mode().IsRegular() {
			text := strings.ReplaceAll(message, `"`+c+`"`, " ")
			return c, strings.TrimSpace(strings.ReplaceAll(text, c, " "))
		}
	}
	return "", message
}

// applyFormat retire la balise finale `[format: ...]` et rend la résolution qu'elle
// demande ; autre balise : résolution du modèle (MOD-42).
func applyFormat(prompt string, w, h int) (string, int, int) {
	m := formatTag.FindStringSubmatchIndex(prompt)
	if m == nil {
		return prompt, w, h
	}
	f := strings.ToLower(prompt[m[2]:m[3]])
	prompt = strings.TrimSpace(prompt[:m[0]])
	has := func(keys ...string) bool {
		for _, k := range keys {
			if strings.Contains(f, k) {
				return true
			}
		}
		return false
	}
	switch {
	case has("portrait", "full-body", "full body", "vertical"):
		return prompt, 832, 1216
	case has("landscape", "paysage", "wide", "horizontal"):
		return prompt, 1216, 832
	case has("square", "carr"):
		return prompt, 1024, 1024
	}
	return prompt, w, h
}

// refine fait reformuler la demande par le raffineur (MOD-42) ; "" si indisponible.
func (s *server) refine(ctx context.Context, mm MediaModel, rm Model, text string, photo bool, notice func(string)) string {
	if rm.Local && s.o.Ensure != nil {
		ectx, cancel := context.WithTimeout(ctx, 90*time.Second)
		err := s.o.Ensure(ectx, rm.ID, notice)
		cancel()
		if err != nil {
			return ""
		}
	}
	if photo {
		text = "[An input photo is attached; write an EDIT instruction: what to change, what must stay identical.] " + text
	}
	system := s.o.Media.RefinePrompt
	if mm.RefineHints != "" {
		system += "\n\nTARGET-MODEL RULES (override the above when they conflict):\n" + mm.RefineHints
	}
	res, err := s.call(ctx, rm, 180*time.Second, llm.Request{
		Messages:  []map[string]any{{"role": "system", "content": system}, {"role": "user", "content": text}},
		MaxTokens: 512, Extra: extra(rm, false),
	})
	if err != nil {
		s.logf("affinage %s : %v", rm.ID, err)
		return ""
	}
	return strings.Trim(strings.Join(strings.Fields(res.Text), " "), `"`)
}

// mediaTurn produit le média d'une session dont le modèle est image ou vidéo (WEB-21) ;
// faux si le modèle n'en est pas un. Le verrou de session est tenu.
func (s *server) mediaTurn(w http.ResponseWriter, r *http.Request, l *live, message string) bool {
	l.mu.Lock()
	mm, ok := s.mediaModel(l.s.Conv.Model)
	if !ok {
		l.mu.Unlock()
		return false
	}
	fork, after := isFork(r), 0
	if fork {
		if after = l.rewind(r, message); after < 0 {
			l.mu.Unlock()
			plain(w, http.StatusBadRequest, summarized)
			return true
		}
	}
	private := l.s.Conv.LocalOnly
	newTitle := ""
	if l.s.Title == "Nouvelle session" {
		l.s.Title = fallbackTitle(message)
		newTitle = l.s.Title
	}
	if !fork {
		l.s.Conv.Messages = append(l.s.Conv.Messages, map[string]any{"role": "user", "content": message})
	}
	s.save(l)
	l.active = true
	l.mu.Unlock()
	if fork {
		s.store.CutTimeline(l.id, after)
	} else {
		s.store.Append(l.id, "user", map[string]any{"content": message})
	}
	defer func() {
		l.mu.Lock()
		l.active = false
		l.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	write := func(e agent.Event) {
		w.Write(frame(e))
		rc.Flush()
	}
	status := func(label string) { write(agent.Event{Type: "status", Fields: map[string]any{"label": label}}) }
	notice := func(text string) { write(agent.Event{Type: "notice", Fields: map[string]any{"text": text}}) }
	defer status("")
	if newTitle != "" {
		write(agent.Event{Type: "session_title", Fields: map[string]any{"id": l.id, "title": newTitle}})
	}
	finish := func(md string) {
		s.update(l, func(ss *session.Session) {
			ss.Conv.Messages = append(ss.Conv.Messages, map[string]any{"role": "assistant", "content": md})
		})
		s.store.Append(l.id, "text", map[string]any{"text": md})
		write(agent.Event{Type: "text", Fields: map[string]any{"text": md}})
	}
	if s.o.StayAwake != nil {
		defer s.o.StayAwake()()
	}
	ctx := session.WithPrivate(r.Context(), private)
	status("préparation du moteur image…")
	if !s.acquireMachineAs(ctx, write, "image") {
		return true
	}
	defer s.machine.release()

	src, text := sourceImage(message)
	prompt, refined := text, false
	if rm, known := s.textModel(mm.Refiner); known && !(private && !rm.Local) {
		status("affinage du prompt (" + mm.Refiner + ")…")
		if out := s.refine(calltrace.WithDefault(s.traced(ctx, l.id), "annex"), mm, rm, text, src != "", notice); out != "" {
			prompt, refined = out, true
		} else {
			notice("affinage indisponible — prompt envoyé tel quel.")
		}
	}
	prompt, width, height := applyFormat(prompt, mm.Width, mm.Height)
	if s.o.Media.UnloadLocal != nil {
		s.o.Media.UnloadLocal() // VRAM libre pour la diffusion (MOD-43)
	}
	md, err := s.generate(ctx, l.id, mm, prompt, src, width, height, status)
	var ce *media.ComfyError
	switch {
	case errors.As(err, &ce):
		md = "[génération d'image interrompue : " + ce.Msg + "]"
	case err != nil:
		s.logf("image : session %s, modèle %s : %v", l.id, mm.ID, err)
		md = "[génération d'image interrompue : erreur interne — " + truncRunes(err.Error(), 160) + "]"
	case refined:
		md += "\n\nPrompt affiné (" + mm.Refiner + ") : `" + prompt + "`"
	}
	finish(md)
	return true
}

// textModel rend le modèle texte d'id donné, s'il est au catalogue.
func (s *server) textModel(id string) (Model, bool) {
	for _, m := range s.catalogue() {
		if id != "" && m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

// generate fait tourner le moteur et enregistre le média dans la session ; rend le
// Markdown du fil (MOD-41, WEB-21).
func (s *server) generate(ctx context.Context, sid string, mm MediaModel, prompt, src string, width, height int, status func(string)) (string, error) {
	if mm.Engine == nil {
		return "", &media.ComfyError{Msg: "moteur ComfyUI non configuré"}
	}
	if err := mm.Engine.EnsureUp(ctx); err != nil {
		return "", err
	}
	status("génération de l'image…")
	workflow, err := os.ReadFile(mm.Workflow)
	if err != nil {
		return "", &media.ComfyError{Msg: "workflow.json illisible : " + err.Error()}
	}
	data, ext, err := mm.Engine.Generate(ctx, string(workflow), prompt, time.Duration(mm.Timeout)*time.Second, src, width, height)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(s.store.Dir(sid), "generated")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := fmt.Sprintf("loom_%d%s", time.Now().UnixMilli(), ext)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	url := "/genimg/" + sid + "/" + name
	switch ext {
	case ".png", ".jpg", ".jpeg", ".webp":
		alt := prompt
		if alt == "" {
			alt = "image"
		}
		return "![" + truncRunes(alt, 80) + "](" + url + ")\n\nImage écrite : `" + path + "`", nil
	}
	return "[vidéo générée — cliquer pour lire](" + url + ")\n\nVidéo écrite : `" + path + "`", nil
}

// freeImageEngines rend la VRAM des moteurs image vivants avant une génération texte
// locale ; leur cache RAM n'est gardé que si le LLM tient à côté avec 4096 Mo de marge.
// Rend la notice à afficher, "" sinon (MOD-43).
func (s *server) freeImageEngines(modelID string) string {
	seen := map[*media.Comfy]bool{}
	var up []*media.Comfy
	for _, m := range s.o.Media.List() {
		if m.Engine != nil && !seen[m.Engine] {
			seen[m.Engine] = true
			if m.Engine.IsUp(500 * time.Millisecond) {
				up = append(up, m.Engine)
			}
		}
	}
	if len(up) == 0 {
		return ""
	}
	size := 0
	if s.o.Media.LocalSizeMB != nil {
		size = s.o.Media.LocalSizeMB(modelID)
	}
	keep := size > 0 && s.o.Media.RAMAvailableMB != nil && s.o.Media.RAMAvailableMB() >= size+4096
	for _, e := range up {
		e.Free(keep)
	}
	if keep {
		return ""
	}
	return "moteur image déchargé de la RAM (insuffisante pour garder LLM + cache image ensemble) : " +
		"la prochaine image repaiera le chargement disque."
}
