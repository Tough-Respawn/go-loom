package runtime

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// StartChild : un moteur externe (ComfyUI, whisper-server) lancé avec la même garde
// que llama-server, et arrêté avec son arbre (DEP-02, MOD-40).
func TestStartChildAndStop(t *testing.T) {
	self, _ := os.Executable()
	port := freePort(t)
	cmd := exec.Command(self, "--port", strconv.Itoa(port))
	cmd.Env = append(os.Environ(), "GOLOOM_FAKE_LLAMA=1", "FAKE_LOAD_MS=0")
	c, err := Spawn(cmd, nil)
	if err != nil {
		t.Fatal(err)
	}
	up := func() bool {
		cl := http.Client{Timeout: time.Second}
		resp, err := cl.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err != nil {
			return false
		}
		resp.Body.Close()
		return true
	}
	deadline := time.Now().Add(10 * time.Second)
	for !up() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !c.Alive() || !up() {
		t.Fatal("enfant non démarré")
	}
	c.Stop()
	if c.Alive() || up() {
		t.Fatal("enfant toujours vivant après Stop")
	}
	select {
	case <-c.Done():
	default:
		t.Fatal("Done non fermé")
	}
	c.Stop() // idempotent
}
