'use strict';
// Page minimale : POST /chat (FormData) puis lecture du flux SSE via fetch.
// Tout contenu reçu passe par textContent / append(string), jamais innerHTML.
const thread = document.getElementById('thread');
const form = document.getElementById('composer');
const input = document.getElementById('input');
const send = document.getElementById('send');
const usage = document.getElementById('usage');

function el(tag, cls, text) {
  const n = document.createElement(tag);
  if (cls) n.className = cls;
  if (text != null) n.textContent = text;
  return n;
}

const scroll = () => { thread.scrollTop = thread.scrollHeight; };

function addMsg(cls, text) {
  const m = el('div', 'msg ' + cls, text);
  thread.append(m);
  scroll();
  return m;
}

function setBusy(busy) {
  input.disabled = busy;
  send.disabled = busy;
  if (!busy) input.focus();
}

// Gestionnaire d'événements d'un tour. Renvoie true quand le tour est fini.
function turn(box) {
  let cur = null, curKind = '';
  const tools = new Map();
  // Les fragments consécutifs d'un même type vont dans le même bloc ;
  // un changement de type (texte, raisonnement, outil) ouvre un nouveau bloc.
  const block = (kind, make) => {
    if (curKind !== kind) { cur = make(); box.append(cur); curKind = kind; }
    return cur;
  };
  const tool = (ev) => {
    const key = ev.id || ev.name;
    let t = tools.get(key);
    if (!t) {
      const card = el('details', 'tool');
      const sum = el('summary');
      t = {
        card, n: 0,
        target: el('span', 'target'),
        state: el('span', 'state'),
        preview: el('div', 'preview'),
      };
      sum.append(el('span', 'name', ev.name || 'outil'), t.target, t.state, t.preview);
      card.append(sum);
      box.append(card);
      curKind = 'tool';
      tools.set(key, t);
    }
    return t;
  };

  return (ev) => {
    switch (ev.type) {
      case 'text':
        block('text', () => el('div', 'text')).append(ev.text || '');
        break;
      case 'reasoning':
        block('reasoning', () => {
          const d = el('details', 'reasoning');
          d.append(el('summary', '', 'Raisonnement'), el('div', 'body'));
          return d;
        }).lastChild.append(ev.text || '');
        break;
      case 'tool_begin':
        tool(ev).state.textContent = 'préparation';
        break;
      case 'tool_args': {
        const t = tool(ev);
        t.n += ev.n || 0;
        t.state.textContent = `préparation (${t.n} car.)`;
        break;
      }
      case 'tool_call':
        tool(ev).state.textContent = 'en cours';
        break;
      case 'tool_result': {
        const t = tool(ev);
        t.card.classList.add(ev.ok ? 'ok' : 'fail');
        t.state.textContent = ev.ok ? 'réussi' : 'échec';
        t.target.textContent = ev.path || ev.cmd || '';
        t.preview.textContent = ev.preview || '';
        if (ev.out_full) t.card.append(el('pre', '', ev.out_full));
        break;
      }
      case 'usage':
        usage.textContent = `Tokens : ${ev.total_tokens ?? 0} (entrée ${ev.prompt_tokens ?? 0}, `
          + `sortie ${ev.completion_tokens ?? 0}, cache ${ev.cached_tokens ?? 0})`;
        break;
      case 'error':
        box.append(el('div', 'error', ev.message || 'Erreur inconnue'));
        scroll();
        return true;
      case 'done':
        return true;
    }
    scroll();
    return false;
  };
}

async function sendMessage(text) {
  addMsg('user', text);
  setBusy(true);
  try {
    const fd = new FormData();
    fd.append('message', text);
    const res = await fetch('/chat', { method: 'POST', body: fd });
    if (!res.ok) {
      const body = (await res.text()).trim();
      addMsg('error', body || (res.status === 429 ? 'Session occupée' : `Erreur ${res.status}`));
      return;
    }
    const handle = turn(addMsg('assistant'));
    const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
    let buf = '';
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += value.replace(/\r/g, '');
      let i;
      while ((i = buf.indexOf('\n\n')) >= 0) {
        const frame = buf.slice(0, i);
        buf = buf.slice(i + 2);
        const data = frame.split('\n').filter((l) => l.startsWith('data:'))
          .map((l) => l.slice(5).replace(/^ /, '')).join('\n');
        if (data && handle(JSON.parse(data))) { reader.cancel(); return; }
      }
    }
  } catch (e) {
    addMsg('error', 'Erreur : ' + e.message);
  } finally {
    setBusy(false);
  }
}

input.addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
    e.preventDefault();
    form.requestSubmit();
  }
});

form.addEventListener('submit', (e) => {
  e.preventDefault();
  const text = input.value.trim();
  if (!text || input.disabled) return;
  input.value = '';
  sendMessage(text);
});
