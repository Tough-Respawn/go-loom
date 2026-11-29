package web

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// WEB-58 : toujours 200 ; chemin choisi, annulation, échec tronqué à 200 caractères,
// délai de 120 s porté par le contexte du sélecteur.
func TestPickFolder(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	var path string
	var err error
	var left time.Duration
	o.PickFolder = func(ctx context.Context) (string, error) {
		if dl, ok := ctx.Deadline(); ok {
			left = time.Until(dl)
		}
		return path, err
	}
	h := New(o)
	for _, c := range []struct {
		path string
		err  error
		want string
	}{
		{"C:/Users/é/projet", nil, `{"path":"C:/Users/é/projet"}`},
		{"", nil, `{"path":""}`},
		{"", errors.New(strings.Repeat("é", 300)), `{"error":"` + strings.Repeat("é", 200) + `","path":""}`},
		{"", context.DeadlineExceeded, `{"error":"délai de 120 s dépassé : aucun dossier choisi","path":""}`},
	} {
		path, err = c.path, c.err
		if rec := post(h, "/pick-folder", nil); rec.Code != 200 || rec.Body.String() != c.want {
			t.Errorf("%v : %d %s", c.err, rec.Code, rec.Body)
		}
	}
	if left < 119*time.Second || left > 120*time.Second {
		t.Fatalf("délai laissé au sélecteur : %v", left)
	}
}

// La commande du sélecteur natif se construit par OS, sans rien lancer. Sous Windows, le
// script passe en clair sur l'entrée standard : jamais de -EncodedCommand ni de base64
// sur la ligne de commande (motif d'obfuscation bloqué par Defender).
func TestPickerCommand(t *testing.T) {
	found := func(names ...string) func(string) (string, error) {
		return func(n string) (string, error) {
			if slices.Contains(names, n) {
				return "/usr/bin/" + n, nil
			}
			return "", exec.ErrNotFound
		}
	}
	for _, c := range []struct {
		goos   string
		look   func(string) (string, error)
		name   string
		cancel int
	}{
		{"linux", found("zenity", "kdialog"), "zenity", 1},
		{"linux", found("kdialog"), "kdialog", 1},
		{"windows", found(), "powershell.exe", -1},
	} {
		p, err := pickerCommand(c.goos, c.look)
		if err != nil || p.name != c.name || p.cancel != c.cancel {
			t.Errorf("%s : %+v %v", c.goos, p, err)
		}
	}
	if _, err := pickerCommand("linux", found()); err == nil || !strings.Contains(err.Error(), "zenity") || !strings.Contains(err.Error(), "kdialog") {
		t.Errorf("sans sélecteur : %v", err)
	}
	p, _ := pickerCommand("windows", found())
	if strings.Join(p.args, " ") != "-NoProfile -NonInteractive -STA -Command -" {
		t.Errorf("arguments Windows : %q", p.args)
	}
	for _, want := range []string{"FolderBrowserDialog", "$owner.TopMost = $true", "ShowDialog($owner)", "UTF8.GetBytes"} {
		if !strings.Contains(p.stdin, want) {
			t.Errorf("script Windows sans %q :\n%s", want, p.stdin)
		}
	}
	// `-Command -` lit l'entrée ligne à ligne : un bloc sur plusieurs lignes resterait en attente.
	for _, line := range strings.Split(p.stdin, "\n") {
		if strings.Count(line, "{") != strings.Count(line, "}") {
			t.Errorf("bloc sur plusieurs lignes : %q", line)
		}
	}
}

// runPicker : chemin lu sur la sortie, annulation (sortie vide, ou code d'annulation),
// échec avec le message d'erreur, délai qui tue la boîte.
func TestRunPicker(t *testing.T) {
	switch os.Getenv("LOOM_PICK_HELPER") { // processus enfant : joue le sélecteur
	case "":
	case "path":
		if in, _ := io.ReadAll(os.Stdin); string(in) != "script" { // entrée transmise puis fermée
			os.Exit(3)
		}
		os.Stdout.WriteString("C:\\Users\\é\\projet\r\n")
		os.Exit(0)
	case "cancel":
		os.Exit(0)
	case "cancel1":
		os.Exit(1)
	case "fail":
		os.Stderr.WriteString("boîte indisponible\n")
		os.Exit(2)
	case "hang":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	run := func(mode string, timeout time.Duration) (string, error) {
		t.Setenv("LOOM_PICK_HELPER", mode)
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return runPicker(ctx, picker{os.Args[0], []string{"-test.run=^TestRunPicker$"}, "script", 1})
	}
	for mode, want := range map[string]string{"path": `C:\Users\é\projet`, "cancel": "", "cancel1": ""} {
		if got, err := run(mode, 30*time.Second); got != want || err != nil {
			t.Errorf("%s : %q %v", mode, got, err)
		}
	}
	if _, err := run("fail", 30*time.Second); err == nil || err.Error() != "boîte indisponible" {
		t.Errorf("échec : %v", err)
	}
	start := time.Now()
	if _, err := run("hang", 300*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Errorf("délai : %v après %v", err, time.Since(start))
	}
}
