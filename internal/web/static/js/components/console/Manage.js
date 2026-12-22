// Onglet « Gérer les modèles » : liste supprimable et assistants d'ajout et de
// recalibration (UI-58 à UI-60, WEB-47, WEB-48).
import { html, useEffect, useState } from '../../../vendor/preact-htm.js';
import { call, errorOf } from '../../lib/api.js';
import { secret } from '../../lib/secret.js';
import { markdown } from '../../lib/render.js';
import { loadModels } from '../../state/sessions.js';
import { emit, focusedTab, S, toast } from '../../state/store.js';
import { Gate, useLoad } from './common.js';

const url = (w) => (w.kind === 'add' ? '/models/add' : '/models/rebench');

// step envoie une réponse à l'assistant et garde son instantané dans S.wizard.
async function step(message) {
  const w = S.wizard;
  if (!w) return;
  w.pending = true;
  emit();
  const r = await call(url(w), { method: 'POST', fields: { message, session_id: w.sid } });
  w.pending = false;
  if (r.ok && r.data) {
    w.snap = r.data;
    w.error = '';
    if (r.data.models_changed) loadModels();
  } else if (r.missing) {
    w.error = `Indisponible : le serveur ne sert pas encore POST ${url(w)}.`;
    w.snap = { active: false };
  } else {
    w.error = errorOf(r);
  }
  emit();
  if (w.snap?.busy) poll();
}

// poll relit l'état toutes les 1,5 s tant qu'une étape travaille, console fermée
// comprise ; la fin d'un travail de fond s'annonce par un toast persistant (UI-60).
let polling = false;
async function poll() {
  if (polling) return;
  polling = true;
  while (S.wizard?.snap?.busy) {
    await new Promise((ok) => setTimeout(ok, 1500));
    const w = S.wizard;
    if (!w) break;
    const r = await call(url(w) + (w.kind === 'add' ? '?session_id=' + encodeURIComponent(w.sid || '') : ''));
    if (!r.ok || !r.data) break;
    w.snap = r.data;
    if (!r.data.busy) loadModels(); // console ouverte ou non, le sélecteur se rafraîchit
    if (!r.data.busy && S.modal !== 'console') {
      const what = w.kind === 'add' ? `Téléchargement terminé « ${w.argument || 'modèle'} » : détail dans Gérer les modèles.`
        : `Recalibration terminée « ${w.argument || 'modèle'} » : verdict dans Gérer les modèles.`;
      toast(what, { duration: 0, actions: [{ label: 'Voir', run: () => { S.modal = 'console'; S.consoleTab = 'manage'; emit(); } }, { label: 'Fermer', run: () => {} }] });
    }
    emit();
  }
  polling = false;
}

