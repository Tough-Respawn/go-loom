// Script classique, exécuté avant le premier rendu : thème et accent mémorisés (UI-63),
// configuration de MathJax avant son chargement (UI-23). Aucun script en ligne (CSP).
(function () {
  var root = document.documentElement;
  var theme = 'dark';
  var accent = 'green';
  try {
    theme = localStorage.getItem('loom-theme') || theme;
    accent = localStorage.getItem('loom-accent') || accent;
  } catch (e) { /* stockage bloqué : défauts */ }
  root.setAttribute('data-theme', theme);
  root.setAttribute('data-accent', accent);
  window.MathJax = {
    tex: {
      inlineMath: [['$', '$'], ['\\(', '\\)']],
      displayMath: [['$$', '$$'], ['\\[', '\\]']],
    },
    options: { enableMenu: false },
    // Glyphes en chemins directs : l'assainissement retire les <use> d'un cache partagé.
    svg: { fontCache: 'none' },
    startup: {
      typeset: false,
      pageReady: function () {
        return window.MathJax.startup.defaultPageReady().then(function () {
          window.__mathjaxReady = true;
          document.dispatchEvent(new Event('mathjax-ready'));
        });
      },
    },
  };
})();
