// Package llamacpp installe et surveille le binaire llama.cpp officiel : choix de la
// release et de la variante, téléchargement, extraction, vérification, ménage des
// anciennes builds (CAL-04 à CAL-09) et veille des mises à jour (MOD-28). Même chaîne
// pour whisper-server de whisper.cpp (DEP-07, whisper.go).
package llamacpp

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GitHub interroge l'API des releases ; API vide = https://api.github.com.
type GitHub struct {
	API  string
	HTTP *http.Client
}

func (g *GitHub) api() string {
	if g.API == "" {
		return "https://api.github.com"
	}
	return strings.TrimRight(g.API, "/")
}

func (g *GitHub) client() *http.Client {
	if g.HTTP == nil {
		return &http.Client{Timeout: 30 * time.Second}
	}
	return g.HTTP
}

// Asset est un fichier d'une release ; Digest = « sha256:<hex> » publié par GitHub (vide
// sur les assets anciens).
type Asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

// Release est une release GitHub ; StableTag = tag de la stable dont le pointeur a été
// suivi (CAL-04).
type Release struct {
	Tag         string  `json:"tag_name"`
	HTMLURL     string  `json:"html_url"`
	PublishedAt string  `json:"published_at"`
	Assets      []Asset `json:"assets"`
	StableTag   string  `json:"-"`
}

func (g *GitHub) get(ctx context.Context, url string, api bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "loom-setup")
	if api {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	return g.client().Do(req)
}

func (g *GitHub) release(ctx context.Context, url string) (*Release, int, error) {
	resp, err := g.get(ctx, url, true)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, nil
	}
	var r Release
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, resp.StatusCode, err
	}
	return &r, resp.StatusCode, nil
}

var tagRe = regexp.MustCompile(`^b\d+$`)

