//go:build windows

package e2e

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// proc est un processus vu dans un instantané du système.
type proc struct {
	pid, parent uint32
	exe         string
}

func snapshot(t *testing.T) []proc {
	t.Helper()
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []proc
	for err = windows.Process32First(h, &e); err == nil; err = windows.Process32Next(h, &e) {
		out = append(out, proc{e.ProcessID, e.ParentProcessID, windows.UTF16ToString(e.ExeFile[:])})
	}
	return out
}

// descendants : tout l'arbre sous pid (enfants, petits-enfants...).
func descendants(t *testing.T, pid uint32) []proc {
	t.Helper()
	all := snapshot(t)
	var out []proc
	for frontier := []uint32{pid}; len(frontier) > 0; {
		var next []uint32
		for _, p := range all {
			for _, f := range frontier {
				if p.parent == f && p.pid != pid {
					out = append(out, p)
					next = append(next, p.pid)
				}
			}
		}
		frontier = next
	}
	return out
}

// DEP-02 : ce que lancent les outils (ici un monitor) meurt avec go-loom, même tué de
// force (TerminateProcess : taskkill /F, plantage), comme llama-server.
func TestBinaryKilledTakesToolProcesses(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{call("c1", "monitor", `{"action":"start","command":"echo READY; sleep 300","description":"orphelin"}`)}},
		fakellm.Reply{Text: []string{"lancé"}},
	)
	defer fake.Close()
	root, workspace := t.TempDir(), t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\n", port, filepath.ToSlash(workspace)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))
	cmd, base := startProcess(t, buildBinary(t), root, false) // nu : rien d'autre que go-loom ne tue ses enfants
	if out := chat(t, base, "lance le monitor"); !strings.Contains(out, "monitor démarré") {
		t.Fatalf("tour : %s", out)
	}
	var tree []proc
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		tree = descendants(t, uint32(cmd.Process.Pid))
		if strings.Contains(fmt.Sprint(tree), "sleep") || time.Now().After(deadline) {
			break
		}
	}
	if !strings.Contains(fmt.Sprint(tree), "sleep") {
		t.Fatalf("sleep du monitor introuvable sous go-loom : %v", tree)
	}

	cmd.Process.Kill() // TerminateProcess : aucun code d'arrêt de go-loom ne s'exécute
	cmd.Wait()
	var left []proc
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		left = left[:0]
		for _, p := range tree {
			if alive(int(p.pid)) {
				left = append(left, p)
			}
		}
		if len(left) == 0 || time.Now().After(deadline) {
			break
		}
	}
	for _, p := range left { // ne laisser aucun orphelin derrière le test
		exec.Command("taskkill", "/F", "/PID", strconv.Itoa(int(p.pid))).Run()
	}
	if len(left) > 0 {
		t.Fatalf("%d processus survivent à go-loom tué de force : %v", len(left), left)
	}
}
