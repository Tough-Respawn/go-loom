// Console de configuration : fenêtre modale à onglets, une section visible (UI-64).
import { html } from '../../../vendor/preact-htm.js';
import { Icon } from '../../lib/icons.js';
import { emit, S } from '../../state/store.js';
import { ConfigLayer } from './ConfigLayer.js';
import { Manage } from './Manage.js';
import { LocalModels, RemoteModels } from './Models.js';
import { Soul } from './Soul.js';

const TABS = [
  ['commun', 'Commun à tous les systèmes', () => html`<${ConfigLayer} layer="commun" />`],
  ['machine', 'Propre à cette machine', () => html`<${ConfigLayer} layer="systeme" />`],
  ['local', 'Modèles locaux', () => html`<${LocalModels} />`],
  ['remote', 'Modèles distants', () => html`<${RemoteModels} />`],
  ['sessions', 'Sessions', () => html`<${Soul} />`],
  ['manage', 'Gérer les modèles', () => html`<${Manage} />`],
];

export function Console() {
  const shut = () => { S.modal = null; emit(); };
  const cur = TABS.find((t) => t[0] === S.consoleTab) || TABS[0];
  return html`<div class="overlay" onClick=${(e) => e.target === e.currentTarget && shut()}>
    <div class="modal console" role="dialog" aria-modal="true" aria-label="Configuration">
      <div class="modal-head"><h2>Configuration</h2>
        <button type="button" class="icon-btn" title="Fermer" aria-label="Fermer" onClick=${shut}><${Icon} name="x" /></button></div>
      <div class="console-tabs" role="tablist">${TABS.map(([id, label]) => html`<button type="button" role="tab" aria-selected=${id === cur[0]}
        class=${id === cur[0] ? 'on' : ''} onClick=${() => { S.consoleTab = id; emit(); }}>${label}</button>`)}</div>
      <div class="console-body" key=${cur[0]}>${cur[2]()}</div>
    </div>
  </div>`;
}
