package install

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// WizardDeps : ce que l'assistant /add-model sait de la machine.
type WizardDeps struct {
	Config    func() *config.Config // configuration courante (racines, modèles)
	HF        *hf.Client
	Machine   func() Machine // recommandation (CAL-52 : RAM totale, VRAM totale si discrète)
	ServerBin func() string  // llama-server configuré : formats et test de chargement
	Hold      func() func()  // garde-éveil pendant le téléchargement (CAL-22)
}

// Wizard est l'assistant /add-model d'une session : recherche, dépôt, quant, id,
// disque, téléchargement (CAL-52) ; ou distant : URL, clé (héritée), modèle, id (CAL-51).
type Wizard struct {
	d     WizardDeps
	state string

	// local
	hits   []hf.Repo
	repo   string
	quants []Quant
	alts   []string // dépôts proposés par lettre quand rien n'est recommandé (CAL-21)
	pick   Quant
	mmproj string
	id     string
	job    *Job

	// distant
	url, key, model string
	models          []string

	mu       sync.Mutex
	finished bool // téléchargement, finalisation et test terminés
	mounted  bool // montage pas encore signalé
}

// NewWizard prépare un assistant.
func NewWizard(d WizardDeps) *Wizard {
	if d.HF == nil {
		d.HF = &hf.Client{}
	}
	return &Wizard{d: d}
}

var urlRe = regexp.MustCompile(`https?://\S+`)

// Status : téléchargement en cours et sa progression, puis le message de fin ; mounted
// vaut true une seule fois quand un modèle vient d'être installé (à monter au sélecteur).
func (w *Wizard) Status() (busy bool, status string, mounted bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	j := w.job
	if j == nil {
		return false, "", false
	}
	if !w.finished {
		return true, fmt.Sprintf("Téléchargement… %d/%d Mo", j.ProgressMB(), j.TotalMB), false
	}
	mounted, w.mounted = w.mounted, false
	return false, j.Message, mounted
}

