//go:build !windows

package tools

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
)

// startTree démarre la commande dans son propre groupe, pour tuer toute sa descendance.
func startTree(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd.Start()
}

// startTied : comme startTree ; l'arrêt forcé de go-loom n'est pas suivi ici (Windows
// seulement : Pdeathsig ne tuerait que le premier processus, pas sa descendance).
func startTied(cmd *exec.Cmd) error { return startTree(cmd) }

func waitTree(cmd *exec.Cmd) error { return cmd.Wait() }

// killTree envoie SIGKILL au groupe, sinon au seul processus (OUT-30).
func killTree(cmd *exec.Cmd) {
	if syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) != nil {
		cmd.Process.Kill()
	}
}

func osLabel() string {
	if runtime.GOOS == "darwin" {
		ver, _ := exec.Command("sw_vers", "-productVersion").Output()
		arch := "Intel"
		if runtime.GOARCH == "arm64" {
			arch = "Apple Silicon"
		}
		return strings.TrimSpace("macOS "+strings.TrimSpace(string(ver))) + " (" + arch + ")"
	}
	data, _ := os.ReadFile("/etc/os-release")
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			if v = strings.Trim(strings.TrimSpace(v), `"`); v != "" {
				return v
			}
		}
	}
	return "Linux"
}
