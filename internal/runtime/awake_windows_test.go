package runtime

import (
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// systemExecutionState lit l'état d'exécution du système (classe 16 de
// CallNtPowerInformation, sans droits d'administrateur).
func systemExecutionState(t *testing.T) uint32 {
	var state uint32
	r, _, _ := syscall.NewLazyDLL("powrprof.dll").NewProc("CallNtPowerInformation").Call(16, 0, 0, uintptr(unsafe.Pointer(&state)), 4)
	if r != 0 {
		t.Fatalf("CallNtPowerInformation : NTSTATUS 0x%x", r)
	}
	return state
}

func TestStayAwakeSetsSystemRequired(t *testing.T) { // MOD-47, Windows réel
	before := systemExecutionState(t)
	s := NewStayAwake()
	s.Acquire()
	deadline := time.Now().Add(2 * time.Second)
	for systemExecutionState(t)&0x1 == 0 {
		if time.Now().After(deadline) {
			t.Fatal("ES_SYSTEM_REQUIRED absent pendant une activité")
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.Release()
	time.Sleep(100 * time.Millisecond)
	t.Logf("état système : avant 0x%x, après Release 0x%x (un autre processus peut tenir le bit)", before, systemExecutionState(t))
}
