package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
)

// Textes des notices de démarrage, portés de loom/web/routes/chat.py:625-690.
const (
	noticeOff     = "serveur modèle éteint : démarrage de la stack en cours…"
	noticeUp      = "serveur modèle démarré."
	noticeLoading = "chargement du modèle en mémoire : la première réponse met plus de temps à démarrer…"
)

// Cadences de l'attente de démarrage (WEB-13) ; variables pour les tests.
var (
	pollEvery   = 700 * time.Millisecond
	noticeEvery = 15 * time.Second
)

// keepArchives : archives de journaux gardées par dossier (MOD-19).
const keepArchives = 40

// Manager gère l'unique llama-server lancé par go-loom : une instance à la fois,
// changer de modèle local = l'arrêter puis le relancer (MOD-09, MOD-20). Un serveur
// lancé hors go-loom n'est jamais arrêté.
type Manager struct {
	// Fetch télécharge un fichier de poids manquant dans le dossier du modèle (MOD-05,
	// typiquement hf.Client.Ensure) ; nil = un fichier absent est une erreur.
	Fetch func(ctx context.Context, repo, name, dir string) error
	// Awake est tenu pendant ces téléchargements (MOD-47) ; nil = rien.
	Awake *StayAwake

	root string
	sem  chan struct{} // sérialise décision, arrêt et lancement (pas l'attente)
	http *http.Client

	mu     sync.Mutex
	srv    config.Server
	models map[string]config.Local
	cur    *proc
	help   map[string]bool // sonde --help par binaire (MOD-15)
}

type proc struct {
	id      string
	def     config.Local
	srv     config.Server // StartTimeout à 0 : n'entre pas dans la comparaison
	child   *Child
	stopped atomic.Bool // arrêt voulu (Stop, bascule), pas une panne
}

func (p *proc) alive() bool { return p != nil && p.child.Alive() }

// State est l'état du serveur local, sondé à l'appel (MOD-22). Pour GET
// /machine_state : model_loaded = Ready && Model == modèle de la session, loading =
// Managed && Reachable && !Ready, any_loaded = Ready, starting = Managed && !Reachable.
type State struct {
	Reachable bool   // une réponse HTTP sur le port, quelle qu'elle soit
	Ready     bool   // /health répond 200 : modèle chargé
	Managed   bool   // un llama-server lancé par go-loom est vivant
	Model     string // id du modèle géré, "" sinon
}

// New prépare le gestionnaire ; rien n'est lancé avant le premier Ensure. root :
// racine de données (var/ y vit, CFG-05).
func New(root string, srv config.Server, locals []config.Local) *Manager {
	m := &Manager{root: root, sem: make(chan struct{}, 1), help: map[string]bool{},
		http: &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}}
	m.Configure(srv, locals)
	return m
}

// Configure remplace la définition des modèles et du serveur. Rien n'est relancé
// tout de suite : le prochain Ensure du modèle en cours le relance si sa définition
// a changé ; un autre modèle prend la nouvelle au chargement (MOD-21).
func (m *Manager) Configure(srv config.Server, locals []config.Local) {
	models := make(map[string]config.Local, len(locals))
	for _, l := range locals {
		models[l.ID] = l
	}
	m.mu.Lock()
	m.srv, m.models = srv, models
	m.mu.Unlock()
}

func (m *Manager) server() config.Server {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.srv
}

// URL est la base OpenAI du serveur local.
func (m *Manager) URL() string { return fmt.Sprintf("http://127.0.0.1:%d/v1", m.server().Port) }

// Ensure rend le modèle local id prêt à répondre : réutilise l'instance en cours,
// bascule (arrêt puis relance) ou démarre, puis attend que /health réponde 200, au
// plus [server] start_timeout. notice reçoit les phases visibles (WEB-13). Annuler
// ctx (STOP) cesse d'attendre sans arrêter le chargement. Un délai dépassé rend nil :
// la génération est tentée quand même.
//
// L'appelant sérialise les générations locales (WEB-23) autour d'Ensure et du tour :
// un Ensure vers un autre modèle coupe celui qui génère.
func (m *Manager) Ensure(ctx context.Context, id string, notice func(string)) error {
	if notice == nil {
		notice = func(string) {}
	}
	p, cold, err := m.prepare(ctx, id, notice)
	if err != nil || p == nil {
		return err
	}
	return m.wait(ctx, p, cold, notice)
}

