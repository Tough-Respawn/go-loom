package tools

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
)

// VisionUnavailable : réponse à read_image quand le modèle n'a pas la vision (OUT-20,
// `loom/tools/read.py:19-23`) ; à passer à Registry.MarkUnavailable.
const VisionUnavailable = "ce modèle N'A PAS la vision : il ne peut pas lire d'image. " +
	"Dis-le franchement à l'utilisateur et propose-lui de basculer sur " +
	"un modèle marqué VISION dans le sélecteur (infobulle au survol)."

var imageMime = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".bmp": "image/bmp",
}

// Sentinelle du résultat image : un message `tool` ne porte que du texte, la boucle la
// remplace par un accusé et ajoute un message `user` multimodal (`loom/agent/inline_image.py`).
const inlineImage = "\x00LOOM_INLINE_IMAGE\x00"

// InlineImage décode un résultat de read_image : légende (le `path` reçu, espaces de
// bord retirés) et data URI ; ok=false pour tout autre résultat.
func InlineImage(result string) (caption, dataURI string, ok bool) {
	rest, found := strings.CutPrefix(result, inlineImage)
	if !found {
		return "", "", false
	}
	caption, dataURI, ok = strings.Cut(rest, "\x00")
	return caption, dataURI, ok
}

// ReadImage rend l'outil read_image, pour un modèle qui a la vision (OUT-20).
func ReadImage(workspace string, maxBytes int) Spec {
	return Spec{
		Name: "read_image",
		Description: "Reads an image on disk (png/jpg/gif/webp/bmp) so you SEE it — including " +
			"chat-attached images flagged with their path. Use it to describe, read " +
			"text, or compare a rendering. Non-image files -> read_file.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":     map[string]any{"type": "string", "description": "Relative to the working directory, or absolute."},
				"question": map[string]any{"type": "string", "description": "Optional focus (e.g. 'what is the exact text?')."},
			},
			"required": []any{"path"},
		},
		Run: func(args map[string]any) (string, error) {
			rel := strArg(args, "path")
			if rel == "" {
				return "", Errorf("argument 'path' manquant")
			}
			p, err := resolvePath(workspace, rel)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(p)
			if err != nil {
				return "", Errorf("fichier introuvable : %s", rel)
			}
			if info.IsDir() {
				return "", Errorf("'%s' est un répertoire, pas une image", rel)
			}
			ext := filepath.Ext(p)
			mime := imageMime[strings.ToLower(ext)]
			if mime == "" {
				if ext == "" {
					ext = "aucune extension"
				}
				return "", Errorf("format image non géré (%s) : png/jpg/jpeg/gif/webp/bmp", ext)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			if len(data) > maxBytes {
				return "", Errorf("image trop volumineuse (%d octets > %d)", len(data), maxBytes)
			}
			return inlineImage + rel + "\x00data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data), nil
		},
	}
}
