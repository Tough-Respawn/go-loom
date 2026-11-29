package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDiscoverMedia(t *testing.T) {
	r1, r2 := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(r1, "local", "image", "sdxl", "model.toml"), "label = \"SDXL\"\nwidth = 832\nrefiner = \"bonsai\"\nrefine_hints = '''\nProse.\n'''\n")
	writeFile(t, filepath.Join(r1, "local", "image", "sdxl", "workflow.json"), `{"1":{"inputs":{"text":"{PROMPT}"}}}`)
	writeFile(t, filepath.Join(r1, "local", "image", "vide", "model.toml"), "label = \"x\"\n")
	writeFile(t, filepath.Join(r1, "local", "video", "wan", "model.toml"), "timeout = 2400\ncomfy_dir = \"D:/c\"\ncomfy_port = 8190\n")
	writeFile(t, filepath.Join(r1, "local", "video", "wan", "workflow.json"), `{}`)
	writeFile(t, filepath.Join(r1, "local", "image", "casse", "model.toml"), "label = \n")
	writeFile(t, filepath.Join(r1, "local", "image", "casse", "workflow.json"), `{}`)
	// Même id sous la seconde racine : la première gagne.
	writeFile(t, filepath.Join(r2, "local", "image", "sdxl", "model.toml"), "label = \"autre\"\n")
	writeFile(t, filepath.Join(r2, "local", "image", "sdxl", "workflow.json"), `{}`)
	got, ignored := DiscoverMedia([]string{r1, r2})
	if len(got) != 2 {
		t.Fatalf("modèles : %+v", got)
	}
	sdxl, wan := got[0], got[1]
	comfy := "C:/tools/ComfyUI"
	if runtime.GOOS != "windows" {
		home, _ := os.UserHomeDir()
		comfy = filepath.Join(home, "tools", "ComfyUI")
	}
	if sdxl.ID != "sdxl" || sdxl.Kind != "image" || sdxl.Label != "SDXL" || sdxl.Width != 832 || sdxl.Height != 1024 ||
		sdxl.ComfyDir != comfy || sdxl.ComfyPort != 8188 || sdxl.Timeout != 600 || sdxl.Refiner != "bonsai" ||
		sdxl.RefineHints != "Prose.\n" || sdxl.Workflow != filepath.Join(r1, "local", "image", "sdxl", "workflow.json") {
		t.Fatalf("sdxl : %+v", sdxl)
	}
	if wan.ID != "wan" || wan.Kind != "video" || wan.Label != "wan" || wan.Timeout != 2400 || wan.ComfyDir != "D:/c" || wan.ComfyPort != 8190 {
		t.Fatalf("wan : %+v", wan)
	}
	joined := strings.Join(ignored, "\n")
	if !strings.Contains(joined, "[loom] modèle image ignoré (fichier manquant) : vide") ||
		!strings.Contains(joined, "[loom] modèle image illisible (casse) : ") {
		t.Fatalf("console : %q", ignored)
	}
}

func TestLoadIncludesMedia(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "models", "local", "image", "sdxl", "model.toml"), "")
	writeFile(t, filepath.Join(root, "models", "local", "image", "sdxl", "workflow.json"), `{}`)
	writeFile(t, filepath.Join(root, "models", "local", "image", "vide", "model.toml"), "")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Media) != 1 || c.Media[0].ID != "sdxl" || !strings.Contains(strings.Join(c.Ignored, "\n"), "vide") {
		t.Fatalf("media %+v, console %q", c.Media, c.Ignored)
	}
}

