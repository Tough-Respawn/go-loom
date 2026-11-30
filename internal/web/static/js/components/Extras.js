// Sections repliées « Skills » (UI-66, UI-69) et « Outils » (UI-70).
import { html, useState } from '../../vendor/preact-htm.js';
import { call, errorOf } from '../lib/api.js';
import { DANGER, Icon } from '../lib/icons.js';
import { setTools } from '../state/sessions.js';
import { emit, focusedTab, INIT, S, toast } from '../state/store.js';

const ORIGINS = { loom: 'skill par défaut du package', user: 'ajouté par toi', learned: 'auto-appris par le modèle', plugin: 'installé via un plugin' };

function Section({ title, extra, children }) {
  const [open, setOpen] = useState(false);
  return html`<section class=${'side-section fold' + (open ? ' open' : '')}>
    <div class="side-title"><button type="button" class="fold-btn" aria-expanded=${open} onClick=${() => setOpen(!open)}>
      <${Icon} name="chevron" cls="caret" />${title}</button>${open ? extra : null}</div>
    ${open ? children : null}
  </section>`;
}

// La liste des skills vient de INIT.skills ({name, description, origin, enabled,
// has_override}, WEB-30) ; les cases suivent les skills désactivés de l'onglet focus.
export function Skills() {
  const skills = INIT.skills;
  const off = focusedTab()?.disabledSkills;
  const on = (s) => (off ? !off.includes(s.name) : s.enabled !== false);
  const newSkill = () => { S.drawer = { create: true, name: '', description: '', body: '' }; emit(); };
  const del = async (name) => {
    S.confirm = null;
    const r = await call('/skill/delete', { method: 'POST', fields: { name } });
    if (!r.ok) return toast(errorOf(r));
    INIT.skills = skills.filter((s) => s.name !== name);
    return emit();
  };
  const toggle = async (names) => {
    const tab = focusedTab();
    if (!tab) return;
    await call('/session/activate', { method: 'POST', fields: { id: tab.sid } });
    const r = await call('/skills', { method: 'POST', fields: { skill: names } });
    if (!r.ok) return toast(errorOf(r));
    tab.disabledSkills = skills.map((s) => s.name).filter((n) => !names.includes(n));
    return emit();
  };
  const enabled = (skills || []).filter(on).map((s) => s.name);
  return html`<${Section} title="Skills" extra=${html`<button type="button" class="btn-mini" onClick=${newSkill}>+ new</button>`}>
    ${!skills ? html`<p class="muted small">Liste des skills indisponible : le serveur ne l'expose pas encore.</p>`
      : !skills.length ? html`<p class="muted small">Aucun skill. Installe un plugin (install_plugin), crée-en un (+ new) ou ajoute ${'loom/skills/<nom>/SKILL.md'}</p>`
        : html`<label class="check small"><input type="checkbox" checked=${enabled.length === skills.length}
            ref=${(el) => { if (el) el.indeterminate = enabled.length > 0 && enabled.length < skills.length; }}
            onChange=${(e) => toggle(e.target.checked ? skills.map((s) => s.name) : [])} /> <span class="muted">tous</span></label>
          ${skills.map((s) => html`<div class="skill-row" title=${s.description || ''}>
            <input type="checkbox" checked=${on(s)} aria-label=${s.name}
              onChange=${(e) => toggle(e.target.checked ? [...enabled, s.name] : enabled.filter((n) => n !== s.name))} />
            <button type="button" class="skill-name" onClick=${() => { S.drawer = { name: s.name }; emit(); }}>${s.name}</button>
            ${s.has_override ? html`<span class="warn-dot" title="Surcharge de session active">•</span>` : null}
            <span class=${'origin o-' + s.origin} title=${ORIGINS[s.origin] || ''}>${s.origin}</span>
            ${s.origin === 'learned' || s.origin === 'user' ? html`<button type="button" class="icon-btn small" title="Supprimer ce skill (fichier retiré du disque)"
              onClick=${() => { S.confirm = 'skill:' + s.name; emit(); }}><${Icon} name="x" /></button>` : null}
            ${S.confirm === 'skill:' + s.name ? html`<div class="confirm-pop" data-confirm><span>Supprimer ce skill ?</span>
              <button type="button" class="btn danger" onClick=${() => del(s.name)}>Supprimer</button>
              <button type="button" class="btn ghost" onClick=${() => { S.confirm = null; emit(); }}>Annuler</button></div>` : null}
          </div>`)}`}
  <//>`;
}

export function Tools() {
  const tab = focusedTab();
  const active = tab?.activeTools || [];
  const names = S.tools || INIT.tools || [...new Set(active)];
  const flip = (name, on) => tab && setTools(tab, on ? [...active, name] : active.filter((n) => n !== name));
  const mode = S.permission === 'allow' ? 'Mode allow : exécution sans confirmation.' : S.permission ? 'Mode : ' + S.permission : '';
  return html`<${Section} title="Outils">
    ${names.length ? names.map((n) => {
      const danger = DANGER.has(n) || n.startsWith('mcp_');
      return html`<label class="check tool-row" title=${danger ? `${n} : modifie le système (gardé par le mode permission)` : n}>
        <input type="checkbox" checked=${active.includes(n)} disabled=${!tab} onChange=${(e) => flip(n, e.target.checked)} />
        <span class="mono">${n}</span>${danger ? html`<span class="danger-mark"><${Icon} name="alert" /></span>` : null}</label>`;
    }) : html`<p class="muted small">Aucun outil disponible.</p>`}
    ${mode ? html`<p class="muted small">${mode}</p>` : null}
  <//>`;
}
