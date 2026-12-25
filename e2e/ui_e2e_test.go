package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

// openUI lance le binaire contre un distant factice et ouvre l'interface dans un
// navigateur pilotable (test sauté sans).
func openUI(t *testing.T, fake *fakellm.Server) (context.Context, string) {
	t.Helper()
	root := t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf("[chat]\nweb_port = %d\n", port))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))
	base := start(t, buildBinary(t), root)
	return browse(t, base), base
}

// browse ouvre base dans le navigateur que check_page piloterait (un navigateur bloqué
// par une stratégie d'entreprise est écarté) et attend le composeur ; test sauté sans
// navigateur pilotable.
func browse(t *testing.T, base string) context.Context {
	t.Helper()
	exe := tools.DrivableBrowser()
	if exe == "" {
		t.Skip("aucun navigateur pilotable (absent, ou bloqué par une stratégie d'entreprise)")
	}
	actx, acancel := chromedp.NewExecAllocator(context.Background(), append(chromedp.DefaultExecAllocatorOptions[:], chromedp.DisableGPU, chromedp.ExecPath(exe))...)
	t.Cleanup(acancel)
	ctx, cancel := chromedp.NewContext(actx)
	t.Cleanup(cancel)
	ctx, stop := context.WithTimeout(ctx, 60*time.Second)
	t.Cleanup(stop)
	if err := chromedp.Do(ctx, chromedp.Navigate(base), chromedp.WaitVisible(chromedp.CSS("textarea"))); err != nil {
		t.Fatal(err)
	}
	return ctx
}

// reload recharge la page et attend le composeur.
func reload(t *testing.T, ctx context.Context, base string) {
	t.Helper()
	if err := chromedp.Do(ctx, chromedp.Navigate(base), chromedp.WaitVisible(chromedp.CSS("textarea"))); err != nil {
		t.Fatal(err)
	}
}

