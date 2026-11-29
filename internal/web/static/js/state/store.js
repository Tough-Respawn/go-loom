// État de la page : un seul objet, muté par les modules d'état, puis emit() redessine
// au prochain cadre (un rendu par cadre, même à des centaines de fragments par seconde).
import { useEffect, useReducer } from '../../vendor/preact-htm.js';

export const INIT = JSON.parse(document.getElementById('loom-init')?.textContent || '{}');

export const S = {
  sessions: INIT.sessions || [], // lignes de GET /sessions, la plus récente en tête
  tabs: new Map(), // sid -> onglet (garde son flux même fermé)
  order: [], // onglets ouverts, dans l'ordre de la barre
  tree: { sid: null }, // disposition : {sid} ou {dir, ratio, a, b} (UI-20)
  focus: null, // sid du panneau focalisé
  full: null, // sid du panneau en plein écran (UI-18)
  drop: null, // calque de dépôt {sid, zone}
  models: [], // [{id, remote, image, video, desc}]
  modelsMissing: false,
  defaultModel: INIT.model || '',
  workspace: INIT.workspace || '',
  toasts: [],
  menu: null, // menu contextuel {x, y, items}
  modal: null, // 'keys' | 'console'
  consoleTab: 'commun',
  wizard: null, // assistant d'ajout ou de recalibration {kind, argument}
  drawer: null, // tiroir de skill
  popover: null, // 'appearance'
  selection: new Set(), // multi-sélection de sessions (UI-73)
  confirm: null, // confirmation en ligne : clé de l'élément
  permission: '', // permission_mode lu sur /config/effective
  sidebar: false, // barre latérale ouverte sur petit écran (UI-03)
  commands: null, // catalogue de la palette (WEB-40)
  tools: null, // [{name, checked}] appris de POST /tools
  mathVersion: 0, // incrémenté au chargement de MathJax : formules recomposées
};

const subs = new Set();
let queued = false;

export function emit() {
  if (queued) return;
  queued = true;
  requestAnimationFrame(() => {
    queued = false;
    subs.forEach((f) => f());
  });
}

// useStore abonne le composant racine ; ses enfants lisent S directement.
export function useStore() {
  const [, force] = useReducer((n) => n + 1, 0);
  useEffect(() => {
    subs.add(force);
    return () => subs.delete(force);
  }, []);
  return S;
}

export const row = (sid) => S.sessions.find((r) => r.id === sid);
export const modelInfo = (id) => S.models.find((m) => m.id === id);

// tabFor rend l'onglet d'une session, créé au besoin (non hydraté).
export function tabFor(sid) {
  let t = S.tabs.get(sid);
  if (!t) {
    const r = row(sid) || {};
    t = {
      sid, hydrated: false, loading: false, blocks: [], title: r.title || 'Session', model: r.model || '',
      kind: r.kind || 'local', workspace: r.workspace || '', thinking: true, localOnly: false, activeTools: [],
      draft: '', images: [], history: [], hist: -1, streaming: false, ctl: null, stopAt: 0, lastEventAt: 0,
      startedAt: 0, firstToken: false, status: '', metrics: null, totals: null, pin: true, noteDedupe: false,
    };
    S.tabs.set(sid, t);
  }
  return t;
}

export const focusedTab = () => (S.focus ? S.tabs.get(S.focus) : null);

let toastSeq = 0;

// toast affiche un message en bas au centre ; duration 0 = persistant (UI-05).
export function toast(text, { actions = [], duration = 8000 } = {}) {
  const t = { id: ++toastSeq, text, actions, leaving: false };
  S.toasts = [...S.toasts, t];
  emit();
  if (duration > 0) setTimeout(() => dismiss(t.id), duration);
  return t.id;
}

export function dismiss(id) {
  const t = S.toasts.find((x) => x.id === id);
  if (!t || t.leaving) return;
  t.leaving = true;
  emit();
  setTimeout(() => {
    S.toasts = S.toasts.filter((x) => x.id !== id);
    emit();
  }, 160);
}

// Préférences du navigateur (UI-82) : tout accès protégé, le stockage peut être bloqué.
export function load(key) {
  try { return JSON.parse(localStorage.getItem(key) || 'null'); } catch { return null; }
}

export function store(key, value) {
  try { localStorage.setItem(key, typeof value === 'string' ? value : JSON.stringify(value)); } catch { /* ignoré */ }
}