// Step traite un message ; secret : la réponse attendue est une clé (saisie masquée).
func (w *Wizard) Step(msg string) (reply string, choices []string, secret, done, changed bool) {
	msg = strings.TrimSpace(msg)
	if rest, ok := strings.CutPrefix(msg, "/add-model"); ok {
		rest = strings.TrimSpace(rest)
		if u := urlRe.FindStringIndex(rest); u != nil {
			warn := ""
			if strings.TrimSpace(rest[u[1]:]) != "" {
				warn = "Le texte qui suit l'URL est ignoré ; si c'était une clé, régénère-la (elle a circulé en clair).\n"
			}
			r, c, s := w.remoteURL(rest[u[0]:u[1]])
			return warn + r, c, s, false, false
		}
		kind, query, _ := strings.Cut(rest, " ")
		switch strings.ToLower(kind) {
		case "local":
			if strings.TrimSpace(query) != "" {
				r, c := w.search(query)
				return r, c, false, false, false
			}
			w.state = "query"
			return "Quel modèle ? Un nom à chercher, une URL ou un id Hugging Face (org/repo).", nil, false, false, false
		case "distant", "remote":
			w.state = "url"
			return "URL de base de l'API OpenAI-compatible (ex. https://api.exemple.com/v1) :", nil, false, false, false
		}
		w.state = "kind"
		return "Ajouter un modèle local (téléchargé depuis Hugging Face, recommandé selon ta machine) ou distant (API OpenAI-compatible) ?", []string{"local", "distant"}, false, false, false
	}
	switch w.state {
	case "kind":
		return w.Step("/add-model " + msg)
	case "query":
		r, c := w.search(msg)
		return r, c, false, false, false
	case "repo":
		if n, err := strconv.Atoi(msg); err == nil && n >= 1 && n <= len(w.hits) {
			r, c := w.inventory(w.hits[n-1].ID)
			return r, c, false, false, false
		}
		r, c := w.search(msg) // texte libre : nouvelle recherche
		return r, c, false, false, false
	case "quant":
		if i := letterIndex(msg); i >= 0 && i < len(w.alts) { // alternative (CAL-21)
			r, c := w.inventory(w.alts[i])
			return r, c, false, false, false
		}
		n, err := strconv.Atoi(msg)
		if err != nil || n < 1 || n > len(w.quants) {
			return "Choisis un numéro de la liste.", numbers(len(w.quants)), false, false, false
		}
		w.pick, w.id, w.state = w.quants[n-1], DeriveID(w.repo), "id"
		return fmt.Sprintf("Id du modèle : %s (réponds « ok » pour l'accepter, ou tape un autre id).", w.id), []string{"ok"}, false, false, false
	case "id":
		if !strings.EqualFold(msg, "ok") {
			w.id = msg
		}
		if root, ok := w.interrupted(); ok { // même dépôt, même quant, même id : reprise (CAL-23)
			return w.download(root), nil, false, false, false
		}
		if err := w.freeID(w.id); err != "" {
			return err, []string{"ok"}, false, false, false
		}
		roots := w.d.Config().ModelsRoots
		if len(roots) > 1 {
			w.state = "root"
			var lines []string
			for i, r := range roots {
				lines = append(lines, fmt.Sprintf("%d. %s (%d Go libres)", i+1, r, runtime.FreeDiskGB(r)))
			}
			return "Sur quel disque ?\n" + strings.Join(lines, "\n"), numbers(len(roots)), false, false, false
		}
		return w.download(roots[0]), nil, false, false, false
	case "root":
		roots := w.d.Config().ModelsRoots
		n, err := strconv.Atoi(msg)
		if err != nil || n < 1 || n > len(roots) {
			n = 1
		}
		return w.download(roots[n-1]), nil, false, false, false
	case "url":
		r, c, s := w.remoteURL(msg)
		return r, c, s, false, false
	case "key":
		r, c, s := w.remoteKey(msg)
		return r, c, s, false, false
	case "model":
		if n, err := strconv.Atoi(msg); err == nil && n >= 1 && n <= len(w.models) {
			msg = w.models[n-1]
		}
		w.model, w.state = msg, "rid"
		w.id = DeriveID("x/" + msg)
		return fmt.Sprintf("Id du modèle : %s (« ok » pour l'accepter, ou un autre id ; réglages avancés : contexte=N, max_tokens=N, vision=oui).", w.id), []string{"ok"}, false, false, false
	case "rid":
		return w.remoteSave(msg)
	}
	return "Lance /add-model pour commencer.", nil, false, true, false
}

func numbers(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = strconv.Itoa(i + 1)
	}
	return out
}

func (w *Wizard) machine() Machine {
	if w.d.Machine == nil {
		return Machine{Margin: 6144, Context: 16384, Slots: 1}
	}
	return w.d.Machine()
}

