// Calques : toasts (UI-05), menu contextuel (UI-11, UI-26), aide des raccourcis (UI-81).
import { html, useEffect, useLayoutEffect, useRef } from '../../vendor/preact-htm.js';
import { Icon } from '../lib/icons.js';
import { panes, MAX_PANES } from '../state/layout.js';
import { openParallel, singleView } from '../state/sessions.js';
import { dismiss, emit, INIT, S, toast } from '../state/store.js';

export function Toasts() {
  return html`<div class="toasts" role="status" aria-live="polite">
    ${S.toasts.map((t) => html`<div key=${t.id} class=${'toast' + (t.leaving ? ' leaving' : '')}>
      <span>${t.text}</span>
      ${t.actions.map((a) => html`<button type="button" class="btn-mini" onClick=${() => { dismiss(t.id); a.run(); }}>${a.label}</button>`)}
    </div>`)}
  </div>`;
}

export function Menu() {
  const ref = useRef();
  const m = S.menu;
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const r = el.getBoundingClientRect();
    el.style.left = Math.max(6, Math.min(m.x, innerWidth - r.width - 6)) + 'px';
    el.style.top = Math.max(6, Math.min(m.y, innerHeight - r.height - 6)) + 'px';
  });
  useEffect(() => {
    if (!m) return undefined;
    const close = (e) => { if (!ref.current?.contains(e.target)) { S.menu = null; emit(); } };
    addEventListener('pointerdown', close, true);
    return () => removeEventListener('pointerdown', close, true);
  }, [m]);
  if (!m) return null;
  const run = (it) => { S.menu = null; emit(); it.run(); };
  return html`<div class="menu" ref=${ref} role="menu">
    ${m.items.map((it) => (it.sep ? html`<div class="menu-sep" />`
      : it.text ? html`<div class="menu-text mono" title=${it.title}>${it.text}</div>`
        : html`<button type="button" role="menuitem" class=${'menu-item' + (it.active ? ' active' : '')} disabled=${it.disabled}
            onClick=${() => run(it)}>${it.label}${it.sub ? html`<span class="muted"> · ${it.sub}</span>` : null}</button>`))}
  </div>`;
}

function download(url) {
  const a = document.createElement('a');
  a.href = url;
  a.download = '';
  document.body.append(a);
  a.click();
  a.remove();
}

// tabMenu : actions sur une session, au curseur (UI-11, UI-75).
export function tabMenu(sid, x, y) {
  const root = INIT.sessions_root || '';
  const path = root ? root + (root.includes('\\') ? '\\' : '/') + sid : sid;
  const n = panes().length;
  S.menu = {
    x, y, items: [
      { label: 'Ouvrir en parallèle', disabled: n >= MAX_PANES, run: () => openParallel(sid) },
      { sep: true },
      { label: 'Remettre en vue simple', disabled: n <= 1, run: singleView },
      { sep: true },
      { text: path, title: 'Dossier réel de la session (session.json, timeline.jsonl, debug.log)' },
      { label: 'Copier le chemin de la session', run: () => navigator.clipboard.writeText(path).then(() => toast('chemin copié'), () => toast('copie impossible')) },
      { label: 'Exporter la conversation (.zip)', run: () => download(`/session/${sid}/export`) },
      { label: 'Télécharger le journal des outils (.md)', run: () => download(`/session/${sid}/journal`) },
    ],
  };
  emit();
}

const KEYS = [
  ['Vues', [['Scinder la vue', ['Ctrl', '\\']], ['Revenir à une vue', ['Ctrl', 'Shift', '\\']], ['Focaliser un panneau', ['Alt', '1…4']],
    ['Bandeau : plein écran', ['double-clic']]]],
  ['Composer', [['Envoyer', ['Entrée']], ['Nouvelle ligne', ['Shift', 'Entrée']], ['Parcourir l\'historique', ['↑', '↓']],
    ['Valider la palette', ['Tab ou Entrée']]]],
  ['Fermer', [['Menu, palette ou fenêtre', ['Échap']], ['Sélectionner des sessions', ['Ctrl', 'clic']], ['Vider la sélection', ['Échap']],
    ['Cette aide', ['?']]]],
];

export function Shortcuts() {
  const close = useRef();
  useEffect(() => {
    const prev = document.activeElement;
    close.current?.focus();
    return () => prev?.focus?.();
  }, []);
  const shut = () => { S.modal = null; emit(); };
  return html`<div class="overlay" onClick=${(e) => e.target === e.currentTarget && shut()}>
    <div class="modal keys" role="dialog" aria-modal="true" aria-label="Raccourcis clavier">
      <div class="modal-head"><h2>Raccourcis clavier</h2>
        <button type="button" class="icon-btn" ref=${close} title="Fermer les raccourcis clavier" aria-label="Fermer les raccourcis clavier" onClick=${shut}><${Icon} name="x" /></button></div>
      <div class="keys-groups">${KEYS.map(([title, rows]) => html`<div class="keys-group"><h3>${title}</h3>
        ${rows.map(([label, chord]) => html`<div class="keys-row"><span>${label}</span>
          <span class="chord">${chord.map((k, i) => html`${i ? html`<i>+</i>` : null}<kbd>${k}</kbd>`)}</span></div>`)}</div>`)}</div>
    </div>
  </div>`;
}
