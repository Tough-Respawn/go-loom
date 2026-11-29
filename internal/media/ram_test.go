package media

import "testing"

func TestRAMAvailableMB(t *testing.T) {
	if mb := RAMAvailableMB(); mb <= 0 || mb > 64<<20 {
		t.Fatalf("RAM disponible : %d Mo", mb)
	}
}
