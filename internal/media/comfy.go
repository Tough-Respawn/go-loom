// Package media pilote les moteurs externes multimédia (DEP-02) : ComfyUI pour l'image
// et la vidéo (MOD-40 à MOD-43), whisper-server pour la transcription (OUT-39).
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	goruntime "github.com/Tough-Respawn/go-loom/internal/runtime"
)

// ComfyError est une erreur montrable telle quelle dans le fil (jamais de trace).
type ComfyError struct{ Msg string }

func (e *ComfyError) Error() string { return e.Msg }

func comfyErr(format string, a ...any) error { return &ComfyError{fmt.Sprintf(format, a...)} }

// Comfy est une instance ComfyUI (`comfy_dir`, `comfy_port`). go-loom ne tue jamais
// une instance lancée hors de lui ; la sienne meurt avec lui (MOD-40).
type Comfy struct {
	Dir  string
	Port int
	// Réglages des attentes ; zéro = valeurs de Loom (180 s, sonde 1 s, historique 1,5 s).
	StartTimeout, ProbeEvery, PollEvery time.Duration

	mu    sync.Mutex
	child *goruntime.Child
}

func (c *Comfy) base() string { return fmt.Sprintf("http://127.0.0.1:%d", c.Port) }

func or(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

var direct = &http.Transport{Proxy: nil} // ComfyUI est local : jamais de proxy

func (c *Comfy) client(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: direct}
}

// IsUp sonde `GET /system_stats`.
func (c *Comfy) IsUp(timeout time.Duration) bool {
	resp, err := c.client(timeout).Get(c.base() + "/system_stats")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

// Python rend l'interpréteur du venv privé de ComfyUI.
func (c *Comfy) Python() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(c.Dir, ".venv", "Scripts", "python.exe")
	}
	return filepath.Join(c.Dir, ".venv", "bin", "python")
}

// EnsureUp démarre ComfyUI si besoin (`main.py --port <port>` dans comfy_dir) et attend
// qu'il réponde, sondage toutes les 1 s, 180 s au plus.
func (c *Comfy) EnsureUp(ctx context.Context) error {
	if c.IsUp(3 * time.Second) {
		return nil
	}
	py := c.Python()
	if fi, err := os.Stat(py); err != nil || fi.IsDir() {
		return comfyErr("ComfyUI introuvable (%s) — vérifie comfy_dir dans model.toml.", py)
	}
	c.mu.Lock()
	if !c.child.Alive() {
		cmd := exec.Command(py, "main.py", "--port", strconv.Itoa(c.Port))
		cmd.Dir = c.Dir
		child, err := goruntime.StartChild(cmd)
		if err != nil {
			c.mu.Unlock()
			return comfyErr("démarrage ComfyUI impossible : %v", err)
		}
		c.child = child
	}
	c.mu.Unlock()
	timeout := or(c.StartTimeout, 180*time.Second)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if c.IsUp(3 * time.Second) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(or(c.ProbeEvery, time.Second)):
		}
	}
	return comfyErr("ComfyUI ne répond pas sur :%d après %d s (premier démarrage lent ? relance ; "+
		"sinon lance-le à la main pour voir l'erreur).", c.Port, int(timeout.Seconds()))
}

// Stop arrête l'instance lancée par go-loom ; une instance externe n'est pas touchée.
func (c *Comfy) Stop() {
	c.mu.Lock()
	child := c.child
	c.child = nil
	c.mu.Unlock()
	child.Stop()
}

