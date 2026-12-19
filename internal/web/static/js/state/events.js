// Traduction des événements du flux (WEB-11) en blocs du fil. La même fonction sert au
// direct et au rejeu du journal (UI-42) : le fil rejoué est celui vu en direct.
import { row } from './store.js';

const NOTE_PREFIX = /^\[User note received mid-turn[^\]]*\]\s*/;
const TERMINAL_CLOSERS = new Set(['text', 'reasoning', 'tool_begin', 'tool_call', 'error', 'done']);
const last = (a) => a[a.length - 1];

// userText retire les notes du harnais d'un message utilisateur affiché.
export function userText(s) {
  return String(s || '')
    .replace(NOTE_PREFIX, '')
    .replace(/^\[Changement de dossier de travail : [\s\S]*?\[Fin du changement de dossier\]\s*/, '');
}

function toolOf(tab, ev) {
  if (ev.id) return tab.blocks.find((b) => b.kind === 'tool' && b.id === ev.id);
  // Sans id (compaction, workflow) : seule une carte encore en cours de même nom est
  // reprise ; une seconde compaction ajoute sa propre carte (À ne pas reproduire).
  return tab.blocks.findLast((b) => b.kind === 'tool' && !b.id && b.name === ev.name && b.state === 'run');
}

function newTool(tab, ev, state) {
  const t = { kind: 'tool', id: ev.id || '', name: ev.name || 'outil', n: 0, state, live: '' };
  if (tab.arenaIds?.has(t.id)) t.arena = true;
  tab.blocks.push(t);
  return t;
}

function agent(tab, id) {
  return tab.blocks.find((b) => b.kind === 'subagent' && b.aid === id);
}

function pushEvent(sa, e) {
  sa.events.push(e);
  if (sa.events.length > 60) sa.events.shift();
}

function closeTerminal(tab) {
  const t = tab.terminal;
  if (!t) return;
  t.done = true;
  tab.terminal = null;
}

// applyEvent mute l'onglet selon un événement ; live = flux en direct (sinon rejeu).
export function applyEvent(tab, ev, live) {
  const dedupe = tab.noteDedupe;
  tab.noteDedupe = false;
  if (live && TERMINAL_CLOSERS.has(ev.type)) closeTerminal(tab);
  const b = last(tab.blocks);
  switch (ev.type) {
    case 'text':
      if (live) tab.firstToken = true;
      tab.status = '';
      if (b?.kind === 'answer') b.text += ev.text || '';
      else tab.blocks.push({ kind: 'answer', text: ev.text || '', model: live ? tab.turnModel : '', provenance: ev.provenance });
      break;
    case 'reasoning':
      if (live) tab.firstToken = true;
      if (b?.kind === 'reasoning') b.text += ev.text || '';
      else tab.blocks.push({ kind: 'reasoning', text: ev.text || '' });
      break;
    case 'tool_begin':
      if (live) tab.firstToken = true;
      if (!toolOf(tab, ev)) newTool(tab, ev, 'args');
      break;
    case 'tool_args': {
      const t = toolOf(tab, ev);
      if (t) t.n += ev.n || 0;
      break;
    }
    case 'tool_call': {
      const t = (ev.id && toolOf(tab, ev)) || newTool(tab, ev, 'run');
      t.state = 'run';
      if (ev.name) t.name = ev.name;
      break;
    }
    case 'parallel':
      tab.arenaIds = new Set([...(tab.arenaIds || []), ...(ev.ids || [])]);
      for (const x of tab.blocks) if (x.kind === 'tool' && tab.arenaIds.has(x.id)) x.arena = true;
      tab.blocks.push({ kind: 'arena', ids: ev.ids || [], names: ev.names || [] });
      break;
    case 'tool_stream': {
      const t = toolOf(tab, ev);
      if (t) t.live = (t.live + (ev.text || '') + '\n').slice(-1400);
      break;
    }
    case 'tool_request':
      if (live) tab.blocks.push({ kind: 'request', id: ev.id, name: ev.name, summary: ev.summary || '', decided: '' });
      break;
    case 'tool_result': {
      if (!ev.id && !ev.name) {
        tab.blocks.push({ kind: 'log', ok: ev.ok, text: ev.preview || '' });
        break;
      }
      const t = toolOf(tab, ev) || newTool(tab, ev, 'run');
      Object.assign(t, {
        state: ev.ok ? 'ok' : 'fail', preview: ev.preview || '', path: ev.path || '', cmd: ev.cmd || '',
        detail: ev.detail || '', inFull: ev.in_full || '', outFull: ev.out_full || '', live: '',
      });
      break;
    }
    case 'artifact':
      tab.blocks.push({ kind: 'artifact', name: ev.name, url: ev.url, size: ev.size || 0 });
      break;
    case 'harness':
      tab.blocks.push({ kind: 'harness', label: ev.kind || 'garde-fou', text: ev.text || '' });
      break;
    case 'monitor_event':
      tab.blocks.push({ kind: 'monitor', label: ev.description || ev.monitor_id || 'monitor', text: ev.text || '' });
      break;
    case 'user':
      tab.blocks.push({ kind: 'user', text: userText(ev.content), provenance: ev.provenance || null });
      tab.noteDedupe = live;
      break;
    case 'note': // suit toujours le `user` de la même note, sauf à la reprise (WEB-24)
      if (!dedupe) tab.blocks.push({ kind: 'user', text: userText(ev.text), provenance: ev.provenance || null });
      break;
    case 'metrics':
      tab.metrics = { sent: ev.sent || 0, recv: ev.recv || 0, tokS: ev.tok_s, live: true };
      break;
    case 'totals':
      tab.totals = ev;
      break;
    case 'subagent_start':
      tab.blocks.push({
        kind: 'subagent', aid: ev.agent_id, label: ev.label || 'sous-agent', model: ev.model_resolved || ev.model_requested || '',
        tin: 0, tout: 0, t0: live ? Date.now() : 0, duration: null, status: 'run', reason: '', tool: '', events: [],
        dropped: 0, cancel: '',
      });
      break;
    case 'subagent_tool_call': {
      const sa = agent(tab, ev.agent_id);
      if (sa) { sa.tool = ev.name; pushEvent(sa, { call: ev.name }); }
      break;
    }
    case 'subagent_tool_result': {
      const sa = agent(tab, ev.agent_id);
      if (sa) { sa.tool = ''; pushEvent(sa, { name: ev.name, ok: ev.ok, preview: ev.preview || '' }); }
      break;
    }
    case 'subagent_usage': {
      const sa = agent(tab, ev.agent_id);
      if (sa) { sa.tin = ev.prompt_tokens || 0; sa.tout = ev.completion_tokens || 0; }
      break;
    }
    case 'subagent_end': {
      const sa = agent(tab, ev.agent_id);
      if (!sa) break;
      Object.assign(sa, {
        status: ev.status || 'completed', reason: ev.stop_reason || '', duration: ev.duration_s ?? null,
        dropped: ev.events_dropped || 0, tool: '',
      });
      if (ev.prompt_tokens != null) { sa.tin = ev.prompt_tokens; sa.tout = ev.completion_tokens || 0; }
      break;
    }
    case 'workspace':
      tab.workspace = ev.path || tab.workspace;
      break;
    case 'session_title': {
      tab.title = ev.title || tab.title;
      const r = row(tab.sid);
      if (r) r.title = tab.title;
      break;
    }
    case 'status':
      tab.status = ev.label || '';
      break;
    case 'notice':
      if (!live) break;
      if (ev.terminal) {
        if (!tab.terminal) {
          tab.terminal = { kind: 'terminal', lines: [], done: false, seq: ev.seq || 0 };
          tab.blocks.push(tab.terminal);
        }
        tab.terminal.lines.push('[loom] ' + (ev.text || ''));
      } else {
        tab.blocks.push({ kind: 'notice', text: ev.text || '' });
      }
      break;
    case 'error':
      tab.blocks.push({ kind: 'error', text: 'Erreur : ' + (ev.message || 'erreur inconnue') });
      break;
    default:
      break;
  }
}

// fromMessages reconstruit un fil sans journal : textes utilisateur et réponse (UI-42).
// Appels d'outils, résultats et recadrages du harnais ([LOOM]) n'y figurent pas.
export function fromMessages(tab, messages) {
  const text = (c) => (typeof c === 'string' ? c : Array.isArray(c) ? c.filter((p) => p.type === 'text').map((p) => p.text).join('\n') : '');
  for (const m of messages || []) {
    const t = text(m.content);
    if (m.role === 'user' && t && !t.startsWith('[Interrupted') && !t.startsWith('[LOOM]\n')) tab.blocks.push({ kind: 'user', text: userText(t) });
    if (m.role === 'assistant' && t) {
      const answer = t.replace(/\n*\[Actions de ce tour : [^\]]*\]\s*$/, '');
      if (answer) tab.blocks.push({ kind: 'answer', text: answer, model: '' });
    }
  }
}

export { closeTerminal };
