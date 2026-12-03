'use strict';
const $ = (s, el = document) => el.querySelector(s);
let config = { public_url: '', max_upload_bytes: 0 };
let currentFile = null;

async function api(method, path, body) {
  const opts = { method, headers: { 'X-Requested-With': 'raccvault' }, credentials: 'same-origin' };
  if (body !== undefined) { opts.headers['Content-Type'] = 'application/json'; opts.body = JSON.stringify(body); }
  const res = await fetch(path, opts);
  if (res.status === 401 && path !== '/api/login') { showLogin(); throw new Error('not logged in'); }
  if (!res.ok) {
    let msg = res.statusText;
    try { msg = (await res.json()).error || msg; } catch (_) {}
    throw new Error(msg);
  }
  return res.status === 204 ? null : res.json();
}

function el(tag, attrs = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (k === 'class') e.className = v;
    else e.setAttribute(k, v);
  }
  for (const c of children) if (c != null) e.append(c);
  return e;
}

function humanSize(n) {
  const u = ['B', 'KB', 'MB', 'GB', 'TB']; let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return i === 0 ? `${n} B` : `${n.toFixed(1)} ${u[i]}`;
}
const fmtTime = (t) => (t ? new Date(t * 1000).toLocaleString() : 'never');
const shareURL = (sh) => `${config.public_url || location.origin}/s/${sh.token}`;
const nowSec = () => Date.now() / 1000;

function showLogin() { $('#login-view').hidden = false; $('#app-view').hidden = true; $('#userbox').hidden = true; }
function showApp(user) {
  $('#login-view').hidden = true; $('#app-view').hidden = false; $('#userbox').hidden = false;
  $('#username').textContent = user.username;
  loadFiles();
}

async function init() {
  try {
    const me = await api('GET', '/api/me');
    config = me; showApp(me.user);
  } catch (_) { showLogin(); }
}

$('#login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  $('#login-error').textContent = '';
  try {
    await api('POST', '/api/login', { username: fd.get('username'), password: fd.get('password') });
    e.target.reset(); init();
  } catch (err) { $('#login-error').textContent = err.message; }
});

$('#logout').addEventListener('click', async () => { await api('POST', '/api/logout').catch(() => {}); showLogin(); });

// ---------- files ----------
async function loadFiles() {
  const files = await api('GET', '/api/files');
  const tbody = $('#files tbody'); tbody.replaceChildren();
  $('#empty').hidden = files.length > 0; $('#files').hidden = files.length === 0;
  for (const f of files) tbody.append(fileRow(f));
}

function fileRow(f) {
  const shares = el('div', { class: 'shares' });
  for (const sh of f.shares) shares.append(shareRow(sh));
  return el('tr', {},
    el('td', { class: 'name' }, el('div', {}, f.name), shares),
    el('td', {}, humanSize(f.size)),
    el('td', {}, fmtTime(f.created_at)),
    el('td', {}, fmtTime(f.expires_at)),
    el('td', { class: 'actions' },
      el('button', { class: 'small', onclick: () => openShare(f) }, 'Share'), ' ',
      el('a', { class: 'button small secondary', href: `/api/files/${f.id}/download` }, 'Download'), ' ',
      el('button', { class: 'danger small', onclick: () => deleteFile(f) }, 'Delete')));
}

function shareRow(sh) {
  const expired = sh.expires_at && sh.expires_at <= nowSec();
  const used = sh.max_downloads && sh.download_count >= sh.max_downloads;
  const bits = [];
  if (sh.has_password) bits.push('🔒');
  bits.push(expired ? 'expired' : `expires ${fmtTime(sh.expires_at)}`);
  bits.push(sh.max_downloads ? `${sh.download_count}/${sh.max_downloads} downloads` : `${sh.download_count} downloads`);
  const url = shareURL(sh);
  return el('div', { class: 'share' + (expired || used ? ' inactive' : '') },
    el('code', {}, url),
    el('button', { class: 'link', onclick: (e) => copy(url, e.target) }, 'copy'),
    el('span', {}, bits.join(' · ')),
    el('button', { class: 'danger small', onclick: () => revokeShare(sh) }, 'revoke'));
}

async function copy(text, btn) {
  try { await navigator.clipboard.writeText(text); btn.textContent = 'copied'; }
  catch (_) { prompt('Copy this link:', text); }
  setTimeout(() => (btn.textContent = 'copy'), 1500);
}

async function deleteFile(f) {
  if (!confirm(`Delete "${f.name}"? Its share links will stop working.`)) return;
  await api('DELETE', `/api/files/${f.id}`); loadFiles();
}
async function revokeShare(sh) {
  if (!confirm('Revoke this link?')) return;
  await api('DELETE', `/api/shares/${sh.id}`); loadFiles();
}

// ---------- share dialog ----------
function openShare(f) { currentFile = f; $('#share-filename').textContent = f.name; $('#share-form').reset(); $('#share-dialog').showModal(); }
$('#share-cancel').addEventListener('click', () => $('#share-dialog').close());
$('#share-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  try {
    const sh = await api('POST', `/api/files/${currentFile.id}/shares`, {
      expires_in_hours: Number(fd.get('expires_in_hours')),
      password: fd.get('password') || '',
      max_downloads: Number(fd.get('max_downloads') || 0),
    });
    $('#share-dialog').close();
    navigator.clipboard?.writeText(shareURL(sh)).catch(() => {});
    loadFiles();
  } catch (err) { alert(err.message); }
});

// ---------- upload ----------
const dz = $('#dropzone');
['dragenter', 'dragover'].forEach((t) => dz.addEventListener(t, (e) => { e.preventDefault(); dz.classList.add('over'); }));
['dragleave', 'drop'].forEach((t) => dz.addEventListener(t, (e) => { e.preventDefault(); dz.classList.remove('over'); }));
dz.addEventListener('drop', (e) => uploadAll(e.dataTransfer.files));
$('#file-input').addEventListener('change', (e) => { uploadAll(e.target.files); e.target.value = ''; });

async function uploadAll(files) {
  for (const f of files) await uploadOne(f).catch(() => {});
  loadFiles();
}

function uploadOne(file) {
  return new Promise((resolve, reject) => {
    const bar = el('progress', { max: '100', value: '0' });
    const label = el('div', {}, `${file.name} (${humanSize(file.size)})`);
    const row = el('div', { class: 'upload' }, label, bar);
    $('#uploads').append(row);
    if (config.max_upload_bytes && file.size > config.max_upload_bytes) {
      label.textContent = `${file.name}: larger than the ${humanSize(config.max_upload_bytes)} limit`;
      label.className = 'error'; bar.remove(); return reject(new Error('too large'));
    }
    const fd = new FormData(); fd.append('file', file);
    const xhr = new XMLHttpRequest();
    xhr.open('POST', `/api/files?expires_in_hours=${$('#file-expiry').value}`);
    xhr.setRequestHeader('X-Requested-With', 'raccvault');
    xhr.upload.onprogress = (e) => { if (e.lengthComputable) bar.value = (e.loaded / e.total) * 100; };
    xhr.onload = () => {
      if (xhr.status === 201) { row.remove(); resolve(); }
      else {
        let msg = xhr.statusText; try { msg = JSON.parse(xhr.responseText).error; } catch (_) {}
        label.textContent = `${file.name}: ${msg}`; label.className = 'error'; bar.remove(); reject(new Error(msg));
      }
    };
    xhr.onerror = () => { label.textContent = `${file.name}: network error`; label.className = 'error'; bar.remove(); reject(new Error('network')); };
    xhr.send(fd);
  });
}

init();
