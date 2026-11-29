// Barre d'en-tête : dossier de travail, métriques du tour, consommation, jauge de
// contexte et compaction (UI-50 à UI-53, UI-79).
import { html, useRef, useState } from '../../vendor/preact-htm.js';
import { call } from '../lib/api.js';
import { tokens } from '../lib/format.js';
import { Icon } from '../lib/icons.js';
import { compact } from '../state/chat.js';
import { setWorkspace } from '../state/sessions.js';
import { emit, focusedTab, S, store } from '../state/store.js';

const SOURCES = { provider: 'lue du provider', local: 'allouée localement', config: 'déclarée' };

function Workdir({ tab }) {
  const [edit, setEdit] = useState(false);
  const [bad, setBad] = useState(false);
  const input = useRef();
  const path = tab?.workspace || S.workspace || '';
  const fail = () => { setBad(true); setTimeout(() => setBad(false), 1500); };
  const apply = async (value) => {
    setEdit(false);
    if (!tab || !value || value === path) return;
    if (await setWorkspace(tab, value)) store('loomWorkdir', value);
    else fail();
  };
  const pick = async () => {
    if (!tab) return;
    const r = await call('/pick-folder', { method: 'POST' });
    if (r.missing || r.data?.error) {
      setEdit(true); // pas de sélecteur natif : saisie du chemin
      setTimeout(() => input.current?.focus(), 0);
      return;
    }
    if (r.data?.path) apply(r.data.path);
  };
  return html`<div class=${'chip workdir' + (bad ? ' bad' : '')} title="Dossier de travail">
    <${Icon} name="folder" />
    ${edit ? html`<input ref=${input} class="mono" value=${path} aria-label="Dossier de travail"
        onKeyDown=${(e) => { if (e.key === 'Enter') apply(e.target.value.trim()); if (e.key === 'Escape') { e.stopPropagation(); setEdit(false); } }}
        onBlur=${(e) => apply(e.target.value.trim())} />`
      : html`<button type="button" class="path mono" title=${path + ' (cliquer pour saisir un chemin)'} onClick=${() => { setEdit(true); setTimeout(() => input.current?.select(), 0); }}>${path || 'aucun dossier'}</button>`}
    <button type="button" class="btn-mini" onClick=${pick} disabled=${!tab}>choisir</button>
    ${tab?.localOnly ? html`<span class="badge private" title="Session privée : rien ne quitte la machine">privée</span>` : null}
  </div>`;
}

function Metrics({ m }) {
  if (!m) return null;
  const rate = m.tokS ? ` · ${m.tokS} tok/s` : '';
  return html`<span class=${'chip metrics mono' + (m.live ? ' live' : '')} title="Tokens: ↑ prompt, ↓ génération">
    <span class="pulse-dot" />↑ ${m.sent} · ↓ ${m.recv}${rate}</span>`;
}

function Usage({ t }) {
  if (!t || (!t.api_calls && !t.tokens_in && !t.tokens_out)) return null;
  const tip = `Entrée : ${t.tokens_in} tokens (cache ${t.cache_pct ?? 0} %)\nSortie : ${t.tokens_out} tokens\nAppels : ${t.api_calls}\n`
    + 'Une API refacture tout le contexte en entrée à chaque appel d\'outil.';
  return html`<span class="chip usage mono" title=${tip}>Σ ${tokens((t.tokens_in || 0) + (t.tokens_out || 0))} tok</span>`;
}

function Gauge({ tab }) {
  const [label, setLabel] = useState('compacter');
  const t = tab?.totals;
  if (!t?.context_window || !t?.context_tokens) return null;
  const pct = Math.min(100, Math.round((t.context_tokens / t.context_window) * 100));
  const level = pct >= 85 ? 'red' : pct >= 70 ? 'yellow' : '';
  const tip = `Fenêtre de contexte : ${t.context_tokens} / ${t.context_window} tokens (${pct}%)\nFenêtre ${SOURCES[t.context_source] || 'déclarée'}\n`
    + 'Au-delà de 85 % environ, les anciens résultats d\'outils sont allégés (microcompaction).';
  const run = async () => {
    setLabel('…');
    const out = await compact(tab);
    setLabel(out);
    setTimeout(() => setLabel('compacter'), out.startsWith('✓') ? 1800 : 3000);
  };
  return html`<span class=${'gauge ' + level} title=${tip}>
    <span class="bar"><span class="fill" style=${{ width: pct + '%' }} /></span><span class="mono">${pct}%</span>
    ${pct >= 70 ? html`<button type="button" class="btn-mini" onClick=${run} disabled=${label === '…'}>${label}</button>` : null}
  </span>`;
}

export function Header() {
  const tab = focusedTab();
  return html`<header class="topbar">
    <button type="button" class="icon-btn burger" aria-label="Barre latérale" onClick=${() => { S.sidebar = !S.sidebar; emit(); }}>☰</button>
    <${Workdir} tab=${tab} />
    <${Metrics} m=${tab?.metrics} />
    <span class="grow" />
    <${Usage} t=${tab?.totals} />
    <${Gauge} tab=${tab} />
  </header>`;
}
