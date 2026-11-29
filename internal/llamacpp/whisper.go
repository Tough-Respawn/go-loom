package llamacpp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// whisperManual : consigne de repli des erreurs de l'installation de whisper-server.
const whisperManual = "installe whisper.cpp à la main et renseigne [transcription] bin dans config/local.toml."

// LatestWhisper rend la release la plus récente de ggml-org/whisper.cpp qui porte des
// binaires (DEP-07) : les releases `v1.x` n'en ont aucun, les releases numérotées
// `bNNNN`, marquées pré-release, les portent (vérifié le 2026-11-29 : v1.9.6 vide,
// b5907 avec whisper-bin-x64.zip). Toute erreur est un message montrable.
func (g *GitHub) LatestWhisper(ctx context.Context) (*Release, error) {
	url := g.api() + "/repos/ggml-org/whisper.cpp/releases?per_page=20"
	resp, err := g.get(ctx, url, true)
	if err != nil {
		return nil, fmt.Errorf("GitHub injoignable (%v) : vérifie la connexion, ou %s", err, whisperManual)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusForbidden:
		return nil, errors.New("GitHub a refusé la requête (403, probable rate-limit anonyme) : réessaie dans une heure, ou " + whisperManual)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub a répondu %d sur %s.", resp.StatusCode, url)
	}
	var list []struct {
		Release
		Draft bool `json:"draft"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("réponse GitHub illisible : %v", err)
	}
	for _, r := range list {
		for _, a := range r.Assets {
			if !r.Draft && strings.Contains(a.Name, "-bin-") {
				return &r.Release, nil
			}
		}
	}
	return nil, errors.New("aucune des 20 dernières releases de ggml-org/whisper.cpp ne porte de binaires : " + whisperManual)
}

// whisperMatrix : (os, arch, cuda) -> motifs d'archive par préférence ; les motifs CUDA
// capturent la version (majeure, mineure). Pas de build CUDA Linux publiée, macOS n'a
// qu'un xcframework (b5907).
var whisperMatrix = map[string][]string{
	"windows/x64/true":    {`^whisper-bin-win-cuda-(\d+)\.(\d+)[\d.]*-x64\.zip$`, `^whisper-cublas-(\d+)\.(\d+)[\d.]*-bin-x64\.zip$`},
	"windows/x64/false":   {`^whisper-bin-x64\.zip$`},
	"windows/arm64/false": {`^whisper-bin-win-cpu-arm64\.zip$`},
	"linux/x64/false":     {`^whisper-bin-ubuntu-x64\.tar\.gz$`},
	"linux/arm64/false":   {`^whisper-bin-ubuntu-arm64\.tar\.gz$`},
}

// SelectWhisper choisit l'archive de whisper-server ; en CUDA, la version CUDA la plus
// haute. nil si rien ne convient (cuda vrai sans build CUDA compris).
func SelectWhisper(r *Release, goos, arch string, cuda bool) *Plan {
	backend := "cpu"
	if cuda {
		backend = "cuda"
	}
	for _, p := range whisperMatrix[fmt.Sprintf("%s/%s/%t", goos, arch, cuda)] {
		rx := regexp.MustCompile("(?i)" + p)
		var best *Asset
		bestV := -1
		for i, a := range r.Assets {
			m := rx.FindStringSubmatch(a.Name)
			if m == nil {
				continue
			}
			v := 0
			if len(m) == 3 {
				major, _ := strconv.Atoi(m[1])
				minor, _ := strconv.Atoi(m[2])
				v = major*1000 + minor
			}
			if v > bestV {
				best, bestV = &r.Assets[i], v
			}
		}
		if best != nil {
			return &Plan{Tag: r.Tag, Backend: backend, Reason: fmt.Sprintf("whisper.cpp %s pour %s %s", backend, goos, arch), Assets: []Asset{*best}}
		}
	}
	return nil
}

// InstallWhisper télécharge et extrait le plan dans <destRoot>/<tag>/, cherche
// whisper-server et vérifie qu'il se lance : `-h` affiche son usage (il n'a pas de
// --version).
func (g *GitHub) InstallWhisper(ctx context.Context, p *Plan, destRoot string, progress func(name string, done, total int)) (string, error) {
	dest, err := g.unpack(ctx, p, destRoot, progress)
	if err != nil {
		return "", err
	}
	bin := FindWhisper(dest)
	if bin == "" {
		return "", fmt.Errorf("whisper-server introuvable dans %s", dest)
	}
	if !VerifyWhisper(bin) {
		return "", fmt.Errorf("%s ne répond pas à -h (DLL manquante, mauvaise architecture ?)", bin)
	}
	return bin, nil
}

// FindWhisper cherche whisper-server(.exe) sous root, comme FindServer.
func FindWhisper(root string) string { return findBin(root, "whisper-server") }

// VerifyWhisper : `whisper-server -h` se lance et affiche son usage.
func VerifyWhisper(bin string) bool {
	out, ok := probe(bin, "-h")
	return ok && strings.Contains(out, "usage:")
}
