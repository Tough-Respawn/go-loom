package e2e

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// buildHelper compile un faux programme de testdata/ (navigateur, llama-server).
func buildHelper(t *testing.T, name string) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go absent : faux programmes non compilables")
	}
	bin := filepath.Join(t.TempDir(), name)
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, "./testdata/"+name).CombinedOutput(); err != nil {
		t.Fatalf("go build %s : %v\n%s", name, err, out)
	}
	return bin
}

// alive : le processus pid tourne encore (Windows : handle non signalé ; ailleurs :
// signal 0 accepté).
func alive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if runtime.GOOS != "windows" {
		return p.Signal(syscall.Signal(0)) == nil
	}
	done := make(chan struct{})
	go func() { p.Wait(); close(done) }()
	select {
	case <-done:
		return false
	case <-time.After(100 * time.Millisecond):
		return true
	}
}

// WEB-02, WEB-03 : avec --app, go-loom ouvre l'UI dans [chat] browser (faux navigateur,
// profil dédié) ; la fenêtre fermée, il arrête le llama-server qu'il a lancé et sort
// avec le code 0. Avec [chat] app_window = true, go-loom tué de force (console
// fermée) emporte la fenêtre.
func TestBinaryAppWindowLinkedToLoom(t *testing.T) {
	root, bin := t.TempDir(), buildBinary(t)
	browser, llama := buildHelper(t, "fakebrowser"), buildHelper(t, "fakellama")
	web, port := freePort(t), freePort(t)
	conf := fmt.Sprintf("[chat]\nweb_port = %d\nbrowser = '%s'\n[server]\nport = %d\nbin = '%s'\ncontext = 4096\n",
		web, filepath.ToSlash(browser), port, filepath.ToSlash(llama))
	writeFile(t, filepath.Join(root, "config", "local.toml"), conf)
	model := filepath.Join(root, "models", "local", "text", "ok")
	writeFile(t, filepath.Join(model, "model.toml"), "repo = \"org/ok\"\nfilename = \"ok.gguf\"\nn_layers = 4\nsize_mb = 1\n")
	writeFile(t, filepath.Join(model, "ok.gguf"), "x")
	base := fmt.Sprintf("http://127.0.0.1:%d/", web)
	profile := filepath.Join(root, "var", "browser-profile")

	var cmd *exec.Cmd
	var out, stderr *syncBuffer
	var exited chan error
	launch := func(args ...string) {
		cmd = exec.Command(bin, args...)
		cmd.Dir = root
		stdout, _ := cmd.StdoutPipe()
		out, stderr, exited = &syncBuffer{}, &syncBuffer{}, make(chan error, 1)
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		c, o, e := cmd, out, exited
		go func() {
			sc := bufio.NewScanner(stdout)
			for sc.Scan() {
				fmt.Fprintln(o, sc.Text())
			}
			e <- c.Wait()
		}()
		t.Cleanup(func() { c.Process.Kill() })
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s : délai dépassé ; stdout %s ; stderr %s", what, out.String(), stderr.String())
			}
		}
	}
	opened := func() bool { _, err := os.Stat(filepath.Join(profile, "args.txt")); return err == nil }

	launch("--app")
	waitFor("UI", func() bool { r, err := http.Get(base); return err == nil && r.Body.Close() == nil })
	resp, err := http.Post(base+"machine/server/start", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var started map[string]any
	json.NewDecoder(resp.Body).Decode(&started)
	resp.Body.Close()
	if started["ok"] != true {
		t.Fatalf("démarrage : %v", started)
	}
	waitFor("llama-server géré", func() bool {
		r, err := http.Get(base + "machine_state")
		if err != nil {
			return false
		}
		defer r.Body.Close()
		var st map[string]any
		json.NewDecoder(r.Body).Decode(&st)
		return st["managed"] == true && st["reachable"] == true
	})
	waitFor("fenêtre ouverte", opened)
	// Une sortie sous 2 s passe pour une délégation (appMinLife) : la fenêtre vit d'abord.
	time.Sleep(2500 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(profile, "close"), nil, 0o644); err != nil { // l'utilisateur ferme la fenêtre
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
		if code := cmd.ProcessState.ExitCode(); code != 0 {
			t.Fatalf("code de sortie %d ; stdout %s ; stderr %s", code, out.String(), stderr.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("go-loom tourne encore après la fermeture de la fenêtre ; stdout %s", out.String())
	}
	if r, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port)); err == nil {
		r.Body.Close()
		t.Fatal("le llama-server géré répond encore après la sortie de go-loom")
	}
	args, _ := os.ReadFile(filepath.Join(profile, "args.txt"))
	want := strings.Join([]string{"--app=" + base, "--user-data-dir=" + profile, "--no-first-run", "--no-default-browser-check",
		"--disable-background-mode", "--disable-session-crashed-bubble"}, "\n")
	if string(args) != want {
		t.Fatalf("arguments du navigateur :\n%s\nattendu :\n%s", args, want)
	}
	if s := out.String(); !strings.Contains(s, "fenêtre d'application ouverte (fakebrowser") || !strings.Contains(s, "fenêtre d'application fermée") {
		t.Fatalf("console : %s", s)
	}

	// Clé de config au lieu du drapeau ; go-loom tué de force : la fenêtre meurt avec lui.
	os.Remove(filepath.Join(profile, "close"))
	os.Remove(filepath.Join(profile, "args.txt"))
	writeFile(t, filepath.Join(root, "config", "local.toml"), strings.Replace(conf, "[chat]\n", "[chat]\napp_window = true\n", 1))
	launch()
	pidRe := regexp.MustCompile(`ouverte \(fakebrowser[^,]*, pid (\d+)\)`)
	waitFor("fenêtre ouverte par app_window", func() bool { return opened() && pidRe.MatchString(out.String()) })
	pid, _ := strconv.Atoi(pidRe.FindStringSubmatch(out.String())[1])
	if !alive(pid) {
		t.Fatalf("faux navigateur %d déjà arrêté", pid)
	}
	cmd.Process.Kill()
	<-exited
	waitFor("fenêtre fermée avec go-loom", func() bool { return !alive(pid) })
}
