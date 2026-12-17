// Package sysmon fournit l'instantané du moniteur système : CPU, RAM, GPU et
// téléchargements en cours ; chaque champ manquant vaut null, jamais une erreur
// (MOD-46, WEB-52).
package sysmon

import (
	"context"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
)

// GPU : nvidia-smi, sinon les compteurs de Windows (gpu.go) ; mémoire en Mo. Temp, Power
// et MemFree nil si non rapportés. Shared : puce intégrée, MemFree compte aussi la RAM
// qu'elle peut emprunter.
type GPU struct {
	Name     string   `json:"name"`
	Util     float64  `json:"util"`
	MemUsed  int      `json:"mem_used"`
	MemTotal int      `json:"mem_total"`
	MemFree  *int     `json:"mem_free"`
	Shared   bool     `json:"shared"`
	Temp     *float64 `json:"temp"`
	Power    *float64 `json:"power"`
}

// RAM en octets.
type RAM struct {
	Used    uint64  `json:"used"`
	Total   uint64  `json:"total"`
	Percent float64 `json:"percent"`
}

// Snapshot est la réponse de GET /sysmon.
type Snapshot struct {
	CPU       *float64      `json:"cpu"`
	RAM       *RAM          `json:"ram"`
	GPU       *GPU          `json:"gpu"`
	Available bool          `json:"available"`
	Downloads []hf.Download `json:"downloads"`
}

// Local décrit un modèle local dont le téléchargement peut être en cours.
type Local struct {
	ID, Dir, Filename string
	SizeMB            int
}

// Monitor échantillonne le CPU en continu sur 1 s dès le premier appel et garde la
// lecture GPU 0,8 s (une sonde coûte 50 à 500 ms).
type Monitor struct {
	gpu func(ramFreeMB int) *GPU // nil : aucune carte lisible

	mu      sync.Mutex
	started bool
	cpu     *float64
	gpuAt   time.Time
	gpuLast *GPU
}

// New prépare un moniteur ; llamaMB rend la mémoire du GPU vue par llama.cpp, en Mo
// (0 = inconnue).
func New(llamaMB func() int) *Monitor {
	r := &gpuReader{llamaMB: llamaMB}
	return &Monitor{gpu: func(ramFreeMB int) *GPU {
		if g := parseGPU(nvidiaSMI()); g != nil {
			return g
		}
		return r.read(ramFreeMB)
	}}
}

func nvidiaSMI() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=name,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return ""
	}
	return string(out)
}

func num(s string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v, err == nil
}

// parseGPU lit la première ligne de nvidia-smi ; VRAM totale inconnue : nil.
func parseGPU(out string) *GPU {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	f := strings.Split(line, ",")
	if len(f) < 6 {
		return nil
	}
	total, ok := num(f[3])
	if !ok || total <= 0 {
		return nil
	}
	g := &GPU{Name: strings.TrimSpace(f[0]), MemTotal: int(total)}
	g.Util, _ = num(f[1])
	used, _ := num(f[2])
	g.MemUsed = int(used)
	free := g.MemTotal - g.MemUsed
	g.MemFree = &free
	if v, ok := num(f[4]); ok {
		g.Temp = &v
	}
	if v, ok := num(f[5]); ok {
		g.Power = &v
	}
	return g
}

func (m *Monitor) sample() {
	idle0, total0, ok0 := runtime.CPUTimes()
	for {
		time.Sleep(time.Second)
		idle, total, ok := runtime.CPUTimes()
		if ok && ok0 && total > total0 {
			v := math.Round((1-float64(idle-idle0)/float64(total-total0))*1000) / 10
			m.mu.Lock()
			m.cpu = &v
			m.mu.Unlock()
		}
		idle0, total0, ok0 = idle, total, ok
	}
}

// Snapshot rend l'instantané ; locals sert aux téléchargements en cours (MOD-05).
func (m *Monitor) Snapshot(locals []Local) Snapshot {
	m.mu.Lock()
	if !m.started {
		m.started = true
		go m.sample()
	}
	s := Snapshot{CPU: m.cpu, Available: true, Downloads: []hf.Download{}}
	total, avail := runtime.RAMTotalMB(), runtime.RAMAvailableMB()
	if time.Since(m.gpuAt) > 800*time.Millisecond {
		m.gpuAt, m.gpuLast = time.Now(), m.gpu(avail)
	}
	s.GPU = m.gpuLast
	m.mu.Unlock()
	if total > 0 {
		used := uint64(total-avail) << 20
		s.RAM = &RAM{Used: used, Total: uint64(total) << 20, Percent: math.Round(float64(total-avail)/float64(total)*1000) / 10}
	}
	for _, l := range locals {
		if d, ok := hf.InProgress(l.Dir, l.Filename, l.SizeMB); ok {
			d.ID = l.ID
			s.Downloads = append(s.Downloads, d)
		}
	}
	return s
}
