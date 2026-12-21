// Onglets « Modèles locaux » (UI-62) et « Modèles distants » (UI-61).
import { html, useState } from '../../../vendor/preact-htm.js';
import { call, errorOf } from '../../lib/api.js';
import { loadModels } from '../../state/sessions.js';
import { ProviderModels, slug } from '../ProviderModels.js';
import { Gate, useFlash, useLoad } from './common.js';

function LocalCard({ m }) {
  const [msg, flash] = useFlash();
  const [err, setErr] = useState('');
  const set = async (key, value) => {
    const r = await call('/models/local/set', { method: 'POST', json: { id: m.id, key, value } });
    if (r.ok) { setErr(''); flash('enregistré'); } else setErr(errorOf(r));
  };
  const num = (key, label, help) => html`<label class="field"><span>${label}</span>
    <input type="number" value=${m[key] ?? ''} placeholder=${help || ''} onChange=${(e) => set(key, e.target.value === '' ? null : e.target.value)} /></label>`;
  const facts = [m.file || m.filename, m.size_gb ? `${m.size_gb} Go` : '', m.repo, m.layers ? `${m.layers} couches` : '', m.vision ? 'vision' : ''].filter(Boolean);
  return html`<div class="card">
    <div class="card-head"><b>${m.id}</b><span class="badge">local</span><span class="ok-mark">${msg}</span></div>
    <div class="muted small mono">${facts.join(' · ')}</div>
    <div class="fields">${num('context', 'Contexte (tokens)')}${num('n_gpu_layers', 'Couches sur GPU', 'auto')}${num('n_cpu_moe', 'Experts MoE en RAM (n)')}
      <label class="check"><input type="checkbox" checked=${!!m.cpu_moe} onChange=${(e) => set('cpu_moe', e.target.checked)} /> Tous les experts en RAM (cpu_moe)</label></div>
    ${err ? html`<p class="error-text small">${err}</p>` : null}
  </div>`;
}

export function LocalModels() {
  const [state] = useLoad('/models/local');
  return html`<${Gate} state=${state} route="GET /models/local">${(d) => (d.models?.length
    ? d.models.map((m) => html`<${LocalCard} key=${m.id} m=${m} />`)
    : html`<p class="muted">aucun modèle local découvert</p>`)}<//>`;
}

const EMPTY = { id: '', base_url: '', model: '', api_key: '', context: '', vision: false };

function RemoteForm({ initial, editing, done }) {
  const [f, setF] = useState(initial);
  const [status, setStatus] = useState('');
  const field = (k) => (e) => setF({ ...f, [k]: e.target.type === 'checkbox' ? e.target.checked : e.target.value });
  // id déduit du modèle choisi, tant que l'utilisateur ne l'a pas écrit lui-même
  const pick = (model, info, provider) => setF({ ...f, model, provider, id: editing || (f.id && f.id !== slug(f.model)) ? f.id : slug(model),
    ...(info ? { context: info.context || '', vision: !!info.vision } : {}) });
  const body = () => {
    const b = { id: f.id.trim(), base_url: f.base_url.trim(), model: f.model.trim(), vision: f.vision, provider: f.provider };
    if (f.api_key) b.api_key = f.api_key;
    if (f.context) b.context = Number(f.context);
    return b;
  };
  const test = async () => {
    if (!f.base_url.trim() || !f.model.trim()) return setStatus('base_url et modèle requis');
    setStatus('test en cours…');
    const r = await call('/models/remote/test', { method: 'POST', json: body() });
    return setStatus(r.data?.ok ? 'connexion OK' : 'échec : ' + (r.data?.message || errorOf(r)));
  };
  const save = async () => {
    if (!f.id.trim() || !f.base_url.trim() || !f.model.trim()) return setStatus('id, base_url et modèle requis');
    setStatus('enregistrement…');
    const r = await call('/models/remote', { method: 'POST', json: body() });
    if (!r.ok) return setStatus(errorOf(r));
    loadModels();
    return done();
  };
  return html`<div class="card form">
    <${ProviderModels} base=${f.base_url} apiKey=${f.api_key} id=${editing ? f.id : ''} current=${f.model}
      keyHint=${editing && initial.key_hint ? `clé actuelle ${initial.key_hint}, vide = inchangée` : ''}
      onChange=${(x) => setF({ ...f, ...x })} onPick=${pick} />
    <label class="field"><span>Modèle côté provider</span><input value=${f.model} onInput=${field('model')} /></label>
    <label class="field"><span>Nom affiché (id)</span><input value=${f.id} disabled=${editing} onInput=${field('id')} /></label>
    <label class="field"><span>Contexte (doc officielle)</span><input type="number" value=${f.context} onInput=${field('context')} /></label>
    <label class="check"><input type="checkbox" checked=${f.vision} onChange=${field('vision')} /> vision</label>
    <div class="row-actions"><button type="button" class="btn ghost" onClick=${test}>Tester</button>
      <button type="button" class="btn" onClick=${save}>Enregistrer</button>
      <button type="button" class="btn ghost" onClick=${done}>Annuler</button><span class="muted small">${status}</span></div>
  </div>`;
}

export function RemoteModels() {
  const [state, reload] = useLoad('/models/config');
  const [form, setForm] = useState(null);
  const [confirm, setConfirm] = useState('');
  const [err, setErr] = useState('');
  const close = () => { setForm(null); reload(); };
  const del = async (id) => {
    setConfirm('');
    const r = await call('/models/remote/' + encodeURIComponent(id), { method: 'DELETE' });
    if (!r.ok) setErr(errorOf(r)); else { loadModels(); reload(); }
  };
  return html`<p class="muted small">La définition d'un distant est commune à tous les systèmes ; sa clé API reste propre à cette machine.</p>
    <${Gate} state=${state} route="GET /models/config">${(d) => html`
      ${(d.remotes || []).length ? d.remotes.map((m) => html`<div class="list-row">
        <div><b>${m.id}</b><div class="muted small mono">${(m.base_url || '').replace(/^https?:\/\//, '').split('/')[0]} · ${m.model} · ${m.context || '?'} ctx ·
          ${m.has_key ? ` clé ${m.key_hint}` : html` <span class="warn">sans clé</span>`}</div></div>
        <span class="grow" />
        ${confirm === m.id ? html`<span class="muted small">Supprimer ${m.id} de Loom ?</span>
            <button type="button" class="btn danger" onClick=${() => del(m.id)}>Confirmer la suppression</button>
            <button type="button" class="btn ghost" onClick=${() => setConfirm('')}>Annuler</button>`
          : html`<button type="button" class="btn-mini" onClick=${() => setForm({ ...EMPTY, ...m, api_key: '', context: m.context || '', editing: true })}>Éditer</button>
            <button type="button" class="btn-mini" onClick=${() => setConfirm(m.id)}>Supprimer</button>`}
      </div>`) : html`<p class="muted">aucun modèle distant</p>`}
      ${err ? html`<p class="error-text small">${err}</p>` : null}
      ${form ? html`<${RemoteForm} initial=${form} editing=${!!form.editing} done=${close} />`
        : html`<button type="button" class="btn" onClick=${() => setForm(EMPTY)}>+ Ajouter un modèle distant</button>`}`}<//>`;
}
