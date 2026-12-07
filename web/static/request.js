'use strict';
(function () {
  const root = document.getElementById('request-app');
  if (!root) return;
  const base = `/r/${root.dataset.token}/uploads`;
  const max = Number(root.dataset.max || 0);
  const dz = document.getElementById('dropzone');
  const list = document.getElementById('uploads');

  function humanSize(n) {
    const u = ['B', 'KB', 'MB', 'GB', 'TB']; let i = 0;
    while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
    return i === 0 ? `${n} B` : `${n.toFixed(1)} ${u[i]}`;
  }

  async function uploadOne(file) {
    const row = document.createElement('div'); row.className = 'upload';
    const label = document.createElement('div'); label.textContent = `${file.name} (${humanSize(file.size)})`;
    const bar = document.createElement('progress'); bar.max = 100; bar.value = 0;
    row.append(label, bar); list.append(row);
    if (max && file.size > max) { label.textContent = `${file.name}: larger than the ${humanSize(max)} limit`; label.className = 'error'; bar.remove(); return; }
    try {
      await RVUpload.upload(base, file, { uploader: document.getElementById('uploader').value }, {
        onProgress: (n) => { bar.value = file.size ? (n / file.size) * 100 : 100; },
        onRetry: () => { label.textContent = `${file.name}: connection lost, retrying…`; },
      });
      label.textContent = `✓ ${file.name} uploaded`; label.className = 'ok'; bar.remove();
    } catch (err) {
      label.textContent = `${file.name}: ${err.message}`; label.className = 'error'; bar.remove();
    }
  }

  async function uploadAll(files) { for (const f of files) await uploadOne(f); }
  ['dragenter', 'dragover'].forEach((t) => dz.addEventListener(t, (e) => { e.preventDefault(); dz.classList.add('over'); }));
  ['dragleave', 'drop'].forEach((t) => dz.addEventListener(t, (e) => { e.preventDefault(); dz.classList.remove('over'); }));
  dz.addEventListener('drop', (e) => uploadAll(e.dataTransfer.files));
  document.querySelectorAll('.paste-key').forEach((k) => (k.textContent = RVUpload.pasteKey));
  RVUpload.onPaste((files) => {
    dz.classList.add('pasted'); setTimeout(() => dz.classList.toggle('pasted', false), 600);
    uploadAll(files);
  });
  document.getElementById('file-input').addEventListener('change', (e) => { uploadAll([...e.target.files]); e.target.value = ''; });
})();
