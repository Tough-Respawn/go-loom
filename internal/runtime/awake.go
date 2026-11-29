package runtime

import (
	goruntime "runtime"
	"sync"
	"time"
)

// applyAwake pose l'état d'éveil du fil courant ; variable pour les tests.
var applyAwake = keepAwake

// StayAwake bloque la veille par inactivité tant qu'au moins une activité (tour de
// chat, génération d'image, téléchargement) la tient ; l'écran peut s'éteindre.
// Sans effet hors Windows (MOD-47).
type StayAwake struct {
	mu   sync.Mutex
	n    int
	wake chan struct{}
}

// NewStayAwake démarre le fil dédié qui pose et réaffirme l'état toutes les 30 s.
func NewStayAwake() *StayAwake {
	s := &StayAwake{wake: make(chan struct{}, 1)}
	go s.loop()
	return s
}

// Acquire : une activité commence.
func (s *StayAwake) Acquire() { s.add(1) }

// Release : une activité finit ; le compteur ne descend jamais sous 0.
func (s *StayAwake) Release() { s.add(-1) }

// Active rend le nombre d'activités en cours.
func (s *StayAwake) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

func (s *StayAwake) add(d int) {
	s.mu.Lock()
	s.n = max(0, s.n+d)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *StayAwake) loop() {
	// SetThreadExecutionState vaut pour le fil appelant : un seul fil OS, fixe.
	goruntime.LockOSThread()
	tick := time.NewTicker(30 * time.Second)
	for {
		applyAwake(s.Active() > 0)
		select {
		case <-s.wake:
		case <-tick.C:
		}
	}
}
