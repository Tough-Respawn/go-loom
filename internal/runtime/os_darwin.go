package runtime

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"
)

// ponytail: macOS minimal, juste pour que `GOOS=darwin go build ./...` passe. Pas de
// garde anti-orphelin (ni Job Object ni Pdeathsig), ni mesures RAM et CPU ; à
// compléter si macOS devient une cible.

func sysAttr(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

type tree struct{ pid int }

func attach(p *os.Process) (*tree, error) {
	return &tree{pid: p.Pid}, errors.New("macOS : pas de garde anti-orphelin")
}

// kill : SIGTERM au groupe, SIGKILL après 10 s (MOD-10).
func (t *tree) kill(p *os.Process, done <-chan struct{}) {
	if t == nil || syscall.Kill(-t.pid, syscall.SIGTERM) != nil {
		p.Kill()
		return
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		syscall.Kill(-t.pid, syscall.SIGKILL)
	}
}

func (t *tree) close() {}

func keepAwake(bool) {}

// CPUTimes : non mesuré sur macOS.
func CPUTimes() (idle, total uint64, ok bool) { return 0, 0, false }

// IsTerminal : f est un vrai terminal (/dev/null et les pipes n'en sont pas).
func IsTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGETA, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// FreeDiskGB : espace libre du disque qui porte path, en Go entiers ; 0 si inconnu.
func FreeDiskGB(path string) int {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return 0
	}
	return int(st.Bavail * uint64(st.Bsize) >> 30)
}

func RAMTotalMB() int      { return 0 } // inconnue sur macOS
func RAMAvailableMB() int  { return 0 } // inconnue sur macOS
func ProcessRSSMB(int) int { return 0 } // inconnue sur macOS