func (w *Wizard) search(q string) (string, []string) {
	if repo, ok := hf.ParseRepo(q); ok {
		return w.inventory(repo)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hits, err := w.d.HF.Search(ctx, q)
	if err != nil {
		w.state = "query"
		return err.Error(), nil
	}
	m := w.machine()
	kept, hidden := hf.FilterByBudget(hits, max(0, m.VRAMMB+m.RAMMB-m.Margin))
	w.hits, w.state = kept, "repo"
	if len(kept) == 0 {
		return fmt.Sprintf("Aucun dépôt GGUF jouable sur cette machine pour « %s » (%d masqué(s)). Une autre recherche ?", q, hidden), nil
	}
	var b strings.Builder
	for i, h := range kept {
		fmt.Fprintf(&b, "%d. %s (%d téléchargements)\n", i+1, h.ID, h.Downloads)
	}
	if hidden > 0 {
		fmt.Fprintf(&b, "%d résultat(s) masqué(s) : trop gros pour cette machine.\n", hidden)
	}
	b.WriteString("Choisis un numéro, ou tape une autre recherche.")
	return b.String(), numbers(len(kept))
}

func (w *Wizard) inventory(repo string) (string, []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	files, err := w.d.HF.Files(ctx, repo)
	if err != nil {
		w.state = "query"
		return err.Error(), nil
	}
	var sup map[string]bool
	if w.d.ServerBin != nil {
		sup = SupportedFormats(w.d.ServerBin())
	}
	a := Analyze(ctx, w.d.HF, repo, files, sup)
	m := w.machine()
	w.repo, w.quants, w.mmproj, w.alts = repo, Recommend(repo, files, a, sup, m), "", nil
	var mm []string
	for _, f := range files {
		if f.MMProj {
			mm = append(mm, f.Filename)
		}
	}
	if len(mm) > 0 {
		sort.Strings(mm)
		w.mmproj = mm[0] // premier par ordre alphabétique (CAL-52)
	}
	if len(w.quants) == 0 {
		w.state = "query"
		return "Le dépôt « " + repo + " » n'expose aucun GGUF chargeable. Une autre recherche ?", nil
	}
	w.state = "quant"
	text, choices := "Quants de "+repo+" :\n"+Inventory(w.quants), numbers(len(w.quants))
	if !slices.ContainsFunc(w.quants, func(q Quant) bool { return q.Recommended }) {
		alts := Alternatives(ctx, w.d.HF, repo, a, func(r string, f []hf.File) []Quant {
			return Recommend(r, f, Analyze(ctx, w.d.HF, r, f, sup), sup, m)
		})
		text += AlternativesText(alts)
		for i, al := range alts {
			w.alts = append(w.alts, al.Repo)
			choices = append(choices, string(rune('a'+i)))
		}
	}
	return text + "Choisis un numéro (le choix reste libre, même « ne tiendra pas »).", choices
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)

// freeID : "" si l'id est valide et absent du sélecteur.
func (w *Wizard) freeID(id string) string {
	if !idRe.MatchString(id) {
		return "Id invalide (lettres, chiffres, -_., 100 caractères au plus, pas de point initial) : tape un autre id."
	}
	c := w.d.Config()
	for _, l := range c.Locals {
		if l.ID == id {
			return "« " + id + " » existe déjà : tape un autre id."
		}
	}
	for _, r := range c.Remotes {
		if r.ID == id {
			return "« " + id + " » existe déjà : tape un autre id."
		}
	}
	for _, root := range c.ModelsRoots {
		if _, err := os.Stat(filepath.Join(root, "local", "text", id)); err == nil {
			return "Un dossier « " + id + " » existe déjà sous " + root + " : tape un autre id."
		}
	}
	return ""
}

// interrupted : racine où un téléchargement du même dépôt et du même quant est resté en
// plan sous cet id (model.toml tel que /add-model l'a écrit, jamais finalisé).
func (w *Wizard) interrupted() (string, bool) {
	if !idRe.MatchString(w.id) {
		return "", false
	}
	want := modelDoc(w.repo, w.pick.Filename, w.pick.SizeMB, w.mmproj).String()
	for _, root := range w.d.Config().ModelsRoots {
		b, err := os.ReadFile(filepath.Join(root, "local", "text", w.id, "model.toml"))
		if err == nil && strings.ReplaceAll(string(b), "\r\n", "\n") == want {
			return root, true
		}
	}
	return "", false
}

// downloading : dossiers dont un téléchargement tourne, toutes sessions confondues ; deux
// téléchargements du même partiel le corrompraient.
var downloading sync.Map

func (w *Wizard) download(root string) string {
	dir := filepath.Join(root, "local", "text", w.id)
	if _, busy := downloading.LoadOrStore(dir, true); busy {
		return "Un téléchargement est déjà en cours dans " + dir + " : attends sa fin."
	}
	if err := WriteModelTOML(dir, w.repo, w.pick.Filename, w.pick.SizeMB, w.mmproj); err != nil {
		w.state = ""
		downloading.Delete(dir)
		return "Écriture du model.toml impossible : " + err.Error()
	}
	files := append([]string{}, w.pick.Parts...)
	if w.mmproj != "" {
		files = append(files, w.mmproj)
	}
	bin := ""
	if w.d.ServerBin != nil {
		bin = w.d.ServerBin()
	}
	j := &Job{ID: w.id, Repo: w.repo, Dir: dir, Files: files, TotalMB: w.pick.SizeMB, ServerBin: bin, Fetch: w.d.HF.Ensure, Hold: w.d.Hold}
	w.mu.Lock()
	w.job, w.finished, w.state = j, false, "download"
	w.mu.Unlock()
	go func() {
		j.Run(context.Background())
		downloading.Delete(dir)
		w.mu.Lock()
		w.finished, w.mounted = true, j.Mounted
		w.mu.Unlock()
	}()
	return fmt.Sprintf("Téléchargement de %s (%d Mo) dans %s : il continue même si tu fermes l'onglet.", w.pick.Filename, w.pick.SizeMB, dir)
}

// sibling : premier distant (ordre des ids) de même base_url qui a une clé (CAL-51).
func (w *Wizard) sibling(url string) (config.Remote, bool) {
	clean := strings.TrimRight(strings.TrimSpace(url), "/")
	for _, r := range w.d.Config().Remotes { // déjà triés par id
		if strings.TrimRight(strings.TrimSpace(r.BaseURL), "/") == clean && r.APIKey != "" {
			return r, true
		}
	}
	return config.Remote{}, false
}

func (w *Wizard) remoteURL(u string) (string, []string, bool) {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		w.state = "url"
		return "URL invalide : elle doit commencer par http:// ou https://.", nil, false
	}
	w.url, w.state = u, "key"
	if s, ok := w.sibling(u); ok {
		return fmt.Sprintf("Clé d'API : « hériter » pour reprendre celle de « %s » (même URL), « aucune » pour s'en passer, ou colle une clé.", s.ID), []string{"hériter", "aucune"}, true
	}
	return "Clé d'API (« aucune » pour s'en passer) :", []string{"aucune"}, true
}

