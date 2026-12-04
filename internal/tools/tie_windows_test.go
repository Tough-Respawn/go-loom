//go:build windows

package tools

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == 259 // STILL_ACTIVE
}

// killedParent lance un faux go-loom (GOLOOM_FAKE_PARENT=mode), lit le PID de l'enfant
// qu'il a lancé, le tue de force (TerminateProcess, comme taskkill /F) et rend ce PID
// et si l'enfant vit encore 5 s plus tard. L'enfant survivant est tué par le test.
func killedParent(t *testing.T, mode string) (pid int, survived bool) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parent := exec.Command(self)
	parent.Env = append(os.Environ(), "GOLOOM_FAKE_PARENT="+mode)
	out, _ := parent.StdoutPipe()
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	if pid, err = strconv.Atoi(strings.TrimSpace(line)); err != nil || !processAlive(pid) {
		parent.Process.Kill()
		t.Fatalf("faux parent %s : %q", mode, line)
	}
	parent.Process.Kill()
	parent.Wait()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if !processAlive(pid) {
			return pid, false
		}
	}
	exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(pid)).Run()
	return pid, true
}

// DEP-02, OUT-31, OUT-35 : un monitor ou un serveur de serve_and_check meurt avec
// go-loom, même tué de force.
func TestTiedChildDiesWithKilledParent(t *testing.T) {
	if pid, survived := killedParent(t, "tied"); survived {
		t.Fatalf("l'enfant %d survit à son parent tué de force", pid)
	}
}

// run_shell : un programme lancé en fond par l'agent survit à go-loom, comme avant
// (il n'est pas arrêté non plus à la fermeture normale).
func TestShellChildOutlivesKilledParent(t *testing.T) {
	if pid, survived := killedParent(t, "tree"); !survived {
		t.Fatalf("l'enfant %d de run_shell est mort avec son parent", pid)
	}
}

// Le Chrome de check_page meurt avec go-loom tué de force, sans Job Object : piloté par
// pipe, il s'arrête quand le pipe se ferme, et ses sous-processus le suivent.
func TestBrowserDiesWithKilledParent(t *testing.T) {
	needBrowser(t)
	if pid, survived := killedParent(t, "browser"); survived {
		t.Fatalf("le navigateur %d survit à son parent tué de force", pid)
	}
}
