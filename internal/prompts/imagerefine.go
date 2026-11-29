package prompts

import _ "embed"

//go:embed image_refine.system.md
var imageRefineSystem string

// ImageRefine est le prompt système du raffineur d'image, porté tel quel (MOD-42,
// `loom/prompts/image_refine.system.md`).
func ImageRefine() string { return load(imageRefineSystem) }