// postForm envoie un formulaire hors du navigateur et rend la réponse JSON.
func postForm(t *testing.T, u string, form url.Values) map[string]any {
	t.Helper()
	resp, err := http.PostForm(u, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	json.NewDecoder(resp.Body).Decode(&out) // réponse HTML (POST /tools) : carte vide
	if resp.StatusCode >= 300 {
		t.Fatalf("POST %s : %d", u, resp.StatusCode)
	}
	return out
}

// send tape msg dans le composeur et appuie sur Entrée dans la même image.
func send(t *testing.T, ctx context.Context, msg string) {
	t.Helper()
	js := `(() => { const ta = document.querySelector('textarea'); ta.value = ` + fmt.Sprintf("%q", msg) + `;
		ta.dispatchEvent(new Event('input', { bubbles: true }));
		ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
		return true; })()`
	if _, err := chromedp.Run(ctx, chromedp.Evaluate[bool](js)); err != nil {
		t.Fatal(err)
	}
}

// waitJS attend qu'une expression JS rende true (10 s).
func waitJS(t *testing.T, ctx context.Context, js, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ok, err := chromedp.Run(ctx, chromedp.Evaluate[bool](js))
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("jamais vrai : %s", what)
}

// clickText clique le premier bouton dont le texte vaut text, dès qu'il existe.
func clickText(t *testing.T, ctx context.Context, text string) {
	t.Helper()
	waitJS(t, ctx, fmt.Sprintf(`(() => { const b = [...document.querySelectorAll('button')].find((b) => b.textContent.trim() === %q);
		if (!b) return false; b.click(); return true; })()`, text), "bouton "+text)
}

// UI-77 : « générer » remplit les deux champs sans les révéler ; l'œil, une icône sans
// texte, bascule masqué et visible.
func TestSoulPassphraseEye(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	ctx, _ := openUI(t, fake)
	clickText(t, ctx, "gérer")
	clickText(t, ctx, "Sessions")
	waitJS(t, ctx, `!!document.querySelector('.pass')`, "champ de phrase de passe")
	// Le message de « générer » cède au verdict 250 ms plus tard : on note tous les textes.
	waitJS(t, ctx, `(() => { window.__seen = []; new MutationObserver(() => document.querySelectorAll('p.small')
		.forEach((p) => window.__seen.push(p.textContent))).observe(document.body, { subtree: true, childList: true, characterData: true });
		return true; })()`, "observateur")
	clickText(t, ctx, "générer")
	waitJS(t, ctx, `window.__seen.includes("phrase générée, clique l'œil pour la lire et la mémoriser")`, "message après générer")
	eye := `document.querySelector('.pass button[aria-pressed]')`
	waitJS(t, ctx, `(() => { const e = `+eye+`; return !!e.querySelector('svg') && e.textContent.trim() === ''
		&& e.getAttribute('aria-label') === 'Afficher la phrase de passe'
		&& [...document.querySelectorAll('input[autocomplete=off]')].filter((i) => i.type === 'text' && getComputedStyle(i).webkitTextSecurity === 'disc').length === 2; })()`, "œil fermé, champs masqués sans type password")
	waitJS(t, ctx, eye+`.click() || true`, "clic sur l'œil")
	waitJS(t, ctx, `(() => { const e = `+eye+`; return e.getAttribute('aria-label') === 'Masquer la phrase de passe'
		&& [...document.querySelectorAll('input[autocomplete=off]')].filter((i) => i.type === 'text' && getComputedStyle(i).webkitTextSecurity === 'none').length === 2; })()`, "champs révélés")
}

// UI-59 : pendant une étape occupée, tout est grisé, annulation comprise.
func TestWizardBusyGreysCancel(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	ctx, _ := openUI(t, fake)
	waitJS(t, ctx, `(() => { const orig = window.fetch; window.fetch = (u, i) => String(u).includes('/models/add')
		? Promise.resolve(new Response(JSON.stringify({ active: true, busy: true, reply: 'Téléchargement', status: '10 %' }), { status: 200 }))
		: orig(u, i); return true; })()`, "étape occupée simulée")
	clickText(t, ctx, "gérer")
	clickText(t, ctx, "+ Ajouter un modèle")
	waitJS(t, ctx, `(() => { const w = document.querySelector('.wizard'); if (!w || !w.textContent.includes('10 %')) return false;
		const all = [...w.querySelectorAll('button, input')];
		return all.length >= 3 && all.every((x) => x.disabled); })()`, "assistant entièrement grisé")
}

// UI-60 : console ouverte, la fin d'un téléchargement rafraîchit la liste des modèles.
func TestWizardEndRefreshesModels(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	ctx, _ := openUI(t, fake)
	waitJS(t, ctx, `(() => { const orig = window.fetch; window.__busy = true; window.__lists = 0; window.fetch = (u, i) => {
		if (String(u).includes('/models/config') && !window.__busy) window.__lists++;
		return String(u).includes('/models/add')
			? Promise.resolve(new Response(JSON.stringify({ active: true, busy: window.__busy, reply: 'Téléchargement', status: '10 %' }), { status: 200 }))
			: orig(u, i); }; return true; })()`, "téléchargement simulé")
	clickText(t, ctx, "gérer")
	clickText(t, ctx, "+ Ajouter un modèle")
	waitJS(t, ctx, `!!document.querySelector('.wizard')?.textContent.includes('10 %')`, "téléchargement affiché")
	waitJS(t, ctx, `(window.__busy = false) || true`, "fin du téléchargement")
	waitJS(t, ctx, `window.__lists > 0 && !!document.querySelector('.wizard')`, "liste relue, console ouverte")
}

// TestComposerEnterSendsFreshText : Entrée juste après la frappe (même image, avant le
// rendu différé par requestAnimationFrame) envoie le texte saisi, pas le brouillon du
// rendu précédent (UI-12).
func TestComposerEnterSendsFreshText(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}}, fakellm.Reply{Text: []string{"ok"}}, fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	ctx, _ := openUI(t, fake)
	const msg = "bonjour depuis le clavier"
	send(t, ctx, msg)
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

