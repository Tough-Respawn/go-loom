package web

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// CTX-15 : pas d'emoji dans une réponse, même quand le modèle ignore la consigne du prompt
// (Bonsai 9B : 13 emojis malgré la règle, 2026-11-30) ; le texte autour reste intact.
func TestAnswerHasNoEmoji(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"## 🔒 Sécurité\n", "- fait ✅ 🇨🇳 Chine ⚖️ droit 1️⃣ un \U0001F468", "‍\U0001F4BB dev\n", "x ≤ 2 → y, « ok »"}})
	defer fake.Close()
	h := New(testOptions(t, fake))
	t.Cleanup(func() { waitBackground(h) })
	var got strings.Builder
	for _, e := range events(t, serve(h, chatReq(msg("actus ?")))) {
		if e["type"] == "text" {
			got.WriteString(e["text"].(string))
		}
	}
	want := "## Sécurité\n- fait Chine droit 1 un dev\nx ≤ 2 → y, « ok »"
	if norm(got.String()) != norm(want) {
		t.Fatalf("flux : %q", got.String())
	}
	waitBackground(h)
	b, _ := json.Marshal(h.(*server).focused(false).s.Conv.Messages)
	if hasEmoji(string(b)) {
		t.Fatalf("emoji enregistré : %s", b)
	}
}

// norm ignore les espaces doublés laissés par un emoji retiré entre deux mots.
func norm(s string) string { return strings.Join(strings.Fields(s), " ") }

func hasEmoji(s string) bool {
	for _, r := range s {
		if isEmoji(r) {
			return true
		}
	}
	return false
}
