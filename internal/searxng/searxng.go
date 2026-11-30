// Package searxng gère l'instance SearXNG locale de web_search (MOD-45) : installation
// sur demande dans Docker, relance d'un conteneur arrêté, mise à jour. Aucune image
// n'est téléchargée sans demande explicite (install, update).
package searxng

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	Container   = "loom-searxng"
	Image       = "searxng/searxng"
	DefaultPort = 8890 // 8080 = llama-swap, 8888 souvent pris par Jupyter
)

// Manager pilote le conteneur géré.
type Manager struct {
	Root string    // racine de données : var/searxng, config/local.toml
	Out  io.Writer // messages à l'utilisateur
	// Docker exécute la CLI docker ; nil = `docker` du PATH.
	Docker      func(timeout time.Duration, args ...string) (stdout, stderr string, err error)
	StartWait   time.Duration // attente après docker start (défaut 12 s)
	InstallWait time.Duration // attente à l'installation (défaut 60 s)
	HubURL      string        // tag latest publié ; "" = Docker Hub
}

// HubTagURL : tag `latest` de l'image sur Docker Hub.
const HubTagURL = "https://hub.docker.com/v2/repositories/searxng/searxng/tags/latest"

func cliDocker(timeout time.Duration, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

func (m *Manager) docker(timeout time.Duration, args ...string) (string, string, error) {
	if m.Docker != nil {
		return m.Docker(timeout, args...)
	}
	return cliDocker(timeout, args...)
}

func (m *Manager) say(format string, a ...any) {
	if m.Out != nil {
		fmt.Fprintf(m.Out, format+"\n", a...)
	}
}

func or(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// DockerAvailable : CLI présente et démon joignable.
func (m *Manager) DockerAvailable() bool {
	_, _, err := m.docker(30*time.Second, "version", "--format", "{{.Server.Version}}")
	return err == nil
}

// ContainerState rend running, exited... ou absent.
func (m *Manager) ContainerState() string {
	out, _, err := m.docker(30*time.Second, "inspect", "-f", "{{.State.Status}}", Container)
	if err != nil {
		return "absent"
	}
	return strings.TrimSpace(out)
}

// IsReady : /healthz répond 200 en 2 s.
func IsReady(url string) bool {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(strings.TrimRight(url, "/") + "/healthz")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitReady(url string, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if IsReady(url) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

// EnsureRunning rend l'instance joignable si possible sans rien installer : prête ->
// vrai ; conteneur géré arrêté -> docker start puis attente ; sinon faux (web_search
// retombe sur ddgs).
func (m *Manager) EnsureRunning(url string) bool {
	if IsReady(url) {
		return true
	}
	if m.ContainerState() != "exited" || !m.DockerAvailable() {
		return false
	}
	if _, _, err := m.docker(30*time.Second, "start", Container); err != nil {
		return false
	}
	return waitReady(url, or(m.StartWait, 12*time.Second))
}

func (m *Manager) settingsDir() string { return filepath.Join(m.Root, "var", "searxng") }

// writeSettings écrit settings.yml une seule fois : l'image officielle refuse
// format=json par défaut.
func (m *Manager) writeSettings() error {
	if err := os.MkdirAll(m.settingsDir(), 0o755); err != nil {
		return err
	}
	p := filepath.Join(m.settingsDir(), "settings.yml")
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	secret := make([]byte, 32)
	rand.Read(secret)
	return os.WriteFile(p, []byte("use_default_settings: true\n"+
		"server:\n"+
		"  secret_key: \""+hex.EncodeToString(secret)+"\"\n"+
		"  limiter: false\n"+
		"search:\n"+
		"  formats:\n"+
		"    - html\n"+
		"    - json\n"), 0o644)
}

func cut(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Install installe (ou répare) le conteneur et écrit searxng_url dans local.toml.
// Rend l'URL prête, ou "" avec l'explication sur Out.
func (m *Manager) Install(port int) string {
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	if !m.DockerAvailable() {
		m.say("[searxng] Docker indisponible : lance Docker Desktop (ou installe-le), " +
			"puis relance `go-loom searxng install`. En attendant, " +
			"web_search continue sur le repli ddgs.")
		return ""
	}
	if err := m.writeSettings(); err != nil {
		m.say("[searxng] settings.yml impossible à écrire : %v", err)
		return ""
	}
	switch m.ContainerState() {
	case "running":
		m.say("[searxng] conteneur déjà actif (%s).", Container)
	case "exited":
		m.say("[searxng] conteneur présent, démarrage (%s)…", Container)
		m.docker(30*time.Second, "start", Container)
	default:
		m.say("[searxng] création du conteneur (image %s, ~200 Mo au 1er pull)…", Image)
		_, stderr, err := m.docker(300*time.Second, "run", "-d", "--name", Container,
			"--restart", "unless-stopped", "-p", fmt.Sprintf("127.0.0.1:%d:8080", port),
			"-v", filepath.ToSlash(m.settingsDir())+":/etc/searxng", Image)
		if err != nil {
			m.say("[searxng] échec docker run : %s", cut(stderr, 300))
			return ""
		}
	}
	if !waitReady(url, or(m.InstallWait, 60*time.Second)) {
		m.say("[searxng] l'instance ne répond pas (docker logs %s pour voir).", Container)
		return ""
	}
	if err := setLocalValue(filepath.Join(m.Root, "config", "local.toml"), "web_search", "searxng_url", url); err != nil {
		m.say("[searxng] prêt sur %s mais écriture config échouée : %v", url, err)
		return ""
	}
	m.say("[searxng] PRÊT : %s (searxng_url écrit dans config/local.toml).", url)
	return url
}

var portRe = regexp.MustCompile(`:(\d+)\s*$`)

// hostPort : port de l'hôte publié pour le 8080 du conteneur, relu par `docker port` ;
// DefaultPort s'il est illisible (conteneur arrêté).
func (m *Manager) hostPort() int {
	port := DefaultPort
	if out, _, err := m.docker(30*time.Second, "port", Container, "8080"); err == nil && strings.TrimSpace(out) != "" {
		if mm := portRe.FindStringSubmatch(strings.Split(strings.TrimSpace(out), "\n")[0]); mm != nil {
			port, _ = strconv.Atoi(mm[1])
		}
	}
	return port
}

// Wire écrit searxng_url vers le conteneur géré déjà présent (MOD-45), sans rien
// installer ni démarrer. Rend l'URL écrite, "" si le conteneur manque ou en cas d'échec.
// Pas de sonde /healthz : un conteneur arrêté sera relancé par la recherche (EnsureRunning).
func (m *Manager) Wire() string {
	if m.ContainerState() == "absent" {
		return ""
	}
	url := fmt.Sprintf("http://127.0.0.1:%d", m.hostPort())
	if err := setLocalValue(filepath.Join(m.Root, "config", "local.toml"), "web_search", "searxng_url", url); err != nil {
		m.say("  [échec] SearXNG géré trouvé (%s) mais écriture config échouée : %v", url, err)
		return ""
	}
	m.say("  SearXNG géré trouvé (%s) : searxng_url = %s écrit dans config/local.toml.", Container, url)
	return url
}

// Update tire la dernière image puis recrée le conteneur sur le même port ;
// settings.yml est conservé. Téléchargement en échec : conteneur en service intact.
func (m *Manager) Update() string {
	port := m.hostPort()
	if _, stderr, err := m.docker(900*time.Second, "pull", Image); err != nil {
		m.say("[searxng] téléchargement de l'image en échec : %s", cut(stderr, 300))
		return ""
	}
	m.docker(30*time.Second, "rm", "-f", Container)
	return m.Install(port)
}

// InstalledImage : empreintes et date (AAAA-MM-JJ) de l'image du conteneur géré ; ok
// faux si Docker ou le conteneur manquent.
func (m *Manager) InstalledImage() (digests []string, date string, ok bool) {
	if m.ContainerState() == "absent" {
		return nil, "", false
	}
	id, _, err := m.docker(30*time.Second, "inspect", "-f", "{{.Image}}", Container)
	if err != nil {
		return nil, "", false
	}
	out, _, err := m.docker(30*time.Second, "image", "inspect", "-f", "{{json .RepoDigests}}|{{.Created}}", strings.TrimSpace(id))
	js, created, found := strings.Cut(strings.TrimSpace(out), "|")
	var repo []string
	if err != nil || !found || json.Unmarshal([]byte(js), &repo) != nil {
		return nil, "", false
	}
	for _, d := range repo {
		digests = append(digests, d[strings.IndexByte(d, '@')+1:])
	}
	return digests, cut(created, 10), true
}

// LatestImage : empreinte et date du tag latest publié ; erreur hors ligne.
func (m *Manager) LatestImage() (digest, date string, err error) {
	u := m.HubURL
	if u == "" {
		u = HubTagURL
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "loom")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return "", "", errors.New("Docker Hub injoignable")
	}
	defer resp.Body.Close()
	var body struct {
		Digest      string `json:"digest"`
		LastUpdated string `json:"last_updated"`
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("Docker Hub injoignable (HTTP %d)", resp.StatusCode)
	}
	if json.NewDecoder(resp.Body).Decode(&body) != nil || body.Digest == "" {
		return "", "", errors.New("Docker Hub n'a pas donné d'empreinte pour latest")
	}
	return body.Digest, cut(body.LastUpdated, 10), nil
}

// Step est l'étape SearXNG de l'installeur (CAL-13) : sans conteneur géré, ok faux et
// rien d'affiché ; sinon l'image en service est comparée au tag publié par empreinte et
// la mise à jour proposée. Rend le statut et le détail du bilan.
func (m *Manager) Step(confirm func(question string) bool) (status, detail string, ok bool) {
	digests, date, ok := m.InstalledImage()
	if !ok {
		return "", "", false
	}
	latest, latestDate, err := m.LatestImage()
	switch {
	case err != nil:
		m.say("  SearXNG (image du %s) : mise à jour non vérifiée : %v", date, err)
		return "ok", "mise à jour non vérifiée", true
	case slices.Contains(digests, latest):
		m.say("  SearXNG (image du %s) : à jour, rien à faire.", date)
		return "ok", "à jour", true
	}
	m.say("  SearXNG : image du %s en service, version du %s disponible.", date, latestDate)
	if !confirm("Mettre à jour SearXNG (~200 Mo, conteneur recréé, réglages conservés) ?") {
		return "ignore", "mise à jour refusée (image du " + date + ")", true
	}
	if url := m.Update(); url != "" {
		m.say("  [ok] SearXNG à jour (%s).", url)
		return "fait", "image du " + latestDate, true
	}
	m.say("  [échec] mise à jour de SearXNG (détail ci-dessus) ; la recherche web passe sur le repli en attendant. Réessayer : go-loom searxng update")
	return "manuel", "mise à jour en échec, à relancer", true
}

// Main exécute `go-loom searxng <commande>` et rend le code de sortie.
func (m *Manager) Main(args []string) int {
	cmd := "install"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "install":
		if m.Install(DefaultPort) == "" {
			return 1
		}
	case "update":
		if m.Update() == "" {
			return 1
		}
	case "status":
		m.say("conteneur : %s", m.ContainerState())
	case "stop":
		m.docker(30*time.Second, "stop", Container)
		m.say("arrêté.")
	default:
		m.say("usage : go-loom searxng [install|update|status|stop]")
		return 2
	}
	return 0
}

// setLocalValue écrit `key = "value"` dans la table [section] de local.toml, en
// gardant le reste du fichier (commentaires compris).
// ponytail: édition par lignes, pas un éditeur TOML ; suffit pour une clé texte.
func setLocalValue(path, section, key, value string) error {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	line := fmt.Sprintf("%s = %s", key, strconv.Quote(value))
	keyRe := regexp.MustCompile(`^\s*` + regexp.QuoteMeta(key) + `\s*=`)
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(data) == 0 {
		lines = nil
	}
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "["+section+"]" {
			start = i
			break
		}
	}
	if start < 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, "["+section+"]", line)
	} else {
		at := start + 1
		replaced := false
		for i := start + 1; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "["); i++ {
			if keyRe.MatchString(lines[i]) {
				lines[i], replaced = line, true
				break
			}
		}
		if !replaced {
			lines = append(lines[:at], append([]string{line}, lines[at:]...)...)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}
