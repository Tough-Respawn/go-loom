// Vue partagée (UI-14 à UI-20) : arbre binaire de panneaux, feuilles {sid}, nœuds
// {dir: 'row'|'col', ratio, a, b}. Une session est affichée dans un panneau au plus.
import { S, store, toast } from './store.js';

export const MAX_PANES = 4;
export const isLeaf = (n) => !n.dir;
export const panes = (n = S.tree) => (isLeaf(n) ? [n] : [...panes(n.a), ...panes(n.b)]);
export const shown = (sid) => panes().some((p) => p.sid === sid);

function find(sid, n = S.tree, parent = null) {
  if (isLeaf(n)) return n.sid === sid ? { node: n, parent } : null;
  return find(sid, n.a, n) || find(sid, n.b, n);
}

export function save() {
  store('loomPanes', { tree: S.tree });
  store('loomTabs', S.order);
}

// show affiche sid dans le panneau focalisé (ou le seul panneau vide).
export function show(sid) {
  const target = find(S.focus) || { node: panes()[0] };
  target.node.sid = sid;
  S.focus = sid;
  save();
}

// split ajoute un panneau à côté de target ; faux s'il y en a déjà 4.
export function split(sid, { dir = 'row', before = false, target = S.focus } = {}) {
  if (panes().length >= MAX_PANES) {
    toast('4 panneaux maximum');
    return false;
  }
  const hit = find(target);
  if (!hit) return false;
  const node = hit.node;
  const old = { sid: node.sid };
  delete node.sid;
  Object.assign(node, { dir, ratio: 0.5, a: before ? { sid } : old, b: before ? old : { sid } });
  S.full = null;
  S.focus = sid;
  save();
  return true;
}

// removePane ferme le panneau de sid (jamais le dernier) ; l'onglet reste ouvert.
export function removePane(sid) {
  const hit = find(sid);
  if (!hit || !hit.parent) return false;
  const p = hit.parent;
  const sibling = p.a === hit.node ? p.b : p.a;
  for (const k of Object.keys(p)) delete p[k];
  Object.assign(p, sibling);
  if (S.full === sid) S.full = null;
  if (S.focus === sid) S.focus = panes()[0].sid;
  save();
  return true;
}

export function single() {
  S.tree = { sid: S.focus };
  S.full = null;
  save();
}

// drop applique un dépôt glissé (UI-19) : centre = remplace ou échange, bord = scinde.
export function drop(target, zone, src) {
  if (!src || src === target) return;
  if (zone === 'center') {
    const a = find(target);
    const b = find(src);
    if (b) b.node.sid = target;
    a.node.sid = src;
    S.focus = src;
    save();
    return;
  }
  if (shown(src) && !removePane(src)) return;
  split(src, { dir: zone === 'left' || zone === 'right' ? 'row' : 'col', before: zone === 'left' || zone === 'top', target });
}

// restore relit une disposition mémorisée : au moins une scission et 2 sessions encore
// connues ; 4 feuilles max, doublons ignorés, feuille invalide remplacée par sa sœur.
export function restore(saved, known) {
  const seen = new Set();
  const clean = (n) => {
    if (!n || typeof n !== 'object') return null;
    if (!n.dir) {
      if (!known.has(n.sid) || seen.has(n.sid) || seen.size >= MAX_PANES) return null;
      seen.add(n.sid);
      return { sid: n.sid };
    }
    if (n.dir !== 'row' && n.dir !== 'col') return null;
    const a = clean(n.a);
    const b = clean(n.b);
    if (!a || !b) return a || b;
    return { dir: n.dir, ratio: Math.min(0.85, Math.max(0.15, Number(n.ratio) || 0.5)), a, b };
  };
  const t = clean(saved?.tree);
  return t && t.dir ? t : null;
}
