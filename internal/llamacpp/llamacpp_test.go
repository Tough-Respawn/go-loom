package llamacpp

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain : le binaire de test se relance en faux llama-server, whisper-server, rg ou
// ffmpeg (GOLOOM_FAKE_VERSION, rendu sur `--version`, `-h` ou `-version`).
//
// GOLOOM_FAKE_DELAY (durée Go) retarde la réponse, comme l'antivirus qui analyse un
// binaire frais à son premier lancement.
func TestMain(m *testing.M) {
	if d, err := time.ParseDuration(os.Getenv("GOLOOM_FAKE_DELAY")); err == nil {
		time.Sleep(d)
	}
	if v, ok := os.LookupEnv("GOLOOM_FAKE_VERSION"); ok {
		if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-h" || os.Args[1] == "-version") {
			fmt.Fprint(os.Stderr, v)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func names(p *Plan) string {
	if p == nil {
		return "<nil>"
	}
	var out []string
	for _, a := range p.Assets {
		out = append(out, a.Name)
	}
	return strings.Join(out, ",")
}

func rel(names ...string) *Release {
	r := &Release{Tag: "b1"}
	for _, n := range names {
		r.Assets = append(r.Assets, Asset{Name: n, URL: "http://x/" + n, Size: 3 << 20})
	}
	return r
}

func TestSelectAssets(t *testing.T) { // CAL-05
	cuda := rel("cudart-llama-bin-win-cuda-12.4-x64.zip", "cudart-llama-bin-win-cuda-13.1-x64.zip", "llama-b1-bin-win-cuda-12.4-x64.zip", "llama-b1-bin-win-vulkan-x64.zip")
	if got := names(Select(cuda, "windows", "x64", true)); got != "llama-b1-bin-win-cuda-12.4-x64.zip,cudart-llama-bin-win-cuda-12.4-x64.zip" {
		t.Fatalf("CUDA : %s", got)
	}
	if got := names(Select(rel("llama-b1-bin-win-cuda-12.4-x64.zip"), "windows", "x64", true)); got != "<nil>" {
		t.Fatalf("CUDA sans cudart : %s", got)
	}
	if got := names(Select(cuda, "windows", "x64", false)); got != "llama-b1-bin-win-vulkan-x64.zip" {
		t.Fatalf("Windows sans NVIDIA : %s", got)
	}
	if got := names(Select(rel("llama-b1-bin-ubuntu-x64.tar.gz"), "linux", "x64", true)); got != "<nil>" {
		t.Fatalf("Linux NVIDIA sans build CUDA : %s", got)
	}
	if got := names(Select(rel("llama-b1-bin-ubuntu-vulkan-x64.zip", "llama-b1-bin-ubuntu-x64.tar.gz"), "linux", "x64", false)); got != "llama-b1-bin-ubuntu-x64.tar.gz" {
		t.Fatalf("Linux sans NVIDIA : %s", got)
	}
	if got := names(Select(rel("llama-b1-bin-macos-arm64.zip"), "darwin", "arm64", true)); got != "llama-b1-bin-macos-arm64.zip" {
		t.Fatalf("macOS sans variante GPU : %s", got)
	}
	if p := Select(cuda, "windows", "x64", true); p.TotalMB() != 6 || p.Backend != "cuda" {
		t.Fatalf("plan : %+v", p)
	}
}

// fakeGitHub sert des releases et des PR ; hits compte les requêtes.
type fakeGitHub struct {
	mu       sync.Mutex
	hits     int
	releases map[string]any // chemin -> JSON
	files    map[string][]byte
	status   int
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.hits++
	g.mu.Unlock()
	if g.status != 0 {
		w.WriteHeader(g.status)
		return
	}
	if b, ok := g.files[r.URL.Path]; ok {
		w.Write(b)
		return
	}
	if v, ok := g.releases[r.URL.Path]; ok {
		if r.Header.Get("User-Agent") == "" || r.Header.Get("Accept") != "application/vnd.github+json" {
			http.Error(w, "en-têtes", 400)
			return
		}
		json.NewEncoder(w).Encode(v)
		return
	}
	http.NotFound(w, r)
}

func newGitHub(t *testing.T) (*fakeGitHub, *GitHub, string) {
	g := &fakeGitHub{releases: map[string]any{}, files: map[string][]byte{}}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return g, &GitHub{API: srv.URL, HTTP: srv.Client()}, srv.URL
}

func TestLatestFollowsNightlyPointer(t *testing.T) { // CAL-04
	g, gh, base := newGitHub(t)
	g.releases["/repos/ggml-org/llama.cpp/releases/latest"] = map[string]any{"tag_name": "v0.9", "assets": []any{
		map[string]any{"name": "nightly-tag.txt", "browser_download_url": base + "/ptr", "size": 6}}}
	g.releases["/repos/ggml-org/llama.cpp/releases/tags/b9999"] = map[string]any{"tag_name": "b9999", "assets": []any{
		map[string]any{"name": "llama-b9999-bin-win-vulkan-x64.zip", "browser_download_url": base + "/z", "size": 1 << 20}}}
	g.files["/ptr"] = []byte("b9999\n")
	r, err := gh.Latest(context.Background())
	if err != nil || r.Tag != "b9999" || r.StableTag != "v0.9" || len(r.Assets) != 1 {
		t.Fatalf("pointeur suivi : %+v %v", r, err)
	}
	g.files["/ptr"] = []byte("foo")
	if r, err = gh.Latest(context.Background()); err != nil || r.Tag != "v0.9" || Select(r, "windows", "x64", false) != nil {
		t.Fatalf("pointeur invalide : %+v %v", r, err)
	}
	g.status = 403
	if _, err = gh.Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "rate-limit anonyme") {
		t.Fatalf("403 : %v", err)
	}
}

// zipWith rend une archive qui contient un exécutable sous dir/name.
func zipWith(t *testing.T, name string, exe []byte) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, _ := z.Create(name)
	w.Write(exe)
	w, _ = z.Create("ggml.dll")
	w.Write([]byte("dll"))
	z.Close()
	return b.Bytes()
}

