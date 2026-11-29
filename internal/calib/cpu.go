package calib

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
)

// coresFromSys compte les cœurs physiques sous root (/sys/devices/system/cpu) : paires
// (physical_package_id, core_id) distinctes ; 0 si illisible.
func coresFromSys(root string) int {
	dirs, _ := filepath.Glob(filepath.Join(root, "cpu[0-9]*", "topology"))
	seen := map[string]bool{}
	for _, d := range dirs {
		pkg, err1 := os.ReadFile(filepath.Join(d, "physical_package_id"))
		core, err2 := os.ReadFile(filepath.Join(d, "core_id"))
		if err1 == nil && err2 == nil {
			seen[strings.TrimSpace(string(pkg))+"/"+strings.TrimSpace(string(core))] = true
		}
	}
	return len(seen)
}

// coresFromSLPI compte les enregistrements RelationProcessorCore (0) d'un tampon
// SYSTEM_LOGICAL_PROCESSOR_INFORMATION_EX (Relationship, puis Size en octets).
func coresFromSLPI(buf []byte) int {
	n := 0
	for len(buf) >= 8 {
		size := binary.LittleEndian.Uint32(buf[4:])
		if size < 8 || int(size) > len(buf) {
			break
		}
		if binary.LittleEndian.Uint32(buf) == 0 {
			n++
		}
		buf = buf[size:]
	}
	return n
}
