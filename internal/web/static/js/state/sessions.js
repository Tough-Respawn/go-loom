// Sessions et onglets : liste, ouverture, création, suppression, import, réglages de
// la session (UI-07 à UI-10, UI-49, UI-55, UI-71 à UI-75, UI-79, UI-80).
import { call, errorOf } from '../lib/api.js';
import { kindOf } from '../lib/format.js';
import { applyEvent, fromMessages } from './events.js';
import { emit, focusedTab, modelInfo, row, S, tabFor, toast } from './store.js';
import { panes, removePane, save, show, shown, single, split } from './layout.js';

export async function refreshSessions() {
  const r = await call('/sessions');
  if (!r.ok || !r.data) return;
  S.sessions = r.data.sessions || [];
  for (const [sid, t] of S.tabs) {
    const rr = row(sid);
    if (rr && !t.streaming) t.title = rr.title || t.title; // titre inféré après le tour (WEB-16)
  }
  // Une session vierge supprimée par le serveur (WEB-29) ferme son onglet.
  for (const sid of [...S.order]) if (!row(sid) && !S.tabs.get(sid)?.streaming) closeTab(sid);
  if (S.modelsMissing) loadModels();
  emit();
}

// loadModels lit le catalogue du sélecteur ; route absente : modèles vus dans les
// lignes de session (avec leur type), sans redemander la route.
let modelsRoute = true;
export async function loadModels() {
  if (modelsRoute) {
    const r = await call('/models/config');
    if (r.ok && r.data?.models) {
      S.models = r.data.models;
      S.modelsMissing = false;
      emit();
      return;
    }
    modelsRoute = !r.missing;
  }
  const ids = new Map();
  for (const x of S.sessions) if (x.model) ids.set(x.model, x.kind);
  if (S.defaultModel && !ids.has(S.defaultModel)) ids.set(S.defaultModel, '');
  S.models = [...ids].map(([id, kind]) => ({ id, remote: kind === 'remote', image: kind === 'image', video: kind === 'video', unknown: !kind }));
  S.modelsMissing = true;
  emit();
}

// kindFor : type d'un modèle ; sans catalogue, le type de la ligne de session fait foi.
function kindFor(id, fallback) {
  const m = modelInfo(id);
  if (m && !m.unknown && !S.modelsMissing) return kindOf(m);
  return fallback || (m && !m.unknown ? kindOf(m) : 'local');
}

// activate aligne la session focus du serveur, dont dépendent /model, /thinking, /reset…
export const activate = (sid) => call('/session/activate', { method: 'POST', fields: { id: sid } });

export async function hydrate(tab) {
  if (tab.hydrated || tab.loading) return;
  tab.loading = true;
  const st = await call('/session_state?id=' + encodeURIComponent(tab.sid));
  if (!st.ok || !st.data) {
    tab.loading = false;
    if (st.status === 404) closeTab(tab.sid);
    emit();
    return;
  }
  const d = st.data;
  Object.assign(tab, {
    title: d.title || tab.title, workspace: d.workspace || '', model: d.model || '', thinking: d.thinking !== false,
    localOnly: !!d.local_only, activeTools: d.active_tools || [], disabledSkills: d.disabled_skills, totals: d.usage_totals || null,
  });
  tab.kind = kindFor(tab.model, row(tab.sid)?.kind);
  if (!tab.streaming) {
    tab.blocks = [];
    if (d.has_timeline) {
      const tl = await call(`/session/${tab.sid}/timeline`);
      for (const e of tl.data?.events || []) applyEvent(tab, { ...e.data, type: e.event }, false);
    } else {
      fromMessages(tab, d.messages);
    }
  }
  tab.history = tab.blocks.filter((b) => b.kind === 'user').map((b) => b.text);
  tab.hydrated = true;
  tab.loading = false;
  emit();
}

// openSession : déjà affichée, son panneau prend le focus ; sinon elle s'affiche dans
// le panneau focalisé (UI-07).
export function openSession(sid) {
  const tab = tabFor(sid);
  if (!S.order.includes(sid)) S.order.push(sid);
  if (shown(sid)) S.focus = sid;
  else show(sid);
  save();
  focusChanged();
  hydrate(tab);
  emit();
}

// focusChanged : le serveur suit la session focalisée (contrôles globaux, UI-16).
export function focusChanged() {
  if (S.focus) activate(S.focus);
}

// openParallel ajoute un panneau à droite ; session déjà affichée : le dernier onglet
// ouvert non affiché est pris (UI-14).
export function openParallel(sid = S.focus) {
  const target = sid && !shown(sid) ? sid : S.order.filter((x) => !shown(x)).pop();
  if (!target) {
    toast("rien à scinder : ouvre un autre onglet d'abord");
    return;
  }
  if (split(target)) {
    if (!S.order.includes(target)) S.order.push(target);
    hydrate(tabFor(target));
    focusChanged();
  }
  emit();
}

