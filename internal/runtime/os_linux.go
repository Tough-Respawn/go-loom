package runtime

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

// sysAttr : nouvelle session (groupe tuable d'un coup) et SIGKILL si go-loom meurt,
// plantage compris (MOD-09).
//
// ponytail: Pdeathsig suit le fil OS qui a lancé l'enfant, pas le processus ; le
// runtime Go ne termine pas ses fils hors LockOSThread, donc tenu en pratique.
func sysAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
}

type tree struct{ pid int }

func attach(p *os.Process) (*tree, error) { return &tree{pid: p.Pid}, nil }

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

func keepAwake(bool) {} // garde-éveil : Windows seulement (MOD-47)