// TestCSPBlocksExfiltrationImage (WEB-06) : la page porte la CSP de la spec, et une image
// Markdown hors de Loom écrite par le modèle, rendue dans le fil, n'émet aucune requête
// (serveur témoin muet). La meta CSP de index.html (UI-22) bloque aussi : sans elle ni
// l'en-tête, le témoin est contacté ; avec l'en-tête seul, il ne l'est plus.
func TestCSPBlocksExfiltrationImage(t *testing.T) {
	var hits atomic.Int32
	witness := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer witness.Close()
	img := witness.URL + "/x.png"
	fake := fakellm.Start(fakellm.Reply{Text: []string{"voici ![](" + img + "?q=secret)"}})
	defer fake.Close()
	ctx, base := openUI(t, fake)
	resp, err := http.Get(base)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "img-src 'self' data: blob:;") {
		t.Fatalf("GET / sans CSP de page : %q", csp)
	}
	send(t, ctx, "montre l'image")
	if err := chromedp.Do(ctx, chromedp.WaitReady(chromedp.CSS(fmt.Sprintf(`img[src^=%q]`, img)))); err != nil {
		t.Fatalf("image jamais rendue dans le fil : %v", err)
	}
	time.Sleep(time.Second) // laisse au navigateur le temps d'émettre la requête s'il le devait
	if n := hits.Load(); n != 0 {
		t.Fatalf("le navigateur a contacté le serveur témoin %d fois (exfiltration)", n)
	}
}

// unfold déplie les sections repliées de la barre latérale (Skills, Outils).
const unfold = `(() => { document.querySelectorAll('.fold-btn[aria-expanded=false]').forEach((b) => b.click()); return true; })()`

// WEB-30, UI-66, UI-70 : dès le chargement, le panneau liste tous les outils proposés
// (cochés selon la session focus) et les skills ; un onglet ouvert ensuite coche les siens.
func TestSidebarListsToolsAndSkillsAtLoad(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	ctx, base := openUI(t, fake)
	postForm(t, base+"session/new", url.Values{"title": {"A"}})
	postForm(t, base+"tools", url.Values{"tool": {"list_dir"}}) // session focus : A
	postForm(t, base+"skills", url.Values{"skill": {"debugging"}})
	b := postForm(t, base+"session/new", url.Values{"title": {"B"}})["id"].(string)
	resp, err := http.Get(base + "session_state?id=" + b)
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		ActiveTools []string `json:"active_tools"`
	}
	json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	reload(t, ctx, base)
	waitJS(t, ctx, unfold, "sections dépliées")
	waitJS(t, ctx, fmt.Sprintf(`(() => { const rows = [...document.querySelectorAll('.tool-row')];
		const on = rows.filter((r) => r.querySelector('input').checked).length;
		const skills = [...document.querySelectorAll('.skill-row input:checked')].map((i) => i.getAttribute('aria-label'));
		return on === %d && rows.some((r) => r.textContent.includes('install_plugin'))
			&& skills.join() === 'code-review,debugging,security-review,trust-boundary'; })()`, len(st.ActiveTools)),
		"outils proposés (cochés selon B) et skills listés au chargement")
	waitJS(t, ctx, `(() => { const o = [...document.querySelectorAll('.session-open')].find((x) => x.querySelector('.session-title').textContent === 'A');
		if (!o) return false; o.click(); return true; })()`, "ouverture de A")
	waitJS(t, ctx, `(() => { const on = [...document.querySelectorAll('.tool-row input:checked')].map((i) => i.parentElement.textContent.trim());
		const skills = [...document.querySelectorAll('.skill-row input:checked')].map((i) => i.getAttribute('aria-label'));
		return on.join() === 'list_dir' && skills.join() === 'debugging'; })()`, "outils et skills actifs de A")
}

