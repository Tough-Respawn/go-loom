package e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// TestComposerEnterSendsFreshText : Entrée juste après la frappe (même image, avant le
// rendu différé par requestAnimationFrame) envoie le texte saisi, pas le brouillon du
// rendu précédent (UI-12).
func TestComposerEnterSendsFreshText(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}}, fakellm.Reply{Text: []string{"ok"}}, fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	root := t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf("[chat]\nweb_port = %d\n", port))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))
	base := start(t, buildBinary(t), root)

	actx, acancel := chromedp.NewExecAllocator(context.Background(), append(chromedp.DefaultExecAllocatorOptions[:], chromedp.DisableGPU)...)
	defer acancel()
	ctx, cancel := chromedp.NewContext(actx)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, 60*time.Second)
	defer stop()
	if err := chromedp.Do(ctx, chromedp.Navigate(base), chromedp.WaitVisible(chromedp.CSS("textarea"))); err != nil {
		if strings.Contains(err.Error(), "executable file not found") {
			t.Skip("pas de Chrome : ", err)
		}
		t.Fatal(err)
	}
	const msg = "bonjour depuis le clavier"
	js := `(() => { const ta = document.querySelector('textarea'); ta.value = ` + fmt.Sprintf("%q", msg) + `;
		ta.dispatchEvent(new Event('input', { bubbles: true }));
		ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
		return true; })()`
	if _, err := chromedp.Run(ctx, chromedp.Evaluate[bool](js)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range fake.Requests() {
			if strings.Contains(fmt.Sprint(r.Body["messages"]), msg) {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("Entrée n'a pas envoyé %q au modèle (%d requête(s) reçue(s))", msg, len(fake.Requests()))
}
