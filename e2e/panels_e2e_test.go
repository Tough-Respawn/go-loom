package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/chromedp/chromedp"
)

// panelState : ce que le serveur a gardé pour une session.
type panelState struct {
	ActiveTools    []string `json:"active_tools"`
	DisabledSkills []string `json:"disabled_skills"`
}

func readPanelState(t *testing.T, base, id string) panelState {
	t.Helper()
	resp, err := http.Get(base + "session_state?id=" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st panelState
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

func evalJS[T any](t *testing.T, ctx context.Context, js string) T {
	t.Helper()
	v, err := chromedp.Run(ctx, chromedp.Evaluate[T](js))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// waitState attend que l'état serveur de la session satisfasse ok, 5 s au plus.
func waitState(t *testing.T, base, id string, ok func(panelState) bool) panelState {
	t.Helper()
	var st panelState
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if st = readPanelState(t, base, id); ok(st) {
			return st
		}
	}
	return st
}

// TestToolAndSkillCheckboxesInBrowser : un vrai clic sur une case du panneau Outils,
// puis du panneau Skills, et ce que le serveur a gardé. Vécu le 2026-12-18 : décocher
// un outil les retirait tous (28 -> 0) pendant que la page en affichait encore 27.
func TestToolAndSkillCheckboxesInBrowser(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	ctx, base := openUI(t, fake)
	id := postForm(t, base+"session/new", url.Values{"title": {"cases"}})["id"].(string)
	reload(t, ctx, base)
	waitJS(t, ctx, unfold, "sections dépliées")
	waitJS(t, ctx, `document.querySelectorAll('.tool-row input:checked').length > 2`, "outils cochés affichés")
	const checkedTools = `document.querySelectorAll('.tool-row input:checked').length`
	before := readPanelState(t, base, id)

	// Décocher un outil ne retire que lui.
	tool := evalJS[string](t, ctx, `(() => { const i = document.querySelector('.tool-row input:checked'); i.click(); return i.parentElement.querySelector('.mono').textContent; })()`)
	if !slices.Contains(before.ActiveTools, tool) {
		t.Fatalf("case cliquée %q : pas un outil actif de la session %v", tool, before.ActiveTools)
	}
	after := waitState(t, base, id, func(s panelState) bool { return len(s.ActiveTools) != len(before.ActiveTools) })
	if len(after.ActiveTools) != len(before.ActiveTools)-1 || slices.Contains(after.ActiveTools, tool) {
		t.Fatalf("après avoir décoché %q : %d outils actifs côté serveur, %d attendus", tool, len(after.ActiveTools), len(before.ActiveTools)-1)
	}
	reload(t, ctx, base)
	waitJS(t, ctx, unfold, "sections dépliées")
	waitJS(t, ctx, checkedTools+` > 2`, "outils cochés affichés")
	if n := evalJS[int](t, ctx, checkedTools); n != len(before.ActiveTools)-1 {
		t.Fatalf("après rechargement, la page affiche %d outils cochés, %d attendus", n, len(before.ActiveTools)-1)
	}

	// Le recocher le rend à la session : c'est ainsi qu'un outil ajouté à go-loom s'active
	// dans une session ouverte avant lui.
	evalJS[bool](t, ctx, `(() => { const row = [...document.querySelectorAll('.tool-row')].find((r) => r.querySelector('.mono').textContent === '`+tool+`'); const i = row.querySelector('input'); i.click(); return i.checked; })()`)
	back := waitState(t, base, id, func(s panelState) bool { return slices.Contains(s.ActiveTools, tool) })
	if len(back.ActiveTools) != len(before.ActiveTools) || !slices.Contains(back.ActiveTools, tool) {
		t.Fatalf("après avoir recoché %q : %v", tool, back.ActiveTools)
	}

	// Décocher un skill ne désactive que lui.
	skills := evalJS[int](t, ctx, `document.querySelectorAll('.skill-row input:checked').length`)
	if skills < 2 {
		t.Fatalf("%d skill(s) coché(s) : il en faut deux pour distinguer « un » de « tous »", skills)
	}
	skill := evalJS[string](t, ctx, `(() => { const i = document.querySelector('.skill-row input:checked'); i.click(); return i.getAttribute('aria-label'); })()`)
	sk := waitState(t, base, id, func(s panelState) bool { return len(s.DisabledSkills) != len(before.DisabledSkills) })
	if len(sk.DisabledSkills) != len(before.DisabledSkills)+1 {
		t.Fatalf("après avoir décoché le skill %q : désactivés côté serveur %v", skill, sk.DisabledSkills)
	}
}
