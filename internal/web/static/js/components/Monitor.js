// Moniteur machine docké en bas de la barre latérale, modèle local seulement (UI-57).
import { html, useEffect, useState } from '../../vendor/preact-htm.js';
import { call } from '../lib/api.js';

const HIST = 48;

function Spark({ values }) {
  const pts = values.map((v, i) => `${(i / (HIST - 1)) * 100},${20 - (Math.max(0, Math.min(100, v)) / 100) * 20}`).join(' ');
  return html`<svg class="spark" viewBox="0 0 100 20" preserveAspectRatio="none" aria-hidden="true"><polyline points=${pts} /></svg>`;
}

// Bar : used et total dans l'unité de /sysmon, per = nombre de ces unités par Go (WEB-52).
function Bar({ used, total, per }) {
  if (used == null || !total) return html`<span class="muted">n/d</span>`;
  const pct = Math.min(100, (used / total) * 100);
  return html`<span class="mbar"><span style=${{ width: pct + '%' }} /></span><span class="mono">${(used / per).toFixed(1)}/${(total / per).toFixed(1)} Go</span>`;
}

const gpuName = (n) => (n || '').replace(/\((TM|R)\)/gi, '').replace(/^(NVIDIA GeForce|AMD|Intel)\s*/i, '').replace(/\s+Graphics$/i, '');

export function Monitor({ visible }) {
  const [d, setD] = useState(null);
  const [hist, setHist] = useState({ cpu: [], gpu: [] });
  const [gone, setGone] = useState(false);
  useEffect(() => {
    if (!visible || gone) return undefined;
    let stop = false;
    const tick = async () => {
      const r = await call('/sysmon');
      if (stop) return;
      if (r.missing) { setGone(true); return; }
      if (r.ok && r.data) {
        setD(r.data);
        setHist((h) => ({
          cpu: [...h.cpu, r.data.cpu ?? 0].slice(-HIST),
          gpu: [...h.gpu, r.data.gpu?.util ?? 0].slice(-HIST),
        }));
      }
      setTimeout(() => !stop && tick(), 1200);
    };
    tick();
    return () => { stop = true; };
  }, [visible, gone]);
  if (!visible || gone || !d) return null;
  const g = d.gpu || {};
  const dl = d.downloads || [];
  return html`<div class="monitor mono">
    <div class="mon-head">${g.name ? gpuName(g.name) : 'GPU indisponible'}${g.temp != null ? ` · ${g.temp}°C` : ''}${g.power != null ? ` · ${g.power} W` : ''}</div>
    <div class="mon-row"><span>CPU</span><${Spark} values=${hist.cpu} /><span>${d.cpu != null ? Math.round(d.cpu) + '%' : 'n/d'}</span></div>
    ${g.util != null ? html`<div class="mon-row"><span>GPU</span><${Spark} values=${hist.gpu} /><span>${Math.round(g.util)}%</span></div>` : null}
    <div class="mon-row"><span>RAM</span><${Bar} used=${d.ram?.used} total=${d.ram?.total} per=${2 ** 30} /></div>
    ${g.mem_total ? html`<div class="mon-row"><span>VRAM</span><${Bar} used=${g.mem_used} total=${g.mem_total} per=${1024} /></div>` : null}
    ${g.mem_free != null ? html`<div class="muted small" title=${g.shared ? 'Puce intégrée : au-delà de sa mémoire réservée, elle emprunte à la RAM. Place pour un modèle, selon la RAM libre.' : null}>${(g.mem_free / 1024).toFixed(1)} Go libres${g.shared ? ' avec la RAM' : ''}</div>` : null}
    ${dl.length ? html`<div class="mon-row"><span>DDL</span><span class="mbar"><span style=${{ width: (dl[0].pct || 0) + '%' }} /></span>
      <span>${dl[0].pct != null ? Math.round(dl[0].pct) + '%' : `${Math.round(dl[0].done_mb)} Mo`}</span></div>
      <div class="muted small">téléchargement · ${dl[0].id}${dl.length > 1 ? ` (+${dl.length - 1})` : ''}</div>` : null}
  </div>`;
}
