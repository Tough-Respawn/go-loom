package media

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeWhisperProcess imite whisper-server : /health, puis /inference qui rend
// FAKE_SEGMENTS en verbose_json et note le fichier reçu dans FAKE_SEEN. Appelé avec
// `-i`, il imite ffmpeg (copie l'entrée vers la sortie).
func fakeWhisperProcess() {
	args := os.Args[1:]
	if argValue(args, "-i") != "" {
		in, out := argValue(args, "-i"), args[len(args)-1]
		b, err := os.ReadFile(in)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ffmpeg:", err)
			os.Exit(1)
		}
		os.WriteFile(out, append([]byte("WAV:"), b...), 0o644)
		os.Exit(0)
	}
	if f := os.Getenv("FAKE_ARGV"); f != "" {
		os.WriteFile(f, []byte(strings.Join(args, " ")), 0o644)
	}
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"ok"}`) })
	http.HandleFunc("/inference", func(w http.ResponseWriter, r *http.Request) {
		file, hdr, err := r.FormFile("file")
		if err != nil || r.FormValue("response_format") != "verbose_json" {
			http.Error(w, `{"error":"bad request"}`, 400)
			return
		}
		b, _ := io.ReadAll(file)
		if f := os.Getenv("FAKE_SEEN"); f != "" {
			fh, _ := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			fmt.Fprintf(fh, "%s=%s\n", filepath.Ext(hdr.Filename), b)
			fh.Close()
		}
		fmt.Fprint(w, os.Getenv("FAKE_SEGMENTS"))
	})
	fmt.Println(http.ListenAndServe("127.0.0.1:"+argValue(args, "--port"), nil))
	os.Exit(1)
}

type whisperFixture struct {
	w          *Whisper
	argv, seen string
}

func newWhisper(t *testing.T) *whisperFixture {
	t.Helper()
	self, _ := os.Executable()
	dir := t.TempDir()
	model := filepath.Join(dir, "ggml-small-q5_1.bin")
	os.WriteFile(model, []byte("ggml"), 0o644)
	f := &whisperFixture{argv: filepath.Join(dir, "argv"), seen: filepath.Join(dir, "seen")}
	t.Setenv("GOLOOM_FAKE_WHISPER", "1")
	t.Setenv("FAKE_ARGV", f.argv)
	t.Setenv("FAKE_SEEN", f.seen)
	t.Setenv("FAKE_SEGMENTS", `{"language":"en","segments":[{"start":0.0,"end":2.5,"text":" Hello there."},`+
		`{"start":31.2,"end":33.0,"text":"  "},{"start":32.0,"end":35.0,"text":" Second part."}]}`)
	f.w = &Whisper{Bin: self, Model: model, Threads: 6, FFmpeg: self, LogPath: filepath.Join(dir, "whisper.log")}
	t.Cleanup(f.w.Stop)
	return f
}

func TestTranscribeStartsServerOnceAndParsesSegments(t *testing.T) {
	f := newWhisper(t)
	wav := filepath.Join(t.TempDir(), "a.wav")
	os.WriteFile(wav, []byte("RIFF"), 0o644)
	segs, lang, err := f.w.Transcribe(context.Background(), wav)
	if err != nil {
		t.Fatal(err)
	}
	if lang != "en" || len(segs) != 2 || segs[0] != (Segment{0, "Hello there."}) || segs[1] != (Segment{32, "Second part."}) {
		t.Fatalf("segments %+v langue %q", segs, lang)
	}
	argv, _ := os.ReadFile(f.argv)
	if !strings.Contains(string(argv), "-m "+f.w.Model) || !strings.Contains(string(argv), "--host 127.0.0.1 --port ") ||
		!strings.Contains(string(argv), "-t 6") || !strings.Contains(string(argv), "-l auto") {
		t.Fatalf("argv : %s", argv)
	}
	first := f.w.child
	if _, _, err := f.w.Transcribe(context.Background(), wav); err != nil || f.w.child != first {
		t.Fatalf("serveur relancé ou erreur : %v", err)
	}
	if seen, _ := os.ReadFile(f.seen); string(seen) != ".wav=RIFF\n.wav=RIFF\n" {
		t.Fatalf("fichiers reçus : %q", seen)
	}
	f.w.Stop()
	if f.w.child.Alive() {
		t.Fatal("whisper-server vivant après Stop")
	}
}

func TestTranscribeConvertsCompressedAudioWithFFmpeg(t *testing.T) {
	f := newWhisper(t)
	opus := filepath.Join(t.TempDir(), "audio.webm")
	os.WriteFile(opus, []byte("OPUS"), 0o644)
	if _, _, err := f.w.Transcribe(context.Background(), opus); err != nil {
		t.Fatal(err)
	}
	if seen, _ := os.ReadFile(f.seen); string(seen) != ".wav=WAV:OPUS\n" {
		t.Fatalf("fichier converti : %q", seen)
	}
	f.w.FFmpeg = filepath.Join(t.TempDir(), "absent-ffmpeg")
	_, _, err := f.w.Transcribe(context.Background(), opus)
	if err == nil || !strings.HasPrefix(err.Error(), "ffmpeg introuvable : il faut ffmpeg pour décoder l'audio .webm") {
		t.Fatalf("sans ffmpeg : %v", err)
	}
}

func TestTranscribeMissingBinaryOrModel(t *testing.T) {
	f := newWhisper(t)
	wav := filepath.Join(t.TempDir(), "a.wav")
	os.WriteFile(wav, []byte("RIFF"), 0o644)
	model := f.w.Model
	f.w.Model = filepath.Join(t.TempDir(), "absent.bin")
	// Installation neuve : les deux messages renvoient vers l'installeur (DEP-07).
	if _, _, err := f.w.Transcribe(context.Background(), wav); err == nil || !strings.HasPrefix(err.Error(), "modèle de transcription absent : "+f.w.Model) ||
		!strings.Contains(err.Error(), "lance `go-loom setup`") {
		t.Fatalf("modèle absent : %v", err)
	}
	f.w.Model, f.w.Bin = model, filepath.Join(t.TempDir(), "whisper-server-absent.exe")
	if _, _, err := f.w.Transcribe(context.Background(), wav); err == nil || !strings.HasPrefix(err.Error(), "whisper-server introuvable : "+f.w.Bin) ||
		!strings.Contains(err.Error(), "lance `go-loom setup`") {
		t.Fatalf("binaire absent : %v", err)
	}
}

// Une transcription à la fois (OUT-39) : deux appels concurrents se suivent.
func TestTranscribeIsSerialized(t *testing.T) {
	f := newWhisper(t)
	wav := filepath.Join(t.TempDir(), "a.wav")
	os.WriteFile(wav, []byte("RIFF"), 0o644)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Go(func() {
			_, _, err := f.w.Transcribe(context.Background(), wav)
			errs <- err
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("blocage")
	}
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}