// prepare décide sous le sémaphore : réutiliser, basculer ou démarrer. p = nil sans
// erreur : un serveur hors go-loom occupe le port, on s'en sert sans y toucher.
func (m *Manager) prepare(ctx context.Context, id string, notice func(string)) (p *proc, cold bool, err error) {
	select {
	case m.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	defer func() { <-m.sem }()
	m.mu.Lock()
	def, ok := m.models[id]
	srv, cur := m.srv, m.cur
	m.mu.Unlock()
	if !ok {
		return nil, false, fmt.Errorf("modèle local inconnu : %s", id)
	}
	srv.StartTimeout, cold = 0, true
	if !cur.alive() {
		// On ne démarre que si rien ne répond : un serveur lancé hors go-loom sert tel
		// quel, sans exiger le GGUF local ni y toucher (MOD-09).
		if reachable, _ := m.health(srv.Port); reachable {
			return nil, false, nil
		}
	}
	if err := m.ensureFiles(ctx, def, notice); err != nil {
		return nil, false, err // avant tout arrêt : le modèle en cours reste servi
	}
	if cur.alive() {
		if cur.id == id && reflect.DeepEqual(cur.def, def) && reflect.DeepEqual(cur.srv, srv) {
			return cur, false, nil
		}
		notice(noticeLoading)
		m.stopLocked()
		cold = false
	} else {
		notice(noticeOff)
	}
	p, err = m.launch(def, srv)
	return p, cold, err
}

// wait attend /health 200 en émettant les notices de WEB-13.
func (m *Manager) wait(ctx context.Context, p *proc, cold bool, notice func(string)) error {
	start, last := time.Now(), time.Now()
	timeout := time.Duration(m.server().StartTimeout) * time.Second
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	said := !cold
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		reachable, ready := m.health(p.srv.Port)
		if reachable && !said {
			said = true
			notice(noticeUp)
			if !ready {
				notice(noticeLoading)
			}
		}
		if ready {
			return nil
		}
		select {
		case <-p.child.Done():
			if p.stopped.Load() {
				return errors.New("serveur modèle arrêté pendant son démarrage")
			}
			notice("le serveur modèle s'est ARRÊTÉ pendant le démarrage — la génération va échouer (cause : var/logs/serve.log).")
			return fmt.Errorf("llama-server (%s) s'est arrêté pendant le démarrage (%s) : voir var/logs/serve.log", p.id, p.child.Cmd.ProcessState)
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		elapsed := time.Since(start)
		if elapsed >= timeout {
			notice(fmt.Sprintf("le serveur modèle charge encore après %d s — la génération est tentée quand même ; si elle échoue, réessaie dans un moment (détails : var/logs/serve.log).", int(elapsed.Seconds())))
			return nil
		}
		if time.Since(last) >= noticeEvery {
			last = time.Now()
			notice(fmt.Sprintf("chargement du modèle en cours… (%d s, un gros modèle peut prendre plusieurs minutes)", int(elapsed.Seconds())))
		}
	}
}

// health sonde /health (2 s) : toute réponse HTTP = joignable, 200 = prêt (MOD-22).
func (m *Manager) health(port int) (reachable, ready bool) {
	resp, err := m.http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		return false, false
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return true, resp.StatusCode == http.StatusOK
}

// launch démarre llama-server pour def. Sa sortie va dans var/logs/serve.log, vidé à
// chaque lancement (MOD-19).
func (m *Manager) launch(def config.Local, srv config.Server) (*proc, error) {
	bin := def.ServerBin
	if bin == "" {
		bin = srv.Bin
	}
	hw := Detect(bin)
	// Copie : p.def reste la définition de la configuration, comparée au Ensure suivant.
	args := Args(WithLazy(def), srv, hw, m.loadMode(bin), m.root)
	logs := filepath.Join(m.root, "var", "logs")
	for _, d := range []string{filepath.Join(logs, "llama"), filepath.FromSlash(slotsDir(m.root))} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	archive(filepath.FromSlash(logFile(m.root, def.ID)))
	log, err := os.Create(filepath.Join(logs, "serve.log"))
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(log, "[loom] Profil détecté : %+v\n[loom] Lancement : %s\n", hw, strings.Join(args, " "))
	cmd := exec.Command(exe(args[0]), args[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = m.root, log, log
	child, err := Spawn(cmd, func() { log.Close() })
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
			err = fmt.Errorf("[loom] ERREUR : binaire '%s' introuvable. Lance '%s' pour installer llama.cpp, ou renseigne 'bin' dans config/local.toml.", bin, llamacpp.SetupCommand)
		}
		fmt.Fprintln(log, err)
		log.Close()
		return nil, err
	}
	if child.AttachErr != nil {
		fmt.Fprintf(log, "[loom] avertissement : llama-server ne mourra pas avec go-loom en cas de plantage (%v)\n", child.AttachErr)
	}
	p := &proc{id: def.ID, def: def, srv: srv, child: child}
	m.mu.Lock()
	m.cur = p
	m.mu.Unlock()
	return p, nil
}

// ensureFiles vérifie chaque partie du GGUF et le projecteur, et télécharge ce qui
// manque dans le dossier du modèle, garde-éveil tenu (MOD-05).
func (m *Manager) ensureFiles(ctx context.Context, def config.Local, notice func(string)) error {
	names := hf.Parts(def.Filename)
	if def.Mmproj != "" {
		names = append(names, def.Mmproj)
	}
	for _, name := range names {
		path := weights(def.Dir, name)
		if _, err := os.Stat(path); err == nil {
			continue
		}
		if m.Fetch == nil || filepath.IsAbs(name) {
			return fmt.Errorf("[loom] modèle %s : fichier absent : %s (à poser là, source : https://huggingface.co/%s)", def.ID, path, def.Repo)
		}
		notice("téléchargement du modèle manquant : " + name + " (la réponse attendra la fin)")
		if m.Awake != nil {
			m.Awake.Acquire()
		}
		err := m.Fetch(ctx, def.Repo, name, def.Dir)
		if m.Awake != nil {
			m.Awake.Release()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Stop arrête l'arbre du llama-server géré et rend RAM et VRAM ; false si aucune
// instance gérée ne tournait (MOD-10).
func (m *Manager) Stop() bool {
	m.sem <- struct{}{}
	defer func() { <-m.sem }()
	return m.stopLocked()
}

// Unload libère la VRAM sans toucher à la sélection : arrête le modèle géré (le
// prochain Ensure le relance). false seulement si un serveur hors go-loom tient le
// port (MOD-23).
func (m *Manager) Unload() bool {
	m.sem <- struct{}{}
	defer func() { <-m.sem }()
	if m.stopLocked() {
		return true
	}
	reachable, _ := m.health(m.server().Port)
	return !reachable
}

func (m *Manager) stopLocked() bool {
	m.mu.Lock()
	p := m.cur
	m.cur = nil
	m.mu.Unlock()
	if !p.alive() {
		return false
	}
	p.stopped.Store(true)
	p.child.Stop()
	return true
}

// State sonde l'état du serveur local (MOD-22).
func (m *Manager) State() State {
	m.mu.Lock()
	p, port := m.cur, m.srv.Port
	m.mu.Unlock()
	var st State
	if p.alive() {
		st.Managed, st.Model, port = true, p.id, p.srv.Port
	}
	st.Reachable, st.Ready = m.health(port)
	return st
}

// LoadMode : le binaire mentionne `--load-mode` dans `--help` (20 s) ; injoignable =
// false, donc `--no-mmap` (MOD-15).
func LoadMode(bin string) bool {
	out, responded := probe(20*time.Second, exe(bin), "--help")
	return responded && strings.Contains(out, "--load-mode")
}

// ResidentMB : poids que def gardera en mémoire avec son binaire, engram lu sur le
// disque exclu (ResidentMB, sonde --help en cache).
func (m *Manager) ResidentMB(def config.Local) int {
	bin := def.ServerBin
	if bin == "" {
		bin = m.server().Bin
	}
	return ResidentMB(WithLazy(def), m.loadMode(bin))
}

// loadMode : LoadMode en cache par chemin de binaire.
func (m *Manager) loadMode(bin string) bool {
	m.mu.Lock()
	v, ok := m.help[bin]
	m.mu.Unlock()
	if ok {
		return v
	}
	v = LoadMode(bin)
	m.mu.Lock()
	m.help[bin] = v
	m.mu.Unlock()
	return v
}

// archive copie le journal d'un modèle dans archive/<nom>-AAAAMMJJ-HHMMSS.log (date
// de modification) avant que llama-server ne l'écrase ; vide ou déjà archivé à la
// même taille : rien. Garde les 40 plus récentes (MOD-19). Best-effort.
func archive(path string) {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() == 0 {
		return
	}
	dir := filepath.Join(filepath.Dir(path), "archive")
	dest := filepath.Join(dir, strings.TrimSuffix(filepath.Base(path), ".log")+"-"+fi.ModTime().Format("20060102-150405")+".log")
	if d, err := os.Stat(dest); err == nil && d.Size() == fi.Size() {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil || os.MkdirAll(dir, 0o755) != nil || os.WriteFile(dest, b, 0o644) != nil {
		return
	}
	os.Chtimes(dest, fi.ModTime(), fi.ModTime())
	prune(dir)
}

func prune(dir string) {
	entries, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	if len(entries) <= keepArchives {
		return
	}
	mtime := map[string]time.Time{}
	for _, e := range entries {
		if fi, err := os.Stat(e); err == nil {
			mtime[e] = fi.ModTime()
		}
	}
	sort.Slice(entries, func(i, j int) bool { return mtime[entries[i]].Before(mtime[entries[j]]) })
	for _, e := range entries[:len(entries)-keepArchives] {
		os.Remove(e)
	}
}
