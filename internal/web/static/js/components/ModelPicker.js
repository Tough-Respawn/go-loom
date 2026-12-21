// Sélecteur de modèle (UI-54, UI-55) et puce machine avec ses actions (UI-56).
import { html, useEffect, useState } from '../../vendor/preact-htm.js';
import { call } from '../lib/api.js';
import { kindOf } from '../lib/format.js';
import { setModel } from '../state/sessions.js';
import { emit, focusedTab, S } from '../state/store.js';

const ORDER = { local: 0, image: 1, video: 2 };
const PICK = '+fournisseur'; // « + » : jamais dans un id de modèle ; ouvre ProviderPick

export function ModelSelect() {
  const tab = focusedTab();
  const current = tab?.model || S.defaultModel;
  const machine = S.models.filter((m) => !m.remote).sort((a, b) => ORDER[kindOf(a)] - ORDER[kindOf(b)]);
  const remote = S.models.filter((m) => m.remote);
  const curKind = kindOf(S.models.find((m) => m.id === current));
  const change = (e) => {
    const id = e.target.value;
    if (id === PICK) { S.modal = 'provider'; emit(); }
    else if (tab) setModel(tab, id);
    else { S.defaultModel = id; emit(); }
    e.target.value = current; // reflète le serveur, pas la liste (UI-55)
  };
  const group = (label, items) => (items.length ? html`<optgroup label=${label}>
    ${items.map((m) => html`<option class=${'kind-' + kindOf(m)} value=${m.id} title=${m.desc || ''} selected=${m.id === current}>${m.id}</option>`)}
  </optgroup>` : null);
  return html`<select class=${'model-select kind-' + curKind} value=${current} onChange=${change} aria-label="Modèle"
      title=${S.modelsMissing ? 'Liste complète indisponible : GET /models/config absent du serveur' : current}>
    ${current && !S.models.some((m) => m.id === current) ? html`<option value=${current}>${current}</option>` : null}
    ${group('sur cette machine', machine)}${group('distant (API)', remote)}
    <option value=${PICK}>+ modèle d'un fournisseur…</option>
  </select>`;
}

function chipText(m) {
  if (m.mode === 'remote') return ['machine · libre (modèle distant)', 'idle'];
  if (m.busy === 'unload') return ['machine · libération…', 'wait'];
  if (m.starting) return ['machine · démarrage du serveur…', 'wait'];
  if (!m.reachable) return ['machine · serveur local éteint', 'off'];
  if (m.loading) return [`machine · ${m.model} chargement…`, 'wait'];
  if (m.model_loaded) return [`machine · ${m.model} chargé`, 'on'];
  return ['machine · modèle déchargé (VRAM libre)', 'idle'];
}

// Sondage : 3 relevés à 800 ms, puis toutes les 3 s tant que l'état est transitoire,
// 42 relevés au plus ; relancé à l'envoi, au changement de modèle, en fin de flux.
let pollToken = 0;
let absent = false; // route non servie : plus aucun relevé
export async function pollMachine() {
  const token = ++pollToken;
  for (let i = 0; i < 42 && token === pollToken && !absent; i++) {
    const r = await call('/machine_state');
    absent = r.missing;
    if (r.missing || !r.ok) { S.machine = null; emit(); return; }
    S.machine = { ...r.data, busy: S.machine?.busy };
    emit();
    const transient = r.data.starting || r.data.loading;
    if (i >= 2 && !transient) return;
    await new Promise((ok) => setTimeout(ok, i < 2 ? 800 : 3000));
  }
}

export function MachineChip() {
  const [busy, setBusy] = useState('');
  const tab = focusedTab();
  useEffect(() => { pollMachine(); }, [tab?.model, tab?.streaming]);
  const m = S.machine;
  if (!m) return null;
  const [text, cls] = chipText(m);
  const local = m.mode !== 'remote';
  const act = async (name, url) => {
    setBusy(name);
    await call(url, { method: 'POST' });
    setBusy('');
    pollMachine();
  };
  return html`<div class="machine">
    <span class=${'machine-dot ' + cls} /><span class="machine-text" title=${text}>${text}</span>
    <div class="machine-actions">
      ${local && !m.reachable && !m.starting ? html`<button type="button" class="btn-mini" disabled=${busy === 'start'} onClick=${() => act('start', '/machine/server/start')}>démarrer le serveur</button>` : null}
      ${local && m.model_loaded && !m.loading ? html`<button type="button" class="btn-mini" disabled=${busy === 'unload'} onClick=${() => act('unload', '/machine/unload')}>décharger le modèle</button>` : null}
      ${m.reachable && m.managed ? html`<button type="button" class="btn-mini" disabled=${busy === 'stop'} onClick=${() => act('stop', '/machine/server/stop')}>éteindre le serveur</button>` : null}
    </div>
  </div>`;
}
