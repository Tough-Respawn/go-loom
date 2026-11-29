// Tiroir de skill : édition (UI-67), création avec génération (UI-68), suppression (UI-69).
import { html, useEffect, useState } from '../../vendor/preact-htm.js';
import { call, errorOf } from '../lib/api.js';
import { Icon } from '../lib/icons.js';
import { emit, INIT, S, toast } from '../state/store.js';

// Brouillon de création gardé en mémoire de la page jusqu'à la création (UI-68).
const draft = { name: '', description: '', body: '', generating: false };

async function generate(setStatus) {
  if (!draft.description.trim()) {
    setStatus('décris d\'abord le skill dans le champ ci-dessus');
    setTimeout(() => setStatus(''), 2500);
    return;
  }
  draft.generating = true;
  emit();
  const r = await call('/skill/generate', { method: 'POST', fields: { description: draft.description, name: draft.name || 'nouveau-skill' } });
  draft.generating = false;
  if (r.ok && r.data?.source) {
    draft.body = r.data.source;
    if (S.drawer?.create) setStatus('brouillon généré, relis, ajuste, puis Créer');
    else toast('skill : brouillon prêt', { actions: [{ label: 'ouvrir', run: () => { S.drawer = { create: true }; emit(); } }] });
  } else if (S.drawer?.create) {
    setStatus(errorOf(r));
  } else {
    toast('skill : ' + errorOf(r));
  }
  emit();
}

export function SkillDrawer() {
  const d = S.drawer;
  const [info, setInfo] = useState(null);
  const [body, setBody] = useState('');
  const [status, setStatus] = useState('');
  const [confirm, setConfirm] = useState(false);
  useEffect(() => {
    if (d.create) return;
    call('/skill?name=' + encodeURIComponent(d.name)).then((r) => {
      if (r.ok && r.data) { setInfo(r.data); setBody(r.data.source || ''); } else setStatus(errorOf(r));
    });
  }, [d.name, d.create]);
  const shut = () => { S.drawer = null; emit(); };
  const save = async (scope) => {
    setStatus('enregistrement…');
    const r = await call('/skill/save', { method: 'POST', fields: { name: d.name, body, scope } });
    setStatus(r.ok ? (scope === 'global' ? 'enregistré pour toutes les sessions ✓' : 'appliqué à cette session ✓') : errorOf(r));
    const s = INIT.skills?.find((x) => x.name === d.name);
    if (r.ok && s) { s.has_override = scope === 'session'; emit(); }
  };
  const create = async () => {
    if (!draft.name.trim()) return setStatus('donne un nom au skill');
    setStatus('création…');
    const r = await call('/skill/create', { method: 'POST', fields: { name: draft.name, description: draft.description, body: draft.body } });
    if (!r.ok || !r.data?.name) return setStatus(errorOf(r));
    if (INIT.skills) INIT.skills.push({ name: r.data.name, description: draft.description, origin: 'user', enabled: true });
    Object.assign(draft, { name: '', description: '', body: '' });
    S.drawer = { name: r.data.name };
    return emit();
  };
  const remove = async () => {
    const r = await call('/skill/delete', { method: 'POST', fields: { name: d.name } });
    if (!r.ok) return setStatus(errorOf(r));
    if (INIT.skills) INIT.skills = INIT.skills.filter((x) => x.name !== d.name);
    return shut();
  };
  const field = (k) => (e) => { draft[k] = e.target.value; emit(); };
  return html`<div class="overlay drawer-bg" onClick=${(e) => e.target === e.currentTarget && shut()}>
    <aside class="drawer" role="dialog" aria-modal="true" aria-label="Skill">
      <div class="modal-head"><h2>${d.create ? 'Nouveau skill' : d.name}</h2>
        <button type="button" class="icon-btn" aria-label="Fermer" onClick=${shut}><${Icon} name="x" /></button></div>
      ${d.create ? html`
        <p class="muted small">[user] nouveau skill, décris-le puis Générer, ou écris le SKILL.md</p>
        <input placeholder="nom-du-skill (lettres/chiffres/tirets)" value=${draft.name} onInput=${field('name')} />
        <textarea rows="3" placeholder="Décris le skill : quand il se déclenche, ce qu'il doit faire…" value=${draft.description} onInput=${field('description')}></textarea>
        <div class="row-actions"><button type="button" class="btn ghost" disabled=${draft.generating} onClick=${() => generate(setStatus)}>${draft.generating ? 'génération…' : 'Générer'}</button>
          ${draft.generating ? html`<span class="muted small"><span class="pulse-dot" />le modèle rédige le SKILL.md… (peut prendre ~1 min si le serveur vient de démarrer)</span>` : null}</div>
        <textarea class="mono grow" value=${draft.body} onInput=${field('body')}></textarea>
        <div class="row-actions"><button type="button" class="btn" onClick=${create}>Créer</button><span class="muted small">${status}</span></div>`
      : html`
        <p class="muted small">${info ? `[${info.origin}] ${info.description || ''}` : ''}</p>
        ${info?.has_override ? html`<p class="small warn">override de session actif</p>` : null}
        ${info && !info.editable_on_disk ? html`<p class="small muted">skill sans fichier sur disque</p>` : null}
        <textarea class="mono grow" value=${body} onInput=${(e) => setBody(e.target.value)}></textarea>
        <div class="row-actions">
          ${info?.deletable ? html`<span class="anchor">${confirm ? html`<span class="confirm-pop left" data-confirm><span>Supprimer ce skill ?</span>
              <button type="button" class="btn danger" onClick=${remove}>Supprimer</button>
              <button type="button" class="btn ghost" onClick=${() => setConfirm(false)}>Annuler</button></span>` : null}
            <button type="button" class="btn ghost" onClick=${() => setConfirm(true)}>Supprimer</button></span>` : null}
          <span class="grow" />
          <button type="button" class="btn ghost" onClick=${() => save('session')}>Cette session</button>
          <button type="button" class="btn" disabled=${!info?.editable_on_disk} onClick=${() => save('global')}>Toutes les sessions</button>
        </div><p class="muted small">${status}</p>`}
    </aside>
  </div>`;
}