export function singleView() {
  single();
  emit();
}

export function closeTab(sid) {
  const i = S.order.indexOf(sid);
  if (i >= 0) S.order.splice(i, 1);
  if (shown(sid) && !removePane(sid)) {
    // Panneau unique : le dernier onglet ouvert non affiché le remplace, sinon vide.
    const next = S.order.filter((x) => !shown(x)).pop() || null;
    panes()[0].sid = next;
    S.focus = next;
    if (next) {
      hydrate(tabFor(next));
      focusChanged();
    }
  }
  if (!S.tabs.get(sid)?.streaming) S.tabs.delete(sid); // un flux en cours continue (À ne pas reproduire)
  save();
  emit();
}

// newSession crée une session avec le dossier et le modèle affichés (UI-10).
export async function newSession() {
  const cur = focusedTab();
  const model = cur?.model || S.defaultModel;
  const workspace = cur?.workspace || S.workspace;
  const r = await call('/session/new', { method: 'POST', fields: { workspace, model } });
  if (!r.ok || !r.data) {
    toast('Création impossible : ' + errorOf(r));
    return null;
  }
  const d = r.data;
  S.defaultModel = d.model || model;
  S.sessions = [d, ...S.sessions.filter((x) => x.id !== d.id)];
  const tab = tabFor(d.id);
  Object.assign(tab, { title: d.title, model: d.model, kind: d.kind, workspace: d.workspace, hydrated: true, thinking: true });
  openSession(d.id);
  refreshSessions();
  return tab;
}

export async function deleteSession(sid) {
  const r = await call('/session/delete', { method: 'POST', fields: { id: sid } });
  if (!r.ok) {
    toast(errorOf(r));
    return false;
  }
  S.sessions = S.sessions.filter((x) => x.id !== sid);
  S.selection.delete(sid);
  if (S.order.includes(sid) || shown(sid)) closeTab(sid);
  emit();
  return true;
}

export async function importSession(file) {
  const r = await call('/session/import', { method: 'POST', fields: { file } });
  if (!r.ok || !r.data?.id) {
    toast(r.network ? 'import impossible (serveur injoignable ?)' : (r.data?.error || r.text || 'import impossible'));
    return;
  }
  toast('conversation importée' + (r.data.model ? ` (modèle : ${r.data.model})` : ''));
  S.sessions = [r.data, ...S.sessions.filter((x) => x.id !== r.data.id)];
  openSession(r.data.id);
}

// Réglages qui ciblent la session focus du serveur : on l'active d'abord.
async function onFocus(tab, url, fields) {
  await activate(tab.sid);
  return call(url, { method: 'POST', fields });
}

export async function setThinking(tab, on) {
  const r = await onFocus(tab, '/thinking', { thinking: on ? '1' : '0' });
  if (r.ok) tab.thinking = r.text === '1';
  else toast(errorOf(r));
  emit();
}

export async function setPrivate(tab, on) {
  const r = await onFocus(tab, '/local_only', { local_only: on ? '1' : '0' });
  if (r.ok) tab.localOnly = r.text === '1';
  else toast(errorOf(r)); // la case reprend l'état précédent (UI-80)
  emit();
}

export async function setModel(tab, id) {
  const r = await onFocus(tab, '/model', { model: id });
  const trig = r.headers?.get('HX-Trigger');
  if (!r.ok || trig) {
    let msg = errorOf(r);
    try { msg = JSON.parse(trig).loomToast || msg; } catch { /* message brut */ }
    toast(msg); // sélecteur remis sur le modèle de la session (UI-55)
    emit();
    return;
  }
  tab.model = id;
  tab.kind = kindFor(id);
  S.defaultModel = id;
  const rr = row(tab.sid);
  if (rr) Object.assign(rr, { model: id, kind: tab.kind });
  emit();
}

export async function setWorkspace(tab, path) {
  const r = await call('/session/workspace', { method: 'POST', fields: { workspace: path, session_id: tab.sid } });
  if (!r.ok) return false;
  tab.workspace = r.data?.workspace || path;
  S.workspace = tab.workspace;
  emit();
  return true;
}

// setTools envoie les outils cochés et apprend la liste complète du fragment rendu.
export async function setTools(tab, names) {
  const r = await onFocus(tab, '/tools', { tool: names });
  if (!r.ok) {
    toast(errorOf(r));
    return;
  }
  tab.activeTools = names;
  const doc = new DOMParser().parseFromString(r.text, 'text/html');
  const found = [...doc.querySelectorAll('input[name=tool]')].map((i) => i.value);
  if (found.length) S.tools = found;
  emit();
}

export async function resetConversation(tab) {
  const r = await onFocus(tab, '/reset', {});
  if (!r.ok) {
    toast(errorOf(r));
    return;
  }
  Object.assign(tab, { blocks: [], totals: null, metrics: null, history: [] });
  emit();
}
