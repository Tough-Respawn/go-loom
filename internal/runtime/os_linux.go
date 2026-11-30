package runtime

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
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

// meminfo lit une ligne `<clé>: N kB` d'un fichier de /proc, en Mo ; 0 si absente.
func meminfo(path, key string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(l, key+":"); ok {
			f := strings.Fields(rest)
			if len(f) > 0 {
				n, _ := strconv.Atoi(f[0])
				return n / 1024
			}
		}
	}
	return 0
}

// CPUTimes rend les temps processeur cumulés (inactif, total), en ticks ; false si
// illisibles. Deux lectures donnent l'utilisation (MOD-46).
func CPUTimes() (idle, total uint64, ok bool) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(string(b), "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return 0, 0, false
	}
	for i, s := range f[1:] {
		n, _ := strconv.ParseUint(s, 10, 64)
		total += n
		if i == 3 || i == 4 { // idle, iowait
			idle += n
		}
	}
	return idle, total, true
}

// IsTerminal : f est un vrai terminal (/dev/null et les pipes n'en sont pas).
func IsTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// freeDiskGB : espace libre du disque qui porte path, en Go entiers ; 0 si inconnu.
func freeDiskGB(path string) int {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return 0
	}
	return int(st.Bavail * uint64(st.Bsize) >> 30)
}

// RAMTotalMB : RAM physique totale, 0 si inconnue.
func RAMTotalMB() int { return meminfo("/proc/meminfo", "MemTotal") }

// RAMAvailableMB : RAM physique disponible, 0 si inconnue.
func RAMAvailableMB() int { return meminfo("/proc/meminfo", "MemAvailable") }

// ProcessRSSMB : mémoire résidente d'un processus, 0 si illisible.
func ProcessRSSMB(pid int) int {
	if pid <= 0 {
		return 0
	}
	return meminfo("/proc/"+strconv.Itoa(pid)+"/status", "VmRSS")
}
