package sysmon

import (
	"math"
	"strings"
)

// adapter : une carte graphique et ses tailles, en Mo.
type adapter struct {
	Name, LUID            string // LUID tel que l'écrivent les compteurs : luid_0x…_0x…
	DedicatedMB, SharedMB int    // réservée à la carte ; prise sur la RAM au besoin
}

// counters : compteurs de Windows, par nom d'instance. Mémoire en octets, moteurs en %.
type counters struct{ Dedicated, Shared, Engine map[string]float64 }

// pickAdapter : la carte qui a le plus de mémoire à elle ; nil sans carte réelle.
func pickAdapter(as []adapter) *adapter {
	var best *adapter
	for i, a := range as {
		if a.DedicatedMB+a.SharedMB > 0 && (best == nil || a.DedicatedMB > best.DedicatedMB) {
			best = &as[i]
		}
	}
	return best
}

// unified : llama.cpp peut-il aussi remplir la mémoire partagée (puce intégrée) ? llamaMB
// est le total qu'il annonce pour la carte : le sien seul pour une carte dédiée, que
// déborder dans la RAM effondrerait ; 0 = inconnu, seule la mémoire réservée est comptée.
func (a adapter) unified(llamaMB int) bool { return llamaMB-a.DedicatedMB > a.SharedMB/2 }

// gpu : l'état affiché. Utilisé et total sont ceux de la mémoire réservée à la carte. Puce
// intégrée : la place libre y ajoute la mémoire partagée, dans la limite de la RAM
// disponible (ramFreeMB) ; hors du total, qui la compterait en plus de la RAM.
func (a adapter) gpu(c counters, ramFreeMB, llamaMB int) *GPU {
	sum := func(m map[string]float64) (v float64) {
		for k, x := range m {
			if strings.Contains(strings.ToLower(k), a.LUID) {
				v += x
			}
		}
		return v
	}
	ded, shared := int(sum(c.Dedicated))>>20, int(sum(c.Shared))>>20
	g := &GPU{Name: a.Name, MemUsed: ded, MemTotal: a.DedicatedMB}
	free := max(0, a.DedicatedMB-ded)
	if a.unified(llamaMB) {
		g.Shared = true
		free += max(0, min(a.SharedMB-shared, ramFreeMB))
	}
	g.MemFree = &free
	// Activité : le moteur le plus chargé, tous processus confondus, comme le gestionnaire
	// des tâches.
	by := map[string]float64{}
	for k, x := range c.Engine {
		if k = strings.ToLower(k); strings.Contains(k, a.LUID) {
			by[k[strings.Index(k, a.LUID):]] += x
		}
	}
	for _, x := range by {
		g.Util = max(g.Util, math.Min(100, math.Round(x)))
	}
	return g
}
