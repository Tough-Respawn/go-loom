package web

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// pickFolder ouvre le sélecteur de dossier natif sur la machine du serveur ; toujours
// 200 : chemin, "" sur annulation, erreur (200 car.) sur échec ou après 120 s (WEB-58).
func (s *server) pickFolder(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	pick := s.o.PickFolder
	if pick == nil {
		pick = nativePickFolder
	}
	path, err := pick(ctx)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusOK, map[string]any{"path": "", "error": "délai de 120 s dépassé : aucun dossier choisi"})
	case err != nil:
		writeJSON(w, http.StatusOK, map[string]any{"path": "", "error": truncRunes(err.Error(), 200)})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"path": path})
	}
}

func nativePickFolder(ctx context.Context) (string, error) {
	p, err := pickerCommand(runtime.GOOS, exec.LookPath)
	if err != nil {
		return "", err
	}
	return runPicker(ctx, p)
}

// picker est la commande d'un sélecteur natif.
type picker struct {
	name   string
	args   []string
	stdin  string // script lu sur l'entrée standard (Windows)
	cancel int    // code de sortie qui veut dire « annulé » ; -1 : aucun (sortie 0 et vide)
}

// winPick : boîte au premier plan grâce à une fenêtre propriétaire TopMost ; le chemin
// part en octets UTF-8 (la console l'écrirait dans sa page de code). Une instruction par
// ligne : `-Command -` exécute l'entrée ligne à ligne, comme une invite.
const winPick = `Add-Type -AssemblyName System.Windows.Forms
$owner = New-Object System.Windows.Forms.Form
$owner.TopMost = $true
$d = New-Object System.Windows.Forms.FolderBrowserDialog
$d.Description = 'Dossier de travail'
if ($d.ShowDialog($owner) -eq [System.Windows.Forms.DialogResult]::OK) { $b = [Text.Encoding]::UTF8.GetBytes($d.SelectedPath); [Console]::OpenStandardOutput().Write($b, 0, $b.Length) }
$owner.Dispose()
`

// pickerCommand rend le sélecteur natif de goos. Sous Windows, le script passe en clair
// sur l'entrée standard : un script encodé en base64 sur la ligne de commande est le
// motif d'obfuscation que Defender bloque.
// ponytail: ni macOS (osascript) ni Wayland pur sans zenity ; à ajouter sur demande.
func pickerCommand(goos string, look func(string) (string, error)) (picker, error) {
	if goos == "windows" {
		// -STA : FolderBrowserDialog l'exige.
		return picker{"powershell.exe", []string{"-NoProfile", "-NonInteractive", "-STA", "-Command", "-"}, winPick, -1}, nil
	}
	if _, err := look("zenity"); err == nil {
		return picker{"zenity", []string{"--file-selection", "--directory", "--title=Dossier de travail"}, "", 1}, nil
	}
	if _, err := look("kdialog"); err == nil {
		return picker{"kdialog", []string{"--getexistingdirectory", "."}, "", 1}, nil
	}
	return picker{}, errors.New("aucun sélecteur de dossier natif : installe zenity ou kdialog, ou saisis le chemin")
}

// runPicker lance le sélecteur et lit le chemin sur sa sortie ; le délai tue la boîte.
func runPicker(ctx context.Context, p picker) (string, error) {
	cmd := exec.CommandContext(ctx, p.name, p.args...)
	cmd.Stdin = strings.NewReader(p.stdin) // fermée après le script
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	path := strings.TrimSpace(string(out))
	if err == nil || path != "" {
		return path, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() == p.cancel {
			return "", nil // annulé (zenity, kdialog)
		}
		if msg := strings.TrimSpace(string(exit.Stderr)); msg != "" {
			return "", errors.New(msg)
		}
	}
	return "", err
}
