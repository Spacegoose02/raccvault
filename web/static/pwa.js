'use strict';
// Installable app: service worker, install button, theme choice, and files
// shared into RaccVault from other apps (Android share sheet).
(function () {
  const { $, el, humanSize, folderOptions, report } = window.RV;

  if ('serviceWorker' in navigator && window.isSecureContext) {
    navigator.serviceWorker.register('/sw.js', { scope: '/' }).catch(() => {});
  }

  // ---------- theme ----------
  const sel = $('#theme-select');
  sel.value = RVTheme.get();
  sel.addEventListener('change', () => RVTheme.set(sel.value));

  // ---------- install ----------
  const standalone = matchMedia('(display-mode: standalone)').matches || navigator.standalone;
  const ios = /iPhone|iPad|iPod/.test(navigator.userAgent);
  let promptEvent = null;
  function showInstall() {
    $('#install-done').hidden = !standalone;
    $('#install-app').hidden = standalone || !promptEvent;
    $('#install-ios').hidden = standalone || !ios;
    $('#install-text').hidden = standalone;
  }
  window.addEventListener('beforeinstallprompt', (e) => { e.preventDefault(); promptEvent = e; showInstall(); });
  window.addEventListener('appinstalled', () => { promptEvent = null; showInstall(); });
  $('#install-app').addEventListener('click', async () => {
    if (!promptEvent) return;
    promptEvent.prompt();
    await promptEvent.userChoice.catch(() => {});
    promptEvent = null; showInstall();
  });
  showInstall();

  // ---------- shared from another app ----------
  let shared = null;
  async function takeShared() {
    if (!('caches' in window)) return null;
    const cache = await caches.open('rv-shared');
    const keys = await cache.keys();
    if (!keys.length) return null;
    const files = []; let text = '';
    for (const req of keys) {
      const res = await cache.match(req);
      if (new URL(req.url).pathname === '/shared/text') text = await res.text();
      else files.push(new File([await res.blob()], decodeURIComponent(res.headers.get('X-Name') || 'shared'),
        { type: res.headers.get('Content-Type') || '' }));
    }
    await caches.delete('rv-shared');
    return { files, text };
  }
  async function handleShared() {
    if (location.hash !== '#shared' || !window.RV_ME) return;
    history.replaceState(null, '', '/#files');
    window.dispatchEvent(new HashChangeEvent('hashchange'));
    try { shared = await takeShared(); } catch (err) { report(err); return; }
    if (!shared) return;
    if (!shared.files.length) { if (shared.text) openPaste(shared.text); return; }
    $('#shared-list').textContent = shared.files.length === 1
      ? `${shared.files[0].name} (${humanSize(shared.files[0].size)})`
      : `${shared.files.length} files, ${humanSize(shared.files.reduce((n, f) => n + f.size, 0))}`;
    await folderOptions($('#shared-folder')).catch(report);
    $('#shared-dialog').showModal();
  }
  $('#shared-form').addEventListener('submit', (e) => {
    e.preventDefault();
    const folder = $('#shared-folder').value;
    $('#shared-dialog').close();
    location.hash = folder ? `files/${folder}` : 'files';
    uploadAll(shared.files, folder);
    shared = null;
  });
  // Wait for sign-in if needed.
  const timer = setInterval(() => {
    if (location.hash !== '#shared') { clearInterval(timer); return; }
    if (window.RV_ME) { clearInterval(timer); handleShared(); }
  }, 300);
})();
