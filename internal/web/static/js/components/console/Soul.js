// Onglet « Sessions » : export et import de l'Âme (.soul), jauge de phrase de passe
// (UI-76 à UI-78).
import { html, useEffect, useRef, useState } from '../../../vendor/preact-htm.js';
import { call, errorOf } from '../../lib/api.js';
import { Icon } from '../../lib/icons.js';
import { refreshSessions } from '../../state/sessions.js';
import { Gate, useLoad } from './common.js';

function Passphrase({ value, setValue, confirm, setConfirm, onVerdict, withConfirm }) {
  const [shown, setShown] = useState(false);
  const [verdict, setVerdict] = useState({ text: '', ok: false });
  const timer = useRef();
  useEffect(() => {
    if (!withConfirm) return undefined;
    clearTimeout(timer.current);
    if (!value) { setVerdict({ text: '', ok: false }); onVerdict(false); return undefined; }
    timer.current = setTimeout(async () => {
      const r = await call('/soul/passphrase/check', { method: 'POST', fields: { passphrase: value } });
      if (!r.ok || !r.data) { setVerdict({ text: errorOf(r), ok: false }); onVerdict(false); return; }
      const { score, ok, crack_display: crack } = r.data;
      const same = value === confirm;
      const text = !ok ? `trop faible (${score}/4), allonge ou clique générer`
        : !same ? `force ${score}/4, les deux champs ne correspondent pas` : `force ${score}/4, crack estimé : ${crack}`;
      setVerdict({ text, ok: ok && same });
      onVerdict(ok && same);
    }, 250);
    return () => clearTimeout(timer.current);
  }, [value, confirm]);
  const generate = async () => {
    const r = await call('/soul/passphrase/generate', { method: 'POST' });
    if (!r.ok || !r.data?.passphrase) { setVerdict({ text: errorOf(r), ok: false }); return; }
    setValue(r.data.passphrase);
    setConfirm(r.data.passphrase);
    setShown(false);
    setVerdict({ text: 'phrase générée, clique l\'œil pour la lire et la mémoriser', ok: false });
  };
  const type = shown ? 'text' : 'password';
  const eye = shown ? 'Masquer la phrase de passe' : 'Afficher la phrase de passe';
  return html`<label class="field"><span>Phrase de passe</span><span class="pass">
      <input type=${type} value=${value} autocomplete="off" onInput=${(e) => setValue(e.target.value)} />
      <button type="button" class="icon-btn" aria-pressed=${shown} aria-label=${eye} title=${eye} onClick=${() => setShown(!shown)}><${Icon} name=${shown ? 'eyeOff' : 'eye'} /></button>
      ${withConfirm ? html`<button type="button" class="btn-mini" onClick=${generate}>générer</button>` : null}</span></label>
    ${withConfirm ? html`<label class="field"><span>Confirmation</span><input type=${type} value=${confirm} autocomplete="off" onInput=${(e) => setConfirm(e.target.value)} /></label>
      <p class=${'small ' + (verdict.ok ? 'good' : 'error-text')}>${verdict.text}</p>` : null}`;
}

function Export() {
  const [state] = useLoad('/soul/sessions');
  const [all, setAll] = useState(true);
  const [picked, setPicked] = useState(null);
  const [dest, setDest] = useState('');
  const [pass, setPass] = useState('');
  const [conf, setConf] = useState('');
  const [strong, setStrong] = useState(false);
  const [msg, setMsg] = useState('');
  const run = async (ids) => {
    setMsg('export…');
    const r = await call('/soul/export', { method: 'POST', fields: { passphrase: pass, session_ids: ids.join(','), dest_dir: dest } });
    setMsg(r.ok && r.data ? `exporté : ${r.data.path} (${Math.round((r.data.size || 0) / 1024)} Ko, ${r.data.sessions} session(s))` : errorOf(r));
  };
  return html`<${Gate} state=${state} route="GET /soul/sessions">${(d) => {
    const list = d.sessions || [];
    const sel = picked || new Set(list.map((s) => s.id));
    const ids = all ? list.map((s) => s.id) : [...sel];
    return html`<h3>Conversations à emporter</h3>
      <label class="check"><input type="checkbox" checked=${all} onChange=${(e) => setAll(e.target.checked)} /> toutes les sessions</label>
      <div class="soul-list">${list.map((s) => html`<label class="check small"><input type="checkbox" disabled=${all} checked=${all || sel.has(s.id)}
        onChange=${(e) => { const n = new Set(sel); if (e.target.checked) n.add(s.id); else n.delete(s.id); setPicked(n); }} />
        ${s.title} <span class="muted">${(s.updated_at || '').slice(0, 10)}</span></label>`)}</div>
      <p class="muted small">Mémoire, identité et skills sont toujours inclus.</p>
      <label class="field"><span>Dossier de destination</span><input class="mono" value=${dest} onInput=${(e) => setDest(e.target.value)} /></label>
      <${Passphrase} value=${pass} setValue=${setPass} confirm=${conf} setConfirm=${setConf} onVerdict=${setStrong} withConfirm=${true} />
      <button type="button" class="btn" disabled=${!strong || !dest.trim()} onClick=${() => run(ids)}>Exporter</button>
      <p class="small">${msg}</p>`;
  }}<//>`;
}

function Import() {
  const [file, setFile] = useState('');
  const [pass, setPass] = useState('');
  const [msg, setMsg] = useState('');
  const run = async () => {
    setMsg('import…');
    const r = await call('/soul/import', { method: 'POST', fields: { file, passphrase: pass } });
    if (!r.ok || !r.data?.report) return setMsg(errorOf(r));
    const x = r.data.report;
    const skills = (x.skills_learned?.ajoutes || 0) + (x.skills_user?.ajoutes || 0);
    setMsg(`importé : ${x.sessions?.ajoutees || 0} session(s) ajoutée(s), ${x.sessions?.remplacees || 0} remplacée(s), `
      + `${x.sessions?.ignorees || 0} ignorée(s) ; skills +${skills} ; mémoire +${x.memoire?.ajoutes || 0}`);
    return refreshSessions(); // liste à jour sans rechargement
  };
  return html`<label class="field"><span>Fichier .soul</span><input class="mono" value=${file} onInput=${(e) => setFile(e.target.value)} /></label>
    <${Passphrase} value=${pass} setValue=${setPass} />
    <p class="muted small">Fusion sans perte : rien n'est écrasé, les conflits sont posés à côté.</p>
    <button type="button" class="btn" disabled=${!file.trim() || !pass} onClick=${run}>Importer</button>
    <p class="small">${msg}</p>`;
}

export function Soul() {
  const [mode, setMode] = useState('export');
  return html`<div class="seg">
      <button type="button" class=${mode === 'export' ? 'on' : ''} onClick=${() => setMode('export')}>Exporter</button>
      <button type="button" class=${mode === 'import' ? 'on' : ''} onClick=${() => setMode('import')}>Importer</button></div>
    ${mode === 'export' ? html`<${Export} />` : html`<${Import} />`}`;
}