func TestAddMedia(t *testing.T) {
	root := t.TempDir()
	export := filepath.Join(t.TempDir(), "export.json")
	writeFile(t, export, `{"6":{"inputs":{"text":"{PROMPT}","seed":"{SEED}"}}}`)
	tmpl := &Media{ComfyDir: "D:/ComfyUI", ComfyPort: 8190, Refiner: "bonsai"}
	base := MediaBase([]string{root}, nil, "video")
	if base != filepath.Join(root, "local", "video") {
		t.Fatalf("base : %s", base)
	}
	reply, m := AddMedia(base, "video", "wan", export, `clip "court"`, 832, 480, tmpl)
	if m == nil || m.ID != "wan" || m.Kind != "video" || m.Timeout != 3600 || !strings.HasPrefix(reply, "✅ « wan » créé et monté") {
		t.Fatalf("reply %q, %+v", reply, m)
	}
	b, _ := os.ReadFile(filepath.Join(base, "wan", "model.toml"))
	want := "label = \"wan\"\nwidth = 832\nheight = 480\ncomfy_dir = \"D:/ComfyUI\"\ncomfy_port = 8190\n" +
		"refiner = \"bonsai\"\ntimeout = 3600\ndescription = \"clip 'court'\"\n"
	if string(b) != want {
		t.Fatalf("model.toml : %q", b)
	}
	// Sans export : dossier préparé, message de reprise ; model.toml existant jamais écrasé.
	reply, m = AddMedia(base, "image", "sdxl", "", "", 1024, 1024, nil)
	if m != nil || !strings.HasPrefix(reply, "📁 Dossier préparé : "+filepath.Join(base, "sdxl")) ||
		!strings.Contains(reply, "relance /add-model image avec le même id « sdxl »") {
		t.Fatalf("sans export : %q", reply)
	}
	b, _ = os.ReadFile(filepath.Join(base, "sdxl", "model.toml"))
	if !strings.Contains(string(b), "timeout = 600\n") || !strings.Contains(string(b), "comfy_port = 8188\n") {
		t.Fatalf("défauts : %q", b)
	}
	os.WriteFile(filepath.Join(base, "sdxl", "model.toml"), []byte("label = \"perso\"\n"), 0o644)
	AddMedia(base, "image", "sdxl", export, "", 1024, 1024, nil)
	if b, _ := os.ReadFile(filepath.Join(base, "sdxl", "model.toml")); string(b) != "label = \"perso\"\n" {
		t.Fatalf("model.toml écrasé : %q", b)
	}
	if MediaBase([]string{root}, []Media{{Kind: "image", Dir: filepath.Join("X:", "r", "local", "image", "a")}}, "video") != filepath.Join("X:", "r", "local", "video") {
		t.Fatal("base voisine d'un modèle image existant")
	}
}

func TestTranscriptionKeys(t *testing.T) { // OUT-39, DEP-02, CFG-19
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tr := c.Transcription
	if tr.Bin != "whisper-server" || tr.Model != "models/whisper/ggml-small-q8_0.bin" || tr.Threads != 0 || tr.FFmpeg != "ffmpeg" {
		t.Fatalf("défauts : %+v", tr)
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[transcription]\nbin = \"C:/tools/whisper/whisper-server.exe\"\nthreads = 4\n")
	if c, err = Load(root); err != nil {
		t.Fatal(err)
	}
	if c.Transcription.Bin != "C:/tools/whisper/whisper-server.exe" || c.Transcription.Threads != 4 || c.Transcription.FFmpeg != "ffmpeg" {
		t.Fatalf("surcharge : %+v", c.Transcription)
	}
}

func TestCheckWorkflow(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "ok.json"), `{"a":"{PROMPT}"}`)
	writeFile(t, filepath.Join(dir, "sans.json"), `{"a":1}`)
	writeFile(t, filepath.Join(dir, "bad.json"), `{"a":`)
	if w, err := CheckWorkflow(filepath.Join(dir, "ok.json")); err != nil || len(w) != 0 {
		t.Fatalf("ok : %v %v", w, err)
	}
	if w, err := CheckWorkflow(filepath.Join(dir, "sans.json")); err != nil || len(w) != 1 || w[0] != "placeholder {PROMPT} absent — le prompt du chat ne sera pas injecté" {
		t.Fatalf("sans prompt : %v %v", w, err)
	}
	if _, err := CheckWorkflow(filepath.Join(dir, "bad.json")); err == nil || !strings.HasPrefix(err.Error(), "JSON invalide : ") {
		t.Fatalf("invalide : %v", err)
	}
	if _, err := CheckWorkflow(filepath.Join(dir, "absent.json")); err == nil || err.Error() != "fichier introuvable ("+filepath.Join(dir, "absent.json")+")" {
		t.Fatalf("absent : %v", err)
	}
}
