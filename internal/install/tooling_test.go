package install

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// fakeTools : réponse du faux binaire, reconnue comme rg (`--version`) et comme ffmpeg
// (`-version`).
const fakeTools = "ripgrep 16.0.0 (rev 669cb4c755)\nffmpeg version n9.1-latest"

func exeOf(name string) string {
	if goruntime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// toolNet simule GitHub : dernières releases de ripgrep et de BtbN/FFmpeg-Builds, dont
// les archives portent le binaire de test (faux rg, faux ffmpeg) ; hits compte tout.
type toolNet struct {
	gh   *llamacpp.GitHub
	hits atomic.Int64
	got  atomic.Value // dernière archive servie
}

func newToolNet(t *testing.T) *toolNet {
	t.Helper()
	self, _ := os.Executable()
	exe, _ := os.ReadFile(self)
	zipOf := func(name string) []byte {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		w, _ := z.Create(name)
		w.Write(exe)
		z.Close()
		return b.Bytes()
	}
	rg := zipOf("ripgrep-16.0.0-x86_64-pc-windows-msvc/" + exeOf("rg"))
	ff := zipOf("ffmpeg-n9.1-latest-win64-lgpl-9.1/bin/" + exeOf("ffmpeg"))
	n := &toolNet{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.hits.Add(1)
		switch r.URL.Path {
		case "/repos/BurntSushi/ripgrep/releases/latest":
			fmt.Fprintf(w, `{"tag_name":"16.0.0","assets":[{"name":"ripgrep-16.0.0-x86_64-pc-windows-msvc.zip","browser_download_url":"%s/rg.zip","size":%d}]}`, srv.URL, len(rg))
		case "/repos/BtbN/FFmpeg-Builds/releases/latest":
			fmt.Fprintf(w, `{"tag_name":"latest","assets":[
				{"name":"ffmpeg-n9.1-latest-win64-gpl-9.1.zip","browser_download_url":"%[1]s/gpl.zip","size":%[2]d},
				{"name":"ffmpeg-n9.1-latest-win64-lgpl-9.1.zip","browser_download_url":"%[1]s/ff.zip","size":%[2]d}]}`, srv.URL, len(ff))
		case "/rg.zip":
			n.got.Store(r.URL.Path)
			w.Write(rg)
		case "/ff.zip", "/gpl.zip":
			n.got.Store(r.URL.Path)
			w.Write(ff)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	n.gh = &llamacpp.GitHub{API: srv.URL, HTTP: srv.Client()}
	t.Setenv("GOLOOM_FAKE_VERSION", fakeTools)
	return n
}

func toolSetup(t *testing.T, root string, n *toolNet, yes bool, input string) (*Setup, *bytes.Buffer) {
	s, out := setupFor(t, root, yes, input) // rien sur le PATH
	s.GitHub = n.gh
	s.defaults()
	return s, out
}

// rg absent : proposé depuis la release officielle, posé dans [tools] rg ; relancé, rien
// à refaire ; config perdue, le binaire déjà extrait est repris sans réseau.
func TestSetupInstallsRipgrep(t *testing.T) {
	root := t.TempDir()
	n := newToolNet(t)
	s, out := toolSetup(t, root, n, true, "")
	s.stepTooling()
	bin := filepath.Join(root, "var", "runtime", "ripgrep", "16.0.0", "ripgrep-16.0.0-x86_64-pc-windows-msvc", exeOf("rg"))
	cfg, _ := config.Load(root)
	if cfg.Rg != filepath.ToSlash(bin) || !strings.Contains(out.String(), "Télécharger ripgrep 16.0.0 (") ||
		!strings.Contains(out.String(), "var/runtime/ripgrep/16.0.0") {
		t.Fatalf("rg %q\n%s", cfg.Rg, out)
	}

	hits := n.hits.Load()
	s, out = toolSetup(t, root, n, true, "")
	s.stepTooling()
	if n.hits.Load() != hits || !strings.Contains(out.String(), "rg : "+filepath.ToSlash(bin)+", rien à faire.") {
		t.Fatalf("relance : %d requêtes\n%s", n.hits.Load()-hits, out)
	}

	os.Remove(filepath.Join(root, "config", "local.toml"))
	s, out = toolSetup(t, root, n, true, "")
	s.stepTooling()
	if cfg, _ = config.Load(root); cfg.Rg != filepath.ToSlash(bin) || n.hits.Load() != hits {
		t.Fatalf("réemploi : %q, %d requêtes\n%s", cfg.Rg, n.hits.Load()-hits, out)
	}
}

// Refus : rien n'est téléchargé, search_text garde son scanner interne.
func TestSetupRipgrepRefused(t *testing.T) {
	root := t.TempDir()
	n := newToolNet(t)
	s, out := toolSetup(t, root, n, false, "n\n")
	s.stepTooling()
	if cfg, _ := config.Load(root); cfg.Rg != "" || n.got.Load() != nil || !strings.Contains(lastReport(s)[2], "ripgrep refusé") {
		t.Fatalf("refus : %q %v %v\n%s", cfg.Rg, n.got.Load(), lastReport(s), out)
	}
}

// Docker absent n'est pas un manque : web_search passe alors par DuckDuckGo.
func TestSetupDockerIsOptional(t *testing.T) {
	s, out := toolSetup(t, t.TempDir(), newToolNet(t), true, "")
	s.stepTooling()
	if !strings.Contains(out.String(), "docker (SearXNG auto-hébergé) absent : facultatif, web_search passe par DuckDuckGo sans lui") {
		t.Fatalf("docker :\n%s", out)
	}
}

// Windows : ffmpeg absent est proposé (build LGPL de BtbN), posé dans [transcription]
// ffmpeg ; ailleurs, la commande de la plateforme, sans requête.
func TestSetupInstallsFFmpeg(t *testing.T) {
	for _, goos := range []string{"windows", "linux"} {
		root := t.TempDir()
		ws, model := filepath.Join(root, "ws", whisperExe()), filepath.Join(root, "ggml.bin")
		writeTestFile(t, ws, "x")
		writeTestFile(t, model, "ggml")
		writeTestFile(t, filepath.Join(root, "config", "local.toml"),
			fmt.Sprintf("[transcription]\nbin = %q\nmodel = %q\n", filepath.ToSlash(ws), filepath.ToSlash(model)))
		n := newToolNet(t)
		s, out := toolSetup(t, root, n, true, "")
		s.GOOS = goos
		s.stepTranscription(runtime.Hardware{})
		cfg, _ := config.Load(root)
		if goos == "linux" {
			if n.hits.Load() != 0 || lastReport(s)[1] != "manuel" || !strings.Contains(out.String(), "[attention] ffmpeg absent : sudo apt install ffmpeg") {
				t.Fatalf("linux : %d requêtes %v\n%s", n.hits.Load(), lastReport(s), out)
			}
			continue
		}
		bin := filepath.Join(root, "var", "runtime", "ffmpeg", "n9.1", "ffmpeg-n9.1-latest-win64-lgpl-9.1", "bin", exeOf("ffmpeg"))
		if cfg.Transcription.FFmpeg != filepath.ToSlash(bin) || n.got.Load() != "/ff.zip" || lastReport(s)[1] != "fait" ||
			!strings.Contains(out.String(), "Télécharger ffmpeg n9.1 (LGPL, ") {
			t.Fatalf("windows : %q %v %v\n%s", cfg.Transcription.FFmpeg, n.got.Load(), lastReport(s), out)
		}
	}
}
