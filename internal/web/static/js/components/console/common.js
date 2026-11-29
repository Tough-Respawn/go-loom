// Briques partagées des onglets de la console : chargement tolérant à une route absente.
import { html, useEffect, useState } from '../../../vendor/preact-htm.js';
import { call, errorOf } from '../../lib/api.js';

// useLoad lit une route GET ; reload() la relit.
export function useLoad(url) {
  const [state, setState] = useState({ loading: true });
  const [n, setN] = useState(0);
  useEffect(() => {
    let live = true;
    call(url).then((r) => live && setState({ loading: false, r }));
    return () => { live = false; };
  }, [url, n]);
  return [state, () => setN((x) => x + 1)];
}

// Gate affiche « Chargement… », une route absente ou une erreur, sinon ses enfants.
export function Gate({ state, route, children }) {
  if (state.loading) return html`<p class="muted">Chargement…</p>`;
  const r = state.r;
  if (r.missing) return html`<p class="notice-box">Indisponible : le serveur ne sert pas encore <span class="mono">${route}</span>.</p>`;
  if (!r.ok) return html`<p class="error-text">${errorOf(r)}</p>`;
  return children(r.data);
}

// useFlash : libellé temporaire (coche d'enregistrement, statut).
export function useFlash() {
  const [msg, setMsg] = useState('');
  const flash = (text, ms = 1400) => {
    setMsg(text);
    if (ms) setTimeout(() => setMsg(''), ms);
  };
  return [msg, flash];
}
