package llamacpp

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

// Assets réels relevés par l'API GitHub le 2026-12-02 : ripgrep 16.0.0 (sans les .sha256,
// .deb, .rpm) et la release `latest` de BtbN/FFmpeg-Builds (sans les variantes shared).
var (
	rg16 = []string{"ripgrep-16.0.0-aarch64-apple-darwin.tar.gz", "ripgrep-16.0.0-aarch64-pc-windows-msvc.zip",
		"ripgrep-16.0.0-aarch64-unknown-linux-gnu.tar.gz", "ripgrep-16.0.0-aarch64-unknown-linux-musl.tar.gz",
		"ripgrep-16.0.0-armv7-unknown-linux-gnueabihf.tar.gz", "ripgrep-16.0.0-i686-pc-windows-msvc.zip",
		"ripgrep-16.0.0-i686-unknown-linux-gnu.tar.gz", "ripgrep-16.0.0-x86_64-apple-darwin.tar.gz",
		"ripgrep-16.0.0-x86_64-pc-windows-gnu.zip", "ripgrep-16.0.0-x86_64-pc-windows-msvc.zip",
		"ripgrep-16.0.0-x86_64-unknown-linux-gnu.tar.gz", "ripgrep-16.0.0-x86_64-unknown-linux-musl.tar.gz",
		"ripgrep-16.0.0-x86_64-pc-windows-msvc.zip.sha256"}
	btbn = []string{"ffmpeg-master-latest-linux64-gpl.tar.xz", "ffmpeg-master-latest-win64-gpl.zip",
		"ffmpeg-master-latest-win64-lgpl.zip", "ffmpeg-master-latest-winarm64-lgpl.zip",
		"ffmpeg-n8.1-latest-win64-gpl-8.1.zip", "ffmpeg-n8.1-latest-win64-lgpl-8.1.zip",
		"ffmpeg-n9.1-latest-linux64-lgpl-9.1.tar.xz", "ffmpeg-n9.1-latest-win64-gpl-9.1.zip",
		"ffmpeg-n9.1-latest-win64-lgpl-9.1.zip", "ffmpeg-n9.1-latest-winarm64-lgpl-9.1.zip",
		"ffmpeg-n9.1-latest-win64-lgpl-shared-9.1.zip"}
)

func TestSelectRipgrep(t *testing.T) {
	r := rel(rg16...)
	r.Tag = "16.0.0"
	for _, c := range []struct{ goos, arch, want string }{
		{"windows", "x64", "ripgrep-16.0.0-x86_64-pc-windows-msvc.zip"},
		{"windows", "arm64", "ripgrep-16.0.0-aarch64-pc-windows-msvc.zip"},
		{"linux", "x64", "ripgrep-16.0.0-x86_64-unknown-linux-musl.tar.gz"}, // statique : aucune libc requise
		{"linux", "arm64", "ripgrep-16.0.0-aarch64-unknown-linux-musl.tar.gz"},
		{"darwin", "arm64", "ripgrep-16.0.0-aarch64-apple-darwin.tar.gz"},
		{"darwin", "x64", "ripgrep-16.0.0-x86_64-apple-darwin.tar.gz"},
		{"freebsd", "x64", "<nil>"},
	} {
		p := SelectRipgrep(r, c.goos, c.arch)
		if got := names(p); got != c.want || (p != nil && p.Tag != "16.0.0") {
			t.Errorf("%s/%s : %s %+v", c.goos, c.arch, got, p)
		}
	}
}

// ffmpeg : variante LGPL (le décodage audio suffit, archive plus légère) de la branche
// stable la plus haute ; .tar.xz (Linux) non géré par extract : rien de proposé.
func TestSelectFFmpeg(t *testing.T) {
	r := rel(btbn...)
	r.Tag = "latest"
	for _, c := range []struct{ goos, arch, want, tag string }{
		{"windows", "x64", "ffmpeg-n9.1-latest-win64-lgpl-9.1.zip", "n9.1"},
		{"windows", "arm64", "ffmpeg-n9.1-latest-winarm64-lgpl-9.1.zip", "n9.1"},
		{"linux", "x64", "<nil>", ""},
		{"darwin", "arm64", "<nil>", ""},
	} {
		p := SelectFFmpeg(r, c.goos, c.arch)
		if got := names(p); got != c.want || (p != nil && p.Tag != c.tag) {
			t.Errorf("%s/%s : %s %+v", c.goos, c.arch, got, p)
		}
	}
	if p := SelectFFmpeg(rel("ffmpeg-master-latest-win64-gpl.zip", "ffmpeg-master-latest-win64-lgpl.zip"), "windows", "x64"); names(p) != "ffmpeg-master-latest-win64-lgpl.zip" || p.Tag != "master" {
		t.Fatalf("sans branche stable : %+v", p)
	}
}

