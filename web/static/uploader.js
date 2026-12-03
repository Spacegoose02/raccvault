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

  async function create(base, file, extra) {
    const res = await fetch(base, {
      method: 'POST', credentials: 'same-origin',
      headers: { ...HDR, 'Content-Type': 'application/json' },
      body: JSON.stringify({ name: file.name, size: file.size, ...extra }),
    });
    if (!res.ok) throw new Error(await errorText(res));
    return res.json();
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
    const key = keyFor(base, file, extra);
    let id = localStorage.getItem(key);
    let offset = null;
    let chunk = 16 * 1024 * 1024;
    if (id) offset = await status(base, id).catch(() => null);
    if (offset === null) {
      const up = await create(base, file, extra);
      id = up.id; offset = 0; chunk = up.chunk_bytes || chunk;
      localStorage.setItem(key, id);
    }
    cancel.id = id;
    onProgress(offset);
    let failures = 0;
    for (;;) {
      if (cancel.cancelled) throw new Error('cancelled');
      const end = Math.min(offset + chunk, file.size);
      const xhr = await sendChunk(base, id, offset, file.slice(offset, end), onProgress, cancel);
      if (xhr === 'abort') throw new Error('cancelled');
      if (xhr && xhr.status === 201) {
        localStorage.removeItem(key);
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
        if (xhr.status === 404 || xhr.status === 410) localStorage.removeItem(key);
        throw new Error(msg);
      }
      // Network error, interruption or server hiccup: back off and resync.
      failures++;
      if (failures > 12) throw new Error('upload failed after repeated network errors; it will resume if you try again');
      opts.onRetry && opts.onRetry(failures);
      await sleep(Math.min(30000, 1000 * 2 ** Math.min(failures, 5)));
      const o = await status(base, id).catch(() => undefined);
      if (o === null) { localStorage.removeItem(key); throw new Error('upload expired on the server, try again'); }
      if (o !== undefined) offset = o;
    }
  }

  return { upload };
})();
