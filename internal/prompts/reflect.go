package prompts

import _ "embed"

//go:embed reflect.system.md
var reflectSystem string

// Reflect est le prompt système de la réflexion post-tour, porté tel quel (MEM-03,
// `loom/prompts/reflect.system.md`).
func Reflect() string { return load(reflectSystem) }