// WEB-48, UI-58 : « Gérer les modèles » montre l'id de chaque modèle, puis sa description.
func TestManageShowsModelIDs(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	ctx, _ := openUI(t, fake)
	clickText(t, ctx, "gérer")
	waitJS(t, ctx, `[...document.querySelectorAll('.list-row')].some((r) => r.querySelector('b')?.textContent === 'fake'
		&& r.textContent.includes('distant, fake-model'))`, "id du distant en gras, suivi de sa description")
}

// UI-61 : « + modèle d'un fournisseur… » du sélecteur ouvre la liste des modèles du
// fournisseur ; un clic crée le distant et l'utilise, sans passer par la configuration.
func TestPickModelFromProvider(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	ctx, _ := openUI(t, fake)
	waitJS(t, ctx, `(() => { const s = document.querySelector('.model-select'); const o = [...(s?.options || [])].find((o) => o.textContent.includes('fournisseur'));
		if (!o) return false; s.value = o.value; s.dispatchEvent(new Event('change', { bubbles: true })); return true; })()`, "entrée « fournisseur » du sélecteur")
	// Adresse libre : le faux serveur sert /v1/models ({"data":[{"id":"fake"}]}).
	waitJS(t, ctx, fmt.Sprintf(`(() => { const i = document.querySelector('.provider-pick input[placeholder^="https"]'); if (!i) return false;
		i.value = %q; i.dispatchEvent(new Event('input', { bubbles: true })); return true; })()`, fake.URL), "fenêtre du fournisseur, adresse libre")
	clickText(t, ctx, "Récupérer les modèles")
	waitJS(t, ctx, `(() => { const b = [...document.querySelectorAll('.model-pick')].find((b) => b.textContent === 'fake'); if (!b) return false;
		b.click(); return true; })()`, "modèle « fake » listé")
	// L'id « fake » est déjà un autre distant (fake-model) : le nouveau prend « fake-2 ».
	waitJS(t, ctx, `!document.querySelector('.provider-pick') && document.querySelector('.model-select')?.value === 'fake-2'`, "distant fake-2 créé et choisi")
}

