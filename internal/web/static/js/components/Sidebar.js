// Barre latérale (UI-01, UI-02, UI-49, UI-74, UI-80).
import { html, useRef } from '../../vendor/preact-htm.js';
import { Icon } from '../lib/icons.js';
import { newSession, resetConversation, setPrivate, setThinking } from '../state/sessions.js';
import { emit, focusedTab, S } from '../state/store.js';
import { Appearance } from './Appearance.js';
import { Skills, Tools } from './Extras.js';
import { MachineChip, ModelSelect } from './ModelPicker.js';
import { Monitor } from './Monitor.js';
import { SessionList } from './SessionList.js';
import { ImportInput } from './TabBar.js';

const PRIVATE_TIP = 'Session privée : rien ne quitte la machine. Sous-agents sur le modèle de la session ; recherche web, '
  + 'lecture d\'URL, vidéo, plugins et MCP coupés ; internet coupé pour le navigateur de vérification et les commandes '
  + 'courantes. Le modèle doit être local.';

export function Sidebar() {
  const tab = focusedTab();
  const file = useRef();
  const local = (tab?.kind || 'local') === 'local';
  const resetting = S.confirm === 'reset';
  return html`<aside class=${'sidebar' + (S.sidebar ? ' open' : '')}>
    <div class="brand-row">
      <span class="brand">Loom<span class="accent">.</span></span>
      ${S.permission === 'allow' ? html`<span class="allow" title="Mode allow : outils exécutés sans confirmation. Passe à ask dans loom.config.toml.">
        <${Icon} name="alert" />allow</span>` : null}
      <span class="grow" />
      <button type="button" class="icon-btn gear" title="Apparence" aria-label="Apparence" aria-expanded=${S.popover === 'appearance'}
        onClick=${() => { S.popover = S.popover === 'appearance' ? null : 'appearance'; emit(); }}><${Icon} name="gear" /></button>
      ${S.popover === 'appearance' ? html`<${Appearance} />` : null}
    </div>
    <div class="side-scroll">
      <section class="side-section">
        <div class="side-title"><span>Sessions</span><span class="grow" />
          <button type="button" class="btn-mini" title="Importer une conversation .zip" onClick=${() => file.current.click()}>importer</button>
          <button type="button" class="btn-mini" onClick=${newSession}>+ new</button></div>
        <${ImportInput} inputRef=${file} />
        <${SessionList} />
      </section>
      <section class="side-section">
        <div class="side-title"><span>Modèle</span><span class="grow" />
          <button type="button" class="btn-mini" onClick=${() => { S.modal = 'console'; S.consoleTab = 'manage'; emit(); }}>gérer</button></div>
        <${ModelSelect} />
        <${MachineChip} />
        <label class="check" title="Réflexion préalable"><input type="checkbox" checked=${tab ? tab.thinking : true} disabled=${!tab}
          onChange=${(e) => setThinking(tab, e.target.checked)} /> Réflexion</label>
        <label class="check" title=${PRIVATE_TIP}><input type="checkbox" checked=${!!tab?.localOnly} disabled=${!tab}
          onChange=${(e) => setPrivate(tab, e.target.checked)} /> Session privée (local)</label>
      </section>
      <${Skills} />
      <${Tools} />
    </div>
    <div class="side-foot">
      <${Monitor} visible=${!!tab && local} />
      ${resetting ? html`<div class="confirm-inline" data-confirm><span>Vider cette conversation ?</span>
        <button type="button" class="btn danger" onClick=${() => { S.confirm = null; resetConversation(tab); }}>Vider</button>
        <button type="button" class="btn ghost" onClick=${() => { S.confirm = null; emit(); }}>Annuler</button></div>`
        : html`<button type="button" class="reset-btn" disabled=${!tab} onClick=${() => { S.confirm = 'reset'; emit(); }}>Reset conversation</button>`}
    </div>
  </aside>`;
}