// Latest rend la dernière release stable de ggml-org/llama.cpp ; si elle ne porte aucun
// binaire, suit le pointeur `nightly-tag.txt` vers la build `bNNNN` (CAL-04). Toute
// erreur est un message montrable.
func (g *GitHub) Latest(ctx context.Context) (*Release, error) {
	url := g.api() + "/repos/ggml-org/llama.cpp/releases/latest"
	r, code, err := g.release(ctx, url)
	switch {
	case err != nil && code == 0:
		return nil, fmt.Errorf("GitHub injoignable (%v) — vérifie la connexion, ou installe llama.cpp à la main et renseigne [server] bin dans config/local.toml.", err)
	case code == http.StatusForbidden:
		return nil, errors.New("GitHub a refusé la requête (403, probable rate-limit anonyme) — réessaie dans une heure, ou installe llama.cpp à la main.")
	case code != http.StatusOK:
		return nil, fmt.Errorf("GitHub a répondu %d sur %s.", code, url)
	case err != nil:
		return nil, fmt.Errorf("réponse GitHub illisible : %v", err)
	}
	var ptr *Asset
	for i, a := range r.Assets {
		if strings.Contains(a.Name, "-bin-") {
			return r, nil
		}
		if a.Name == "nightly-tag.txt" {
			ptr = &r.Assets[i]
		}
	}
	if ptr == nil {
		return r, nil
	}
	resp, err := g.get(ctx, ptr.URL, false)
	if err != nil {
		return r, nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	resp.Body.Close()
	tag := strings.TrimSpace(string(b))
	if resp.StatusCode != http.StatusOK || !tagRe.MatchString(tag) {
		return r, nil
	}
	n, code, err := g.release(ctx, g.api()+"/repos/ggml-org/llama.cpp/releases/tags/"+tag)
	if err != nil || code != http.StatusOK {
		return r, nil
	}
	n.StableTag = r.Tag
	return n, nil
}

// Plan est ce que l'installeur propose de télécharger.
type Plan struct {
	Tag, Backend, Reason string
	Assets               []Asset
}

// TotalMB : taille annoncée, 1 Mo au moins par fichier.
func (p *Plan) TotalMB() int {
	n := 0
	for _, a := range p.Assets {
		n += max(1, int(a.Size>>20))
	}
	return n
}

type variant struct {
	backend   string
	patterns  []string
	companion string // compagnon obligatoire (DLL CUDA)
}

// matrix : (os, arch, nvidia) -> motifs par ordre de préférence (CAL-05).
var matrix = map[string]variant{
	"windows/x64/true":    {"cuda", []string{`bin-win-cuda.*x64\.zip$`}, `^cudart-.*win-cuda.*x64\.zip$`},
	"windows/x64/false":   {"vulkan/cpu", []string{`bin-win-vulkan-x64\.zip$`, `bin-win-cpu-x64\.zip$`, `bin-win-avx2-x64\.zip$`}, ""},
	"windows/arm64/false": {"cpu", []string{`bin-win-cpu-arm64\.zip$`}, ""},
	"linux/x64/true":      {"cuda", []string{`bin-ubuntu.*cuda.*x64.*\.(zip|tar\.gz)$`}, ""},
	"linux/x64/false":     {"cpu/vulkan", []string{`bin-ubuntu-x64\.(zip|tar\.gz)$`, `bin-ubuntu-vulkan-x64\.(zip|tar\.gz)$`}, ""},
	"macos/arm64/false":   {"metal", []string{`bin-macos-arm64\.zip$`}, ""},
	"macos/x64/false":     {"cpu", []string{`bin-macos-x64\.zip$`}, ""},
}

// Arch : `arm64` pour arm64 ou aarch64, sinon `x64`.
func Arch(goarch string) string {
	if goarch == "arm64" || goarch == "aarch64" {
		return "arm64"
	}
	return "x64"
}

var cudaVerRe = regexp.MustCompile(`(?i)cuda-(\d+\.\d+)`)

// Select choisit les assets pour (goos, arch, nvidia) ; nil si aucun ne convient
// (guidage manuel). Un `cudart-` n'est jamais pris comme binaire (CAL-05).
func Select(r *Release, goos, arch string, nvidia bool) *Plan {
	if goos == "darwin" {
		goos = "macos"
	}
	v, ok := matrix[fmt.Sprintf("%s/%s/%t", goos, arch, nvidia)]
	if !ok {
		if v, ok = matrix[fmt.Sprintf("%s/%s/false", goos, arch)]; !ok {
			return nil
		}
	}
	var chosen *Asset
	for _, p := range v.patterns {
		rx := regexp.MustCompile("(?i)" + p)
		for i, a := range r.Assets {
			if rx.MatchString(a.Name) && !strings.HasPrefix(strings.ToLower(a.Name), "cudart-") {
				chosen = &r.Assets[i]
				break
			}
		}
		if chosen != nil {
			break
		}
	}
	if chosen == nil {
		return nil
	}
	plan := &Plan{Tag: r.Tag, Backend: v.backend, Reason: fmt.Sprintf("build %s pour %s %s", v.backend, goos, arch), Assets: []Asset{*chosen}}
	if v.companion != "" {
		rx := regexp.MustCompile("(?i)" + v.companion)
		var comps, same []Asset
		ver := cudaVerRe.FindStringSubmatch(chosen.Name)
		for _, a := range r.Assets {
			if rx.MatchString(a.Name) {
				comps = append(comps, a)
				if ver != nil && strings.Contains(strings.ToLower(a.Name), "cuda-"+ver[1]) {
					same = append(same, a)
				}
			}
		}
		switch {
		case len(same) > 0:
			plan.Assets = append(plan.Assets, same[0])
		case len(comps) > 0:
			plan.Assets = append(plan.Assets, comps[0])
		default:
			return nil // DLL CUDA introuvables : pas d'installation fiable
		}
	}
	return plan
}

// Install télécharge et extrait les assets du plan dans <destRoot>/<tag>/ (binaire et
// DLL ensemble), retire les archives, cherche llama-server et le vérifie (CAL-06).
// progress(asset, Mo faits, Mo total) est appelé par bloc de 1 Mio.
func (g *GitHub) Install(ctx context.Context, p *Plan, destRoot string, progress func(name string, done, total int)) (bin, version string, err error) {
	dest, err := g.unpack(ctx, p, destRoot, progress)
	if err != nil {
		return "", "", err
	}
	bin = FindServer(dest)
	if bin == "" {
		return "", "", fmt.Errorf("llama-server introuvable dans %s", dest)
	}
	version, ok := Verify(bin)
	if !ok {
		return "", "", fmt.Errorf("%s ne répond pas à --version (DLL manquante, mauvaise architecture ?)", bin)
	}
	return bin, version, nil
}

// unpack télécharge et extrait les assets du plan dans <destRoot>/<tag>/ (rendu),
// archives retirées.
func (g *GitHub) unpack(ctx context.Context, p *Plan, destRoot string, progress func(name string, done, total int)) (string, error) {
	dest := filepath.Join(destRoot, p.Tag)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	dl := &http.Client{Transport: g.client().Transport} // sans délai global : archive de 1 Go
	for _, a := range p.Assets {
		archive := filepath.Join(dest, a.Name)
		if err := download(ctx, dl, a, archive, progress); err != nil {
			return "", err
		}
		err := extract(archive, dest)
		os.Remove(archive)
		if err != nil {
			return "", fmt.Errorf("extraction de %s : %w", a.Name, err)
		}
	}
	return dest, nil
}

func download(ctx context.Context, c *http.Client, a Asset, target string, progress func(string, int, int)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "loom-setup")
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("téléchargement de %s : %w", a.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("téléchargement de %s : HTTP %d", a.Name, resp.StatusCode)
	}
	fh, err := os.Create(target)
	if err != nil {
		return err
	}
	defer fh.Close()
	total := int(max(resp.ContentLength, 0) >> 20)
	buf, done, sum := make([]byte, 1<<20), int64(0), sha256.New()
	for {
		n, rerr := io.ReadFull(resp.Body, buf)
		if n > 0 {
			if _, err := fh.Write(buf[:n]); err != nil {
				return err
			}
			sum.Write(buf[:n])
			done += int64(n)
			if progress != nil {
				progress(a.Name, int(done>>20), total)
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("téléchargement de %s : %w", a.Name, rerr)
		}
	}
	if resp.ContentLength > 0 && done != resp.ContentLength {
		return fmt.Errorf("téléchargement de %s : coupé à %d/%d octets", a.Name, done, resp.ContentLength)
	}
	if want, ok := strings.CutPrefix(a.Digest, "sha256:"); ok {
		if got := hex.EncodeToString(sum.Sum(nil)); !strings.EqualFold(got, want) {
			fh.Close()
			os.Remove(target)
			return fmt.Errorf("téléchargement de %s : empreinte SHA-256 incorrecte (attendue %s, obtenue %s) : archive supprimée, relance l'installation", a.Name, want, got)
		}
	}
	return fh.Close()
}

// inside rend la destination d'une entrée d'archive, refusée si elle sort du dossier.
func inside(dest, name string) (string, error) {
	p := filepath.Join(dest, filepath.FromSlash(name))
	if rel, err := filepath.Rel(dest, p); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(name) {
		return "", fmt.Errorf("chemin hors du dossier : %s", name)
	}
	return p, nil
}

// within refuse p si le vrai chemin de son plus proche ancêtre existant sort de root (un
// lien déjà posé mène ailleurs) ; les dossiers manquants seront créés sous cet ancêtre.
func within(root, p string) error {
	for dir := filepath.Dir(p); ; dir = filepath.Dir(dir) {
		real, err := filepath.EvalSymlinks(dir)
		if errors.Is(err, fs.ErrNotExist) && filepath.Dir(dir) != dir {
			continue
		}
		if err != nil {
			return err
		}
		if rel, err := filepath.Rel(root, real); err != nil || !filepath.IsLocal(rel) {
			return fmt.Errorf("chemin hors du dossier par un lien : %s", p)
		}
		return nil
	}
}

// linkOK : cible relative sans aucun « .. » : un lien ne mène que dans le sous-arbre de
// son propre dossier, chaînes de liens comprises (`libllama.so -> libllama.so.0` passe).
func linkOK(target string) bool {
	return filepath.IsLocal(target) && !strings.Contains("/"+filepath.ToSlash(target)+"/", "/../")
}

func writeFile(path string, r io.Reader, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	os.Remove(path) // un lien déjà là n'est jamais suivi
	fh, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode|0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(fh, r); err != nil {
		fh.Close()
		return err
	}
	return fh.Close()
}

// extract dépaquette un .zip ou un .tar.gz ; tout chemin qui sortirait du dossier est
// refusé : nom lexical, vrai chemin du parent avant chaque écriture (liens déjà posés),
// cible de lien qui remonte (chaîne `a -> .`, `a/b -> ..`).
func extract(archive, dest string) error {
	root, err := filepath.EvalSymlinks(dest)
	if err != nil {
		return err
	}
	target := func(name string) (string, error) {
		p, err := inside(dest, name)
		if err == nil {
			err = within(root, p)
		}
		return p, err
	}
	if strings.HasSuffix(archive, ".tar.gz") {
		fh, err := os.Open(archive)
		if err != nil {
			return err
		}
		defer fh.Close()
		gz, err := gzip.NewReader(fh)
		if err != nil {
			return err
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			p, err := target(h.Name)
			if err != nil {
				return err
			}
			switch h.Typeflag {
			case tar.TypeDir:
				err = os.MkdirAll(p, 0o755)
			case tar.TypeReg:
				err = writeFile(p, tr, fs.FileMode(h.Mode).Perm())
			case tar.TypeSymlink:
				if !linkOK(h.Linkname) {
					return fmt.Errorf("lien refusé (cible absolue ou qui remonte) : %s -> %s", h.Name, h.Linkname)
				}
				os.MkdirAll(filepath.Dir(p), 0o755)
				err = os.Symlink(h.Linkname, p)
			}
			if err != nil {
				return err
			}
		}
	}
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	for _, f := range z.File {
		p, err := target(f.Name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			os.MkdirAll(p, 0o755)
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = writeFile(p, rc, f.Mode().Perm())
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// FindServer cherche llama-server(.exe) sous root (premier par chemin trié) et pose le
// bit exécutable sous POSIX ; "" si absent.
func FindServer(root string) string { return findBin(root, "llama-server") }

func findBin(root, name string) string {
	var found []string
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (d.Name() == name || d.Name() == name+".exe") {
			found = append(found, p)
		}
		return nil
	})
	if len(found) == 0 {
		return ""
	}
	sort.Strings(found)
	if !strings.HasSuffix(found[0], ".exe") {
		if fi, err := os.Stat(found[0]); err == nil {
			os.Chmod(found[0], fi.Mode()|0o755)
		}
	}
	return found[0]
}

// Verify lance `llama-server --version` (15 s) et rend la première ligne non vide de
// stdout+stderr ; false si le binaire ne se lance pas ou ne dit rien.
func Verify(bin string) (string, bool) {
	out, ok := probe(bin, "--version")
	if !ok {
		return "", false
	}
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l, true
		}
	}
	return "", false
}

