// readSSE lit un flux `text/event-stream` de go-loom (une ligne `data:` JSON par
// événement, WEB-10) et appelle onEvent pour chacun ; onEvent rend true pour arrêter.
export async function readSSE(res, onEvent) {
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let buf = '';
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return;
    buf += value.replace(/\r/g, '');
    let i;
    while ((i = buf.indexOf('\n\n')) >= 0) {
      const block = buf.slice(0, i);
      buf = buf.slice(i + 2);
      const data = block.split('\n').filter((l) => l.startsWith('data:'))
        .map((l) => l.slice(5).replace(/^ /, '')).join('\n');
      if (!data) continue;
      let ev;
      try { ev = JSON.parse(data); } catch { continue; }
      if (onEvent(ev)) {
        reader.cancel().catch(() => {});
        return;
      }
    }
  }
}
