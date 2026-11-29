package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var startedRe = regexp.MustCompile(`^monitor démarré : id=([0-9a-f]{10}), (300s max|1s max|durée de la session)\. stderr: (.+\.log)\. Les lignes stdout seront injectées en événements\.$`)

func startMonitor(t *testing.T, r *Registry, args map[string]any) (id, log string) {
	t.Helper()
	args["action"] = "start"
	if args["description"] == nil {
		args["description"] = "essai"
	}
	got := r.Run("monitor", args)
	m := startedRe.FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("start : %q", got)
	}
	return m[1], m[3]
}

// waitEvents draine jusqu'à obtenir n événements (ou échoue après 10 s).
func waitEvents(t *testing.T, h *MonitorHub, session string, n int) []MonitorEvent {
	t.Helper()
	var all []MonitorEvent
	deadline := time.Now().Add(10 * time.Second)
	for len(all) < n && time.Now().Before(deadline) {
		all = append(all, h.Drain(session)...)
		time.Sleep(50 * time.Millisecond)
	}
	if len(all) < n {
		t.Fatalf("%d événement(s) sur %d : %+v", len(all), n, all)
	}
	return all
}

func monitorRegistry(t *testing.T) (*MonitorHub, *Registry, string) {
	t.Helper()
	ws := t.TempDir()
	h := NewMonitorHub(filepath.Join(t.TempDir(), "logs", "monitors"))
	t.Cleanup(h.StopAll)
	return h, NewRegistry(h.Tool("s1", ws, false)), ws
}

func TestMonitorInjectsStdoutAsFramedEvents(t *testing.T) {
	h, r, _ := monitorRegistry(t)
	var notified atomic.Int32
	h.Notify = func(session string) {
		if session == "s1" {
			notified.Add(1)
		}
	}
	id, log := startMonitor(t, r, map[string]any{"command": "echo READY"})
	ev := waitEvents(t, h, "s1", 1)[0]
	if ev.MonitorID != id || ev.Description != "essai" || ev.Text != "READY" || ev.Final || len(ev.ID) != 12 {
		t.Fatalf("événement : %+v", ev)
	}
	if ev.ModelContent != Untrusted("événement du monitor « essai » :\nREADY", "stdout du monitor "+id) {
		t.Fatalf("contenu modèle : %q", ev.ModelContent)
	}
	if _, err := os.Stat(log); err != nil || filepath.Base(log) != id+".log" {
		t.Fatalf("log stderr : %s %v", log, err)
	}
	if notified.Load() == 0 {
		t.Fatal("Notify jamais appelé")
	}
	if d := h.Tool("s1", ".", false).Description; !strings.HasPrefix(d, "Surveille une commande en arrière-plan : chaque ligne stdout devient un événement dans la conversation.") {
		t.Fatalf("description : %q", d)
	}
}

func TestMonitorBatchesAndReportsFailure(t *testing.T) {
	h, r, _ := monitorRegistry(t)
	_, log := startMonitor(t, r, map[string]any{"command": "echo a; echo b; sleep 1; echo c; echo oups >&2; exit 3"})
	evs := waitEvents(t, h, "s1", 3)
	want := []string{"a\nb", "c", "monitor terminé en erreur (exit 3) ; stderr disponible dans " + log}
	for i, w := range want {
		if evs[i].Text != w || evs[i].Final != (i == 2) {
			t.Errorf("événement %d : %+v", i, evs[i])
		}
	}
	if b, _ := os.ReadFile(log); strings.TrimSpace(string(b)) != "oups" {
		t.Errorf("stderr : %q", b)
	}
}

func TestMonitorTimeoutAndTooChatty(t *testing.T) {
	h, r, _ := monitorRegistry(t)
	startMonitor(t, r, map[string]any{"command": "sleep 30", "timeout_s": 1})
	ev := waitEvents(t, h, "s1", 1)[0]
	if ev.Text != "monitor arrêté : timeout de 1s atteint" || !ev.Final {
		t.Fatalf("timeout : %+v", ev)
	}
	if got := r.Run("monitor", map[string]any{"action": "list"}); got != "[]" {
		t.Fatalf("monitor encore listé : %q", got)
	}

	h.MaxPerMinute = 2
	startMonitor(t, r, map[string]any{"command": "for i in 1 2 3 4 5 6; do echo $i; sleep 0.4; done"})
	evs := waitEvents(t, h, "s1", 3)
	if evs[0].Text != "1" || evs[1].Text != "2" || evs[2].Text != "monitor arrêté : trop bavard, resserre ton filtre" || !evs[2].Final {
		t.Fatalf("trop bavard : %+v", evs)
	}
	time.Sleep(time.Second)
	if extra := h.Drain("s1"); len(extra) != 0 {
		t.Fatalf("événements après l'arrêt : %+v", extra)
	}
}

