package calib

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
)

func TestCoresFromSys(t *testing.T) { // CAL-32, CAL-35 : cœurs physiques sous Linux
	root := t.TempDir()
	for cpu, pc := range [][2]int{{0, 0}, {0, 0}, {0, 1}, {0, 1}, {1, 0}} { // 2 hyperthreads, 2e socket
		d := filepath.Join(root, fmt.Sprintf("cpu%d", cpu), "topology")
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "physical_package_id"), []byte(fmt.Sprintf("%d\n", pc[0])), 0o644)
		os.WriteFile(filepath.Join(d, "core_id"), []byte(fmt.Sprintf("%d\n", pc[1])), 0o644)
	}
	os.MkdirAll(filepath.Join(root, "cpufreq"), 0o755)
	if n := coresFromSys(root); n != 3 {
		t.Fatalf("cœurs : %d, attendu 3", n)
	}
	if n := coresFromSys(filepath.Join(root, "absent")); n != 0 {
		t.Fatalf("illisible : %d", n)
	}
}

func TestCoresFromSLPI(t *testing.T) { // CAL-32, CAL-35 : cœurs physiques sous Windows
	var buf []byte
	for _, r := range [][2]uint32{{0, 48}, {2, 56}, {0, 48}, {1, 80}} { // cœur, cache, cœur, NUMA
		rec := make([]byte, r[1])
		binary.LittleEndian.PutUint32(rec, r[0])
		binary.LittleEndian.PutUint32(rec[4:], r[1])
		buf = append(buf, rec...)
	}
	if n := coresFromSLPI(buf); n != 2 {
		t.Fatalf("cœurs : %d, attendu 2", n)
	}
	if n := coresFromSLPI(buf[:5]); n != 0 {
		t.Fatalf("tampon tronqué : %d", n)
	}
}

func TestThreadOptions(t *testing.T) { // CAL-35
	if got := fmt.Sprint(threadOptions(6, 12, 6)); got != "[6 3 12]" {
		t.Fatalf("physiques lus : %s", got)
	}
	if got := fmt.Sprint(threadOptions(6, 12, 0)); got != "[6 12]" {
		t.Fatalf("physiques inconnus : %s", got)
	}
}

func TestPhysicalCoresReal(t *testing.T) {
	if goruntime.GOOS != "windows" && goruntime.GOOS != "linux" {
		t.Skip("lecture des cœurs physiques : Windows et Linux seulement")
	}
	n := physicalCores()
	if n < 1 || n > goruntime.NumCPU() {
		t.Fatalf("cœurs physiques : %d pour %d logiques", n, goruntime.NumCPU())
	}
	t.Logf("cœurs physiques %d, logiques %d", n, goruntime.NumCPU())
}
