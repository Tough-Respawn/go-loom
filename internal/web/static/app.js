// Point d'entrée de l'interface : disposition, raccourcis globaux, collage d'images.
// Preact + htm sans étape de build, bibliothèques vendorées (aucun CDN).
import { html, render } from './vendor/preact-htm.js';
import { call } from './js/lib/api.js';
import { addImages } from './js/components/Composer.js';
import { Console } from './js/components/console/Console.js';
import { Header } from './js/components/Header.js';
import { Menu, Shortcuts, Toasts } from './js/components/Overlays.js';
import { KeyConfirm, ProviderPick } from './js/components/ProviderModels.js';
import { focusPane } from './js/components/Pane.js';
import { Panes } from './js/components/Panes.js';
import { Sidebar } from './js/components/Sidebar.js';
import { SkillDrawer } from './js/components/SkillDrawer.js';
import { TabBar } from './js/components/TabBar.js';
import { UpdateBanner } from './js/components/UpdateBanner.js';
import { panes, restore } from './js/state/layout.js';
import { activate, loadModels, openParallel, singleView } from './js/state/sessions.js';
import { emit, focusedTab, INIT, load, S, tabFor, useStore } from './js/state/store.js';

function App() {
  useStore();
  return html`<div class="app">
    <${Sidebar} />
    <div class="main">
      <${UpdateBanner} />
      <${Header} />
      <${TabBar} />
      <${Panes} />
    </div>
    ${S.sidebar ? html`<div class="scrim" onClick=${() => { S.sidebar = false; emit(); }} />` : null}
    <${Toasts} />
    <${Menu} />
    ${S.modal === 'keys' ? html`<${Shortcuts} />` : null}
    ${S.modal === 'console' ? html`<${Console} />` : null}
    ${S.modal === 'provider' ? html`<${ProviderPick} />` : null}
    ${S.keyConfirm ? html`<${KeyConfirm} key=${S.keyConfirm.base_url + S.keyConfirm.key_env} />` : null}
    ${S.drawer ? html`<${SkillDrawer} key=${S.drawer.name || 'new'} />` : null}
  </div>`;
}

// Disposition au chargement : onglets et vue partagée mémorisés, sinon la session focus.
function restoreLayout() {
  const known = new Set(S.sessions.map((r) => r.id));
  const tabs = (load('loomTabs') || []).filter((sid) => known.has(sid));
  const tree = restore(load('loomPanes'), known);
  const active = known.has(INIT.active_session) ? INIT.active_session : '';
  if (tree) {
    S.tree = tree;
    const shownIds = panes().map((p) => p.sid);
    S.order = [...new Set([...tabs, ...shownIds])];
    S.focus = shownIds.includes(active) ? active : shownIds[0];
  } else {
    S.order = tabs;
    const first = active || tabs[tabs.length - 1] || null;
    S.tree = { sid: first };
    S.focus = first;
    if (first && !S.order.includes(first)) S.order.push(first);
  }
  for (const sid of S.order) tabFor(sid);
  // Outils et skills de la session focus connus dès le premier rendu, avant /session_state.
  const focusTab = S.tabs.get(active);
  if (focusTab) Object.assign(focusTab, { activeTools: INIT.active_tools || [], disabledSkills: (INIT.skills || []).filter((s) => !s.enabled).map((s) => s.name) });
  if (S.focus && S.focus !== INIT.active_session) activate(S.focus);
}

// Échap ferme le calque du dessus, un seul à la fois (À ne pas reproduire : huit
// écouteurs qui fermaient tout).
function closeTop() {
  if (S.keyConfirm) S.keyConfirm.resolve(false);
  else if (S.menu) S.menu = null;
  else if (S.modal) S.modal = null;
  else if (S.drawer) S.drawer = null;
  else if (S.popover) S.popover = null;
  else if (S.confirm) S.confirm = null;
  else if (S.selection.size) S.selection.clear();
  else if (S.sidebar) S.sidebar = false;
  else return false;
  emit();
  return true;
}

const typing = (el) => el && (el.tagName === 'TEXTAREA' || el.tagName === 'INPUT' || el.tagName === 'SELECT' || el.isContentEditable);

addEventListener('keydown', (e) => {
  const slash = e.code === 'Backslash' || e.code === 'IntlBackslash';
  if (e.ctrlKey && slash) {
    e.preventDefault();
    if (e.shiftKey) singleView();
    else openParallel();
    return;
  }
  if (e.altKey && !e.ctrlKey && /^Digit[1-4]$/.test(e.code)) { // Ctrl+Alt = AltGr sous Windows
    const p = panes()[Number(e.code.slice(5)) - 1];
    if (!p?.sid) return;
    e.preventDefault();
    focusPane(p.sid);
    tabFor(p.sid).focusInput = true;
    emit();
    return;
  }
  if (e.key === 'Escape' && closeTop()) {
    e.preventDefault();
    return;
  }
  if (e.key === '?' && !typing(e.target) && !S.modal) {
    e.preventDefault();
    S.modal = 'keys';
    emit();
  }
});

// Un collage d'images n'importe où dans la page les joint au panneau focalisé (UI-44).
addEventListener('paste', (e) => {
  const files = [...(e.clipboardData?.files || [])].filter((f) => f.type.startsWith('image/'));
  const tab = focusedTab();
  if (!files.length || !tab) return;
  e.preventDefault();
  addImages(tab, files);
});

// Une confirmation en ligne se ferme par un clic ailleurs (UI-69, UI-72).
addEventListener('pointerdown', (e) => {
  if (S.confirm && !e.target.closest('[data-confirm]')) {
    S.confirm = null;
    emit();
  }
}, true);

document.addEventListener('mathjax-ready', () => { S.mathVersion += 1; emit(); });

restoreLayout();
render(html`<${App} />`, document.getElementById('app'));
loadModels();
call('/config/effective').then((r) => { if (r.ok && r.data) { S.permission = r.data.permission_mode || ''; emit(); } });