func exeName() string {
	if goruntime.GOOS == "windows" {
		return "llama-server.exe"
	}
	return "llama-server"
}

func TestInstallExtractsAndVerifies(t *testing.T) { // CAL-06
	g, gh, base := newGitHub(t)
	self, _ := os.Executable()
	exe, _ := os.ReadFile(self)
	g.files["/good.zip"] = zipWith(t, "build/bin/"+exeName(), exe)
	t.Setenv("GOLOOM_FAKE_VERSION", "version: 9100 (abc)\n")
	plan := &Plan{Tag: "b9100", Assets: []Asset{{Name: "good.zip", URL: base + "/good.zip", Size: 1}}}
	dest := t.TempDir()
	var progress []string
	bin, version, err := gh.Install(context.Background(), plan, dest, func(name string, done, total int) {
		progress = append(progress, fmt.Sprintf("%s %d/%d", name, done, total))
	})
	if err != nil {
		t.Fatal(err)
	}
	if bin != filepath.Join(dest, "b9100", "build", "bin", exeName()) || version != "version: 9100 (abc)" || len(progress) == 0 {
		t.Fatalf("installé : %s %q %v", bin, version, progress)
	}
	if left, _ := filepath.Glob(filepath.Join(dest, "b9100", "*.zip")); len(left) != 0 {
		t.Fatalf("archive restée : %v", left)
	}
	if FindServer(dest) != bin {
		t.Fatalf("FindServer : %s", FindServer(dest))
	}
	if b, ok := BinaryBuild(bin); !ok || b != 9100 {
		t.Fatalf("build : %d", b)
	}

	t.Setenv("GOLOOM_FAKE_VERSION", "") // binaire muet
	plan.Tag = "b9200"
	if _, _, err := gh.Install(context.Background(), plan, dest, nil); err == nil {
		t.Fatal("binaire muet accepté")
	}

	var evil bytes.Buffer
	z := zip.NewWriter(&evil)
	w, _ := z.Create("../evil.txt")
	w.Write([]byte("x"))
	z.Close()
	g.files["/evil.zip"] = evil.Bytes()
	plan = &Plan{Tag: "b1", Assets: []Asset{{Name: "evil.zip", URL: base + "/evil.zip"}}}
	if _, _, err := gh.Install(context.Background(), plan, dest, nil); err == nil {
		t.Fatal("chemin hors dossier accepté")
	}
	if _, err := os.Stat(filepath.Join(dest, "evil.txt")); err == nil {
		t.Fatal("fichier écrit hors du dossier de la build")
	}
}

// CAL-06 : le `digest` des assets GitHub (`sha256:…`) est vérifié ; un écart supprime
// l'archive et n'extrait rien.
func TestInstallChecksDigest(t *testing.T) {
	g, gh, base := newGitHub(t)
	self, _ := os.Executable()
	exe, _ := os.ReadFile(self)
	archive := zipWith(t, exeName(), exe)
	g.files["/z.zip"] = archive
	t.Setenv("GOLOOM_FAKE_VERSION", "version: 9100 (abc)\n")
	release := func(digest string) {
		g.releases["/repos/ggml-org/llama.cpp/releases/latest"] = map[string]any{"tag_name": "b9100", "assets": []any{
			map[string]any{"name": "llama-b9100-bin-win-vulkan-x64.zip", "browser_download_url": base + "/z.zip", "size": len(archive), "digest": digest}}}
	}
	dest := t.TempDir()
	release("sha256:" + strings.Repeat("0", 64))
	r, err := gh.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = gh.Install(context.Background(), Select(r, "windows", "x64", false), dest, nil)
	if err == nil || !strings.Contains(err.Error(), "empreinte SHA-256") {
		t.Fatalf("empreinte fausse acceptée : %v", err)
	}
	if left, _ := os.ReadDir(filepath.Join(dest, "b9100")); len(left) != 0 {
		t.Fatalf("archive ou contenu restés : %v", left)
	}
	sum := sha256.Sum256(archive)
	release("sha256:" + hex.EncodeToString(sum[:]))
	r, _ = gh.Latest(context.Background())
	if _, _, err := gh.Install(context.Background(), Select(r, "windows", "x64", false), dest, nil); err != nil {
		t.Fatalf("bonne empreinte : %v", err)
	}
}

