'use strict';
// Page minimale : sessions (liste, création, ouverture, suppression), POST /chat
// (FormData) puis lecture du flux SSE via fetch.
// Tout contenu reçu passe par textContent / append(string), jamais innerHTML.
const thread = document.getElementById('thread');
const form = document.getElementById('composer');
const input = document.getElementById('input');
const send = document.getElementById('send');
const usage = document.getElementById('usage');
const titleEl = document.getElementById('title');
const list = document.getElementById('sessions');
const init = JSON.parse(document.getElementById('loom-init').textContent || '{}');
let current = init.active_session || '';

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

function post(url, fields) {
  const fd = new FormData();
  for (const [k, v] of Object.entries(fields || {})) fd.append(k, v);
  return fetch(url, { method: 'POST', body: fd });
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
      case 'note':
        box.append(el('div', 'note', ev.text || ''));
        curKind = 'note';
        break;
      case 'notice':
        box.append(el('div', 'notice', ev.text || ''));
        curKind = 'notice';
        break;
      case 'session_title':
        titleEl.textContent = ev.title || 'go-loom';
        refresh();
        break;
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

// Rejoue le journal d'affichage d'une session (GET /session/<id>/timeline).
async function replay(id) {
  thread.replaceChildren();
  usage.textContent = '';
  if (!id) return;
  const res = await fetch(`/session/${id}/timeline`);
  if (!res.ok) return;
  let handle = null;
  for (const { event, data } of (await res.json()).events) {
    if (event === 'user') {
      addMsg('user', data.content || '');
      handle = null;
      continue;
    }
    if (!handle) handle = turn(addMsg('assistant'));
    handle({ type: event, ...data });
  }
}

async function refresh() {
  const res = await fetch('/sessions');
  if (!res.ok) return;
  const { sessions } = await res.json();
  list.replaceChildren(...sessions.map((s) => {
    const li = el('li', s.id === current ? 'current' : '');
    const open = el('button', 'open', s.title || 'Session');
    open.type = 'button';
    open.title = s.workspace || '';
    open.addEventListener('click', () => activate(s.id));
    const del = el('button', 'delete', '×');
    del.type = 'button';
    del.setAttribute('aria-label', `Supprimer « ${s.title || 'Session'} »`);
    del.addEventListener('click', () => remove(s.id, s.title));
    li.append(open, del);
    if (s.id === current) titleEl.textContent = s.title || 'go-loom';
    return li;
  }));
}

async function activate(id) {
  const res = await post('/session/activate', { id });
  if (!res.ok) return;
  current = id;
  await replay(id);
  refresh();
}

async function remove(id, title) {
  if (!confirm(`Supprimer la session « ${title || 'Session'} » ?`)) return;
  const res = await post('/session/delete', { id });
  if (!res.ok) {
    addMsg('error', (await res.text()).trim() || `Erreur ${res.status}`);
    return;
  }
  if (id === current) {
    const { active } = await (await fetch('/sessions')).json();
    current = active || '';
    await replay(current);
  }
  refresh();
}

document.getElementById('new-session').addEventListener('click', async () => {
  const res = await post('/session/new');
  if (!res.ok) return;
  current = (await res.json()).id;
  titleEl.textContent = 'Nouvelle session';
  await replay('');
  refresh();
  input.focus();
});

async function sendMessage(text) {
  addMsg('user', text);
  setBusy(true);
  try {
    const fields = { message: text };
    if (current) fields.session_id = current;
    const res = await post('/chat', fields);
    if (res.status === 202) {
      addMsg('notice', (await res.text()).trim());
      return;
    }
    if (!res.ok) {
      const body = (await res.text()).trim();
      addMsg('error', body || `Erreur ${res.status}`);
      return;
    }
    if (!(res.headers.get('Content-Type') || '').startsWith('text/event-stream')) {
      const data = await res.json();
      addMsg('notice', data.message || data.ui_action || JSON.stringify(data));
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
    if (!current) {
      const { active } = await (await fetch('/sessions')).json();
      current = active || '';
    }
    refresh();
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

replay(current);
refresh();
