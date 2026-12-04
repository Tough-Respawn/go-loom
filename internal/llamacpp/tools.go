package llamacpp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// LatestOf rend la dernière release de repo (« propriétaire/nom ») ; manual dit quoi
// faire à la main quand GitHub refuse ou ne répond pas. Toute erreur est un message
// montrable.
func (g *GitHub) LatestOf(ctx context.Context, repo, manual string) (*Release, error) {
	url := g.api() + "/repos/" + repo + "/releases/latest"
	r, code, err := g.release(ctx, url)
	switch {
	case err != nil && code == 0:
		return nil, fmt.Errorf("GitHub injoignable (%v) : vérifie la connexion, ou %s", err, manual)
	case code == http.StatusForbidden:
		return nil, errors.New("GitHub a refusé la requête (403, probable rate-limit anonyme) : réessaie dans une heure, ou " + manual)
	case code != http.StatusOK:
		return nil, fmt.Errorf("GitHub a répondu %d sur %s.", code, url)
	case err != nil:
		return nil, fmt.Errorf("réponse GitHub illisible : %v", err)
	}
	return r, nil
}

// ripgrepTargets : triplets des archives de BurntSushi/ripgrep par (os, arch), par
// préférence ; sous Linux, musl d'abord (binaire statique, aucune libc requise).
var ripgrepTargets = map[string][]string{
	"windows/x64":   {"x86_64-pc-windows-msvc"},
	"windows/arm64": {"aarch64-pc-windows-msvc"},
	"linux/x64":     {"x86_64-unknown-linux-musl", "x86_64-unknown-linux-gnu"},
	"linux/arm64":   {"aarch64-unknown-linux-musl", "aarch64-unknown-linux-gnu"},
	"darwin/x64":    {"x86_64-apple-darwin"},
	"darwin/arm64":  {"aarch64-apple-darwin"},
}

// SelectRipgrep choisit l'archive de ripgrep ; nil si rien ne convient.
func SelectRipgrep(r *Release, goos, arch string) *Plan {
	for _, target := range ripgrepTargets[goos+"/"+arch] {
		for _, a := range r.Assets {
			if strings.HasPrefix(a.Name, "ripgrep-") &&
				(strings.HasSuffix(a.Name, "-"+target+".zip") || strings.HasSuffix(a.Name, "-"+target+".tar.gz")) {
				return &Plan{Tag: r.Tag, Backend: target, Reason: fmt.Sprintf("ripgrep %s pour %s %s", r.Tag, goos, arch), Assets: []Asset{a}}
			}
		}
	}
	return nil
}

// ffmpegRe : build LGPL de BtbN/FFmpeg-Builds, d'une branche stable
// (`ffmpeg-n9.1-latest-win64-lgpl-9.1.zip`) ou de master ; en .zip seulement : extract
// ne lit pas le .tar.xz des builds Linux. LGPL : le décodage audio de la transcription
// n'a besoin d'aucun codec GPL, et l'archive est plus légère.
var ffmpegRe = regexp.MustCompile(`^ffmpeg-(n(\d+)\.(\d+)|master)-latest-(win64|winarm64)-lgpl(?:-\d+\.\d+)?\.zip$`)

// SelectFFmpeg choisit la build ffmpeg (Windows) de la branche stable la plus haute,
// master en repli ; Tag = branche (`n9.1`, `master`). nil hors Windows.
func SelectFFmpeg(r *Release, goos, arch string) *Plan {
	platform := map[string]string{"x64": "win64", "arm64": "winarm64"}[arch]
	if goos != "windows" || platform == "" {
		return nil
	}
	var best *Asset
	bestV, tag := -1, ""
	for i, a := range r.Assets {
		m := ffmpegRe.FindStringSubmatch(a.Name)
		if m == nil || m[4] != platform {
			continue
		}
		v := 0 // master : seulement sans branche stable
		if m[2] != "" {
			major, _ := strconv.Atoi(m[2])
			minor, _ := strconv.Atoi(m[3])
			v = 1 + major*1000 + minor
		}
		if v > bestV {
			best, bestV, tag = &r.Assets[i], v, m[1]
		}
	}
	if best == nil {
		return nil
	}
	return &Plan{Tag: tag, Backend: "lgpl", Reason: fmt.Sprintf("ffmpeg %s (LGPL) pour %s %s", tag, goos, arch), Assets: []Asset{*best}}
}

// InstallRipgrep télécharge et extrait le plan dans <destRoot>/<tag>/, cherche rg et
// vérifie qu'il répond à --version.
func (g *GitHub) InstallRipgrep(ctx context.Context, p *Plan, destRoot string, progress func(name string, done, total int)) (string, error) {
	return g.installTool(ctx, p, destRoot, progress, "rg", VerifyRipgrep)
}

// InstallFFmpeg télécharge et extrait le plan dans <destRoot>/<tag>/, cherche ffmpeg et
// vérifie qu'il répond à -version.
func (g *GitHub) InstallFFmpeg(ctx context.Context, p *Plan, destRoot string, progress func(name string, done, total int)) (string, error) {
	return g.installTool(ctx, p, destRoot, progress, "ffmpeg", VerifyFFmpeg)
}

func (g *GitHub) installTool(ctx context.Context, p *Plan, destRoot string, progress func(string, int, int), name string, verify func(string) bool) (string, error) {
	dest, err := g.unpack(ctx, p, destRoot, progress)
	if err != nil {
		return "", err
	}
	bin := findBin(dest, name)
	if bin == "" {
		return "", fmt.Errorf("%s introuvable dans %s", name, dest)
	}
	if !verify(bin) {
		return "", fmt.Errorf("%s ne répond pas à sa vérification de version (mauvaise architecture ?)", bin)
	}
	return bin, nil
}

// FindRipgrep cherche rg(.exe) sous root, comme FindServer.
func FindRipgrep(root string) string { return findBin(root, "rg") }

// FindFFmpeg cherche ffmpeg(.exe) sous root, comme FindServer.
func FindFFmpeg(root string) string { return findBin(root, "ffmpeg") }

// VerifyRipgrep : `rg --version` se lance et se présente.
func VerifyRipgrep(bin string) bool {
	out, ok := probe(bin, "--version")
	return ok && strings.HasPrefix(strings.TrimSpace(out), "ripgrep ")
}

// VerifyFFmpeg : `ffmpeg -version` se lance et se présente.
func VerifyFFmpeg(bin string) bool {
	out, ok := probe(bin, "-version")
	return ok && strings.Contains(out, "ffmpeg version")
}
