package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestDocEditsPreserveComments(t *testing.T) {
	d := ParseDoc("# en-tête\nrepo = \"org/r\"   # source\nfilename = \"a#b.gguf\"\nubatch = 512\nbatch = 1024\n\n[table]\nx = 1\n")
	d.Set("filename", "c.gguf")
	d.Set("n_layers", 26)
	d.Set("ubatch", nil)
	d.Add([]string{"placement NON mesuré : experts en RAM par défaut (sûr)"}, "cpu_moe", true)
	got := d.String()
	want := "# en-tête\nrepo = \"org/r\"   # source\nfilename = \"c.gguf\"\nbatch = 1024\nn_layers = 26\n\n# placement NON mesuré : experts en RAM par défaut (sûr)\ncpu_moe = true\n\n[table]\nx = 1\n"
	if got != want {
		t.Fatalf("document :\n%s\nattendu :\n%s", got, want)
	}
	var m map[string]any
	if _, err := toml.Decode(got, &m); err != nil || m["n_layers"] != int64(26) || m["cpu_moe"] != true {
		t.Fatalf("TOML invalide : %v %v", err, m)
	}
	if !d.Has("batch") || d.Has("ubatch") {
		t.Fatal("Has")
	}
}

func TestDocGroupStampReplacedOnce(t *testing.T) { // CAL-44
	d := ParseDoc("repo = \"r\"\nn_cpu_moe = 4\ncpu_moe = true\n")
	for _, detail := range []string{"experts_cpu : mesuré", "gpu_total : mesuré"} {
		d.SetGroup("placement élu par la sonde — "+detail, []string{"placement élu par la sonde"},
			Field{"cpu_moe", false}, Field{"n_cpu_moe", nil}, Field{"n_gpu_layers", 999})
	}
	d.SetGroup("context calibré par loom-setup (pente mesurée) — vitesse", []string{"context calibré par loom-setup"}, Field{"context", 32768})
	d.SetGroup("context calibré par loom-setup (pente mesurée) — capacité", []string{"context calibré par loom-setup"}, Field{"context", 16384})
	got := d.String()
	want := "repo = \"r\"\n# placement élu par la sonde — gpu_total : mesuré\ncpu_moe = false\nn_gpu_layers = 999\n\n# context calibré par loom-setup (pente mesurée) — capacité\ncontext = 16384\n"
	if got != want {
		t.Fatalf("document :\n%s\nattendu :\n%s", got, want)
	}
}

// CAL-44 : seuls les commentaires écrits par l'outil (marqueur exact) sont remplacés ; un
// commentaire humain et le commentaire de fin de ligne d'une clé réécrite restent.
func TestDocGroupKeepsHumanComments(t *testing.T) {
	d := ParseDoc("# placement à revoir après l'achat de RAM\nn_gpu_layers = 20  # ne pas toucher\n# placement NON mesuré : experts en RAM par défaut (sûr)\n# — /rebench compare avec tout-GPU et écrit l'élu.\ncpu_moe = true\nname = \"a#b\" # nom\n")
	d.SetGroup("placement élu par la sonde (go-loom) : tout sur GPU", []string{"placement élu par la sonde", "placement NON mesuré : experts en RAM par défaut (sûr)", "— /rebench compare avec tout-GPU et écrit l'élu."},
		Field{"n_gpu_layers", 999}, Field{"cpu_moe", nil})
	d.Set("name", "c")
	want := "# placement à revoir après l'achat de RAM\n# placement élu par la sonde (go-loom) : tout sur GPU\nn_gpu_layers = 999  # ne pas toucher\nname = \"c\" # nom\n"
	if got := d.String(); got != want {
		t.Fatalf("document :\n%s\nattendu :\n%s", got, want)
	}
}

func TestDocTables(t *testing.T) { // CAL-06, CAL-44
	d := ParseDoc("# machine\n[chat]\nweb_port = 8100\n\n[server]\n# chemin\nport = 18091\n")
	d.SetIn("server", "bin", "C:/llama/llama-server.exe")
	d.SetIn("server", "port", 18092)
	d.SetIn("chat", "default_model", "m")
	d.ReplaceTable("bench", Field{"context", 16384}, Field{"context_mecanisme", "vitesse"})
	d.ReplaceTable("bench", Field{"context", 32768})
	want := "# machine\n[chat]\nweb_port = 8100\ndefault_model = \"m\"\n\n[server]\n# chemin\nport = 18092\nbin = \"C:/llama/llama-server.exe\"\n\n[bench]\ncontext = 32768\n"
	if got := d.String(); got != want {
		t.Fatalf("document :\n%s\nattendu :\n%s", got, want)
	}
	if !d.HasTable("bench") || d.HasTable("override") {
		t.Fatal("HasTable")
	}
	e := ParseDoc("")
	e.SetIn("server", "bin", "x")
	if e.String() != "[server]\nbin = \"x\"\n" {
		t.Fatalf("fichier vide : %q", e.String())
	}
}

// CFG-14 : nil retire la clé de sa table seulement ; un commentaire après l'en-tête
// n'empêche pas de retrouver la table (sinon une seconde [server] rendrait le TOML invalide).
func TestDocSetInNilAndHeaderComment(t *testing.T) {
	d := ParseDoc("# garde-moi\n[override]\nthreads = 6\n# n_gpu_layers = 35\n\n[chat]\nthreads = 2\n\n[server]  # machine\nport = 1\n")
	d.SetIn("override", "threads", nil)
	d.SetIn("override", "absente", nil)
	d.SetIn("nulle_part", "x", nil)
	d.SetIn("server", "port", 2)
	want := "# garde-moi\n[override]\n# n_gpu_layers = 35\n\n[chat]\nthreads = 2\n\n[server]  # machine\nport = 2\n"
	if got := d.String(); got != want {
		t.Fatalf("document :\n%s\nattendu :\n%s", got, want)
	}
}

func TestDocWriteFileAtomic(t *testing.T) {
	p := filepath.Join(t.TempDir(), "model.toml")
	writeFile(t, p, "# c\nrepo = \"r\"\n")
	d, err := ReadDoc(p)
	if err != nil {
		t.Fatal(err)
	}
	d.Set("unloadable", "llama_model_load: error \"x\" \\ y")
	if err := d.WriteFile(p); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if _, err := toml.DecodeFile(p, &m); err != nil || m["unloadable"] != "llama_model_load: error \"x\" \\ y" {
		t.Fatalf("relu : %v %v", err, m)
	}
	if d2, _ := ReadDoc(p); !strings.HasPrefix(d2.String(), "# c\n") {
		t.Fatalf("commentaire perdu : %q", d2.String())
	}
}