function Wizard() {
  const w = S.wizard;
  const [answer, setAnswer] = useState('');
  useEffect(() => {
    if (w.start) {
      w.start = false;
      step(`${w.kind === 'add' ? '/add-model' : '/rebench'}${w.argument ? ' ' + w.argument : ''}`);
    }
  }, [w]);
  const snap = w.snap || {};
  const busy = w.pending || snap.busy;
  const cancel = async () => {
    await step('/cancel');
    S.wizard = null;
    emit();
  };
  const reply = (text) => { setAnswer(''); step(text); };
  return html`<div class="card wizard">
    <div class="card-head"><b>${w.kind === 'add' ? 'Ajouter un modèle' : 'Recalibrer un modèle'}</b></div>
    ${w.error ? html`<p class="error-text">${w.error}</p>` : null}
    ${snap.reply ? html`<div class="md" dangerouslySetInnerHTML=${{ __html: markdown(snap.reply) }} />` : null}
    <p class="muted small">${busy ? snap.status || 'Chargement…' : snap.status || ''}</p>
    ${snap.log?.length ? html`<pre class="wizard-log">${snap.log.join('\n')}</pre>` : null}
    ${(snap.choices || []).length ? html`<div class="row-actions">${snap.choices.map((c) => {
      const label = typeof c === 'string' ? c : c.label || c.value;
      return html`<button type="button" class="btn ghost" disabled=${busy} onClick=${() => reply(typeof c === 'string' ? c : c.value || c.label)}>${label}</button>`;
    })}</div>` : null}
    ${snap.active !== false ? html`<div class="row-actions">
      <input ...${secret(!!snap.secret)} class=${'grow' + (snap.secret ? ' secret' : '')} placeholder="Ta réponse" value=${answer} disabled=${busy}
        onInput=${(e) => setAnswer(e.target.value)} onKeyDown=${(e) => e.key === 'Enter' && answer.trim() && reply(answer.trim())} />
      <button type="button" class="btn" disabled=${busy || !answer.trim()} onClick=${() => reply(answer.trim())}>Continuer</button>
      <button type="button" class="btn ghost" disabled=${busy} onClick=${cancel}>${w.kind === 'add' ? 'Annuler l\'ajout' : 'Annuler'}</button></div>`
      : html`<button type="button" class="btn ghost" onClick=${() => { S.wizard = null; emit(); }}>Fermer</button>`}
  </div>`;
}

function impact(m) {
  const base = m.kind === 'local' ? `Supprimer ${m.id} et ses fichiers du disque ?`
    : m.kind === 'remote' ? `Supprimer ${m.id} de Loom ?` : `Supprimer la définition de ${m.id} ? Les poids partagés seront conservés.`;
  return (m.is_default ? 'C\'est le modèle distant par défaut. ' : '') + base;
}

export function Manage() {
  const [state, reload] = useLoad('/models/removable');
  const [confirm, setConfirm] = useState('');
  const open = (kind, argument = '') => {
    if (S.wizard?.snap?.busy) return toast('Une étape est déjà en cours.');
    S.wizard = { kind, argument, sid: focusedTab()?.sid || '', start: true };
    return emit();
  };
  const del = async (m) => {
    setConfirm('');
    const r = await call('/models/installed/' + encodeURIComponent(m.id), { method: 'DELETE' });
    toast(r.network ? 'Suppression impossible : serveur injoignable' : r.ok ? (r.data?.message || 'Modèle supprimé') : (r.data?.message || 'Suppression refusée'));
    reload();
    loadModels();
  };
  return html`<p class="muted">Ajoute, recalibre ou supprime un modèle. Les conversations en cours continuent.</p>
    ${S.wizard ? html`<${Wizard} key=${S.wizard.kind} />` : html`<div class="row-actions">
      <button type="button" class="btn" onClick=${() => open('add')}>+ Ajouter un modèle</button>
      <button type="button" class="btn ghost" onClick=${() => open('rebench')}>Recalibrer un modèle local…</button></div>`}
    <h3>Modèles installés</h3>
    <${Gate} state=${state} route="GET /models/removable">${(d) => (d.models?.length ? d.models.map((m) => html`<div class="list-row">
      <b>${m.id}</b>${m.label ? html`<span class="muted small">${m.label}</span>` : null}<span class="badge">${m.kind}</span><span class="grow" />
      ${confirm === m.id ? html`<span class="muted small">${impact(m)}</span>
          <button type="button" class="btn danger" onClick=${() => del(m)}>Confirmer la suppression</button>
          <button type="button" class="btn ghost" onClick=${() => setConfirm('')}>Annuler</button>`
        : html`${m.kind === 'local' ? html`<button type="button" class="btn-mini" onClick=${() => open('rebench', m.id)}>Recalibrer…</button>` : null}
          <button type="button" class="btn-mini" disabled=${m.busy} onClick=${() => setConfirm(m.id)}>${m.busy ? 'En cours d\'utilisation' : 'Supprimer…'}</button>`}
    </div>`) : html`<p class="muted">Aucun modèle à supprimer.</p>`)}<//>`;
}
