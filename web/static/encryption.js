'use strict';
// Owner side of encrypted request links: set up a key, unlock it with the
// passphrase (kept in memory for this tab only), show real file names and
// decrypt downloads in the browser.
window.RVEnc = (function () {
  const { api, el, $, humanSize, fmtTime, report } = window.RV;
  let record = null;   // {public, wrapped, created_at} or null
  let loaded = false;
  let priv = null;     // unlocked private key, this tab only
  const names = new Map(); // file id -> real name, after unlocking

  const isEnc = (f) => /\.rvenc$/i.test(f.name);

  async function load() {
    if (!loaded) { record = (await api('GET', '/api/me/encryption')).key; loaded = true; }
    return record;
  }

  // ---------- account card ----------
  async function loadCard() {
    try { await load(); } catch (err) { report(err); return; }
    $('#enc-off').hidden = !!record; $('#enc-on').hidden = !record;
    if (record) $('#enc-created').textContent = fmtTime(record.created_at);
    $('#enc-unsupported').hidden = RVCrypto.supported();
    $('#enc-lock').hidden = !priv;
  }
  function openSetup(replace) {
    const f = $('#enc-setup-form'); f.reset();
    $('#enc-setup-title').textContent = replace ? 'Replace encryption key' : 'Set up encryption';
    $('#enc-replace-warning').hidden = !replace;
    $('#enc-password-row').hidden = !(replace && config.user && config.user.has_password);
    $('#enc-setup-error').textContent = '';
    $('#enc-setup-dialog').showModal();
  }
  $('#enc-setup').addEventListener('click', () => openSetup(false));
  $('#enc-replace').addEventListener('click', () => openSetup(true));
  $('#enc-lock').addEventListener('click', () => { priv = null; names.clear(); loadCard(); });
  $('#enc-setup-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const f = e.target, err = $('#enc-setup-error');
    if (f.pass.value.length < 10) { err.textContent = 'Use at least 10 characters. A few random words work well.'; return; }
    if (f.pass.value !== f.pass2.value) { err.textContent = "The passphrases don't match."; return; }
    const btn = f.querySelector('button[type=submit]'); btn.disabled = true; err.textContent = 'Creating key…';
    try {
      const k = await RVCrypto.createKey(f.pass.value);
      const r = await api('PUT', '/api/me/encryption', { ...k, password: f.password.value });
      record = r.key; priv = null; names.clear();
      $('#enc-setup-dialog').close();
      loadCard();
    } catch (ex) { err.textContent = ex.message; }
    btn.disabled = false;
  });

  // ---------- unlocking ----------
  let waiting = null;
  async function unlocked() {
    if (priv) return priv;
    await load();
    if (!record) throw new Error('You have no encryption key set up, so this file can\'t be opened here.');
    if (!RVCrypto.supported()) throw new Error('Decrypting needs a secure (https) connection.');
    $('#enc-unlock-form').reset(); $('#enc-unlock-error').textContent = '';
    $('#enc-unlock-dialog').showModal();
    return new Promise((resolve, reject) => { waiting = { resolve, reject }; });
  }
  $('#enc-unlock-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const btn = e.target.querySelector('button[type=submit]'); btn.disabled = true;
    $('#enc-unlock-error').textContent = 'Unlocking…';
    try {
      priv = await RVCrypto.unlock(record, e.target.pass.value);
      $('#enc-unlock-dialog').close();
      const w = waiting; waiting = null; w && w.resolve(priv);
      revealNames(shown);
    } catch (ex) { $('#enc-unlock-error').textContent = ex.message; }
    btn.disabled = false;
  });
  $('#enc-unlock-dialog').addEventListener('close', () => {
    if (waiting) { const w = waiting; waiting = null; w.reject(new Error('cancelled')); }
  });

  // ---------- file list ----------
  function nameCell(f) {
    return el('span', { class: 'enc-name', 'data-enc': f.id, title: names.has(f.id) ? f.name : 'Encrypted in the uploader\'s browser' },
      '🔒 ', names.get(f.id) || f.name);
  }
  // After the list renders, fill in real names when the key is unlocked.
  let shown = [];
  async function revealNames(files) {
    shown = files;
    if (!priv) return;
    for (const f of files.filter((x) => isEnc(x) && !names.has(x.id))) {
      try {
        const res = await fetch(`/api/files/${f.id}/download`, { headers: { Range: 'bytes=0-16383' }, credentials: 'same-origin' });
        const meta = await RVCrypto.readMeta(new Uint8Array(await res.arrayBuffer()), priv);
        names.set(f.id, meta.name);
        document.querySelectorAll(`[data-enc="${f.id}"]`).forEach((n) => { n.textContent = `🔒 ${meta.name}`; n.title = f.name; });
      } catch (_) { /* not ours or damaged: keep the stored name */ }
    }
  }
  async function decryptFile(f, btn) {
    let key;
    try { key = await unlocked(); } catch (ex) { if (ex.message !== 'cancelled') report(ex); return; }
    const label = btn.textContent; btn.disabled = true; btn.textContent = 'Decrypting…';
    try {
      const res = await fetch(`/api/files/${f.id}/download`, { credentials: 'same-origin' });
      if (!res.ok) throw new Error(`download failed (${res.status})`);
      const { meta, blob } = await RVCrypto.decrypt(res.body, key, (done, total) => {
        btn.textContent = total ? `Decrypting ${Math.floor((done / total) * 100)}%` : 'Decrypting…';
      });
      names.set(f.id, meta.name);
      const url = URL.createObjectURL(blob);
      const a = el('a', { href: url, download: meta.name }); document.body.append(a); a.click(); a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 60000);
      document.querySelectorAll(`[data-enc="${f.id}"]`).forEach((n) => { n.textContent = `🔒 ${meta.name}`; });
      $('#enc-lock').hidden = false;
    } catch (ex) { report(ex); }
    btn.disabled = false; btn.textContent = label;
  }

  // ---------- request dialog ----------
  async function requestOptions() {
    const box = $('#request-encrypted'), hint = $('#request-enc-hint');
    try { await load(); } catch (_) {}
    box.disabled = !record || !RVCrypto.supported();
    hint.hidden = !!record;
  }

  return { isEnc, loadCard, nameCell, revealNames, decryptFile, requestOptions, unlocked: () => !!priv };
})();
