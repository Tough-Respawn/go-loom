// Choix d'un modèle chez un fournisseur (UI-61) : catalogue models.dev ou adresse libre, un
// clic choisit. Servi par l'onglet « Modèles distants » et par
// le sélecteur de modèle (« + modèle d'un fournisseur… »).
import { html, useEffect, useRef, useState } from '../../vendor/preact-htm.js';
import { call, errorOf } from '../lib/api.js';
import { loadModels, setModel } from '../state/sessions.js';
import { emit, focusedTab, S } from '../state/store.js';
import { Icon } from '../lib/icons.js';
import { Gate, useLoad } from './console/common.js';

const clean = (u) => (u || '').trim().replace(/\/+$/, '');
export const providerAt = (providers, url) => providers.find((p) => p.base_url && p.base_url === clean(url));
// slug : un id de distant valide (lettres, chiffres, -_., 100 au plus, pas de point initial).
export const slug = (model) => model.replace(/[^A-Za-z0-9._-]+/g, '-').replace(/^[.-]+/, '').slice(0, 100);

const bare = (id) => id.replace(/^models\//, ''); // Google préfixe ses ids dans sa liste
const short = (n) => (n >= 1e6 ? `${+(n / 1e6).toFixed(2)}M` : `${Math.round(n / 1000)}k`);
const facts = (m) => (m ? [m.deprecated ? 'déprécié' : '', m.context ? `${short(m.context)} ctx` : '', m.vision ? 'vision' : '', m.tools ? '' : 'sans outils',
  m.price_in || m.price_out ? `${m.price_in || 0} / ${m.price_out || 0} $/M` : ''].filter(Boolean).join(' · ') : '');

// ProviderModels : fournisseur, clé, liste. base et apiKey appartiennent au parent
// (onChange) ; onPick(id, fiche du catalogue ou undefined, id du fournisseur) au clic. La
// liste vient du catalogue, sans clé ; « Récupérer les modèles » interroge le fournisseur.
// La clé d'une variable ne part donc jamais vers une adresse du catalogue sans un clic.
export function ProviderModels({ base, apiKey, id, keyHint, current, onChange, onPick }) {
  const [state] = useLoad('/models/providers');
  const providers = state.r?.data?.providers || [];
  const [pid, setPid] = useState(null); // null : déduit de l'adresse ; '' : personnalisé
  const p = pid === null ? providerAt(providers, base) : providers.find((x) => x.id === pid);
  const [known, setKnown] = useState([]); // fiches du catalogue
  const [list, setList] = useState(null);
  const [status, setStatus] = useState('');
  const [q, setQ] = useState('');
  const turn = useRef(0); // une réponse d'un ancien choix est ignorée
  const fetchList = async () => {
    if (!clean(base)) return setStatus('adresse requise');
    const n = ++turn.current;
    setStatus('lecture des modèles…');
    const r = await call('/models/remote/list', { method: 'POST', json: { base_url: base, api_key: apiKey || undefined, id: id || undefined } });
    if (n !== turn.current) return undefined;
    if (!r.data?.ok) return setStatus('liste indisponible : ' + (r.data?.message || errorOf(r)));
    setList(r.data.models);
    return setStatus(`${r.data.models.length} modèle(s) chez le fournisseur`);
  };
  useEffect(() => {
    const n = ++turn.current;
    setKnown([]); setList(null); setStatus(''); setQ('');
    if (!p) return;
    if (!p.models) { if (p.builtin && (p.key_set || apiKey)) fetchList(); return; } // catalogue jamais reçu
    call('/models/providers/' + encodeURIComponent(p.id)).then((r) => {
      if (n !== turn.current) return;
      if (!r.ok) { setStatus(errorOf(r)); return; }
      setKnown(r.data.models);
      const ids = r.data.models.filter((m) => !m.deprecated).map((m) => m.id);
      setList(ids);
      setStatus(`${ids.length} modèle(s) au catalogue`);
    });
  }, [p?.id]);
  const choose = (e) => {
    const x = providers.find((y) => y.id === e.target.value);
    setPid(e.target.value);
    onChange({ base_url: x ? x.base_url || x.template : '', api_key: '' }); // une clé collée ne suit pas vers un autre fournisseur
  };
  let note = null;
  if (!apiKey && p?.key_env && p.base_url) {
    note = p.key_set ? html`<span class="muted small">clé lue dans <span class="mono">${p.key_env}</span></span>`
      : html`<span class="warn small"><span class="mono">${p.key_env}</span> absente de l'environnement de go-loom : colle une clé, ou définis la variable puis relance go-loom.</span>`;
  }
  const byID = new Map(known.map((m) => [m.id, m]));
  const shown = (list || []).filter((m) => m.toLowerCase().includes(q.trim().toLowerCase()));
  const options = (xs) => xs.map((x) => html`<option key=${x.id} value=${x.id} selected=${p?.id === x.id}>${x.label}</option>`);
  return html`<label class="field"><span>Fournisseur</span>
      <select class="provider-select" value=${p ? p.id : ''} disabled=${state.loading} onChange=${choose}>
        <option value="">${state.loading ? 'lecture du catalogue…' : 'Personnalisé (adresse libre)'}</option>
        ${providers.some((x) => x.key_set) ? html`<optgroup label="clé trouvée">${options(providers.filter((x) => x.key_set))}</optgroup>` : null}
        <optgroup label="fournisseurs">${options(providers.filter((x) => !x.key_set))}</optgroup>
      </select></label>
    ${state.r && !state.r.ok ? html`<span class="warn small">${errorOf(state.r)}</span>` : null}
    ${state.r?.data?.warning ? html`<span class="warn small">${state.r.data.warning}</span>` : null}
    ${p?.base_url ? html`<span class="muted small mono">${p.base_url}</span>`
      : html`<label class="field"><span>base_url</span><input value=${base} placeholder="https://…/v1" onInput=${(e) => onChange({ base_url: e.target.value })} /></label>`}
    ${p && !p.base_url ? html`<span class="warn small">${p.template ? 'Remplace ${…} par ta valeur.' : "Le catalogue ne donne pas d'adresse compatible OpenAI : reprends celle de la documentation du fournisseur."} Colle aussi la clé.</span>` : null}
    ${p?.doc ? html`<a class="small" href=${p.doc} target="_blank" rel="noreferrer">documentation du fournisseur</a>` : null}
    <label class="field"><span>Clé API</span><input type="password" value=${apiKey} autocomplete="off" placeholder=${keyHint || ''}
      onInput=${(e) => onChange({ api_key: e.target.value })} /></label>
    ${note}
    <div class="row-actions"><button type="button" class="btn ghost" onClick=${fetchList}>Récupérer les modèles</button>
      <span class="muted small">${status}</span></div>
    ${list?.length ? html`<input class="model-filter" placeholder="filtrer les modèles" value=${q} onInput=${(e) => setQ(e.target.value)} />
      <div class="model-list" role="listbox" aria-label="Modèles du fournisseur">
        ${shown.slice(0, 200).map((m) => html`<button key=${m} type="button" role="option" aria-selected=${m === current}
          class=${'model-pick' + (m === current ? ' on' : '')} onClick=${() => onPick(m, byID.get(bare(m)), p?.id)}>
          <span class="model-pick-id">${m}</span><span class="muted small">${facts(byID.get(bare(m)))}</span></button>`)}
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
  const pick = async (d, model, provider) => {
    const base = clean(f.base_url);
    if (!base) return setErr('adresse requise');
    const remotes = d.remotes || [];
    let id = remotes.find((r) => r.base_url === base && r.model === model)?.id;
    if (!id) {
      const taken = (x) => remotes.some((r) => r.id === x) || S.models.some((m) => m.id === x);
      id = slug(model);
      for (let n = 2; taken(id); n++) id = `${slug(model)}-${n}`;
      setErr('enregistrement…');
      const r = await call('/models/remote', { method: 'POST', json: { id, base_url: base, model, provider, api_key: f.api_key || undefined } });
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
        <${ProviderModels} base=${f.base_url} apiKey=${f.api_key}
          onChange=${(x) => setF({ ...f, ...x })} onPick=${(m, _, provider) => pick(d, m, provider)} />
        ${err ? html`<p class="muted small">${err}</p>` : null}`}<//></div>
    </div>
  </div>`;
}
