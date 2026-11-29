// Cartes d'outil (UI-29), arène d'appels parallèles (UI-32) et lignes de journal.
import { html, useState } from '../../vendor/preact-htm.js';
import { Icon, toolIcon } from '../lib/icons.js';
import { Step } from './Step.js';

const running = (t) => t.state === 'args' || t.state === 'run';

function Status({ t }) {
  if (running(t)) return t.n ? `${t.n} car.` : '…';
  return html`<${Icon} name=${t.state === 'ok' ? 'check' : 'x'} />`;
}

// IoLine : aperçu d'une ligne, dépliable si multiligne ou plus de 90 caractères.
function IoLine({ tag, short, full, force = false }) {
  const [open, setOpen] = useState(false);
  full = full || short || '';
  short = String(short || full).split('\n')[0];
  const canOpen = force || full.includes('\n') || full.length > 90 || full !== short;
  return html`<div class=${'io' + (open ? ' open' : '')}>
    <button type="button" class="io-tag" disabled=${!canOpen} aria-expanded=${open} onClick=${() => setOpen(!open)}>${tag}</button>
    ${open ? html`<pre class="io-full">${full}</pre>` : html`<span class="io-short" onClick=${() => canOpen && setOpen(true)}>${short}</span>`}
  </div>`;
}

function Body({ t, force }) {
  const input = t.cmd || t.path || t.inFull || '';
  return html`
    ${input || force ? html`<${IoLine} tag="IN" short=${input} full=${t.inFull || input} force=${force} />` : null}
    ${running(t) ? null : html`<${IoLine} tag="OUT" short=${t.preview} full=${t.outFull || t.detail || t.preview} force=${force} />`}
    ${running(t) && t.live ? html`<pre class="tool-live">${t.live}</pre>` : null}`;
}

export function ToolCard({ t }) {
  return html`<${Step} icon=${toolIcon(t.name)} cls=${'tool ' + t.state} pulse=${running(t)}>
    <div class="tool-card">
      <div class="tool-head"><span class="tool-name">${t.name}</span><span class="tool-state"><${Status} t=${t} /></span></div>
      <${Body} t=${t} />
    </div>
  <//>`;
}

const NAMES = ['Zidane', 'Messi', 'Ronaldo', 'Mbappé', 'Ronaldinho', 'Maradona', 'Benzema', 'Mahrez', 'Salah', 'Modrić', 'Iniesta', 'Neymar'];

// agentName : prénom déterministe pour un appel du groupe (UI-32).
export function agentName(seed, i) {
  let h = 0;
  for (const c of String(seed || '')) h = (h * 31 + c.charCodeAt(0)) >>> 0;
  return NAMES[(h + i) % NAMES.length];
}

export function Arena({ tab, b }) {
  const tools = b.ids.map((id) => tab.blocks.find((x) => x.kind === 'tool' && x.id === id));
  const busy = tools.some((t) => !t || running(t));
  return html`<${Step} icon="agents" cls="arena" pulse=${busy}>
    <div class="arena-title">${b.ids.length} agents en parallèle${busy ? html`<span class="blink" />` : null}</div>
    <div class="arena-grid">
      ${tools.map((t, i) => {
        const name = agentName(b.ids.join(','), i);
        return html`<div class=${'agent-card ' + (t ? t.state : 'args')} key=${b.ids[i]}>
          <div class="agent-head">
            <span class="avatar">${name[0]}</span><span class="agent-name">${name}</span>
            <span class="agent-tool">${t?.name || b.names[i] || ''}</span>
            <span class="tool-state">${t ? html`<${Status} t=${t} />` : '…'}</span>
          </div>
          ${t ? html`<${Body} t=${t} force=${true} />` : null}
        </div>`;
      })}
    </div>
  <//>`;
}

export function LogLine({ b }) {
  return html`<div class=${'log-line' + (b.ok === false ? ' fail' : '')}>${b.text}</div>`;
}