// probeTimeout borne une vérification de version. Le premier lancement d'un binaire
// fraîchement extrait attend l'analyse de l'antivirus : 13,7 s et 24,9 s mesurées pour
// le ffmpeg.exe de 132 Mo (0,4 s ensuite), au-delà des 15 s d'origine. Sert au setup et
// à la veille des mises à jour (en fond) : rien d'interactif n'attend.
var probeTimeout = 2 * time.Minute

// probe lance `bin arg` (probeTimeout) et rend stdout+stderr ; false si le binaire ne se
// lance pas (un code de sortie non nul compte comme lancé).
func probe(bin, arg string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, filepath.FromSlash(bin), arg).CombinedOutput()
	var exit *exec.ExitError
	if ctx.Err() != nil || (err != nil && !errors.As(err, &exit)) {
		return "", false
	}
	return string(out), true
}

var (
	buildRe    = regexp.MustCompile(`build (\d+)`)
	versionRe  = regexp.MustCompile(`version:\s*(\d+)\b`)
	upstreamRe = regexp.MustCompile(`(?m)^upstream_build=(\d+)\s*$`)
)

// ParseBuild lit le numéro de build de `--version` : `build N` ou `version: N`.
func ParseBuild(line string) (int, bool) {
	m := buildRe.FindStringSubmatch(line)
	if m == nil {
		m = versionRe.FindStringSubmatch(line)
	}
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// HomeBuild : un BUILD.txt côtoie le binaire (build maison, mise à jour par
// recompilation).
func HomeBuild(bin string) bool {
	_, err := os.Stat(filepath.Join(filepath.Dir(bin), "BUILD.txt"))
	return err == nil
}

// BinaryBuild rend la build officielle à comparer : `upstream_build=N` du BUILD.txt,
// sinon celle de `--version` (CAL-08, MOD-28).
func BinaryBuild(bin string) (int, bool) {
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(bin), "BUILD.txt")); err == nil {
		if m := upstreamRe.FindSubmatch(b); m != nil {
			n, err := strconv.Atoi(string(m[1]))
			return n, err == nil
		}
	}
	line, ok := Verify(bin)
	if !ok {
		return 0, false
	}
	return ParseBuild(line)
}

