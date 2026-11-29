// Envoi, flux, Stop, notes en vol, transfert et commandes d'interface (UI-26, UI-33,
// UI-37, UI-39, UI-43 à UI-48, UI-53).
import { call, errorOf, post } from '../lib/api.js';
import { readSSE } from '../lib/sse.js';
import { applyEvent, closeTerminal } from './events.js';
import { dismiss, emit, S, toast } from './store.js';
import { openSession, refreshSessions } from './sessions.js';

const INTERFACE = new Set(['/add-model', '/remove-model', '/rebench', '/cancel']);

// submit route une saisie : commande d'interface, note en vol ou message (UI-45, UI-48).
export function submit(tab, text) {
  const cmd = text.split(/\s+/, 1)[0];
  if (INTERFACE.has(cmd)) {
    interfaceCommand(tab, text, cmd);
    return true;
  }
  if (tab.streaming) {
    if (tab.images.length) {
      toast('images impossibles pendant une génération, retire-les pour envoyer une note texte, ou Stop d\'abord');
      return false;
    }
    note(tab, text);
    return true;
  }
  tab.history.push(text);
  tab.hist = -1;
  const images = tab.images;
  tab.images = [];
  send(tab, text, { images });
  return true;
}

async function interfaceCommand(tab, text, cmd) {
  const r = await call('/chat', { method: 'POST', fields: { message: text, session_id: tab.sid } });
  if (!r.ok || !r.data) {
    toast(r.network && cmd === '/cancel' ? 'Annulation impossible : serveur injoignable' : errorOf(r));
    return;
  }
  const d = r.data;
  if (d.ui_action === 'cancel_interface') {
    toast(d.message || 'Commande d’interface annulée.');
    S.wizard = null;
  } else {
    S.modal = 'console';
    S.consoleTab = 'manage';
    if (d.ui_action === 'add_model' || d.ui_action === 'rebench') {
      S.wizard = { kind: d.ui_action === 'add_model' ? 'add' : 'rebench', argument: d.argument || '', sid: tab.sid, start: true };
    }
  }
  emit();
}

async function note(tab, text) {
  const r = await call('/note', { method: 'POST', fields: { text, session_id: tab.sid } });
  if (r.ok) toast('note transmise, prise en compte au prochain point d\'arrêt du modèle');
  else if (r.network) toast('note perdue : go-loom injoignable');
  else toast(r.data?.error || 'note refusée (session ?)');
}

// send ouvre un tour et lit son flux ; un flux continue hors écran (UI-13).
export async function send(tab, text, { images = [], url = '/chat', extra = {}, echo = {}, refused } = {}) {
  const shownImages = images.map((f) => URL.createObjectURL(f));
  const bubble = { kind: 'user', text, images: shownImages, ...echo };
  tab.blocks.push(bubble);
  Object.assign(tab, {
    streaming: true, startedAt: Date.now(), lastEventAt: Date.now(), firstToken: false, status: '', stopAt: 0,
    turnModel: tab.model, metrics: { sent: 0, recv: 0, tokS: null, live: true }, pin: true,
  });
  const ctl = new AbortController();
  tab.ctl = ctl;
  emit();
  let finished = false;
  try {
    const res = await post(url, { message: text, session_id: tab.sid, image: images, ...extra }, ctl.signal);
    const type = res.headers.get('Content-Type') || '';
    if (res.status === 202) {
      bubble.queued = true;
      tab.blocks.push({ kind: 'notice', text: (await res.text()).trim() || 'Message mis en file d\'attente : pris au prochain point d\'arrêt.' });
    } else if (!res.ok) {
      const body = (await res.text()).trim() || 'Requête refusée.';
      if (refused) {
        tab.blocks.splice(tab.blocks.indexOf(bubble), 1);
        refused(body);
      } else {
        tab.blocks.push({ kind: 'error', text: body });
      }
    } else if (!type.startsWith('text/event-stream')) {
      const d = await res.json().catch(() => ({}));
      tab.blocks.push({ kind: 'notice', text: d.message || d.ui_action || '' });
    } else {
      await readSSE(res, (ev) => {
        tab.lastEventAt = Date.now();
        applyEvent(tab, ev, true);
        if (ev.type === 'notice' && ev.terminal) followServerLog(tab);
        emit();
        if (ev.type === 'done') finished = true;
        return ev.type === 'done' || ev.type === 'error';
      });
    }
  } catch (e) {
    if (!ctl.signal.aborted) {
      tab.blocks.push({ kind: 'error', text: `Erreur : ${e.message} (connexion à go-loom perdue ?)` });
    }
  } finally {
    closeTerminal(tab);
    Object.assign(tab, { streaming: false, ctl: null, stopAt: 0, status: '' });
    if (tab.metrics) tab.metrics.live = false;
    emit();
    refreshSessions();
    // Le titre inféré est posé après `done`, sans événement (WEB-16) : relecture différée.
    if (finished) setTimeout(refreshSessions, 6000);
  }
}

