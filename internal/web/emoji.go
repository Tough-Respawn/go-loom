package web

import "strings"

// Filtre des emojis des réponses (CTX-15) : la consigne du prompt ne suffit pas aux
// petits modèles (Bonsai 9B : 13 emojis malgré la règle, 2026-11-30). Appliqué au texte
// affiché et enregistré, jamais aux arguments d'outils (fichiers écrits).

// isEmoji : pictogrammes, drapeaux, symboles divers et dingbats, sélecteurs de
// variante, cabochon de touche et étiquettes des drapeaux régionaux.
func isEmoji(r rune) bool {
	switch {
	case r >= 0x1F000 && r <= 0x1FAFF, // pictogrammes, émoticônes, drapeaux régionaux
		r >= 0x2600 && r <= 0x27BF, // symboles divers et dingbats (☀ ⚖ ✅ ❌ ✨ ➡)
		r >= 0x2B00 && r <= 0x2BFF, // ⬆ ⭐ ⭕
		r == 0xFE0E, r == 0xFE0F,   // sélecteurs de variante
		r == 0x20E3,                  // cabochon de touche (1️⃣)
		r >= 0xE0020 && r <= 0xE007F: // étiquettes (drapeaux de sous-régions)
		return true
	}
	return false
}

// emojiFilter retire les emojis d'un flux de morceaux ; une liaison ZWJ (U+200D) n'est
// retirée que si elle suit un emoji, même dans le morceau précédent (séquences 👨‍💻),
// et reste ailleurs (écritures qui en ont besoin).
type emojiFilter struct{ prev bool }

func (f *emojiFilter) clean(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case isEmoji(r):
			f.prev = true
		case r == 0x200D && f.prev:
		default:
			f.prev = false
			b.WriteRune(r)
		}
	}
	return b.String()
}
