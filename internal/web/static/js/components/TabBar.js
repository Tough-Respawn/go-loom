// Barre d'onglets (UI-08 à UI-11) ; toujours affichée pour garder « + » et « ? ».
import { html, useRef } from '../../vendor/preact-htm.js';
import { Icon } from '../lib/icons.js';
import { shown } from '../state/layout.js';
import { closeTab, importSession, newSession, openSession } from '../state/sessions.js';
import { emit, S, tabFor } from '../state/store.js';
import { tabMenu } from './Overlays.js';
import { DRAG } from './Pane.js';

export function ImportInput({ inputRef }) {
  return html`<input type="file" accept=".zip,application/zip" hidden ref=${inputRef}
    onChange=${(e) => { const f = e.target.files[0]; e.target.value = ''; if (f) importSession(f); }} />`;
}

export function TabBar() {
  const file = useRef();
  return html`<div class="tabbar" role="tablist">
    <div class="tabs">
      ${S.order.map((sid) => {
        const t = tabFor(sid);
        const cls = ['tab', 'kind-' + t.kind, sid === S.focus ? 'focused' : '', sid !== S.focus && shown(sid) ? 'visible' : ''].join(' ');
        return html`<div key=${sid} class=${cls} role="tab" aria-selected=${sid === S.focus} draggable="true"
            title=${`${t.title} : ${t.model || 'modèle par défaut'}`}
            onClick=${() => openSession(sid)} onContextMenu=${(e) => { e.preventDefault(); tabMenu(sid, e.clientX, e.clientY); }}
            onDragStart=${(e) => { e.dataTransfer.setData(DRAG, sid); e.dataTransfer.effectAllowed = 'move'; }}>
          <span class=${'gen-dot' + (t.streaming ? ' on' : '')} />
          <span class="tab-title">${t.title}</span>
          <button type="button" class="tab-close" title="Fermer l'onglet (la session reste dans la sidebar)" aria-label="Fermer l'onglet"
            onClick=${(e) => { e.stopPropagation(); closeTab(sid); }}><${Icon} name="x" /></button>
        </div>`;
      })}
    </div>
    <button type="button" class="tab-btn" title="Nouvelle session (clic droit : importer une conversation .zip)" aria-label="Nouvelle session"
      onClick=${newSession} onContextMenu=${(e) => { e.preventDefault(); file.current.click(); }}>+</button>
    <button type="button" class="tab-btn" title="Raccourcis clavier" aria-label="Raccourcis clavier" onClick=${() => { S.modal = 'keys'; emit(); }}>?</button>
    <${ImportInput} inputRef=${file} />
  </div>`;
}