func (c *Comfy) post(path string, payload any, timeout time.Duration) (map[string]any, error) {
	body, _ := json.Marshal(payload)
	resp, err := c.client(timeout).Post(c.base()+path, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// upload envoie la photo d'entrée (`POST /upload/image`, overwrite=true) et rend le
// nom sous lequel un nœud LoadImage la charge.
func (c *Comfy) upload(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", comfyErr("photo d'entrée illisible (%s) : %v", path, err)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("image", filepath.Base(path))
	part.Write(data)
	mw.WriteField("overwrite", "true")
	mw.Close()
	resp, err := c.client(60*time.Second).Post(c.base()+"/upload/image", mw.FormDataContentType(), &buf)
	if err != nil {
		return "", comfyErr("upload de la photo vers ComfyUI échoué : %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Name string `json:"name"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.Name == "" {
		out.Name = filepath.Base(path)
	}
	return out.Name, nil
}

// jsonText sérialise sans échapper < > & (comme json.dumps(ensure_ascii=False)).
func jsonText(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// Generate injecte la demande dans le workflow, le soumet, attend le résultat et rend
// le média produit et son extension (MOD-41, `loom/runtime/comfy.py:141-256`).
func (c *Comfy) Generate(ctx context.Context, workflow, prompt string, timeout time.Duration, image string, width, height int) ([]byte, string, error) {
	// Windows peut différer la suppression d'une sortie encore ouverte : best-effort.
	if old, err := filepath.Glob(filepath.Join(c.Dir, "output", "loom_*")); err == nil {
		for _, f := range old {
			os.Remove(f)
		}
	}
	if width <= 0 {
		width = 1024
	}
	if height <= 0 {
		height = 1024
	}
	wf := strings.ReplaceAll(workflow, `"{PROMPT}"`, jsonText(prompt))
	wf = strings.ReplaceAll(wf, `"{SEED}"`, strconv.FormatUint(rand.Uint64()>>1, 10))
	wf = strings.ReplaceAll(wf, `"{WIDTH}"`, strconv.Itoa(width))
	wf = strings.ReplaceAll(wf, `"{HEIGHT}"`, strconv.Itoa(height))
	if strings.Contains(wf, `"{IMAGE}"`) {
		if image == "" {
			return nil, "", comfyErr("ce modèle ÉDITE une photo existante : mets le chemin du fichier " +
				"image (ex. C:/photos/moi.jpg) dans ton message, avec l'instruction.")
		}
		name, err := c.upload(image)
		if err != nil {
			return nil, "", err
		}
		wf = strings.ReplaceAll(wf, `"{IMAGE}"`, jsonText(name))
	}
	var graph map[string]any
	if err := json.Unmarshal([]byte(wf), &graph); err != nil {
		return nil, "", comfyErr("workflow.json invalide après injection : %v", err)
	}
	sub, err := c.post("/prompt", map[string]any{"prompt": graph}, 30*time.Second)
	if err != nil {
		return nil, "", comfyErr("soumission à ComfyUI échouée : %v", err)
	}
	pid, _ := sub["prompt_id"].(string)
	if _, refused := sub["error"]; refused || pid == "" {
		detail := []rune(jsonText(sub))
		return nil, "", comfyErr("workflow refusé par ComfyUI : %s", string(detail[:min(len(detail), 300)]))
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-time.After(or(c.PollEvery, 1500*time.Millisecond)):
		}
		data, ext, done, err := c.poll(pid)
		if done || err != nil {
			return data, ext, err
		}
	}
	return nil, "", comfyErr("génération sans réponse après %d s (timeout).", int(timeout.Seconds()))
}

type pair struct {
	key string
	raw json.RawMessage
}

// pairs rend les membres d'un objet JSON dans leur ordre : le premier fichier de
// sortie gagne, comme dans Loom (ordre des nœuds de l'historique).
func pairs(raw json.RawMessage) []pair {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var out []pair
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return out
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return out
		}
		out = append(out, pair{fmt.Sprint(k), v})
	}
	return out
}

// poll lit `GET /history/<id>` : done quand l'exécution a fini (fichier ou erreur).
func (c *Comfy) poll(pid string) ([]byte, string, bool, error) {
	resp, err := c.client(10 * time.Second).Get(c.base() + "/history/" + url.PathEscape(pid))
	if err != nil {
		return nil, "", false, nil // transitoire : ComfyUI charge le modèle
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, "", false, nil
	}
	var hist map[string]json.RawMessage
	if json.Unmarshal(raw, &hist) != nil || hist[pid] == nil {
		return nil, "", false, nil
	}
	var entry struct {
		Status struct {
			Str      string            `json:"status_str"`
			Messages []json.RawMessage `json:"messages"`
		} `json:"status"`
		Outputs json.RawMessage `json:"outputs"`
	}
	json.Unmarshal(hist[pid], &entry)
	if entry.Status.Str == "error" {
		msg := "?"
		for _, m := range entry.Status.Messages {
			var pairMsg []json.RawMessage
			var kind string
			var detail struct {
				Exception string `json:"exception_message"`
			}
			if json.Unmarshal(m, &pairMsg) == nil && len(pairMsg) == 2 && json.Unmarshal(pairMsg[0], &kind) == nil &&
				kind == "execution_error" && json.Unmarshal(pairMsg[1], &detail) == nil {
				msg = detail.Exception
				break
			}
		}
		r := []rune(msg)
		return nil, "", true, comfyErr("génération échouée côté ComfyUI : %s", string(r[:min(len(r), 200)]))
	}
	for _, node := range pairs(entry.Outputs) {
		for _, list := range pairs(node.raw) {
			var items []map[string]any
			if json.Unmarshal(list.raw, &items) != nil {
				continue
			}
			for _, im := range items {
				name, _ := im["filename"].(string)
				if name == "" {
					continue
				}
				data, ext, err := c.fetch(im)
				return data, ext, true, err
			}
		}
	}
	return nil, "", false, nil
}

// fetch télécharge un fichier de sortie (`GET /view`) puis supprime la copie de
// ComfyUI (4 essais espacés de 0,7 s).
func (c *Comfy) fetch(im map[string]any) ([]byte, string, error) {
	name, _ := im["filename"].(string)
	sub, _ := im["subfolder"].(string)
	typ, _ := im["type"].(string)
	if typ == "" {
		typ = "output"
	}
	q := url.Values{"filename": {name}, "subfolder": {sub}, "type": {typ}}
	resp, err := c.client(120 * time.Second).Get(c.base() + "/view?" + q.Encode())
	if err != nil {
		return nil, "", comfyErr("récupération du média échouée : %v", err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, "", comfyErr("récupération du média échouée : %v", err)
	}
	ext := filepath.Ext(name)
	if ext == "" {
		ext = ".png"
	}
	dup := filepath.Join(c.Dir, "output", sub, name)
	for i := 0; i < 4; i++ {
		if err := os.Remove(dup); err == nil || errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(700 * time.Millisecond)
	}
	return data, ext, nil
}

// Free rend la VRAM (`POST /free`) ; keepRAM garde les poids en cache RAM. Best-effort,
// jamais bloquant (MOD-43).
func (c *Comfy) Free(keepRAM bool) {
	c.post("/free", map[string]any{"unload_models": true, "free_memory": !keepRAM}, 10*time.Second)
}

// Engines tient une instance par couple (comfy_dir, comfy_port).
type Engines struct {
	mu sync.Mutex
	m  map[string]*Comfy
}

// For rend l'instance d'un couple, créée au premier appel.
func (e *Engines) For(dir string, port int) *Comfy {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.m == nil {
		e.m = map[string]*Comfy{}
	}
	key := dir + "|" + strconv.Itoa(port)
	if e.m[key] == nil {
		e.m[key] = &Comfy{Dir: dir, Port: port}
	}
	return e.m[key]
}

// All rend les instances connues.
func (e *Engines) All() []*Comfy {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]*Comfy, 0, len(e.m))
	for _, c := range e.m {
		out = append(out, c)
	}
	return out
}

// StopAll arrête les instances lancées par go-loom.
func (e *Engines) StopAll() {
	for _, c := range e.All() {
		c.Stop()
	}
}
