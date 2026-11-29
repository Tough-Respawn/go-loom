// Menu « Apparence » : thème, accent, accès à la console (UI-63).
import { html, useEffect, useRef } from '../../vendor/preact-htm.js';
import { emit, S } from '../state/store.js';

const THEMES = [['dark', 'Dark (sombre neutre)'], ['night', 'Bleu nuit (plus doux)'], ['azure', 'Bleu azur (plus clair)']];
const ACCENTS = [['green', 'Vert'], ['blue', 'Bleu'], ['violet', 'Violet'], ['amber', 'Ambre'], ['rose', 'Rose']];

function apply(attr, key, value) {
  document.documentElement.setAttribute(attr, value);
  try { localStorage.setItem(key, value); } catch { /* préférence non mémorisée */ }
  emit();
}

export function Appearance() {
  const ref = useRef();
  useEffect(() => {
    const close = (e) => {
      if (!ref.current?.contains(e.target) && !e.target.closest('.gear')) { S.popover = null; emit(); }
    };
    addEventListener('pointerdown', close, true);
    return () => removeEventListener('pointerdown', close, true);
  }, []);
  const root = document.documentElement;
  return html`<div class="popover appearance" ref=${ref} role="dialog" aria-label="Apparence">
    <h3>Thème</h3>
    ${THEMES.map(([id, label]) => html`<label class="check"><input type="radio" name="theme" checked=${root.dataset.theme === id}
      onChange=${() => apply('data-theme', 'loom-theme', id)} /> ${label}</label>`)}
    <h3>Accent</h3>
    <div class="swatches">${ACCENTS.map(([id, label]) => html`<button type="button" class=${'swatch a-' + id + (root.dataset.accent === id ? ' on' : '')}
      title=${label} aria-label=${label} onClick=${() => apply('data-accent', 'loom-accent', id)} />`)}</div>
    <button type="button" class="btn wide" onClick=${() => { S.popover = null; S.modal = 'console'; S.consoleTab = 'commun'; emit(); }}>Ouvrir la console de configuration</button>
    <button type="button" class="btn wide ghost" onClick=${() => { S.popover = null; S.modal = 'console'; S.consoleTab = 'manage'; emit(); }}>Gérer les modèles</button>
  </div>`;
}
