// Zone de saisie : envoi, notes en vol, Stop, historique, palette « / », images
// (UI-12, UI-39, UI-43 à UI-47).
import { html, useEffect, useLayoutEffect, useMemo, useRef, useState } from '../../vendor/preact-htm.js';
import { call } from '../lib/api.js';
import { Icon } from '../lib/icons.js';
import { stop, submit } from '../state/chat.js';
import { newSession } from '../state/sessions.js';
import { emit, S, toast } from '../state/store.js';

const MAX_IMAGES = 6;

export function addImages(tab, files) {
  const imgs = [...files].filter((f) => f.type.startsWith('image/'));
  if (!imgs.length) return;
  const room = MAX_IMAGES - tab.images.length;
  tab.images = [...tab.images, ...imgs.slice(0, Math.max(0, room))];
  if (imgs.length > room) toast(`${MAX_IMAGES} images au plus par message : ${imgs.length - Math.max(0, room)} ignorée(s)`);
  emit();
}

async function loadCommands() {
  if (S.commands) return;
  S.commands = [];
  const r = await call('/commands');
  S.commands = r.data?.commands || [];
  emit();
}

const placeholder = (w) => (w < 340 ? 'Écris une demande…'
  : w < 560 ? 'Écris une demande… (« / » commandes)'
    : 'Écris une demande, Loom agit avec ses outils… (« / » pour les commandes)');

export function Composer({ tab, sid, focused, width }) {
  const ta = useRef();
  const file = useRef();
  const [idx, setIdx] = useState(0);
  const [palOff, setPalOff] = useState(false);
  const text = tab.draft;
  const items = useMemo(() => {
    if (palOff || !text.startsWith('/') || /\s/.test(text)) return [];
    return (S.commands || []).filter((c) => c.name.toLowerCase().startsWith(text.toLowerCase()));
  }, [text, palOff, S.commands]);
  const sel = items.length ? ((idx % items.length) + items.length) % items.length : 0;

  useEffect(() => { loadCommands(); }, []);
  useLayoutEffect(() => {
    const el = ta.current;
    if (!el) return;
    el.style.height = 'auto';
    el.style.height = Math.min(el.scrollHeight, 200) + 'px';
    if (tab.focusInput && focused) {
      tab.focusInput = false;
      el.focus();
      el.setSelectionRange(el.value.length, el.value.length);
    }
  });

  const setText = (v) => {
    tab.draft = v;
    setPalOff(false);
    setIdx(0);
    emit();
  };

  // tab.draft et non `text` : le rendu est différé d'une image (emit), Entrée frappée juste
  // après la saisie verrait encore le brouillon du rendu précédent.
  const send = async () => {
    const raw = tab.draft;
    const value = raw.trim();
    if (!value) return;
    let target = tab;
    if (!sid) {
      target = await newSession();
      if (!target) return;
      target.images = tab.images;
      tab.images = [];
    }
    tab.draft = '';
    if (!submit(target, value)) tab.draft = raw; // refus : le texte reste
    emit();
  };

  const complete = (c) => setText(c.name + ' ');

  const onKey = (e) => {
    if (items.length) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        e.preventDefault();
        setIdx(sel + (e.key === 'ArrowDown' ? 1 : -1));
        return;
      }
      if (e.key === 'Tab') {
        e.preventDefault();
        complete(items[sel]);
        return;
      }
      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopPropagation();
        setPalOff(true);
        return;
      }
      if (e.key === 'Enter' && !e.shiftKey && text !== items[sel].name) {
        e.preventDefault();
        complete(items[sel]);
        return;
      }
    }
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      send();
      return;
    }
    const el = e.currentTarget;
    if (e.key === 'ArrowUp' && el.selectionStart === 0 && el.selectionEnd === 0 && tab.history.length) {
      e.preventDefault();
      tab.hist = tab.hist < 0 ? tab.history.length - 1 : Math.max(0, tab.hist - 1);
      tab.draft = tab.history[tab.hist];
      emit();
    } else if (e.key === 'ArrowDown' && tab.hist >= 0) {
      e.preventDefault();
      tab.hist += 1;
      if (tab.hist >= tab.history.length) tab.hist = -1;
      tab.draft = tab.hist < 0 ? '' : tab.history[tab.hist];
      emit();
    }
  };

  const previews = useMemo(() => tab.images.map((f) => URL.createObjectURL(f)), [tab.images]);
  const stopping = tab.streaming && tab.stopAt;

  return html`<div class="composer" onDragOver=${(e) => e.dataTransfer.types.includes('Files') && e.preventDefault()}
      onDrop=${(e) => { if (e.dataTransfer.files.length) { e.preventDefault(); addImages(tab, e.dataTransfer.files); } }}>
    ${items.length ? html`<ul class="palette" role="listbox">
      ${items.map((c, i) => html`<li role="option" aria-selected=${i === sel} class=${i === sel ? 'sel' : ''}
        onMouseEnter=${() => setIdx(i)} onMouseDown=${(e) => { e.preventDefault(); complete(c); ta.current.focus(); }}>
        <span class="mono">${c.usage || c.name}</span><span class="muted">${c.description}</span></li>`)}
    </ul>` : null}
    ${tab.images.length ? html`<div class="thumbs">${previews.map((u, i) => html`<span class="thumb">
      <img src=${u} alt="" /><button type="button" title="Retirer" aria-label="Retirer"
        onClick=${() => { tab.images = tab.images.filter((_, j) => j !== i); emit(); }}><${Icon} name="x" /></button></span>`)}</div>` : null}
    <div class="composer-row">
      <button type="button" class="icon-btn" title="Joindre une image" aria-label="Joindre une image" onClick=${() => file.current.click()}><${Icon} name="clip" /></button>
      <input type="file" accept="image/*" multiple hidden ref=${file} onChange=${(e) => { addImages(tab, e.target.files); e.target.value = ''; }} />
      <textarea ref=${ta} rows="1" value=${text} placeholder=${placeholder(width)} aria-label="Message"
        onInput=${(e) => setText(e.target.value)} onKeyDown=${onKey} onBlur=${() => setTimeout(() => setPalOff(true), 120)}
        onFocus=${() => setPalOff(false)}></textarea>
      ${tab.streaming
        ? html`<button type="button" class="btn stop" onClick=${() => stop(tab)}
            title=${stopping ? 'Arrêt demandé : cliquer encore coupe tout de suite' : 'Arrêter la génération'}>${stopping ? 'Arrêt…' : 'Stop'}</button>`
        : html`<button type="button" class="btn send" onClick=${send} disabled=${!text.trim()}>Envoyer</button>`}
    </div>
  </div>`;
}