func TestMonitorListStopAndErrors(t *testing.T) {
	h, r, ws := monitorRegistry(t)
	id, log := startMonitor(t, r, map[string]any{"command": "sleep 30", "description": "attente", "persistent": true})
	var list []map[string]any
	got := r.Run("monitor", map[string]any{"action": "list"})
	if err := json.Unmarshal([]byte(got), &list); err != nil || len(list) != 1 || !strings.HasPrefix(got, "[\n  {\n    \"id\": \""+id) {
		t.Fatalf("list : %q", got)
	}
	if l := list[0]; l["description"] != "attente" || l["command"] != "sleep 30" || l["persistent"] != true || l["running"] != true || l["stderr_log"] != log {
		t.Fatalf("list : %v", l)
	}
	if got := r.Run("monitor", map[string]any{"action": "stop", "monitor_id": id}); got != "monitor "+id+" arrêté (process et descendance tués)" {
		t.Fatalf("stop : %q", got)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && r.Run("monitor", map[string]any{"action": "list"}) != "[]"; {
		time.Sleep(50 * time.Millisecond)
	}
	if evs := h.Drain("s1"); len(evs) != 0 {
		t.Fatalf("un arrêt demandé n'est pas une erreur : %+v", evs)
	}
	cases := map[string]map[string]any{
		"erreur: monitor inconnu ou déjà terminé : nope":               {"action": "stop", "monitor_id": "nope"},
		"erreur: 'monitor_id' manquant pour action='stop'":             {"action": "stop"},
		"erreur: action attendue : start, list ou stop":                {"action": "event"},
		"erreur: 'command' manquant pour action='start'":               {"action": "start", "description": "x"},
		"erreur: 'description' manquante pour action='start'":          {"action": "start", "command": "echo"},
		"erreur: commande interdite par la politique de sécurité":      {"action": "start", "command": "rm -rf build", "description": "x"},
		"erreur: session absente : impossible de rattacher le monitor": nil,
	}
	for want, args := range cases {
		reg := r
		if args == nil {
			reg, args = NewRegistry(h.Tool("", ws, false)), map[string]any{"action": "start", "command": "echo", "description": "x"}
		}
		if got := reg.Run("monitor", args); got != want {
			t.Errorf("%v : %q", args, got)
		}
	}
}

func TestMonitorStopSessionDropsPendingAndCapsQueue(t *testing.T) {
	h, r, ws := monitorRegistry(t)
	h.MaxPending = 2
	startMonitor(t, r, map[string]any{"command": "echo 1; sleep 0.4; echo 2; sleep 0.4; echo 3; sleep 30"})
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		h.mu.Lock()
		q := h.events["s1"]
		third := len(q) > 0 && q[len(q)-1].Text == "3"
		h.mu.Unlock()
		if third {
			break
		}
	}
	evs := h.Drain("s1")
	if len(evs) != 2 || evs[0].Text != "2" || evs[1].Text != "3" {
		t.Fatalf("file bornée : %+v", evs)
	}
	startMonitor(t, r, map[string]any{"command": "echo pending; sleep 30"})
	time.Sleep(700 * time.Millisecond)
	if n := h.StopSession("s1"); n != 2 {
		t.Fatalf("StopSession : %d", n)
	}
	if evs := h.Drain("s1"); len(evs) != 0 {
		t.Fatalf("événements gardés après StopSession : %+v", evs)
	}

	write(t, filepath.Join(ws, ".env"), "API_KEY=sk-12345678\n")
	startMonitor(t, r, map[string]any{"command": "echo cle sk-12345678"})
	if ev := waitEvents(t, h, "s1", 1)[0]; ev.Text != "cle <redacted>" {
		t.Fatalf("caviardage : %q", ev.Text)
	}
}
