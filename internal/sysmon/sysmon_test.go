package sysmon

import (
	"encoding/json"
	"testing"
	"time"
)

func TestParseGPU(t *testing.T) {
	g := parseGPU("NVIDIA GeForce RTX 2060, 37, 970, 6144, 52, 18.43\n")
	if g == nil || g.Name != "NVIDIA GeForce RTX 2060" || g.Util != 37 || g.MemUsed != 970 || g.MemTotal != 6144 || *g.Temp != 52 || *g.Power != 18.43 {
		t.Fatalf("GPU : %+v", g)
	}
	if g := parseGPU("NVIDIA X, [N/A], 970, 6144, [N/A], [N/A]\n"); g == nil || g.Temp != nil || g.Power != nil || g.Util != 0 {
		t.Fatalf("champs absents : %+v", g)
	}
	if parseGPU("NVIDIA X, 1, 2, [N/A], 3, 4") != nil {
		t.Fatal("VRAM totale inconnue : null attendu")
	}
}

func TestSnapshotShape(t *testing.T) { // WEB-52
	m := New(nil)
	m.gpu = func(int) *GPU { return nil } // aucune carte lisible
	s := m.Snapshot(nil)
	time.Sleep(1200 * time.Millisecond)
	s = m.Snapshot(nil)
	b, _ := json.Marshal(s)
	var out map[string]any
	json.Unmarshal(b, &out)
	for _, k := range []string{"cpu", "ram", "gpu", "available", "downloads"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("clé %s absente : %s", k, b)
		}
	}
	if out["gpu"] != nil || out["available"] != true || out["cpu"] == nil {
		t.Fatalf("instantané : %s", b)
	}
	ram := out["ram"].(map[string]any)
	if ram["total"].(float64) <= 0 || ram["used"].(float64) <= 0 {
		t.Fatalf("RAM : %s", b)
	}
	if string(mustJSON(out["downloads"])) != "[]" {
		t.Fatalf("téléchargements : %s", b)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
