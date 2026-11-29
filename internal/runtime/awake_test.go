package runtime

import (
	"testing"
	"time"
)

func TestStayAwakeCountsActivities(t *testing.T) { // MOD-47
	got := make(chan bool, 16)
	defer func(f func(bool)) { applyAwake = f }(applyAwake)
	applyAwake = func(on bool) { got <- on }
	next := func() bool {
		select {
		case v := <-got:
			return v
		case <-time.After(2 * time.Second):
			t.Fatal("aucun appel au système")
			return false
		}
	}

	s := NewStayAwake()
	if next() {
		t.Fatal("éveil forcé sans activité")
	}
	s.Acquire()
	first := next()
	s.Acquire()
	if !first || !next() {
		t.Fatal("activité en cours sans garde-éveil")
	}
	s.Release()
	if !next() {
		t.Fatal("une activité reste : la garde doit tenir")
	}
	s.Release()
	if next() {
		t.Fatal("plus d'activité : la garde doit être relâchée")
	}
	s.Release() // jamais négatif
	if next() || s.Active() != 0 {
		t.Fatalf("compteur : %d", s.Active())
	}
}
