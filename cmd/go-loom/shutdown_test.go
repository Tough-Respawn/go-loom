package main

import (
	"os"
	"testing"
	"time"
)

// DEP-02 : un arrêt bloqué (mgr.Stop attend la fin d'un téléchargement) ne retient pas
// go-loom au-delà du délai, et un second Ctrl+C sort tout de suite.
func TestShutdownDoesNotHangOnBlockedStep(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	ran := false
	start := time.Now()
	shutdown([]func(){func() { ran = true }, func() { <-block }}, 200*time.Millisecond, nil)
	if !ran || time.Since(start) > 2*time.Second {
		t.Fatalf("étapes : ran=%v, durée %v", ran, time.Since(start))
	}
	again := make(chan os.Signal, 1)
	again <- os.Interrupt
	start = time.Now()
	shutdown([]func(){func() { <-block }}, time.Minute, again)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("second Ctrl+C ignoré : %v", time.Since(start))
	}
}
