// Bandeau de mise à jour llama.cpp : lecture seule, masquable jusqu'au prochain avis (UI-06).
import { html, useEffect, useState } from '../../vendor/preact-htm.js';
import { call } from '../lib/api.js';
import { Icon } from '../lib/icons.js';
import { toast } from '../state/store.js';

const KEY = 'loomLlamaUpdateDismissed';

export function UpdateBanner() {
  const [notice, setNotice] = useState(null);
  const [hidden, setHidden] = useState(() => { try { return localStorage.getItem(KEY) || ''; } catch { return ''; } });
  useEffect(() => {
    let stop = false;
    const read = async () => {
      const r = await call('/llama/update');
      if (stop || r.missing) return;
      setNotice(r.ok ? r.data?.notice || null : null);
    };
    read();
    const t1 = setTimeout(read, 45000);
    const t2 = setInterval(read, 3600000);
    return () => { stop = true; clearTimeout(t1); clearInterval(t2); };
  }, []);
  if (!notice) return null;
  const key = notice.key || notice.text || '';
  if (key === hidden) return null;
  const dismiss = () => { try { localStorage.setItem(KEY, key); } catch { /* non mémorisé */ } setHidden(key); };
  return html`<div class="banner">
    <span>${notice.text || notice.message || 'Une build llama.cpp plus récente est disponible.'}</span>
    ${notice.command ? html`<code class="mono">${notice.command}</code>
      <button type="button" class="btn-mini" onClick=${() => navigator.clipboard.writeText(notice.command).then(() => toast('commande copiée'))}>copier</button>` : null}
    <button type="button" class="icon-btn" title="Masquer jusqu'au prochain changement" aria-label="Masquer" onClick=${dismiss}><${Icon} name="x" /></button>
  </div>`;
}
