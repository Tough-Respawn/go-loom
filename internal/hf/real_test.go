package hf

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/gguf"
)

// countingTransport compte les octets reçus.
type countingTransport struct{ n atomic.Int64 }

type countingBody struct {
	r interface {
		Read([]byte) (int, error)
		Close() error
	}
	n *atomic.Int64
}

func (b countingBody) Read(p []byte) (int, error) {
	k, err := b.r.Read(p)
	b.n.Add(int64(k))
	return k, err
}
func (b countingBody) Close() error { return b.r.Close() }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		resp.Body = countingBody{resp.Body, &c.n}
	}
	return resp, err
}

// TestRealHub : Hugging Face réel (GOLOOM_REAL_NET=1) : recherche, inventaire, lecture
// distante d'un en-tête (CAL-17 : moins de 20 Mio), un petit fichier téléchargé.
func TestRealHub(t *testing.T) {
	if os.Getenv("GOLOOM_REAL_NET") != "1" {
		t.Skip("GOLOOM_REAL_NET non posé")
	}
	ct := &countingTransport{}
	c := &Client{HTTP: &http.Client{Transport: ct}}
	ctx := context.Background()
	hits, err := c.Search(ctx, "Qwen3-30B-A3B")
	if err != nil || len(hits) == 0 {
		t.Fatalf("recherche : %v %v", hits, err)
	}
	t.Logf("recherche : %d dépôts, premier %s (%d téléchargements)", len(hits), hits[0].ID, hits[0].Downloads)
	repo := "unsloth/Qwen3-30B-A3B-GGUF"
	files, err := c.Files(ctx, repo)
	if err != nil || len(files) == 0 {
		t.Fatalf("inventaire : %v", err)
	}
	t.Logf("inventaire de %s : %d fichiers, plus petit %s (%d Mo), plus gros %s (%d Mo)", repo, len(files), files[0].Filename, files[0].SizeMB, files[len(files)-1].Filename, files[len(files)-1].SizeMB)
	var pick File
	for _, f := range files {
		if !f.Aux && len(f.Parts) == 1 {
			pick = f
			break
		}
	}
	before := ct.n.Load()
	h, err := gguf.ReadURL(ctx, c.HTTP, c.base()+"/"+repo+"/resolve/main/"+pick.Filename)
	if err != nil {
		t.Fatal(err)
	}
	s := h.Summary()
	traffic := ct.n.Load() - before
	t.Logf("en-tête de %s : moe=%v f_exp=%.3f f_emb=%.3f params=%d, %d Kio reçus", pick.Filename, s.MoE, s.FExp, s.FEmb, s.Params, traffic>>10)
	if !s.MoE || s.FExp <= 0 || s.FExp >= 1 || traffic > 20<<20 {
		t.Fatalf("analyse : %+v, %d octets", s, traffic)
	}
	dir := t.TempDir()
	if err := c.Ensure(ctx, repo, "README.md", dir); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(filepath.Join(dir, "README.md"))
	t.Logf("petit fichier réel : README.md, %d octets", fi.Size())
}
