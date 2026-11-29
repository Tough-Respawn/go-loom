//go:build !windows

package media

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// RAMAvailableMB rend MemAvailable de /proc/meminfo en Mo, 0 si inconnue (MOD-43).
func RAMAvailableMB() int {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) >= 2 && fields[0] == "MemAvailable:" {
			kb, _ := strconv.Atoi(fields[1])
			return kb >> 10
		}
	}
	return 0
}