// Bloc terminal du serveur modèle : journal relu toutes les 1,2 s jusqu'au premier signe
// du modèle (UI-30). Route absente : seules les lignes « [loom] » s'affichent.
function followServerLog(tab) {
  const term = tab.terminal;
  if (!term || term.following) return;
  term.following = true;
  const tick = async () => {
    const r = await call('/server/log?since=' + term.seq);
    if (r.ok && r.data) {
      term.seq = r.data.seq ?? term.seq;
      term.lines.push(...(r.data.lines || []));
      if (term.lines.length > 400) term.lines.splice(0, term.lines.length - 400);
      emit();
    }
    if (!term.done && !r.missing) setTimeout(tick, 1200);
  };
  tick();
}

// stop : /cancel puis lecture du flux jusqu'au bout pour voir une reprise sur note ;
// coupure après 3 s de silence ou au second Stop (UI-39).
export function stop(tab) {
  if (!tab.streaming) return;
  post('/cancel', { session_id: tab.sid }).catch(() => {});
  const ctl = tab.ctl;
  if (tab.stopAt) {
    ctl?.abort();
    return;
  }
  const at = Date.now();
  tab.stopAt = at;
  emit();
  const watch = setInterval(() => {
    if (tab.ctl !== ctl || tab.stopAt !== at) return clearInterval(watch);
    if (Date.now() - Math.max(at, tab.lastEventAt) > 3000) {
      clearInterval(watch);
      ctl?.abort();
    }
  }, 500);
}

// handoff envoie une réponse à une autre session ouverte (UI-26).
export async function handoff(src, target, text, provenance) {
  const chain = (provenance || []).map((p) => p.model || p.title).filter(Boolean);
  const route = [...chain, src.model || 'modèle par défaut', target.model || 'modèle par défaut'];
  const fields = {
    source_session_id: src.sid, handoff_id: Math.random().toString(36).slice(2, 12),
    provenance: JSON.stringify(provenance || []),
  };
  const label = target.title || 'session';
  const open = { label: 'Ouvrir', run: () => openSession(target.sid) };
  const fail = (msg) => {
    src.blocks.push({ kind: 'error', text: 'Transfert impossible : ' + msg });
    emit();
  };
  if (target.streaming) {
    const r = await call('/handoff', { method: 'POST', fields: { ...fields, message: text, session_id: target.sid } });
    if (r.status === 202) toast(`En file dans « ${label} »`, { actions: [open] });
    else fail(errorOf(r));
    return;
  }
  const id = toast(`Envoyé vers « ${label} »`, { actions: [open] });
  await send(target, text, {
    url: '/handoff', extra: fields, echo: { provenance: [{ model: src.model || 'modèle par défaut' }], route: route.join(' → ') },
    refused: (msg) => { dismiss(id); fail(msg); },
  });
}

export async function decide(tab, block, approve) {
  block.decided = approve ? 'ok' : 'no';
  emit();
  await call('/tool_decision', { method: 'POST', fields: { id: block.id, approve: approve ? '1' : '0' } });
}

export async function cancelAgent(tab, sa) {
  sa.cancel = 'pending';
  emit();
  const r = await call(`/session/${tab.sid}/subagent/${encodeURIComponent(sa.aid)}/cancel`, { method: 'POST' });
  sa.cancel = r.ok && r.data?.state === 'cancelling' ? 'accepted' : 'refused';
  if (r.missing) toast('Annulation d\'un sous-agent indisponible : route absente du serveur');
  emit();
}

// fork tronque la conversation après un message et remet son texte dans la saisie (UI-27).
export async function fork(tab, block) {
  const users = tab.blocks.filter((b) => b.kind === 'user');
  const r = await call('/fork', { method: 'POST', fields: { user_index: users.indexOf(block), text: block.text, session_id: tab.sid } });
  if (!r.ok) {
    tab.blocks.push({ kind: 'error', text: errorOf(r) });
  } else {
    tab.blocks = tab.blocks.slice(0, tab.blocks.indexOf(block) + 1);
    tab.draft = r.data?.text ?? block.text;
    tab.focusInput = true;
  }
  emit();
}

// compact allège le contexte sans appel modèle (UI-53) ; rend le libellé à afficher.
export async function compact(tab) {
  const r = await call('/compact', { method: 'POST', fields: { session_id: tab.sid } });
  if (r.status === 429) return 'génération en cours';
  if (!r.ok || !r.data) return 'erreur';
  const freed = r.data.collapsed || 0;
  tab.totals = { ...tab.totals, ...r.data };
  emit();
  return freed > 0 ? `✓ −${freed}` : 'déjà compact';
}
