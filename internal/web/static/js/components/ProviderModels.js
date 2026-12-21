// Choix d'un modèle chez un fournisseur (UI-61) : catalogue intégré ou adresse libre, liste
// lue chez le fournisseur, un clic choisit. Servi par l'onglet « Modèles distants » et par
// le sélecteur de modèle (« + modèle d'un fournisseur… »).
import { html, useEffect, useState } from '../../vendor/preact-htm.js';
import { call, errorOf } from '../lib/api.js';
import { loadModels, setModel } from '../state/sessions.js';
import { emit, focusedTab, S } from '../state/store.js';
import { Icon } from '../lib/icons.js';
import { Gate, useLoad } from './console/common.js';

const clean = (u) => (u || '').trim().replace(/\/+$/, '');
export const providerAt = (providers, url) => providers.find((p) => p.base_url === clean(url));
// slug : un id de distant valide (lettres, chiffres, -_., 100 au plus, pas de point initial).
export const slug = (model) => model.replace(/[^A-Za-z0-9._-]+/g, '-').replace(/^[.-]+/, '').slice(0, 100);

// ProviderModels : fournisseur, clé, liste. base et apiKey appartiennent au parent
// (onChange) ; onPick(model) au clic sur un modèle.
export function ProviderModels({ providers, base, apiKey, id, keyHint, current, onChange, onPick }) {
  const p = providerAt(providers, base);
  const [list, setList] = useState(null);
  const [status, setStatus] = useState('');
  const [q, setQ] = useState('');
  const fetchList = async () => {
    if (!clean(base)) return setStatus('adresse requise');
    setList(null);
    setStatus('lecture des modèles…');
    const r = await call('/models/remote/list', { method: 'POST', json: { base_url: base, api_key: apiKey || undefined, id: id || undefined } });
    if (!r.data?.ok) return setStatus('liste indisponible : ' + (r.data?.message || errorOf(r)));
    setList(r.data.models);
    return setStatus(`${r.data.models.length} modèle(s)`);
  };
  useEffect(() => { setList(null); setStatus(''); if (p) fetchList(); }, [p?.id]); // fournisseur connu : liste lue dès le choix
  let note = null;
  if (!apiKey && p) {
    note = p.key_set ? html`<span class="muted small">clé lue dans <span class="mono">${p.key_env}</span></span>`
      : html`<span class="warn small"><span class="mono">${p.key_env}</span> absente de l'environnement de go-loom : colle une clé, ou définis la variable puis relance go-loom.</span>`;
  }
  const shown = (list || []).filter((m) => m.toLowerCase().includes(q.trim().toLowerCase()));
  return html`<label class="field"><span>Fournisseur</span>
      <select class="provider-select" value=${p ? p.base_url : ''} onChange=${(e) => onChange({ base_url: e.target.value })}>
        <option value="">Personnalisé (adresse libre)</option>
        ${providers.map((x) => html`<option value=${x.base_url} selected=${p?.id === x.id}>${x.label}</option>`)}
      </select></label>
    ${p ? html`<span class="muted small mono">${p.base_url}</span>`
      : html`<label class="field"><span>base_url</span><input value=${base} placeholder="https://…/v1" onInput=${(e) => onChange({ base_url: e.target.value })} /></label>`}
    <label class="field"><span>Clé API</span><input type="password" value=${apiKey} autocomplete="off" placeholder=${keyHint || ''}
      onInput=${(e) => onChange({ api_key: e.target.value })} /></label>
    ${note}
    <div class="row-actions"><button type="button" class="btn ghost" onClick=${fetchList}>Récupérer les modèles</button>
      <span class="muted small">${status}</span></div>
    ${list?.length ? html`<input class="model-filter" placeholder="filtrer les modèles" value=${q} onInput=${(e) => setQ(e.target.value)} />
      <div class="model-list" role="listbox" aria-label="Modèles du fournisseur">
        ${shown.slice(0, 200).map((m) => html`<button type="button" role="option" aria-selected=${m === current}
          class=${'model-pick' + (m === current ? ' on' : '')} onClick=${() => onPick(m)}>${m}</button>`)}
        ${shown.length > 200 ? html`<span class="muted small">200 sur ${shown.length} : filtre pour affiner</span>` : null}
      </div>` : null}`;
}

// ProviderPick : fenêtre ouverte depuis le sélecteur de modèle ; un clic crée le distant
// (ou reprend celui qui vise déjà ce modèle à cette adresse) et l'utilise.
export function ProviderPick() {
  const [state] = useLoad('/models/config');
  const [f, setF] = useState({ base_url: '', api_key: '' });
  const [err, setErr] = useState('');
  const shut = () => { S.modal = null; emit(); };
  const pick = async (d, model) => {
    const base = clean(f.base_url);
    const remotes = d.remotes || [];
    let id = remotes.find((r) => r.base_url === base && r.model === model)?.id;
    if (!id) {
      const taken = (x) => remotes.some((r) => r.id === x) || S.models.some((m) => m.id === x);
      id = slug(model);
      for (let n = 2; taken(id); n++) id = `${slug(model)}-${n}`;
      setErr('enregistrement…');
      const r = await call('/models/remote', { method: 'POST', json: { id, base_url: base, model, api_key: f.api_key || undefined } });
      if (!r.ok) return setErr(errorOf(r));
      await loadModels();
    }
    const tab = focusedTab();
    if (tab) await setModel(tab, id);
    else S.defaultModel = id;
    return shut();
  };
  return html`<div class="overlay" onClick=${(e) => e.target === e.currentTarget && shut()}>
    <div class="modal provider-pick" role="dialog" aria-modal="true" aria-label="Modèle d'un fournisseur">
      <div class="modal-head"><h2>Modèle d'un fournisseur</h2>
        <button type="button" class="icon-btn" title="Fermer" aria-label="Fermer" onClick=${shut}><${Icon} name="x" /></button></div>
      <div class="console-body"><${Gate} state=${state} route="GET /models/config">${(d) => html`
        <${ProviderModels} providers=${d.providers || []} base=${f.base_url} apiKey=${f.api_key}
          onChange=${(x) => setF({ ...f, ...x })} onPick=${(m) => pick(d, m)} />
        ${err ? html`<p class="muted small">${err}</p>` : null}`}<//></div>
    </div>
  </div>`;
}
