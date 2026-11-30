package install

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// whisperRepo : dépôt Hugging Face des modèles ggml de whisper.cpp.
const whisperRepo = "ggerganov/whisper.cpp"

// stepRank : le pire statut d'une partie fait celui de l'étape.
var stepRank = map[string]int{"ok": 0, "fait": 1, "ignore": 2, "manuel": 3, "echec": 4}

// ffmpegHint : commande d'installation de ffmpeg sur la plateforme.
func ffmpegHint(goos string) string {
	switch goos {
	case "windows":
		return "winget install Gyan.FFmpeg"
	case "linux":
		return "sudo apt install ffmpeg"
	}
	return "installe ffmpeg (https://ffmpeg.org)"
}

func (s *Setup) whisperDir() string { return filepath.Join(s.Root, "var", "runtime", "whisper") }

// stepTranscription installe whisper-server et son modèle, puis constate ffmpeg, pour
// watch_video sans sous-titres (DEP-07) ; ce qui est déjà en place est laissé.
func (s *Setup) stepTranscription(hw runtime.Hardware) {
	s.say("")
	s.say("[5/6] Transcription (watch_video sans sous-titres)")
	tr := s.cfg().Transcription
	status, details := "ok", []string{}
	note := func(st, detail string) {
		if stepRank[st] > stepRank[status] {
			status = st
		}
		details = append(details, detail)
	}
	note(s.whisperBinary(hw, tr.Bin))
	note(s.whisperModel(tr.Model))
	if binFound(tr.FFmpeg, s.LookPath) {
		note("ok", "ffmpeg présent")
	} else {
		s.say("  [attention] ffmpeg absent : %s (décodage de l'audio YouTube ; sinon renseigne [transcription] ffmpeg)", ffmpegHint(s.GOOS))
		note("manuel", "ffmpeg absent : "+ffmpegHint(s.GOOS))
	}
	s.add("transcription", status, strings.Join(details, " ; "))
}

// whisperBinary : binaire configuré, sinon déjà extrait sous var/runtime/whisper/, sinon
// téléchargé depuis la dernière release qui porte des binaires. CPU par défaut : le GPU
// est réservé au modèle local (OUT-39) ; la variante CUDA se choisit sur question.
func (s *Setup) whisperBinary(hw runtime.Hardware, bin string) (string, string) {
	if binFound(bin, s.LookPath) {
		s.say("  whisper-server : %s, rien à faire.", bin)
		return "ok", "whisper-server en place"
	}
	s.say("  Config [transcription] bin = %q : introuvable (ni fichier, ni PATH).", bin)
	if found := llamacpp.FindWhisper(s.whisperDir()); found != "" && llamacpp.VerifyWhisper(found) {
		return s.setWhisper(found, "whisper-server déjà extrait, réutilisé")
	}
	rel, err := s.GitHub.LatestWhisper(context.Background())
	if err != nil {
		s.say("  [échec] %v", err)
		return "echec", "whisper-server : " + firstLine(err.Error())
	}
	plan := llamacpp.SelectWhisper(rel, s.GOOS, s.Arch, false)
	nvidia := hw.GPU && (strings.EqualFold(hw.Backend, "cuda") || hw.Backend == "")
	if gpu := llamacpp.SelectWhisper(rel, s.GOOS, s.Arch, true); nvidia && gpu != nil {
		cpu := "aucune variante CPU"
		if plan != nil {
			cpu = fmt.Sprintf("CPU (%d Mo)", plan.TotalMB())
		}
		s.say("  GPU NVIDIA vu : whisper.cpp existe en CUDA, mais la transcription prendrait alors de la VRAM au modèle local.")
		if s.confirm(fmt.Sprintf("Prendre la variante CUDA (%d Mo) plutôt que %s ?", gpu.TotalMB(), cpu), false) {
			plan = gpu
		}
	}
	if plan == nil {
		s.say("  Aucune archive whisper.cpp ne convient à cette machine (release %s) :", rel.Tag)
		for _, a := range rel.Assets {
			s.say("    - %s", a.Name)
		}
		s.say("  Installe whisper.cpp à la main et renseigne [transcription] bin dans config/local.toml.")
		return "manuel", "aucune archive whisper.cpp pour " + s.GOOS + " " + s.Arch
	}
	if !s.confirm(fmt.Sprintf("Télécharger whisper.cpp %s (%s, %d Mo) dans var/runtime/whisper/%s ?", plan.Tag, plan.Backend, plan.TotalMB(), plan.Tag), true) {
		return "ignore", "whisper-server refusé"
	}
	last := -1
	got, err := s.GitHub.InstallWhisper(context.Background(), plan, s.whisperDir(), func(name string, done, total int) {
		if done/50 != last {
			last = done / 50
			fmt.Fprintf(s.Out, "  %s : %d/%d Mo\n", name, done, total)
		}
	})
	if err != nil {
		s.say("  [échec] %v", err)
		return "echec", "whisper-server : " + firstLine(err.Error())
	}
	return s.setWhisper(got, fmt.Sprintf("whisper-server %s (%s) installé", plan.Tag, plan.Backend))
}

func (s *Setup) setWhisper(bin, detail string) (string, string) {
	if err := s.setLocal("transcription", "bin", filepath.ToSlash(bin)); err != nil {
		s.say("  [échec] %v", err)
		return "echec", err.Error()
	}
	s.say("  [ok] %s ; config/local.toml : [transcription] bin", filepath.ToSlash(bin))
	return "fait", detail
}

// whisperModel télécharge le modèle configuré (nom de fichier du dépôt ggerganov/whisper.cpp)
// s'il manque, reprise d'un fichier partiel comprise, puis pose [transcription] model.
func (s *Setup) whisperModel(model string) (string, string) {
	if model == "" {
		s.say("  [attention] [transcription] model vide : renseigne un modèle ggml de %s.", whisperRepo)
		return "manuel", "[transcription] model vide"
	}
	path := model
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.Root, path)
	}
	if _, err := os.Stat(path); err == nil {
		s.say("  Modèle : %s, rien à faire.", model)
		return "ok", "modèle en place"
	}
	name, dir := filepath.Base(path), filepath.Dir(path)
	ctx := context.Background()
	mb, err := s.HF.FileMB(ctx, whisperRepo, name)
	if err != nil {
		s.say("  [échec] %v", err)
		return "echec", "modèle : " + firstLine(err.Error())
	}
	if !s.confirm(fmt.Sprintf("Télécharger le modèle de transcription %s (%d Mo, Hugging Face %s) dans %s ?", name, mb, whisperRepo, filepath.ToSlash(filepath.Dir(model))), true) {
		return "ignore", "modèle refusé"
	}
	done := make(chan error, 1)
	go func() { done <- s.HF.Ensure(ctx, whisperRepo, name, dir) }()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				s.say("  [échec] %v", err)
				return "echec", "modèle : " + firstLine(err.Error())
			}
			if err := s.setLocal("transcription", "model", model); err != nil {
				s.say("  [échec] %v", err)
				return "echec", err.Error()
			}
			s.say("  [ok] %s ; config/local.toml : [transcription] model", model)
			return "fait", "modèle " + name + " téléchargé"
		case <-tick.C:
			fmt.Fprintf(s.Out, "  %s : %d/%d Mo\n", name, hf.ProgressMB(dir), mb)
		}
	}
}
