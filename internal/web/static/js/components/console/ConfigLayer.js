// Onglets « Commun à tous les systèmes » et « Propre à cette machine » (UI-65, CFG-13).
import { html, useState } from '../../../vendor/preact-htm.js';
import { call, errorOf } from '../../lib/api.js';
import { secret } from '../../lib/secret.js';
import { Gate, useFlash, useLoad } from './common.js';

function Control({ p, save }) {
  const v = p.value;
  const common = { 'aria-label': p.label || p.key };
  if (p.type === 'bool') return html`<input type="checkbox" checked=${!!v} onChange=${(e) => save(e.target.checked)} ...${common} />`;
  if (p.type === 'select') {
    return html`<select value=${v ?? ''} onChange=${(e) => save(e.target.value)} ...${common}>
      ${(p.options || []).map((o) => html`<option value=${o}>${o}</option>`)}</select>`;
  }
  const kind = p.type === 'secret' ? secret() : { type: p.type === 'int' ? 'number' : 'text' };
  return html`<input ...${kind} value=${p.type === 'secret' ? '' : v ?? ''} placeholder=${v == null ? 'auto' : p.type === 'secret' && v ? '••••' : ''}
    onChange=${(e) => save(e.target.value)} ...${common} />`;
}

function Param({ p, machine, reload }) {
  const [msg, flash] = useFlash();
  const [err, setErr] = useState('');
  const save = async (value) => {
    const r = await call('/config/set', { method: 'POST', json: { section: p.section, key: p.key, value } });
    if (r.ok) { setErr(''); flash('✓'); p.value = value; p.source = r.data?.source || p.source; if (machine) reload(); } else setErr(errorOf(r));
  };
  const resetIt = async () => {
    const r = await call('/config/reset', { method: 'POST', json: { section: p.section, key: p.key } });
    if (r.ok) reload(); else setErr(errorOf(r));
  };
  const overridden = machine && p.source === 'systeme';
  return html`<div class=${'param' + (overridden ? ' overridden' : '')}>
    <span class="param-label">${p.label || p.key}
      ${p.help ? html`<span class="info" title=${p.help}>i</span>` : null}
      ${p.applies === 'restart' ? html`<span class="badge">redémarrage</span>` : null}</span>
    <span class="param-ctl"><${Control} p=${p} save=${save} />
      <span class="ok-mark">${msg}</span>
      ${overridden ? html`<button type="button" class="link" onClick=${resetIt}>réinitialiser</button>` : null}</span>
    ${err ? html`<span class="error-text small">${err}</span>` : null}
  </div>`;
}

export function ConfigLayer({ layer }) {
  const [state, reload] = useLoad('/config');
  return html`<${Gate} state=${state} route="GET /config">${(d) => (d.sections || []).map((s) => {
    const params = s.params.filter((p) => p.layer === layer);
    if (!params.length) return null;
    const basic = params.filter((p) => !p.advanced);
    const adv = params.filter((p) => p.advanced);
    const row = (p) => html`<${Param} key=${p.key} p=${p} machine=${layer === 'systeme'} reload=${reload} />`;
    return html`<div class="cfg-section"><h3>${s.label}</h3>${basic.map(row)}
      ${adv.length ? html`<details><summary>Réglages avancés (${adv.length})</summary>${adv.map(row)}</details>` : null}</div>`;
  })}<//>`;
}