// UI-61, WEB-49 : un fournisseur du catalogue montre ses modèles sans que sa clé parte ; la
// clé attend un accord (refuser ne crée rien), le modèle est essayé, puis un
// clic crée le distant avec le contexte, la vision et les prix de la fiche. Un fournisseur
// sans adresse la demande.
func TestPickModelFromCatalogue(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"acme": {"name": "Acme", "api": %q, "env": ["ACME_API_KEY"], "models": {
			"acme/gros": {"tool_call": true, "modalities": {"input": ["text", "image"], "output": ["text"]}, "limit": {"context": 262144}, "cost": {"input": 0.5, "output": 2}}}},
			"trous": {"name": "Trous", "api": "https://${COMPTE}.example/v1", "env": ["TROUS_API_KEY"], "models": {}}}`, fake.URL)
	}))
	defer src.Close()
	t.Setenv("LOOM_CATALOG_URL", src.URL)
	t.Setenv("ACME_API_KEY", "sk-acme")
	ctx, base := openUI(t, fake)
	choose := func(sel, text string) {
		t.Helper()
		waitJS(t, ctx, fmt.Sprintf(`(() => { const s = document.querySelector(%q); const o = [...(s?.options || [])].find((o) => o.textContent.includes(%q));
			if (!o) return false; s.value = o.value; s.dispatchEvent(new Event('change', { bubbles: true })); return true; })()`, sel, text), "choix « "+text+" »")
	}
	choose(".model-select", "fournisseur")
	// Un champ password ferait proposer au navigateur d'enregistrer la clé.
	waitJS(t, ctx, `(() => { const i = document.querySelector('.provider-pick input.secret'); return !!i && getComputedStyle(i).webkitTextSecurity === 'disc'
		&& !document.querySelector('input[type=password]'); })()`, "clé masquée sans type password")
	choose(".provider-select", "Trous")
	waitJS(t, ctx, `document.querySelector('.provider-pick input[placeholder^="https"]')?.value === 'https://${COMPTE}.example/v1'`, "adresse à trous éditable")
	choose(".provider-select", "Acme")
	waitJS(t, ctx, `(() => { const b = document.querySelector('.model-pick'); if (!b || !b.textContent.includes('262k ctx · vision · 0.5 / 2 $/M')) return false;
		b.click(); return true; })()`, "modèle et fiche du catalogue")
	waitJS(t, ctx, `!!document.querySelector('.key-confirm')?.textContent.includes('ACME_API_KEY') && document.querySelector('.key-confirm').textContent.includes('127.0.0.1')`, "confirmation : quelle clé, vers qui")
	clickText(t, ctx, "Annuler")
	waitJS(t, ctx, `!document.querySelector('.key-confirm') && document.querySelector('.provider-pick').textContent.includes('clé non envoyée')`, "refus : rien n'est envoyé")
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("%d requête(s) malgré le refus", n)
	}
	waitJS(t, ctx, `(document.querySelector('.model-pick').click(), true)`, "nouveau clic")
	waitJS(t, ctx, `(() => { const b = [...document.querySelectorAll('.key-confirm button')].find((b) => b.textContent.startsWith('Envoyer') && !b.disabled); if (!b) return false; b.click(); return true; })()`, "accord")
	waitJS(t, ctx, `!document.querySelector('.provider-pick') && document.querySelector('.model-select')?.value === 'acme-gros'`, "distant acme-gros créé et choisi")
	if r := fake.Requests(); len(r) != 1 || r[0].Header.Get("Authorization") != "Bearer sk-acme" {
		t.Fatalf("essai du modèle : %v", r)
	}
	resp, err := http.Get(base + "/models/config")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); !strings.Contains(string(b), `"context":262144`) || !strings.Contains(string(b), `"model":"acme/gros"`) {
		t.Fatalf("distant créé : %s", b)
	}
}

// UI-57, WEB-52 : le moniteur affiche la RAM (octets) et la VRAM (Mo) en Go, une décimale.
func TestMonitorShowsGigabytes(t *testing.T) {
	root, bin := t.TempDir(), buildBinary(t)
	// [server] bin : un fichier existant, sinon la machine est « à installer » ; port libre :
	// aucun serveur modèle n'y répond, rien n'est amorcé.
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf("[chat]\nweb_port = %d\n[server]\nport = %d\nbin = %q\n",
		freePort(t), freePort(t), filepath.ToSlash(bin)))
	writeFile(t, filepath.Join(root, "models", "local", "text", "ok", "model.toml"),
		"repo = \"org/ok\"\nfilename = \"ok.gguf\"\nn_layers = 4\nsize_mb = 1\ncontext = 8192\n") // calibré : aucun avertissement avant l'URL
	base := start(t, bin, root)
	postForm(t, base+"session/new", nil) // modèle local : moniteur affiché
	ctx := browse(t, base)
	waitJS(t, ctx, `(() => { const rows = [...document.querySelectorAll('.mon-row')].filter((r) => ['RAM', 'VRAM'].includes(r.firstElementChild.textContent));
		return rows.length > 0 && rows.every((r) => /^\d+\.\d\/\d+\.\d Go$/.test(r.lastElementChild.textContent)); })()`, "RAM et VRAM en Go")
	// Dessous, la place libre : une puce intégrée y ajoute la RAM qu'elle peut emprunter.
	gpu := func(shared bool, free int, under string) {
		waitJS(t, ctx, fmt.Sprintf(`(() => { const orig = window.__fetch ??= window.fetch; window.fetch = (u, i) => String(u).includes('/sysmon')
			? Promise.resolve(new Response(JSON.stringify({ cpu: 1, ram: { used: 2 ** 34, total: 2 ** 35 }, downloads: [],
				gpu: { name: 'X', util: 0, mem_used: 4096, mem_total: 8192, mem_free: %d, shared: %t } }), { status: 200 }))
			: orig(u, i); return true; })()`, free, shared), "moniteur simulé")
		waitJS(t, ctx, fmt.Sprintf(`(() => { const r = [...document.querySelectorAll('.mon-row')].find((r) => r.firstElementChild.textContent === 'VRAM');
			return r?.lastElementChild.textContent === '4.0/8.0 Go' && r.nextElementSibling.textContent === %q; })()`, under), under)
	}
	gpu(true, 40960, "40.0 Go libres avec la RAM")
	gpu(false, 4096, "4.0 Go libres")
}

// UI-26 : une réponse transférée s'affiche en Markdown rendu, CRLF compris ; un message
// tapé reste du texte brut.
func TestHandoffBubbleRendersMarkdown(t *testing.T) {
	var replies []fakellm.Reply
	for range 8 { // tours, titres : tout répond le même Markdown
		replies = append(replies, fakellm.Reply{Text: []string{"## Titre\r\n\r\n**gras** et `code`"}})
	}
	fake := fakellm.Start(replies...)
	defer fake.Close()
	ctx, base := openUI(t, fake)
	a := postForm(t, base+"session/new", url.Values{"title": {"A"}})["id"].(string)
	b := postForm(t, base+"session/new", url.Values{"title": {"B"}})["id"].(string)
	tabs, _ := json.Marshal([]string{a, b})
	waitJS(t, ctx, fmt.Sprintf(`localStorage.setItem('loomTabs', %q) || true`, tabs), "deux onglets mémorisés")
	reload(t, ctx, base) // B (focus) affiché, A ouvert en onglet
	send(t, ctx, "**tapé**")
	waitJS(t, ctx, `(() => { const u = document.querySelector('.user-msg'); return !!u && !u.querySelector('.md')
		&& u.querySelector('.user-text')?.textContent === '**tapé**'; })()`, "message tapé en texte brut")
	clickText(t, ctx, "→ envoyer")
	clickText(t, ctx, "Ouvrir")
	waitJS(t, ctx, `(() => { const u = [...document.querySelectorAll('.user-msg')].find((x) => x.textContent.includes('transféré depuis'));
		const md = u?.querySelector('.md');
		return !!md && md.querySelector('h2')?.textContent === 'Titre' && md.querySelector('strong')?.textContent === 'gras'
			&& !md.textContent.includes('##') && !md.innerHTML.includes('\r'); })()`, "bulle transférée en Markdown rendu")
}

// UI-27 : « ↩ repartir » relance le modèle sur le message, sans doublon ni passage par la
// saisie ; le fil rechargé est le même.
func TestForkRelaunchesInPlace(t *testing.T) {
	fake := fakellm.Start()
	fake.Next = func(int) fakellm.Reply { return fakellm.Reply{Text: []string{"réponse"}} }
	defer fake.Close()
	ctx, base := openUI(t, fake)
	const state = `(() => [...document.querySelectorAll('.user-text')].map((u) => u.textContent).join('|') + '#'
		+ document.querySelectorAll('.user-msg .fork').length + '#' + document.querySelector('textarea').value)()`
	send(t, ctx, "premier")
	waitJS(t, ctx, state+` === 'premier#1#'`, "premier tour fini")
	send(t, ctx, "second")
	waitJS(t, ctx, state+` === 'premier|second#2#'`, "second tour fini")
	turns := func() (n int) {
		for _, r := range fake.Requests() {
			if ms, _ := r.Body["messages"].([]any); len(ms) > 0 && strings.HasSuffix(fmt.Sprint(ms[len(ms)-1]), "content:premier role:user]") {
				n++
			}
		}
		return n
	}
	before := turns()
	clickText(t, ctx, "↩ repartir") // le premier message
	waitJS(t, ctx, state+` === 'premier#1#'`, "relance en place, saisie vide")
	if got := turns(); got != before+1 {
		t.Fatalf("le modèle devait être relancé une fois : %d puis %d", before, got)
	}
	reload(t, ctx, base)
	waitJS(t, ctx, state+` === 'premier#1#' && document.body.textContent.includes('réponse')`, "fil rechargé identique")
}
