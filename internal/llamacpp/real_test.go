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

// TestRealWhisperRelease : releases réelles de whisper.cpp (GOLOOM_REAL_NET=1), aucun
// binaire téléchargé.
func TestRealWhisperRelease(t *testing.T) {
	if os.Getenv("GOLOOM_REAL_NET") != "1" {
		t.Skip("GOLOOM_REAL_NET non posé")
	}
	r, err := (&GitHub{}).LatestWhisper(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"windows", "linux"} {
		for _, cuda := range []bool{false, true} {
			p := SelectWhisper(r, goos, "x64", cuda)
			if p == nil && !(goos == "linux" && cuda) {
				t.Fatalf("%s cuda=%v : aucune archive dans %s", goos, cuda, r.Tag)
			}
			if p != nil {
				t.Logf("%s %s : %s, %d Mo", r.Tag, p.Reason, names(p), p.TotalMB())
			}
		}
	}
}
