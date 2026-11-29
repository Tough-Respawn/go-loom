package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
	goruntime "github.com/Tough-Respawn/go-loom/internal/runtime"
)

// Whisper gère whisper-server (whisper.cpp) comme llama-server (DEP-02) : lancé au
// premier besoin sur un port libre de la boucle locale, tué avec go-loom. Une seule
// transcription à la fois (OUT-39).
type Whisper struct {
	Bin, Model   string
	Threads      int
	FFmpeg       string        // décodage des formats que whisper.cpp ne lit pas (opus, AAC...)
	LogPath      string        // sortie du serveur, vidée à chaque lancement ; "" = jetée
	StartTimeout time.Duration // zéro = 120 s

	mu    sync.Mutex // une transcription à la fois
	cmu   sync.Mutex // protège child : Stop n'attend pas la transcription en cours
	child *goruntime.Child
	port  int
}

func (w *Whisper) current() *goruntime.Child {
	w.cmu.Lock()
	defer w.cmu.Unlock()
	return w.child
}

// Segment est un passage transcrit : début en secondes, texte.
type Segment struct {
	Start float64
	Text  string
}

// readable : formats que whisper.cpp décode sans ffmpeg (mesuré le 2026-11-29 : webm
// opus et m4a AAC refusés par whisper-cli b5907).
var readable = map[string]bool{".wav": true, ".mp3": true, ".flac": true}

// Transcribe transcrit un fichier audio ou vidéo local ; rend les passages et la
// langue détectée.
func (w *Whisper) Transcribe(ctx context.Context, path string) ([]Segment, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	audio := path
	if !readable[strings.ToLower(filepath.Ext(path))] {
		wav, cleanup, err := w.convert(ctx, path)
		if err != nil {
			return nil, "", err
		}
		defer cleanup()
		audio = wav
	}
	if err := w.ensure(ctx); err != nil {
		return nil, "", err
	}
	return w.inference(ctx, audio)
}

func (w *Whisper) convert(ctx context.Context, path string) (string, func(), error) {
	bin := w.FFmpeg
	if bin == "" {
		bin = "ffmpeg"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return "", nil, fmt.Errorf("ffmpeg introuvable : il faut ffmpeg pour décoder l'audio %s (opus et AAC de YouTube "+
			"compris) avant la transcription ; installe-le ou renseigne [transcription] ffmpeg", filepath.Ext(path))
	}
	dir, err := os.MkdirTemp("", "loom-audio-")
	if err != nil {
		return "", nil, err
	}
	wav := filepath.Join(dir, "audio.wav")
	out, err := exec.CommandContext(ctx, bin, "-nostdin", "-loglevel", "error", "-y", "-i", path,
		"-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wav).CombinedOutput()
	if err != nil {
		os.RemoveAll(dir)
		return "", nil, fmt.Errorf("décodage audio impossible (ffmpeg) : %s", strings.TrimSpace(string(out)))
	}
	return wav, func() { os.RemoveAll(dir) }, nil
}

func (w *Whisper) base() string { return "http://127.0.0.1:" + strconv.Itoa(w.port) }

func (w *Whisper) healthy() bool {
	c := http.Client{Timeout: 2 * time.Second, Transport: direct}
	resp, err := c.Get(w.base() + "/health")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// ensure démarre whisper-server s'il ne tourne pas et attend qu'il ait chargé le modèle.
func (w *Whisper) ensure(ctx context.Context) error {
	if w.current().Alive() {
		return nil
	}
	// Installation neuve : l'installeur pose binaire et modèle (DEP-07).
	if _, err := os.Stat(w.Model); err != nil {
		return fmt.Errorf("modèle de transcription absent : %s ; lance `%s` (étape transcription), ou pose un modèle "+
			"ggml de https://huggingface.co/ggerganov/whisper.cpp et renseigne [transcription] model", w.Model, llamacpp.SetupCommand)
	}
	bin, err := exec.LookPath(w.Bin)
	if err != nil {
		return fmt.Errorf("whisper-server introuvable : %s ; lance `%s` (étape transcription), ou installe "+
			"whisper.cpp à la main et renseigne [transcription] bin", w.Bin, llamacpp.SetupCommand)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	w.port = ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	args := []string{"-m", w.Model, "--host", "127.0.0.1", "--port", strconv.Itoa(w.port), "-l", "auto"}
	if w.Threads > 0 {
		args = append(args, "-t", strconv.Itoa(w.Threads))
	}
	cmd := exec.Command(bin, args...)
	if w.LogPath != "" {
		os.MkdirAll(filepath.Dir(w.LogPath), 0o755)
		if log, err := os.Create(w.LogPath); err == nil {
			cmd.Stdout, cmd.Stderr = log, log
			defer log.Close() // l'enfant garde son propre handle
		}
	}
	child, err := goruntime.Spawn(cmd, nil)
	if err != nil {
		return fmt.Errorf("démarrage de whisper-server impossible : %v", err)
	}
	w.cmu.Lock()
	w.child = child
	w.cmu.Unlock()
	timeout := w.StartTimeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for !w.healthy() {
		select {
		case <-child.Done():
			return fmt.Errorf("whisper-server s'est arrêté au démarrage (journal : %s)", w.LogPath)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			child.Stop()
			return fmt.Errorf("whisper-server ne répond pas après %d s (journal : %s)", int(timeout.Seconds()), w.LogPath)
		}
	}
	return nil
}

func (w *Whisper) inference(ctx context.Context, audio string) ([]Segment, string, error) {
	data, err := os.ReadFile(audio)
	if err != nil {
		return nil, "", err
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", filepath.Base(audio))
	part.Write(data)
	mw.WriteField("response_format", "verbose_json")
	mw.WriteField("temperature", "0.0")
	mw.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.base()+"/inference", &body)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := (&http.Client{Transport: direct}).Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("transcription impossible : %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("transcription impossible : HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Language string `json:"language"`
		Segments []struct {
			Start float64 `json:"start"`
			Text  string  `json:"text"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, "", errors.New("transcription impossible : réponse illisible de whisper-server")
	}
	var segs []Segment
	for _, s := range out.Segments {
		if t := strings.TrimSpace(s.Text); t != "" {
			segs = append(segs, Segment{s.Start, t})
		}
	}
	return segs, out.Language, nil
}

// Stop arrête whisper-server s'il a été lancé, sans attendre une transcription en cours.
func (w *Whisper) Stop() { w.current().Stop() }
