// Fil de conversation (UI-21 à UI-42) : un composant par sorte de bloc.
import { html, useLayoutEffect, useMemo, useRef, useState } from '../../vendor/preact-htm.js';
import { size } from '../lib/format.js';
import { Icon } from '../lib/icons.js';
import { markdown } from '../lib/render.js';
import { decide, fork, handoff } from '../state/chat.js';
import { emit, S, tabFor } from '../state/store.js';
import { Step } from './Step.js';
import { SubagentCard } from './Subagent.js';
import { Arena, LogLine, ToolCard } from './ToolCard.js';

const EXAMPLES = [
  'Lis le README de ce dossier et résume ce que fait le projet.',
  'Lance les tests et corrige la première erreur que tu trouves.',
  'Cherche sur le web la dernière version de llama.cpp et dis-moi ce qui change.',
];

export function EmptyState({ tab }) {
  const pick = (text) => {
    tab.draft = text;
    tab.focusInput = true;
    emit();
  };
  return html`<div class="empty">
    <p>Écris une demande. Loom agit avec ses outils : lire, écrire, exécuter, chercher.</p>
    <div class="examples">${EXAMPLES.map((e) => html`<button type="button" class="example" onClick=${() => pick(e)}>${e}</button>`)}</div>
    <p class="keys-hint"><kbd>/</kbd> commandes <kbd>?</kbd> raccourcis clavier <kbd>Entrée</kbd> envoyer</p>
  </div>`;
}

async function copy(text, setLabel) {
  try {
    await navigator.clipboard.writeText(text);
    setLabel('copié');
  } catch {
    setLabel('échec');
  }
  setTimeout(() => setLabel('copier'), 1200);
}

function CopyButton({ text }) {
  const [label, setLabel] = useState('copier');
  return html`<button type="button" class="btn-mini" onClick=${() => copy(text, setLabel)}>${label}</button>`;
}

// Bouton « copier » de chaque bloc de code : le code est lu avant l'ajout du bouton.
function addCodeButtons(root) {
  for (const pre of root?.querySelectorAll('pre') || []) {
    if (pre.querySelector('.code-copy')) continue;
    const code = pre.textContent;
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'btn-mini code-copy';
    b.textContent = 'copier';
    b.addEventListener('click', () => copy(code, (l) => { b.textContent = l; }));
    pre.append(b);
  }
}

function SendTo({ tab, b }) {
  const targets = S.order.filter((sid) => sid !== tab.sid).map((sid) => tabFor(sid));
  const go = (t) => handoff(tab, t, b.text, b.provenance);
  const click = (e) => {
    if (targets.length === 1) return go(targets[0]);
    const r = e.currentTarget.getBoundingClientRect();
    targets.sort((x, y) => (y.sid === S.focus) - (x.sid === S.focus));
    S.menu = {
      x: r.left, y: r.bottom + 4,
      items: targets.map((t) => ({ label: t.title, sub: t.model || 'modèle par défaut', active: t.sid === S.focus, run: () => go(t) })),
    };
    emit();
  };
  return html`<button type="button" class="btn-mini no-focus" disabled=${!targets.length} onClick=${click}
    title=${targets.length ? 'Envoyer cette réponse comme message dans une autre session ouverte' : 'Aucune autre session ouverte : ouvre un autre onglet pour y envoyer ce message'}>→ envoyer</button>`;
}

function Answer({ tab, b, live }) {
  const ref = useRef();
  const body = useMemo(() => markdown(b.text), [b.text, S.mathVersion]);
  useLayoutEffect(() => addCodeButtons(ref.current), [body]);
  return html`<${Step} icon="chat" cls="answer">
    ${b.model ? html`<div class="who">${b.model}</div>` : null}
    <div class=${'md' + (live ? ' streaming' : '')} ref=${ref} dangerouslySetInnerHTML=${{ __html: body }} />
    ${live ? null : html`<div class="answer-actions"><${SendTo} tab=${tab} b=${b} /><${CopyButton} text=${b.text} /></div>`}
  <//>`;
}

function Reasoning({ b, live }) {
  const [open, setOpen] = useState(false);
  const folded = !live && !open;
  return html`<${Step} icon="think" cls="think" pulse=${live}>
    <div class=${'reasoning' + (live ? ' live' : '') + (folded ? ' folded' : '')} role=${live ? null : 'button'} tabindex=${live ? null : 0}
      title=${live ? null : open ? 'Replier' : 'Lire toute la réflexion'} onClick=${() => !live && setOpen(!open)}>${b.text}</div>
  <//>`;
}

