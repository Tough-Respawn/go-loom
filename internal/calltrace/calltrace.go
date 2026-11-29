// Package calltrace porte le rôle d'un appel modèle (turn, prime, keepwarm, title,
// reflect...), sa trace dans le journal de session avec la divergence de préfixe
// (CTX-30) et la copie des requêtes pour les rejouer hors de go-loom (CTX-31,
// `loom/agent/calltrace.py:122`).
package calltrace

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type purposeKey struct{}

// WithPurpose marque le contexte d'un appel modèle de son rôle.
func WithPurpose(ctx context.Context, purpose string) context.Context {
	return context.WithValue(ctx, purposeKey{}, purpose)
}

// Purpose rend le rôle de l'appel, `turn` par défaut.
func Purpose(ctx context.Context) string {
	if p, ok := ctx.Value(purposeKey{}).(string); ok && p != "" {
		return p
	}
	return "turn"
}

// Dump copie chaque POST .../chat/completions dans Dir : tous les champs sauf
// `stream`, plus `purpose`. Le fichier contient le prompt complet (identité, fichiers
// lus) : données personnelles, jamais dans le dépôt.
type Dump struct {
	Dir  string
	Base http.RoundTripper
}

// FromEnv enveloppe base si LOOM_DUMP_REQUESTS désigne un dossier.
func FromEnv(base http.RoundTripper) http.RoundTripper {
	if dir := strings.TrimSpace(os.Getenv("LOOM_DUMP_REQUESTS")); dir != "" {
		return &Dump{Dir: dir, Base: base}
	}
	return base
}

func (d *Dump) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/chat/completions") && req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(raw))
		d.write(Purpose(req.Context()), raw) // une copie ratée ne fait jamais échouer l'appel
	}
	return d.Base.RoundTrip(req)
}

func (d *Dump) write(purpose string, raw []byte) {
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		return
	}
	delete(payload, "stream")
	payload["purpose"] = purpose
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(payload) != nil || os.MkdirAll(d.Dir, 0o755) != nil {
		return
	}
	now := time.Now()
	name := fmt.Sprintf("%s_%03d_%s.json", now.Format("20060102T150405"), now.Nanosecond()/1e6, purpose)
	os.WriteFile(filepath.Join(d.Dir, name), bytes.TrimSuffix(b.Bytes(), []byte("\n")), 0o600)
}
