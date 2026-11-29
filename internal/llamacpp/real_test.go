package llamacpp

import (
	"context"
	"os"
	goruntime "runtime"
	"testing"
)

// TestRealRelease : une requête à l'API GitHub réelle (GOLOOM_REAL_NET=1), aucun
// binaire téléchargé ; GOLOOM_REAL_LLAMA lit la build d'un vrai binaire.
func TestRealRelease(t *testing.T) {
	if os.Getenv("GOLOOM_REAL_NET") != "1" {
		t.Skip("GOLOOM_REAL_NET non posé")
	}
	r, err := (&GitHub{}).Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p := Select(r, goruntime.GOOS, Arch(goruntime.GOARCH), true)
	if p == nil {
		t.Fatalf("aucun asset pour cette machine dans %s (stable %s)", r.Tag, r.StableTag)
	}
	t.Logf("release %s (stable %s), plan %s : %d Mo, %v", r.Tag, r.StableTag, p.Backend, p.TotalMB(), names(p))
	if bin := os.Getenv("GOLOOM_REAL_LLAMA"); bin != "" {
		v, ok := Verify(bin)
		b, _ := BinaryBuild(bin)
		t.Logf("binaire réel : %q (%v), build %d", v, ok, b)
	}
}