// User : un message tapé reste du texte brut ; une réponse transférée (provenance,
// UI-26) est du Markdown de modèle, rendu et assaini comme une réponse.
function User({ tab, b, uidx }) {
  const from = b.provenance?.length ? b.provenance[b.provenance.length - 1] : null;
  const route = b.route || (b.provenance || []).map((p) => p.model || p.title).join(' → ');
  const body = useMemo(() => (from ? markdown(String(b.text || '').replace(/\r\n?/g, '\n')) : ''), [b.text, from, S.mathVersion]);
  return html`<div class=${'user-msg' + (b.queued ? ' queued' : '')} id=${`u-${tab.sid}-${uidx}`}>
    ${b.queued ? html`<span class="badge warn" title="En file : sera pris au prochain point d'arrêt">en file</span>` : null}
    ${from ? html`<span class="badge" title=${'Parcours : ' + route}>transféré depuis ${from.model || from.title || 'une session'}</span>` : null}
    ${from ? html`<div class="md" dangerouslySetInnerHTML=${{ __html: body }} />` : html`<div class="user-text">${b.text}</div>`}
    ${b.images?.length ? html`<div class="user-images">${b.images.map((u) => html`<img src=${u} alt="" />`)}</div>` : null}
    ${tab.streaming ? null : html`<button type="button" class="btn-mini fork" title="Repartir de ce message" onClick=${() => fork(tab, b)}>↩ repartir</button>`}
  </div>`;
}

function Artifact({ b }) {
  const [bad, setBad] = useState(false);
  return html`<${Step} icon="image" cls="artifact">
    <div class="artifact-head"><span class="mono">${b.name}</span> · ${size(b.size)} · <a href=${b.url} target="_blank" rel="noopener">ouvrir</a></div>
    ${bad ? html`<div class="muted">Ce fichier n'est pas une image lisible (contenu invalide pour son extension).</div>`
      : html`<img class="artifact-img" src=${b.url} alt=${b.name} loading="lazy" onError=${() => setBad(true)} />`}
  <//>`;
}

function Request({ tab, b }) {
  return html`<${Step} icon="shield" cls=${'request' + (b.decided ? ' decided' : '')}>
    <div><b>${b.name}</b> veut s'exécuter : <span class="mono">${b.summary}</span></div>
    ${b.decided ? html`<div class="muted">→ ${b.decided === 'ok' ? 'autorisé' : 'refusé'}</div>`
      : html`<div class="row-actions">
        <button type="button" class="btn" onClick=${() => decide(tab, b, true)}>Autoriser</button>
        <button type="button" class="btn ghost" onClick=${() => decide(tab, b, false)}>Refuser</button></div>`}
  <//>`;
}

function Terminal({ b }) {
  const ref = useRef();
  useLayoutEffect(() => { if (ref.current) ref.current.scrollTop = ref.current.scrollHeight; });
  return html`<${Step} icon="terminal" cls="terminal" pulse=${!b.done}>
    <div class="tool-head"><span class="tool-name">serveur modèle</span><span class="tool-state">${b.done ? html`<${Icon} name="check" />` : '…'}</span></div>
    <pre class="term" ref=${ref}>${b.lines.slice(-400).join('\n')}</pre>
  <//>`;
}

function Block({ tab, b, live, uidx }) {
  switch (b.kind) {
    case 'user': return html`<${User} tab=${tab} b=${b} uidx=${uidx} />`;
    case 'answer': return html`<${Answer} tab=${tab} b=${b} live=${live} />`;
    case 'reasoning': return html`<${Reasoning} b=${b} live=${live} />`;
    case 'tool': return html`<${ToolCard} t=${b} />`;
    case 'arena': return html`<${Arena} tab=${tab} b=${b} />`;
    case 'subagent': return html`<${SubagentCard} tab=${tab} sa=${b} />`;
    case 'log': return html`<${LogLine} b=${b} />`;
    case 'artifact': return html`<${Artifact} b=${b} />`;
    case 'request': return html`<${Request} tab=${tab} b=${b} />`;
    case 'terminal': return html`<${Terminal} b=${b} />`;
    case 'harness':
    case 'monitor':
      return html`<${Step} icon=${b.kind === 'harness' ? 'shield' : 'gauge'} cls="voice">
        <div class="voice-band">${b.kind === 'harness' ? 'LOOM · ' + b.label : 'monitor · ' + b.label}</div>
        <div class="voice-text">${b.text}</div><//>`;
    case 'error': return html`<${Step} icon="alert" cls="error"><div class="error-text">${b.text}</div><//>`;
    case 'notice': return html`<div class="notice">${b.text}</div>`;
    default: return null;
  }
}

export function Thread({ tab }) {
  const n = tab.blocks.length;
  let uidx = -1;
  return html`<div class="thread">
    ${tab.blocks.map((b, i) => {
      if (b.kind === 'tool' && b.arena) return null; // déjà dans son arène (UI-32)
      if (b.kind === 'user') uidx += 1;
      return html`<${Block} key=${i} tab=${tab} b=${b} live=${tab.streaming && i === n - 1} uidx=${uidx} />`;
    })}
  </div>`;
}
