package runtime

import (
	"context"
	"errors"
	"os"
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

// parseNvidiaSMI lit la première ligne de `nvidia-smi --query-gpu=name,memory.free,
// memory.total --format=csv,noheader,nounits` ; total 0 s'il manque.
func parseNvidiaSMI(out string) (name string, freeMB, totalMB int, ok bool) {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	parts := strings.Split(line, ",")
	if len(parts) < 2 {
		return "", 0, 0, false
	}
	free, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil || free < 0 {
		return "", 0, 0, false
	}
	if len(parts) > 2 {
		totalMB, _ = strconv.Atoi(strings.TrimSpace(parts[2]))
	}
	return strings.TrimSpace(parts[0]), free, max(0, totalMB), true
}

// gpuLibs : backends GPU livrés en bibliothèque à côté du binaire (MOD-11).
var gpuLibs = []string{"ggml-vulkan.dll", "libggml-vulkan.so", "ggml-cuda.dll", "libggml-cuda.so"}

// ForCalibration rend le profil vu par la calibration : un profil `--list-devices`
// fait foi (un build statique n'a aucune bibliothèque) ; le repli nvidia-smi, sans
// backend, ne sait pas si le build offloade : GPU seulement si une bibliothèque GPU est
// à côté du binaire, sinon profil CPU (MOD-11).
func ForCalibration(hw Hardware, bin string) Hardware {
	if !hw.GPU || hw.Backend != "" {
		return hw
	}
	for _, n := range gpuLibs {
		if fi, err := os.Stat(filepath.Join(filepath.Dir(exe(bin)), n)); err == nil && !fi.IsDir() {
			return hw
		}
	}
	return Hardware{Threads: hw.Threads}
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

// smiTimeout : délai accordé à nvidia-smi (MOD-11).
var smiTimeout = 10 * time.Second

// Detect : le binaire configuré fait foi (`--list-devices`, 30 s) ; nvidia-smi
// (smiTimeout) seulement s'il ne répond pas (MOD-11).
func Detect(bin string) Hardware {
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
	if out, ok := probe(smiTimeout, "nvidia-smi", "--query-gpu=name,memory.free,memory.total", "--format=csv,noheader,nounits"); ok {
		if name, free, total, ok := parseNvidiaSMI(out); ok {
			hw.GPU, hw.Name, hw.FreeMB, hw.TotalMB, hw.Discrete = true, name, free, total, true
		}
	}
	return hw
}

// exe normalise les séparateurs : CreateProcess refuse un chemin relatif à slashs.
func exe(bin string) string { return filepath.FromSlash(bin) }