func (w *Wizard) remoteKey(answer string) (string, []string, bool) {
	switch strings.ToLower(answer) {
	case "", "hériter", "heriter", "inherit", "entrée", "entree", "enter":
		s, ok := w.sibling(w.url)
		if !ok {
			return "Aucun distant de même URL n'a de clé à hériter : colle une clé, ou « aucune ».", []string{"aucune"}, true
		}
		w.key = s.APIKey
	case "aucune", "none", "-":
		w.key = ""
	default:
		w.key = answer
	}
	w.state, w.models = "model", listModels(w.url, w.key)
	if len(w.models) == 0 {
		return "Liste des modèles indisponible : tape le nom du modèle chez le fournisseur.", nil, false
	}
	shown := w.models
	if len(shown) > 30 {
		shown = shown[:30]
	}
	return "Modèle chez le fournisseur (numéro ou nom) :", shown, false
}

// listModels : GET <base>/models, clé en Bearer, 10 s ; ids triés (CAL-51).
func listModels(base, key string) []string {
	req, err := http.NewRequest(http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil {
		return nil
	}
	var ids []string
	for _, d := range body.Data {
		ids = append(ids, d.ID)
	}
	sort.Strings(ids)
	return ids
}

func (w *Wizard) remoteSave(answer string) (string, []string, bool, bool, bool) {
	fields := strings.Fields(answer)
	ctx, maxTok, vision := 0, 0, false
	if len(fields) > 0 && !strings.Contains(fields[0], "=") && !strings.EqualFold(fields[0], "ok") {
		w.id = fields[0]
	}
	for _, f := range fields {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(k) {
		case "contexte", "context":
			ctx, _ = strconv.Atoi(v)
		case "max_tokens":
			maxTok, _ = strconv.Atoi(v)
		case "vision":
			vision = strings.EqualFold(v, "oui") || strings.EqualFold(v, "yes") || v == "1" || strings.EqualFold(v, "true")
		}
	}
	if err := w.freeID(w.id); err != "" {
		return err, []string{"ok"}, false, false, false
	}
	dir := filepath.Join(w.d.Config().ModelsRoots[0], "remote", w.id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err.Error(), nil, false, true, false
	}
	d := config.ParseDoc("")
	d.Set("base_url", w.url)
	d.Set("model", w.model)
	if w.key != "" {
		d.Set("api_key", w.key)
	}
	if ctx > 0 {
		d.Set("context", ctx)
	}
	if maxTok > 0 {
		d.Set("max_tokens", maxTok)
	}
	if vision {
		d.Set("vision", true)
	}
	if err := d.WriteFile(filepath.Join(dir, "model.toml")); err != nil {
		return err.Error(), nil, false, true, false
	}
	w.state = ""
	return fmt.Sprintf("Modèle distant « %s » ajouté — disponible dans le sélecteur.", w.id), nil, false, true, true
}
