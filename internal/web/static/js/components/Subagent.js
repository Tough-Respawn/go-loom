// Carte de sous-agent : une ligne par ouvrier, chronologie dépliable, arrêt ciblé (UI-31).
import { html, useEffect, useState } from '../../vendor/preact-htm.js';
import { Icon } from '../lib/icons.js';
import { cancelAgent } from '../state/chat.js';
import { Step } from './Step.js';

function useTicker(on) {
  const [, set] = useState(0);
  useEffect(() => {
    if (!on) return undefined;
    const id = setInterval(() => set((n) => n + 1), 1000);
    return () => clearInterval(id);
  }, [on]);
}

function status(sa) {
  if (sa.status === 'run') {
    if (sa.cancel === 'pending' || sa.cancel === 'accepted') return 'arrêt…';
    if (sa.cancel === 'refused') return 'annulation refusée';
    return sa.tool ? '→ ' + sa.tool : 'en cours…';
  }
  if (sa.status === 'completed') return html`<${Icon} name="check" />${sa.reason && sa.reason !== 'natural' ? ' · ' + sa.reason : ''}`;
  if (sa.status === 'cancelled') return 'arrêté';
  return html`<${Icon} name="x" /> · ${sa.reason || 'échec'}`;
}

export function SubagentCard({ tab, sa }) {
  const [open, setOpen] = useState(false);
  const run = sa.status === 'run';
  useTicker(run && sa.t0);
  const secs = sa.duration != null ? Math.round(sa.duration) : sa.t0 ? Math.round((Date.now() - sa.t0) / 1000) : null;
  const meta = [sa.model, `${sa.tin}/${sa.tout} tok`, secs != null ? `${secs}s` : ''].filter(Boolean).join(' · ');
  const shown = sa.events.slice(-50);
  const stoppable = run && sa.cancel !== 'pending' && sa.cancel !== 'accepted';
  return html`<${Step} icon="agent" cls=${'subagent ' + sa.status} pulse=${run}>
    <div class="sub-card">
      <div class="sub-head" onClick=${() => setOpen(!open)} title="Chronologie de l'ouvrier">
        <span class="avatar">${(sa.label || 'A').trim()[0].toUpperCase()}</span>
        <span class="agent-name">${sa.label || 'sous-agent'}</span>
        <span class="sub-meta">${meta}</span>
        <span class="sub-status">${status(sa)}</span>
        ${stoppable ? html`<button type="button" class="btn-mini" onClick=${(e) => { e.stopPropagation(); cancelAgent(tab, sa); }}
          title="Arrêter cet ouvrier : le fil principal et les autres ouvriers continuent">${sa.cancel === 'refused' ? 'réessayer' : 'arrêter'}</button>` : null}
        <span class=${'caret' + (open ? ' open' : '')}><${Icon} name="chevron" /></span>
      </div>
      ${open ? html`<div class="sub-log">
        ${shown.map((e) => (e.call
          ? html`<div class="sub-line">→ ${e.call}</div>`
          : html`<div class=${'sub-line' + (e.ok ? '' : ' fail')}><${Icon} name=${e.ok ? 'check' : 'x'} /> ${e.name}${e.preview ? ' : ' + e.preview : ''}</div>`))}
        ${sa.events.length > 50 ? html`<div class="sub-line faint">… affichage borné aux 50 derniers</div>` : null}
        ${sa.dropped ? html`<div class="sub-line faint">… ${sa.dropped} événements non conservés (chronologie bornée)</div>` : null}
      </div>` : null}
    </div>
  <//>`;
}
