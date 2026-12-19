package calib

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/prompts"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// ServerProbe lance le vrai llama-server avec la ligne de commande exacte de
// l'exécutant pour ce modèle ; seuls le port, `-c`, `--slot-save-path` et `--log-file`
// diffèrent, et `-lv` reste celui de l'exécutant (CAL-28). Chaque mesure tue l'arbre
// du serveur (CAL-38).
type ServerProbe struct {
	Model    config.Local
	Server   config.Server
	HW       runtime.Hardware
	LoadMode bool
	Port     int // 8131 par défaut

	HealthTimeout time.Duration          // 600 s
	HealthEvery   time.Duration          // 3 s
	Settle        time.Duration          // 4 s après l'arrêt, avant la mesure suivante
	Mem           func(int) (int, error) // mémoire du serveur de PID donné ; nil = selon la machine

	ramBefore int
}

func (p *ServerProbe) port() int {
	if p.Port == 0 {
		return 8131
	}
	return p.Port
}

// MemoryMode : ce que mesure MemMB (CAL-38) : `rss` sans GPU, `ram_delta` en mémoire
// unifiée, `device` sur GPU discret.
func (p *ServerProbe) MemoryMode() string {
	switch {
	case !p.HW.GPU:
		return "rss"
	case !p.HW.Discrete:
		return "ram_delta"
	}
	return "device"
}

// Args rend l'argv de la sonde au contexte par slot ctx.
func (p *ServerProbe) Args(ctx int) []string { return p.args(p.Model, ctx) }

func (p *ServerProbe) args(m config.Local, ctx int) []string {
	m.Context = ctx
	s := p.Server
	s.Port, s.LogVerbosity = p.port(), 0 // ni --log-file ni -lv de runtime.Args
	var out []string
	full := runtime.Args(m, s, p.HW, p.LoadMode, "")
	for i := 0; i < len(full); i++ {
		if full[i] == "--slot-save-path" {
			i++
			continue
		}
		out = append(out, full[i])
	}
	if p.Server.LogVerbosity != 0 {
		out = append(out, "-lv", strconv.Itoa(p.Server.LogVerbosity))
	}
	return out
}

// server est un llama-server sondé, journal dans un fichier temporaire.
type server struct {
	child *runtime.Child
	log   *os.File
}

func (p *ServerProbe) start(m config.Local, ctx int) (*server, error) {
	// Port déjà pris (llama-server orphelin) : son /health ferait passer la sonde pour
	// prête, et sa VRAM fausserait la mémoire mesurée ; refus plutôt qu'un autre port.
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", p.port()), time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("chargement refusé à ctx=%d : port %d déjà occupé avant le lancement de la sonde (llama-server orphelin ?) ; "+
			"arrête ce processus puis relance la calibration", ctx, p.port())
	}
	args := p.args(m, ctx)
	if p.MemoryMode() == "ram_delta" {
		p.ramBefore = runtime.RAMAvailableMB()
	}
	log, err := os.CreateTemp("", "loom-sonde-*.log")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(filepath.FromSlash(args[0]), args[1:]...)
	cmd.Stdout, cmd.Stderr = log, log
	child, err := runtime.Spawn(cmd, nil)
	if err != nil {
		log.Close()
		os.Remove(log.Name())
		return nil, fmt.Errorf("chargement KO à ctx=%d : %v", ctx, err)
	}
	srv := &server{child: child, log: log}
	timeout, every := p.HealthTimeout, p.HealthEvery
	if timeout == 0 {
		timeout = 600 * time.Second
	}
	if every == 0 {
		every = 3 * time.Second
	}
	hc := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !child.Alive() {
			return nil, fmt.Errorf("chargement KO à ctx=%d (llama-server sorti, code %d)%s", ctx, child.Cmd.ProcessState.ExitCode(), logTail(p.stop(srv)))
		}
		if resp, err := hc.Get(fmt.Sprintf("http://127.0.0.1:%d/health", p.port())); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return srv, nil
			}
		}
		select {
		case <-child.Done():
		case <-time.After(every):
		}
	}
	return nil, fmt.Errorf("chargement KO à ctx=%d (health timeout)%s", ctx, logTail(p.stop(srv)))
}