func TestParseBuild(t *testing.T) { // CAL-08, MOD-28
	for line, want := range map[string]int{"version: 9442 (abc)": 9442, "0.5.0-dev (build 11364, commit 620d)": 11364, "rien": 0} {
		if got, _ := ParseBuild(line); got != want {
			t.Fatalf("%q : %d", line, got)
		}
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "BUILD.txt"), []byte("note\nupstream_build=11362\n"), 0o644)
	if b, ok := BinaryBuild(filepath.Join(dir, "llama-server.exe")); !ok || b != 11362 || !HomeBuild(filepath.Join(dir, "llama-server.exe")) {
		t.Fatalf("BUILD.txt : %d %v", b, ok)
	}
}

func TestStaleBuilds(t *testing.T) { // CAL-09
	root := t.TempDir()
	for _, b := range []string{"b100", "b200", "b300", "b400", "autre"} {
		os.MkdirAll(filepath.Join(root, b), 0o755)
		os.WriteFile(filepath.Join(root, b, "llama-server.exe"), make([]byte, 1<<20), 0o644)
	}
	stale, mb := Stale(root, []string{filepath.Join(root, "b400", "llama-server.exe"), filepath.Join(root, "b100", "llama-server.exe")})
	if len(stale) != 1 || filepath.Base(stale[0]) != "b200" || mb != 1 {
		t.Fatalf("à supprimer : %v (%d Mo)", stale, mb)
	}
}

func TestBuildNotice(t *testing.T) { // MOD-28
	latest := &Latest{Tag: "b9100", Build: 9100}
	n := BuildNotice(9000, latest, nil, "")
	if n == nil || n.Kind != "official" || !strings.Contains(n.Message, "b9100") || !strings.Contains(n.Message, "b9000") || n.Key != "official:b9100:9000:" {
		t.Fatalf("officiel : %+v", n)
	}
	if n := BuildNotice(9100, latest, nil, ""); n != nil {
		t.Fatalf("à jour : %+v", n)
	}
	prs := []PR{{Number: 1, Merged: true, Title: "a"}, {Number: 2, Title: "b"}}
	if n := BuildNotice(9000, latest, prs, "make"); n.Kind != "rebuild" || n.Command != "make" || n.Key != "rebuild:b9100:9000:1" {
		t.Fatalf("recompilation : %+v", n)
	}
	if n := BuildNotice(9100, latest, prs, "make"); n.Kind != "info" {
		t.Fatalf("info : %+v", n)
	}
}

func TestCheckUsesDayCache(t *testing.T) { // MOD-28
	g, gh, _ := newGitHub(t)
	g.releases["/repos/ggml-org/llama.cpp/releases/latest"] = map[string]any{"tag_name": "b9100", "assets": []any{}}
	self, _ := os.Executable()
	cache := filepath.Join(t.TempDir(), "llama_update.json")
	t.Setenv("GOLOOM_FAKE_VERSION", "version: 9000 (abc)")
	r := gh.Check(context.Background(), self, nil, "", cache, 24*time.Hour)
	if r.Notice == nil || r.Notice.Kind != "official" || r.CurrentBuild != 9000 {
		t.Fatalf("première passe : %+v", r)
	}
	hits := g.hits
	t.Setenv("GOLOOM_FAKE_VERSION", "version: 9100 (abc)")
	r = gh.Check(context.Background(), self, nil, "", cache, 24*time.Hour)
	if r.Notice != nil || r.CurrentBuild != 9100 || g.hits != hits {
		t.Fatalf("seconde passe : %+v, %d requêtes", r, g.hits-hits)
	}
	hits = g.hits
	if r := gh.Check(context.Background(), filepath.Join(t.TempDir(), "absent.exe"), nil, "", filepath.Join(t.TempDir(), "c.json"), time.Hour); r.Notice != nil || g.hits != hits {
		t.Fatalf("binaire illisible : %+v, %d requêtes", r, g.hits-hits)
	}
	g.status = 500
	if r := gh.Check(context.Background(), self, nil, "", filepath.Join(t.TempDir(), "c.json"), time.Hour); r.Notice != nil || r.Error == "" {
		t.Fatalf("hors ligne : %+v", r)
	}
}
