// Liste des sessions : ouverture, suppression confirmée en ligne, multi-sélection
// (UI-71 à UI-73).
import { html, useEffect, useState } from '../../vendor/preact-htm.js';
import { fullDate, relTime } from '../lib/format.js';
import { Icon } from '../lib/icons.js';
import { deleteSession, openSession } from '../state/sessions.js';
import { emit, S } from '../state/store.js';

function useMinute() {
  const [, set] = useState(0);
  useEffect(() => {
    const id = setInterval(() => set((n) => n + 1), 60000);
    return () => clearInterval(id);
  }, []);
}

function Row({ r }) {
  const confirming = S.confirm === 'session:' + r.id;
  const selected = S.selection.has(r.id);
  const click = (e) => {
    if (e.ctrlKey || e.metaKey) {
      if (selected) S.selection.delete(r.id);
      else S.selection.add(r.id);
      emit();
      return;
    }
    S.selection.clear();
    openSession(r.id);
  };
  return html`<li class=${'session' + (r.id === S.focus ? ' current' : '') + (selected ? ' selected' : '') + (confirming ? ' confirming' : '')}
      title=${`${r.workspace || ''} · ${r.model || 'modèle par défaut'}`}>
    <button type="button" class="session-open" onClick=${click}>
      <span class=${'kind-dot kind-' + (r.kind || 'local')} />
      <span class="session-title">${r.title || 'Session'}</span>
      <span class="session-time" title=${fullDate(r.updated_at)}>${relTime(r.updated_at)}</span>
    </button>
    <button type="button" class="session-del" title="Supprimer cette session" aria-label="Supprimer cette session"
      onClick=${() => { S.confirm = 'session:' + r.id; emit(); }}><${Icon} name="x" /></button>
    ${confirming ? html`<div class="confirm-pop" data-confirm>
      <span>Supprimer cette session ?</span>
      <button type="button" class="btn danger" onClick=${() => { S.confirm = null; deleteSession(r.id); }}>Supprimer</button>
      <button type="button" class="btn ghost" onClick=${() => { S.confirm = null; emit(); }}>Annuler</button>
    </div>` : null}
  </li>`;
}

export function SessionList() {
  useMinute();
  const n = S.selection.size;
  const removeSelected = async () => {
    for (const sid of [...S.selection]) await deleteSession(sid);
    S.selection.clear();
    emit();
  };
  return html`<div class="session-list">
    ${n ? html`<div class="selbar"><span>${n} ${n > 1 ? 'sélectionnées' : 'sélectionnée'}</span>
      <button type="button" class="btn-mini danger" onClick=${removeSelected}>supprimer</button>
      <button type="button" class="btn-mini" onClick=${() => { S.selection.clear(); emit(); }}>annuler</button></div>` : null}
    <ul>${S.sessions.map((r) => html`<${Row} key=${r.id} r=${r} />`)}</ul>
    ${S.sessions.length ? null : html`<p class="muted small">Aucune session.</p>`}
  </div>`;
}
