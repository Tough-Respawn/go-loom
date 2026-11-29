// Formats d'affichage : nombres de tokens, heures relatives, tailles.

// tokens : « k » dès 1 000 (1 décimale sous 10 k), « M » dès 1 000 000 (2 sous 10 M) (UI-51).
export function tokens(n) {
  n = Number(n) || 0;
  if (n >= 1e6) return (n / 1e6).toFixed(n < 1e7 ? 2 : 0).replace(/\.(\d*?)0+$/, '.$1').replace(/\.$/, '') + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(n < 1e4 ? 1 : 0).replace(/\.0$/, '') + 'k';
  return String(n);
}

// relTime : arrondi vers le bas, jamais « il y a 60 min » ni « il y a 24 h » (UI-71).
export function relTime(iso, now = Date.now()) {
  const t = Date.parse(iso);
  if (!t) return '';
  const s = Math.max(0, Math.floor((now - t) / 1000));
  if (s < 60) return "à l'instant";
  const m = Math.floor(s / 60);
  if (m < 60) return `il y a ${m} min`;
  const h = Math.floor(m / 60);
  if (h < 24) return `il y a ${h} h`;
  const d = Math.floor(h / 24);
  if (d === 1) return 'hier';
  if (d < 30) return `il y a ${d} j`;
  const dt = new Date(t);
  return `${String(dt.getDate()).padStart(2, '0')}/${String(dt.getMonth() + 1).padStart(2, '0')}`;
}

export const fullDate = (iso) => {
  const t = Date.parse(iso);
  return t ? new Date(t).toLocaleString('fr-FR') : '';
};

export const size = (n) => (n >= 1024 ? `${Math.round(n / 1024)} Ko` : `${n} o`);

// kindOf rend le type d'un modèle : local, remote, image, video.
export const kindOf = (m) => (!m ? 'local' : m.video ? 'video' : m.image ? 'image' : m.remote ? 'remote' : 'local');
