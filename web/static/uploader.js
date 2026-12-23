'use strict';
// Chunked, resumable uploader shared by the app and public request pages.
// Interrupted uploads resume from the server's offset, including after a page
// reload (the upload id is remembered in localStorage per file).
window.RVUpload = (function () {
  const HDR = { 'X-Requested-With': 'raccvault' };
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

  function keyFor(base, file, extra) {
    return `rv-up:${base}:${extra.folder_id || ''}:${file.name}:${file.size}:${file.lastModified}`;
  }

  async function errorText(res) {
    try { return (await res.json()).error || res.statusText; } catch (_) { return res.statusText; }
  }

  async function create(base, file, extra, cancel, onWait) {
    for (let tries = 0; ; tries++) {
      const res = await fetch(base, {
        method: 'POST', credentials: 'same-origin',
        headers: { ...HDR, 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: file.name, size: file.size, ...extra }),
      });
      if (res.ok) return res.json();
      // Many files at once can hit the server's rate limit: wait for our turn.
      if (res.status !== 429 || tries >= 60) throw new Error(await errorText(res));
      if (onWait) onWait();
      await sleep((Number(res.headers.get('Retry-After')) || 5) * 1000);
      if (cancel.cancelled) throw new Error('cancelled');
    }
  }

  async function status(base, id) {
    const res = await fetch(`${base}/${id}`, { method: 'HEAD', credentials: 'same-origin', headers: HDR });
    if (res.status === 404) return null;
    if (!res.ok) throw new Error(`status ${res.status}`);
    return Number(res.headers.get('Upload-Offset'));
  }

  function sendChunk(base, id, offset, blob, onProgress, xhrRef) {
    return new Promise((resolve) => {
      const xhr = new XMLHttpRequest();
      xhrRef.current = xhr;
      xhr.open('PATCH', `${base}/${id}`);
      xhr.setRequestHeader('X-Requested-With', 'raccvault');
      xhr.setRequestHeader('Upload-Offset', String(offset));
      xhr.setRequestHeader('Content-Type', 'application/offset+octet-stream');
      xhr.upload.onprogress = (e) => onProgress(offset + e.loaded);
      xhr.onload = () => resolve(xhr);
      xhr.onerror = () => resolve(null);
      xhr.onabort = () => resolve('abort');
      xhr.send(blob);
    });
  }

  // upload(base, file, extra, {onProgress, cancelRef}) resolves with the file JSON.
  async function upload(base, file, extra = {}, opts = {}) {
    const onProgress = opts.onProgress || (() => {});
    const cancel = opts.cancelRef || {};
    // Encrypted files can't resume after a reload (their key lives only in
    // this page), so they aren't remembered.
    const key = file.sliceAsync ? null : keyFor(base, file, extra);
    const store = key ? localStorage : { getItem: () => null, setItem() {}, removeItem() {} };
    let id = store.getItem(key);
    let offset = null;
    let chunk = 16 * 1024 * 1024;
    if (id) offset = await status(base, id).catch(() => null);
    if (offset === null) {
      const up = await create(base, file, extra, cancel, opts.onWait);
      id = up.id; offset = 0; chunk = up.chunk_bytes || chunk;
      store.setItem(key, id);
    }
    cancel.id = id;
    onProgress(offset);
    let failures = 0;
    for (;;) {
      if (cancel.cancelled) throw new Error('cancelled');
      const end = Math.min(offset + chunk, file.size);
      const xhr = await sendChunk(base, id, offset, file.sliceAsync ? await file.sliceAsync(offset, end) : file.slice(offset, end), onProgress, cancel);
      if (xhr === 'abort') throw new Error('cancelled');
      if (xhr && xhr.status === 201) {
        store.removeItem(key);
        onProgress(file.size);
        return JSON.parse(xhr.responseText);
      }
      if (xhr && (xhr.status === 204 || xhr.status === 409)) {
        offset = Number(xhr.getResponseHeader('Upload-Offset'));
        failures = 0;
        continue;
      }
      if (xhr && xhr.status >= 400 && xhr.status < 500 && xhr.status !== 408 && xhr.status !== 429 && xhr.status !== 400) {
        let msg = xhr.statusText;
        try { msg = JSON.parse(xhr.responseText).error || msg; } catch (_) {}
        if (xhr.status === 404 || xhr.status === 410) store.removeItem(key);
        throw new Error(msg);
      }
      // Network error, interruption or server hiccup: back off and resync.
      failures++;
      if (failures > 12) throw new Error('upload failed after repeated network errors; it will resume if you try again');
      opts.onRetry && opts.onRetry(failures);
      await sleep(Math.min(30000, 1000 * 2 ** Math.min(failures, 5)));
      const o = await status(base, id).catch(() => undefined);
      if (o === null) { store.removeItem(key); throw new Error('upload expired on the server, try again'); }
      if (o !== undefined) offset = o;
    }
  }

  // ---------- clipboard paste ----------
  // Screenshots and "Copy image" put a file on the clipboard with a generic
  // name such as image.png. Those get a timestamped name so several pastes
  // don't collide; files copied in Explorer/Finder keep their real names.
  const EXT = { 'image/png': 'png', 'image/jpeg': 'jpg', 'image/gif': 'gif', 'image/webp': 'webp',
    'image/bmp': 'bmp', 'image/svg+xml': 'svg', 'image/avif': 'avif', 'image/heic': 'heic', 'image/tiff': 'tiff' };
  const GENERIC = /^(image|blob|clipboard|untitled|screenshot)?(\.[a-z0-9]+)?$/i;
  let lastStamp = '', stampCount = 0;

  function stamp() {
    const d = new Date(), p = (n) => String(n).padStart(2, '0');
    const s = `${d.getFullYear()}${p(d.getMonth() + 1)}${p(d.getDate())}-${p(d.getHours())}${p(d.getMinutes())}${p(d.getSeconds())}`;
    stampCount = s === lastStamp ? stampCount + 1 : 0; lastStamp = s;
    return stampCount ? `${s}-${stampCount + 1}` : s;
  }

  function isTextTarget(t) {
    return t && (t.isContentEditable || t.tagName === 'TEXTAREA' ||
      (t.tagName === 'INPUT' && !['checkbox', 'radio', 'button', 'submit', 'file', 'range', 'color'].includes(t.type)));
  }

  // pastedFiles(event) returns the files on the clipboard, renamed where needed,
  // or [] when the paste should be left alone (no files, or text going into a field).
  function pastedFiles(e) {
    const cd = e.clipboardData;
    if (!cd) return [];
    let files = [...(cd.files || [])];
    if (!files.length) {
      files = [...(cd.items || [])].filter((i) => i.kind === 'file').map((i) => i.getAsFile()).filter(Boolean);
    }
    if (!files.length) return [];
    // Copying from Word or a web page can put text and an image on the clipboard;
    // when the cursor is in a text field, let the text paste happen as normal.
    if (isTextTarget(e.target) && cd.types && [...cd.types].includes('text/plain')) return [];
    return files.map((f) => {
      if (f.name && !GENERIC.test(f.name)) return f;
      const ext = EXT[f.type] || (f.name.match(/\.([a-z0-9]+)$/i) || [])[1] || 'bin';
      return new File([f], `pasted-${stamp()}.${ext}`, { type: f.type, lastModified: Date.now() });
    });
  }

  // onPaste(handler) calls handler(files) for every paste that carries files.
  function onPaste(handler) {
    document.addEventListener('paste', (e) => {
      const files = pastedFiles(e);
      if (!files.length) return;
      if (handler(files, e) !== false) e.preventDefault();
    });
  }

  const pasteKey = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent) ? '⌘V' : 'Ctrl+V';

  return { upload, pastedFiles, onPaste, pasteKey };
})();
