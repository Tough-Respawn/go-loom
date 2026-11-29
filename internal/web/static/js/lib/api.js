// Accès HTTP au serveur go-loom. Une route pas encore servie (404 du routeur Go,
// « 404 page not found », ou 405) est signalée par `missing` pour que l'écran l'affiche
// au lieu de casser.

function form(fields) {
  const fd = new FormData();
  for (const [k, v] of Object.entries(fields || {})) {
    if (v == null) continue;
    if (Array.isArray(v)) v.forEach((x) => fd.append(k, x));
    else fd.append(k, v);
  }
  return fd;
}

// post envoie un formulaire (multipart) et rend la réponse brute.
export function post(url, fields, signal) {
  return fetch(url, { method: 'POST', body: form(fields), signal });
}

// call rend {ok, status, data, text, missing} sans jamais lever : réseau coupé = status 0.
export async function call(url, { method = 'GET', fields, json, signal } = {}) {
  const init = { method, signal };
  if (json !== undefined) {
    init.headers = { 'Content-Type': 'application/json' };
    init.body = JSON.stringify(json);
  } else if (fields) {
    init.body = form(fields);
  }
  let res;
  try {
    res = await fetch(url, init);
  } catch (e) {
    return { ok: false, status: 0, data: null, text: '', missing: false, network: true };
  }
  const text = await res.text().catch(() => '');
  let data = null;
  try { data = JSON.parse(text); } catch { /* corps texte */ }
  const missing = res.status === 405 || (res.status === 404 && text.startsWith('404 page not found'));
  return { ok: res.ok, status: res.status, data, text: text.trim(), missing, headers: res.headers };
}

// errorOf rend le message lisible d'une réponse en échec.
export function errorOf(r, fallback = 'Requête refusée.') {
  if (r.network) return 'serveur injoignable';
  if (r.missing) return 'route absente du serveur';
  return (r.data && (r.data.error || r.data.message)) || r.text || fallback;
}
