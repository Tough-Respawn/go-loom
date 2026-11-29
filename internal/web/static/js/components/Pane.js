// Panneau de conversation : bandeau, fil, navigateur de prompts, ligne d'activité et
// saisie (UI-16 à UI-19, UI-24, UI-40, UI-41).
import { html, useEffect, useLayoutEffect, useRef, useState } from '../../vendor/preact-htm.js';
import { Icon } from '../lib/icons.js';
import { drop, panes, removePane } from '../state/layout.js';
import { focusChanged, hydrate } from '../state/sessions.js';
import { emit, S, tabFor } from '../state/store.js';
import { Composer } from './Composer.js';
import { tabMenu } from './Overlays.js';
import { EmptyState, Thread } from './Thread.js';

const GHOST = { sid: null, blocks: [], draft: '', images: [], history: [], hist: -1, streaming: false, pin: true };
export const DRAG = 'application/x-loom-sid';

export function focusPane(sid) {
  if (S.focus === sid) return;
  S.focus = sid;
  focusChanged();
  emit();
}

function zoneOf(e, el) {
  const r = el.getBoundingClientRect();
  const x = (e.clientX - r.left) / r.width;
  const y = (e.clientY - r.top) / r.height;
  if (x >= 0.3 && x <= 0.7 && y >= 0.3 && y <= 0.7) return 'center';
  const d = { left: x, right: 1 - x, top: y, bottom: 1 - y };
  return Object.keys(d).reduce((a, b) => (d[a] <= d[b] ? a : b));
}

function useTick(on, ms) {
  const [, set] = useState(0);
  useEffect(() => {
    if (!on) return undefined;
    const id = setInterval(() => set((n) => n + 1), ms);
    return () => clearInterval(id);
  }, [on, ms]);
}

function Activity({ tab }) {
  useTick(tab.streaming, 500);
  if (!tab.streaming || Date.now() - tab.lastEventAt < 2500) return null;
  const secs = Math.round((Date.now() - tab.startedAt) / 1000);
  const label = tab.status
    || (tab.firstToken ? 'le modèle travaille'
      : S.machine?.loading ? `chargement du modèle · ${secs} s` : `préparation du contexte (prefill) · ${secs} s`);
  return html`<div class="activity"><span class="pulse-dot" />${label}<span class="dots" /></div>`;
}

function PromptNav({ tab, scroller }) {
  const users = tab.blocks.filter((b) => b.kind === 'user');
  if (users.length < 2) return null;
  const go = (i) => {
    const el = scroller.current?.querySelector(`#u-${tab.sid}-${i}`);
    if (!el) return;
    el.scrollIntoView({ behavior: 'smooth', block: 'center' });
    el.classList.add('flash');
    setTimeout(() => el.classList.remove('flash'), 900);
  };
  return html`<nav class="prompt-nav" aria-label="Messages de la conversation">
    ${users.map((u, i) => html`<button type="button" class="pn-item" onClick=${() => go(i)}><span class="pn-dot" /><span class="pn-text">${u.text}</span></button>`)}
  </nav>`;
}

export function Pane({ sid }) {
  const tab = sid ? tabFor(sid) : GHOST;
  const scroller = useRef();
  const root = useRef();
  const [width, setWidth] = useState(800);
  const many = panes().length > 1;
  const focused = S.focus === sid;

  useEffect(() => { if (sid) hydrate(tab); }, [sid]);
  useEffect(() => {
    const ro = new ResizeObserver(([e]) => setWidth(e.contentRect.width));
    ro.observe(root.current);
    return () => ro.disconnect();
  }, []);
  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && tab.pin) el.scrollTop = el.scrollHeight;
  });

  const over = (e) => {
    if (!e.dataTransfer.types.includes(DRAG)) return;
    e.preventDefault();
    const zone = zoneOf(e, root.current);
    if (S.drop?.sid !== sid || S.drop?.zone !== zone) {
      S.drop = { sid, zone };
      emit();
    }
  };
  const dropped = (e) => {
    const src = e.dataTransfer.getData(DRAG);
    if (!src) return;
    e.preventDefault();
    const zone = S.drop?.zone || 'center';
    S.drop = null;
    if (sid) drop(sid, zone, src);
    focusChanged();
    emit();
  };
  const leave = (e) => {
    if (!root.current.contains(e.relatedTarget) && S.drop?.sid === sid) {
      S.drop = null;
      emit();
    }
  };
  const fullscreen = () => { S.full = S.full === sid ? null : sid; emit(); };

  return html`<section ref=${root} class=${'pane kind-' + (tab.kind || 'local') + (focused && many ? ' focused' : '') + (many ? ' many' : '')}
      onPointerDown=${(e) => !e.target.closest('.no-focus') && sid && focusPane(sid)} onFocusIn=${(e) => !e.target.closest('.no-focus') && sid && focusPane(sid)}
      onDragOver=${over} onDrop=${dropped} onDragLeave=${leave}>
    ${many && sid ? html`<header class="pane-head" draggable="true" onDragStart=${(e) => { e.dataTransfer.setData(DRAG, sid); e.dataTransfer.effectAllowed = 'move'; }}
        onDblClick=${(e) => !e.target.closest('button') && fullscreen()} onContextMenu=${(e) => { e.preventDefault(); tabMenu(sid, e.clientX, e.clientY); }}>
      <span class=${'gen-dot' + (tab.streaming ? ' on' : '')} />
      <span class="pane-title">${tab.title}</span>
      <button type="button" class="icon-btn" title="Basculer plein écran (ou double-clic sur le bandeau)" onClick=${fullscreen}><${Icon} name="expand" /></button>
      <button type="button" class="icon-btn" title="Fermer le panneau (l'onglet et la session restent)" onClick=${() => { removePane(sid); focusChanged(); emit(); }}><${Icon} name="x" /></button>
    </header>` : null}
    <div class="scroller" ref=${scroller} onScroll=${(e) => { const el = e.currentTarget; tab.pin = el.scrollTop + el.clientHeight >= el.scrollHeight - 120; }}>
      <div class="column">
        ${tab.blocks.length || tab.loading ? html`<${Thread} tab=${tab} />` : html`<${EmptyState} tab=${tab} />`}
      </div>
    </div>
    ${!many ? html`<${PromptNav} tab=${tab} scroller=${scroller} />` : null}
    <div class="column bottom">
      <${Activity} tab=${tab} />
      <${Composer} tab=${tab} sid=${sid} focused=${focused || !many} width=${width} />
    </div>
    ${S.drop?.sid === sid ? html`<div class=${'drop-zone ' + S.drop.zone} />` : null}
  </section>`;
}
