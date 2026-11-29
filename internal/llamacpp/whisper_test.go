package llamacpp

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

// b5907 : assets réels de la release du 2026-11-20 (API GitHub, 2026-11-29).
var b5907 = []string{"whisper-b5907-xcframework.zip", "whisper-bin-ubuntu-arm64.tar.gz", "whisper-bin-ubuntu-x64.tar.gz",
	"whisper-bin-win-cpu-arm64.zip", "whisper-bin-win-cuda-11.8.0-x64.zip", "whisper-bin-win-cuda-12.4.0-x64.zip",
	"whisper-bin-win-cuda-13.5-arm64.zip", "whisper-bin-win-opencl-adreno-arm64.zip", "whisper-bin-Win32.zip",
	"whisper-bin-x64.zip", "whisper-blas-bin-Win32.zip", "whisper-blas-bin-x64.zip"}

func TestSelectWhisper(t *testing.T) { // DEP-07
	r := rel(b5907...)
	for _, c := range []struct {
		goos, arch string
		cuda       bool
		want       string
	}{
		{"windows", "x64", false, "whisper-bin-x64.zip"},
		{"windows", "x64", true, "whisper-bin-win-cuda-12.4.0-x64.zip"}, // la version CUDA la plus haute
		{"windows", "arm64", false, "whisper-bin-win-cpu-arm64.zip"},
		{"linux", "x64", false, "whisper-bin-ubuntu-x64.tar.gz"},
		{"linux", "x64", true, "<nil>"}, // pas de build CUDA Linux publiée
		{"linux", "arm64", false, "whisper-bin-ubuntu-arm64.tar.gz"},
		{"darwin", "arm64", false, "<nil>"}, // xcframework seulement
	} {
		if got := names(SelectWhisper(r, c.goos, c.arch, c.cuda)); got != c.want {
			t.Errorf("%s/%s cuda=%v : %s", c.goos, c.arch, c.cuda, got)
		}
	}
	old := rel("whisper-bin-x64.zip", "whisper-cublas-11.8.0-bin-x64.zip", "whisper-cublas-12.4.0-bin-x64.zip") // nommage de b5130
	if p := SelectWhisper(old, "windows", "x64", true); names(p) != "whisper-cublas-12.4.0-bin-x64.zip" || p.Backend != "cuda" || p.Tag != "b1" {
		t.Fatalf("ancien nommage CUDA : %+v", p)
	}
}

func TestLatestWhisperSkipsReleasesWithoutBinaries(t *testing.T) { // DEP-07
	g, gh, base := newGitHub(t)
	asset := func(n string) any {
		return map[string]any{"name": n, "browser_download_url": base + "/" + n, "size": 1 << 20}
	}
	g.releases["/repos/ggml-org/whisper.cpp/releases"] = []any{
		map[string]any{"tag_name": "b6000", "draft": true, "assets": []any{asset("whisper-bin-x64.zip")}},
		map[string]any{"tag_name": "v1.9.6", "assets": []any{}},
		map[string]any{"tag_name": "b5907", "prerelease": true, "assets": []any{asset("whisper-b5907-xcframework.zip"), asset("whisper-bin-x64.zip")}},
		map[string]any{"tag_name": "b5454", "prerelease": true, "assets": []any{asset("whisper-bin-x64.zip")}},
	}
	r, err := gh.LatestWhisper(context.Background())
	if err != nil || r.Tag != "b5907" || len(r.Assets) != 2 {
		t.Fatalf("release : %+v %v", r, err)
	}
	g.releases["/repos/ggml-org/whisper.cpp/releases"] = []any{map[string]any{"tag_name": "v1.9.6", "assets": []any{}}}
	if _, err := gh.LatestWhisper(context.Background()); err == nil || !strings.Contains(err.Error(), "[transcription] bin") {
		t.Fatalf("aucune release avec binaires : %v", err)
	}
	g.status = 403
	if _, err := gh.LatestWhisper(context.Background()); err == nil || !strings.Contains(err.Error(), "rate-limit anonyme") {
		t.Fatalf("403 : %v", err)
	}
}

func TestInstallWhisperExtractsAndVerifies(t *testing.T) { // DEP-07
	g, gh, base := newGitHub(t)
	self, _ := os.Executable()
	exe, _ := os.ReadFile(self)
	name := "whisper-server"
	if goruntime.GOOS == "windows" {
		name += ".exe"
	}
	g.files["/w.zip"] = zipWith(t, "Release/"+name, exe)
	plan := &Plan{Tag: "b5907", Backend: "cpu", Assets: []Asset{{Name: "whisper-bin-x64.zip", URL: base + "/w.zip", Size: 1}}}
	dest := t.TempDir()
	t.Setenv("GOLOOM_FAKE_VERSION", "usage: whisper-server [options]\n") // `-h` : pas de --version
	bin, err := gh.InstallWhisper(context.Background(), plan, dest, nil)
	if err != nil || bin != filepath.Join(dest, "b5907", "Release", name) || FindWhisper(dest) != bin {
		t.Fatalf("installé : %q %v (FindWhisper %q)", bin, err, FindWhisper(dest))
	}
	if left, _ := filepath.Glob(filepath.Join(dest, "b5907", "*.zip")); len(left) != 0 {
		t.Fatalf("archive restée : %v", left)
	}
	if FindServer(dest) != "" {
		t.Fatal("whisper-server pris pour llama-server")
	}
	t.Setenv("GOLOOM_FAKE_VERSION", "") // binaire muet
	plan.Tag = "b5908"
	if _, err := gh.InstallWhisper(context.Background(), plan, dest, nil); err == nil {
		t.Fatal("binaire muet accepté")
	}
}