// Stale rend les builds `b<N>` de runtimeDir à proposer au ménage : ni en service, ni
// citées par un server_bin (chemins de keep), ni la plus récente des inutilisées
// (retour arrière). Taille totale en Mo (CAL-09).
func Stale(runtimeDir string, keep []string) ([]string, int) {
	entries, _ := os.ReadDir(runtimeDir)
	var unused []string
	for _, e := range entries {
		if !e.IsDir() || !tagRe.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(runtimeDir, e.Name())
		used := false
		for _, k := range keep {
			if rel, err := filepath.Rel(dir, k); err == nil && !strings.HasPrefix(rel, "..") {
				used = true
			}
		}
		if !used {
			unused = append(unused, dir)
		}
	}
	sort.Slice(unused, func(i, j int) bool {
		a, _ := strconv.Atoi(filepath.Base(unused[i])[1:])
		b, _ := strconv.Atoi(filepath.Base(unused[j])[1:])
		return a < b
	})
	if len(unused) < 2 {
		return nil, 0
	}
	stale := unused[:len(unused)-1]
	var size int64
	for _, d := range stale {
		filepath.WalkDir(d, func(p string, de fs.DirEntry, err error) error {
			if err == nil && !de.IsDir() {
				if fi, err := de.Info(); err == nil {
					size += fi.Size()
				}
			}
			return nil
		})
	}
	return stale, int(size >> 20)
}
