// Étape du fil : pastille à icône sur le rail, puis le contenu (UI-21).
import { html } from '../../vendor/preact-htm.js';
import { Icon } from '../lib/icons.js';

export function Step({ icon, cls = '', pulse = false, children }) {
  return html`<div class=${'step ' + cls}>
    <span class=${'rail-dot' + (pulse ? ' pulse' : '')}><${Icon} name=${icon} /></span>
    <div class="step-body">${children}</div>
  </div>`;
}
