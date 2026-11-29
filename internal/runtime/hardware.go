package runtime

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"
)

var deviceRe = regexp.MustCompile(`^\s*([A-Za-z]+)(\d+):\s+(.+?)\s+\((\d+)\s+MiB,\s+(\d+)\s+MiB free\)\s*$`)

// parseDevices lit la sortie de `llama-server --list-devices` : premier device
// retenu, Count = nombre de lignes de device (MOD-11).
func parseDevices(out string) Hardware {
	var hw Hardware
	for _, line := range strings.Split(out, "\n") {
		m := deviceRe.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		if hw.Count == 0 {
			hw.GPU, hw.Backend, hw.Name = true, m[1], m[3]
			hw.TotalMB, _ = strconv.Atoi(m[4])
			hw.FreeMB, _ = strconv.Atoi(m[5])
		}
		hw.Count++
	}
	return hw
}

// parseNvidiaSMI lit la première ligne de `nvidia-smi --query-gpu=name,memory.free
// --format=csv,noheader,nounits`.
func parseNvidiaSMI(out string) (name string, freeMB int, ok bool) {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	parts := strings.Split(line, ",")
	if len(parts) < 2 {
		return "", 0, false
	}
	free, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || free < 0 {
		return "", 0, false
	}
	return strings.TrimSpace(parts[0]), free, true
}

// probe lance une commande bornée ; ok = le programme a répondu (code de sortie
// quelconque), faux s'il est introuvable ou dépasse le délai.
func probe(timeout time.Duration, name string, args ...string) (out string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	b, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	var exit *exec.ExitError
	if ctx.Err() != nil || (err != nil && !errors.As(err, &exit)) {
		return "", false
	}
	return string(b), true
}

// detect : le binaire configuré fait foi (`--list-devices`, 30 s) ; nvidia-smi
// (10 s) seulement s'il ne répond pas (MOD-11).
func detect(bin string) Hardware {
	_, smiErr := exec.LookPath("nvidia-smi")
	if out, ok := probe(30*time.Second, exe(bin), "--list-devices"); ok {
		hw := parseDevices(out)
		hw.Threads = goruntime.NumCPU()
		hw.Discrete = hw.GPU && (strings.EqualFold(hw.Backend, "cuda") || smiErr == nil)
		return hw
	}
	hw := Hardware{Threads: goruntime.NumCPU()}
	if smiErr != nil {
		return hw
	}
	if out, ok := probe(10*time.Second, "nvidia-smi", "--query-gpu=name,memory.free", "--format=csv,noheader,nounits"); ok {
		if name, free, ok := parseNvidiaSMI(out); ok {
			hw.GPU, hw.Name, hw.FreeMB, hw.Discrete = true, name, free, true
		}
	}
	return hw
}

// exe normalise les séparateurs : CreateProcess refuse un chemin relatif à slashs.
func exe(bin string) string { return filepath.FromSlash(bin) }