func TestLatestOf(t *testing.T) {
	g, gh, base := newGitHub(t)
	g.releases["/repos/BurntSushi/ripgrep/releases/latest"] = map[string]any{"tag_name": "16.0.0", "assets": []any{
		map[string]any{"name": "ripgrep-16.0.0-x86_64-pc-windows-msvc.zip", "browser_download_url": base + "/rg.zip", "size": 1 << 20}}}
	r, err := gh.LatestOf(context.Background(), "BurntSushi/ripgrep", "renseigne [tools] rg")
	if err != nil || r.Tag != "16.0.0" || len(r.Assets) != 1 {
		t.Fatalf("release : %+v %v", r, err)
	}
	if _, err := gh.LatestOf(context.Background(), "x/absent", "renseigne [tools] rg"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("404 : %v", err)
	}
	g.status = 403
	if _, err := gh.LatestOf(context.Background(), "BurntSushi/ripgrep", "renseigne [tools] rg"); err == nil ||
		!strings.Contains(err.Error(), "rate-limit anonyme") || !strings.Contains(err.Error(), "renseigne [tools] rg") {
		t.Fatalf("403 : %v", err)
	}
}

// Premier lancement d'un binaire fraîchement extrait : l'antivirus l'analyse avant de le
// laisser démarrer (ffmpeg.exe de 132 Mo : 13,7 s et 24,9 s mesurées, puis 0,4 s). La
// vérification attend au-delà des 15 s d'origine.
func TestVerifyWaitsForSlowFirstLaunch(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOLOOM_FAKE_VERSION", "ffmpeg version n9.1-latest")
	t.Setenv("GOLOOM_FAKE_DELAY", "16s")
	if !VerifyFFmpeg(self) {
		t.Fatal("binaire lent au premier lancement refusé")
	}
}

func TestInstallToolsExtractAndVerify(t *testing.T) {
	g, gh, base := newGitHub(t)
	self, _ := os.Executable()
	exe, _ := os.ReadFile(self)
	ext := ""
	if goruntime.GOOS == "windows" {
		ext = ".exe"
	}
	g.files["/rg.zip"] = zipWith(t, "ripgrep-16.0.0-x86_64-pc-windows-msvc/rg"+ext, exe)
	g.files["/ff.zip"] = zipWith(t, "ffmpeg-n9.1-latest-win64-lgpl-9.1/bin/ffmpeg"+ext, exe)
	dest := t.TempDir()

	t.Setenv("GOLOOM_FAKE_VERSION", "ripgrep 16.0.0 (rev 669cb4c755)\n")
	rg := &Plan{Tag: "16.0.0", Assets: []Asset{{Name: "rg.zip", URL: base + "/rg.zip", Size: 1}}}
	bin, err := gh.InstallRipgrep(context.Background(), rg, filepath.Join(dest, "ripgrep"), nil)
	if err != nil || bin != filepath.Join(dest, "ripgrep", "16.0.0", "ripgrep-16.0.0-x86_64-pc-windows-msvc", "rg"+ext) || FindRipgrep(filepath.Join(dest, "ripgrep")) != bin {
		t.Fatalf("ripgrep : %q %v", bin, err)
	}

	t.Setenv("GOLOOM_FAKE_VERSION", "ffmpeg version n9.1-latest Copyright (c) 2000-2026\n")
	ff := &Plan{Tag: "n9.1", Assets: []Asset{{Name: "ff.zip", URL: base + "/ff.zip", Size: 1}}}
	bin, err = gh.InstallFFmpeg(context.Background(), ff, filepath.Join(dest, "ffmpeg"), nil)
	if err != nil || bin != filepath.Join(dest, "ffmpeg", "n9.1", "ffmpeg-n9.1-latest-win64-lgpl-9.1", "bin", "ffmpeg"+ext) {
		t.Fatalf("ffmpeg : %q %v", bin, err)
	}

	t.Setenv("GOLOOM_FAKE_VERSION", "") // binaire muet : refusé
	rg.Tag = "16.0.1"
	if _, err := gh.InstallRipgrep(context.Background(), rg, filepath.Join(dest, "ripgrep"), nil); err == nil {
		t.Fatal("rg muet accepté")
	}
}