// stop tue l'arbre, laisse la mémoire se libérer, lit puis supprime le journal (6
// essais si Windows le tient encore).
func (p *ServerProbe) stop(s *server) string {
	s.child.Stop()
	settle := p.Settle
	if settle == 0 {
		settle = 4 * time.Second
	}
	time.Sleep(settle)
	s.log.Close()
	b, _ := os.ReadFile(s.log.Name())
	for i := 0; i < 6; i++ {
		if err := os.Remove(s.log.Name()); err == nil || os.IsNotExist(err) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	return string(b)
}

// logTail : lignes ` E ` d'abord, sinon les dernières ; 4 lignes de 200 caractères.
func logTail(text string) string {
	var lines, errs []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
			if strings.Contains(" "+l+" ", " E ") {
				errs = append(errs, l)
			}
		}
	}
	pick := lines
	if len(errs) > 0 {
		pick = errs
	}
	if len(pick) == 0 {
		return ""
	}
	if len(pick) > 4 {
		pick = pick[len(pick)-4:]
	}
	for i, l := range pick {
		if r := []rune(l); len(r) > 200 {
			pick[i] = string(r[:200])
		}
	}
	return " — journal serveur : " + strings.Join(pick, " | ")
}

func (p *ServerProbe) memory(s *server) (int, error) {
	if p.Mem != nil {
		return p.Mem(s.child.Cmd.Process.Pid)
	}
	switch p.MemoryMode() {
	case "rss":
		return runtime.ProcessRSSMB(s.child.Cmd.Process.Pid), nil
	case "ram_delta":
		return max(0, p.ramBefore-runtime.RAMAvailableMB()), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return 0, fmt.Errorf("nvidia-smi : %v", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strconv.Atoi(strings.TrimSpace(line))
}

type timings struct {
	PromptN    int     `json:"prompt_n"`
	PredictedN int     `json:"predicted_n"`
	TG         float64 `json:"predicted_per_second"`
	PP         float64 `json:"prompt_per_second"`
	DraftN     int     `json:"draft_n"` // tokens proposés par la tête MTP…
	Accepted   int     `json:"draft_n_accepted"`
}

func (p *ServerProbe) post(path string, body map[string]any, out any) error {
	b, _ := json.Marshal(body)
	hc := &http.Client{Timeout: time.Hour, Transport: &http.Transport{Proxy: nil}}
	resp, err := hc.Post(fmt.Sprintf("http://127.0.0.1:%d%s", p.port(), path), "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s : HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (p *ServerProbe) completion(prompt string, n int, cache bool, slot int) (timings, error) {
	body := map[string]any{"prompt": prompt, "n_predict": n, "temperature": 0.0, "cache_prompt": cache}
	if slot >= 0 {
		body["id_slot"] = slot
	}
	var r struct {
		Timings timings `json:"timings"`
	}
	err := p.post("/completion", body, &r)
	return r.Timings, err
}

func (p *ServerProbe) tokens(text string) int {
	var r struct {
		Tokens []any `json:"tokens"`
	}
	if p.post("/tokenize", map[string]any{"content": text}, &r) != nil || len(r.Tokens) == 0 {
		return max(1, len(text)/2) // repli prudent : un token pour 2 caractères
	}
	return len(r.Tokens)
}

const phrase = "La pente mesurée vaut mieux que la formule du header. "

// corpus : du vrai texte, les prompts système embarqués. Une phrase répétée (13 tokens
// distincts) gonfle le prefill d'un MoE aux experts en RAM : 247 t/s contre 108 sur un
// texte réel, même serveur, même profondeur.
var corpus = prompts.Local() + "\n\n" + prompts.Subagent() + "\n\n" + prompts.Strong() + "\n\n"

// probeText : le corpus mis bout à bout jusqu'à n tokens environ, comptés par le serveur.
// ponytail: au-delà d'un passage (quelques milliers de tokens) le corpus revient en bloc ;
// un texte plus long si la mesure à grande profondeur s'écarte de l'usage.
func (p *ServerProbe) probeText(n int) string {
	want := max(64, n) * len(corpus) / p.tokens(corpus)
	return strings.ToValidUTF8(strings.Repeat(corpus, want/len(corpus)+1)[:want], "")
}

// Run : serveur neuf au contexte ctx, mémoire lue après /health ; depth > 0 : warmup
// jetable puis mesure des débits à cette profondeur (2 requêtes /completion en tout).
func (p *ServerProbe) Run(ctx, depth int) (pt Point, err error) {
	s, err := p.start(p.Model, ctx)
	if err != nil {
		return Point{}, err
	}
	pt = Point{Ctx: ctx}
	defer func() { // arrêt différé : une panique ne laisse aucun serveur en vie
		cp := ParseCheckpoints(p.stop(s))
		pt.Check = &cp
	}()
	if pt.MemMB, err = p.memory(s); err != nil || depth <= 0 {
		return pt, err
	}
	if _, err := p.completion(strings.Repeat(phrase, 40), 16, false, -1); err != nil {
		return pt, err
	}
	t, err := p.completion(p.probeText(min(depth, ctx-96-256)), 96, false, -1)
	if err != nil {
		return pt, err
	}
	pt.TG, pt.PP = math.Round(t.TG*10)/10, math.Round(t.PP*10)/10
	pt.PromptN, pt.PredictedN = t.PromptN, t.PredictedN
	return pt, nil
}

// Isolation : un slot, contexte 4096 ; A, puis B sans préfixe commun, puis A + suffixe ;
// rend les tokens retraités au premier passage et au retour (CAL-33).
func (p *ServerProbe) Isolation() (first, back int, err error) {
	m := p.Model
	m.CacheIsolation = false
	srv := p.Server
	srv.NParallel = 1
	q := *p
	q.Server = srv
	s, err := q.start(m, 4096)
	if err != nil {
		return 0, 0, err
	}
	defer q.stop(s)
	a := strings.Repeat("Le cache de conversation doit survivre aux appels annexes. ", 60)
	r1, err := q.completion(a, 8, true, -1)
	if err != nil {
		return 0, 0, err
	}
	if _, err := q.completion(strings.Repeat("Un texte sans aucun préfixe commun vient occuper le slot. ", 60), 8, true, -1); err != nil {
		return 0, 0, err
	}
	r3, err := q.completion(a+"Et maintenant ?", 8, true, -1)
	return r1.PromptN, r3.PromptN, err
}

// CacheCheck : rejeu de la séquence réelle avec la configuration finale (CAL-42).
type CacheCheck struct {
	First, Back, AnnexSlot, Slots int
	Reused                        *bool
}

// Text : résumé lisible.
func (c CacheCheck) Text() string {
	return fmt.Sprintf("retour %d/%d tokens retraités, annexe sur le slot %d, %d slot(s)", c.Back, c.First, c.AnnexSlot, c.Slots)
}

// VerifyCache : conversation sur le slot 0, annexe routée comme en production (slot 1
// s'il y a deux slots), retour sur le slot 0, au contexte ctx.
func (p *ServerProbe) VerifyCache(ctx int) (CacheCheck, error) {
	slots := max(1, p.Server.NParallel)
	if p.Model.CacheIsolation {
		slots = max(slots, 2)
	}
	c := CacheCheck{Slots: slots}
	if slots >= 2 {
		c.AnnexSlot = 1
	}
	s, err := p.start(p.Model, ctx)
	if err != nil {
		return c, err
	}
	defer p.stop(s)
	a := strings.Repeat("La conversation garde son cache quand les annexes sont routées. ", 60)
	r1, err := p.completion(a, 8, true, 0)
	if err != nil {
		return c, err
	}
	if _, err := p.completion(strings.Repeat("Un titre ou une réflexion annexe vient occuper un autre slot. ", 60), 8, true, c.AnnexSlot); err != nil {
		return c, err
	}
	r3, err := p.completion(a+"Et maintenant ?", 8, true, 0)
	if err != nil {
		return c, err
	}
	c.First, c.Back = r1.PromptN, r3.PromptN
	c.Reused = CacheReused(c.First, c.Back)
	return c, nil
}
