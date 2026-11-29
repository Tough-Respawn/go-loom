// Rendu du texte du modèle (UI-22, UI-23) : Markdown (marked) puis assainissement
// (DOMPurify) de tout le HTML produit, formules comprises. Jamais d'insertion brute.

const { marked, DOMPurify } = window;
marked.setOptions({ breaks: true, gfm: true });

// Liens externes : toujours dans un nouvel onglet, sans accès à la page (UI-22).
DOMPurify.addHook('afterSanitizeAttributes', (node) => {
  if (node.tagName === 'A' && /^https?:/i.test(node.getAttribute('href') || '')) {
    node.setAttribute('target', '_blank');
    node.setAttribute('rel', 'noopener noreferrer');
  }
});

const PURIFY = { ADD_TAGS: ['mjx-container', 'mjx-assistive-mml'], ADD_ATTR: ['display', 'jax', 'target', 'unselectable'] };

// protectMath met les formules de côté avant marked, qui abîmerait `_` et `*`.
export function protectMath(raw) {
  const maths = [];
  const stash = (delim, tex) => {
    // € manque aux polices TeX du bundle SVG (« Math input error ») : \text{} le rend.
    maths.push(delim + tex.replace(/€/g, '\\text{€}') + delim);
    return `@@MATH${maths.length - 1}@@`;
  };
  let s = raw;
  s = s.replace(/\$\$([\s\S]+?)\$\$/g, (_, t) => stash('$$', t));
  s = s.replace(/\\\[([\s\S]+?)\\\]/g, (_, t) => stash('$$', t.trim()));
  s = s.replace(/\\\(([\s\S]+?)\\\)/g, (_, t) => stash('$', t.trim()));
  s = s.replace(/(?<!\$)\$(?!\$)([^\n$]+?)\$(?!\$)/g, (_, t) => stash('$', t));
  return { text: s, maths };
}

const esc = (s) => s.replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

// Composition synchrone et cache par source : pendant un flux, chaque fragment re-rend
// tout le Markdown, une composition asynchrone serait effacée par le rendu suivant.
const cache = new Map();

function mathHtml(src) {
  const MJ = window.MathJax;
  if (!MJ || typeof MJ.tex2svg !== 'function') return esc(src); // composé au chargement
  const hit = cache.get(src);
  if (hit !== undefined) return hit;
  const display = src.startsWith('$$');
  const tex = display ? src.slice(2, -2) : src.slice(1, -1);
  let out;
  try {
    out = MJ.tex2svg(tex, { display }).outerHTML;
    MJ.startup?.document?.updateDocument?.();
  } catch {
    out = esc(src);
  }
  if (cache.size > 2000) cache.clear();
  cache.set(src, out);
  return out;
}

export function markdown(raw) {
  const { text, maths } = protectMath(raw || '');
  const html = marked.parse(text).replace(/@@MATH(\d+)@@/g, (_, i) => mathHtml(maths[+i] || ''));
  return DOMPurify.sanitize(html, PURIFY);
}

export const mathReady = () => typeof window.MathJax?.tex2svg === 'function';
