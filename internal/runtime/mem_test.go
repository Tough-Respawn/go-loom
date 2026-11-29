package runtime

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestMemoryProbes(t *testing.T) { // CAL-30, CAL-38
	total, avail := RAMTotalMB(), RAMAvailableMB()
	if total < 512 || avail <= 0 || avail > total {
		t.Fatalf("RAM : totale %d Mo, disponible %d Mo", total, avail)
	}
	if rss := ProcessRSSMB(os.Getpid()); rss <= 0 || rss > total {
		t.Fatalf("RSS du test : %d Mo", rss)
	}
	if ProcessRSSMB(-1) != 0 {
		t.Fatal("PID invalide : 0 attendu")
	}
}

func TestNullDeviceIsNotATerminal(t *testing.T) { // CAL-01, MOD-29
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if IsTerminal(f) {
		t.Fatal("le périphérique nul passe pour un terminal : l'installeur poserait des questions sans personne")
	}
}

func TestSpawnStopKillsChild(t *testing.T) { // DEP-02
	self, _ := os.Executable()
	cmd := exec.Command(self, "-test.run=^$")
	cmd.Env = append(os.Environ(), "GOLOOM_FAKE_LLAMA=1", "FAKE_LOAD_MS=0", "FAKE_ARGV=")
	cmd.Args = append(cmd.Args, "--port", "0")
	exited := make(chan bool, 1)
	c, err := Spawn(cmd, func() { exited <- true })
	if err != nil || c.AttachErr != nil {
		t.Fatalf("Spawn : %v %v", err, c.AttachErr)
	}
	time.Sleep(200 * time.Millisecond)
	if !c.Alive() || !c.Stop() || c.Alive() || c.Stop() {
		t.Fatal("Stop doit tuer une fois, puis rendre false")
	}
	if !<-exited {
		t.Fatal("after non appelé")
	}
}
