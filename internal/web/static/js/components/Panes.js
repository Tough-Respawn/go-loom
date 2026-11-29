// Arbre des panneaux et séparateurs redimensionnables (UI-18, UI-20).
import { html } from '../../vendor/preact-htm.js';
import { save } from '../state/layout.js';
import { emit, S } from '../state/store.js';
import { Pane } from './Pane.js';

function resize(e, node) {
  e.preventDefault();
  const box = e.currentTarget.parentElement.getBoundingClientRect();
  const move = (ev) => {
    const r = node.dir === 'row' ? (ev.clientX - box.left) / box.width : (ev.clientY - box.top) / box.height;
    node.ratio = Math.min(0.85, Math.max(0.15, r));
    emit();
  };
  const up = () => {
    removeEventListener('pointermove', move);
    removeEventListener('pointerup', up);
    document.body.classList.remove('resizing');
    save();
  };
  document.body.classList.add('resizing');
  addEventListener('pointermove', move);
  addEventListener('pointerup', up);
}

function Node({ node }) {
  if (!node.dir) return html`<${Pane} key=${node.sid || 'vide'} sid=${node.sid} />`;
  const pct = (node.ratio * 100).toFixed(2);
  return html`<div class=${'split ' + node.dir}>
    <div class="split-a" style=${{ flexBasis: pct + '%' }}><${Node} node=${node.a} /></div>
    <div class="sep" role="separator" aria-orientation=${node.dir === 'row' ? 'vertical' : 'horizontal'} onPointerDown=${(e) => resize(e, node)} />
    <div class="split-b"><${Node} node=${node.b} /></div>
  </div>`;
}

export function Panes() {
  return html`<div class="panes">${S.full ? html`<${Pane} key=${S.full} sid=${S.full} />` : html`<${Node} node=${S.tree} />`}</div>`;
}
