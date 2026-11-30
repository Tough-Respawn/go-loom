package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// TestRealWatchVideoTranscribes (DEP-07, OUT-39) : vraie transcription par le
// whisper-server et le modèle qu'a installés `go-loom setup` dans GOLOOM_REAL_WHISPER_ROOT,
// sur GOLOOM_REAL_VIDEO (URL sans sous-titres ou fichier audio local), à travers un tour
// du binaire où le faux modèle appelle watch_video. Port : GOLOOM_REAL_PORT (8221).
func TestRealWatchVideoTranscribes(t *testing.T) {
	setupRoot, video := os.Getenv("GOLOOM_REAL_WHISPER_ROOT"), os.Getenv("GOLOOM_REAL_VIDEO")
	if setupRoot == "" || video == "" {
		t.Skip("GOLOOM_REAL_WHISPER_ROOT et GOLOOM_REAL_VIDEO non posés")
	}
	installed, err := config.Load(setupRoot)
	if err != nil {
		t.Fatal(err)
	}
	tr := installed.Transcription
	model := tr.Model
	if !filepath.IsAbs(model) {
		model = filepath.Join(setupRoot, model)
	}
	port := os.Getenv("GOLOOM_REAL_PORT")
	if port == "" {
		port = "8221"
	}
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{call("v1", "watch_video", fmt.Sprintf(`{"url":%q}`, video))}},
		fakellm.Reply{Text: []string{"transcrit"}},
	)
	defer fake.Close()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf("[chat]\nweb_port = %s\n[transcription]\nbin = %q\nmodel = %q\n",
		port, tr.Bin, filepath.ToSlash(model)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"), fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))
	chat(t, start(t, buildBinary(t), root), "que dit cette vidéo ?")
	got := toolResults(fake)["v1"]
	t.Logf("watch_video :\n%s", got)
	if !strings.Contains(got, "Source du transcript : transcription locale Whisper") || !strings.Contains(got, "[00:") {
		t.Fatalf("pas de transcription locale :\n%s", got)
	}
	if log, err := os.ReadFile(filepath.Join(root, "var", "logs", "whisper.log")); err == nil {
		t.Logf("whisper.log (fin) :\n%s", log[max(0, len(log)-1500):])
	}
}
