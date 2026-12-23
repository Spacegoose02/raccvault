'use strict';
const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
let config = { public_url: '', max_upload_bytes: 0, logout_url: '', trash_days: 30 };
let currentFolder = '';
let allFolders = [];
let searchText = '';
let sorting = { sort: 'name', order: 'asc' };
try { sorting = { ...sorting, ...JSON.parse(localStorage.getItem('rv-sort') || '{}') }; } catch (_) {}

// ---------- helpers ----------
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
  const text = await res.text(); // 202/204 replies have no body
  return text ? JSON.parse(text) : null;
}

function el(tag, attrs = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v == null || v === false) continue;
    if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (k === 'class') e.className = v;
    else e.setAttribute(k, v === true ? '' : v);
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
const baseURL = () => config.public_url || location.origin;
const nowSec = () => Date.now() / 1000;
const report = (err) => { if (err.message !== 'not logged in') alert(err.message); };

async function copy(text, btn) {
  try { await navigator.clipboard.writeText(text); btn.textContent = 'copied'; }
  catch (_) { prompt('Copy this link:', text); }
  setTimeout(() => (btn.textContent = 'copy'), 1500);
}

$$('dialog [data-close]').forEach((b) => b.addEventListener('click', () => b.closest('dialog').close()));

// ---------- auth & navigation ----------
async function showLogin() {
  $('#login-view').hidden = false; $('#nav').hidden = true; $('#userbox').hidden = true;
  $$('.view').forEach((v) => (v.hidden = true));
  const params = new URLSearchParams(location.search);
  if (params.get('login_error')) {
    $('#sso-error').textContent = params.get('login_error');
    history.replaceState(null, '', location.pathname + location.hash);
  }
  let opts = { password_login: true, providers: [] };
  try { opts = await (await fetch('/api/auth/options')).json(); } catch (_) {}
  const box = $('#sso-buttons'); box.replaceChildren();
  for (const p of opts.providers) {
    box.append(el('a', { class: 'button sso', href: `/auth/oidc/${encodeURIComponent(p.id)}/login` }, `Sign in with ${p.name}`));
  }
  $('#login-form').hidden = !opts.password_login; $('#code-form').hidden = true;
  $('#sso-divider').hidden = !(opts.password_login && opts.providers.length);
}

async function init() {
  try {
    config = await api('GET', '/api/me');
  } catch (_) { showLogin(); return; }
  const u = config.user;
  $('#login-view').hidden = true; $('#nav').hidden = false; $('#userbox').hidden = false;
  $('#username').textContent = u.display_name || u.username;
  $('#admin-tab').hidden = !u.is_admin;
  window.RV_ME = u.id;
  api('GET', '/api/libraries').then((libs) => { $('#library-tab').hidden = !libs.length; }).catch(() => {});
  updateUsage();
  // SSO users sign out at the identity provider.
  $('#logout').hidden = u.auth_source === 'proxy' && !config.logout_url;
  route();
}

function route() {
  const [view, arg, ...rest] = location.hash.slice(1).split('/');
  let v = ['files', 'library', 'withme', 'shares', 'requests', 'trash', 'admin', 'account'].includes(view) ? view : 'files';
  if (v === 'admin' && !(config.user && config.user.is_admin)) v = 'files';
  $$('.view').forEach((s) => (s.hidden = s.id !== `${v}-view`));
  $$('.tab').forEach((t) => t.classList.toggle('active', t.dataset.view === v));
  if (v === 'files') {
    const folder = arg || '';
    if (folder !== currentFolder) clearSearch(false);
    currentFolder = folder; loadFiles();
  }
  if (v === 'shares') loadShares();
  if (v === 'withme') window.RVPeople.show(arg || '');
  if (v === 'account') loadAccount();
  if (v === 'library') window.RVLibrary.show(arg, rest.map(decodeURIComponent).join('/'));
  if (v === 'requests') loadRequests();
  if (v === 'trash') loadTrash();
  if (v === 'admin') window.RVAdmin.show(arg || 'dashboard');
}

async function updateUsage() {
  try { config = { ...config, ...(await api('GET', '/api/me')) }; } catch (_) { return; }
  const used = config.used_bytes || 0, quota = config.quota_bytes || 0;
  $('#usage').hidden = false;
  const fill = $('#usage-fill');
  fill.className = quota && used / quota > 0.9 ? 'warn' : '';
  fill.style.width = `${quota ? Math.min(100, (used / quota) * 100) : 0}%`;
  $('#usage-text').textContent = quota ? `${humanSize(used)} of ${humanSize(quota)} used` : `${humanSize(used)} used`;
  $('.usage-bar', $('#usage')).hidden = !quota;
}
window.addEventListener('hashchange', route);
$$('.tab').forEach((t) => t.addEventListener('click', () => { location.hash = t.dataset.view; }));
const openFolder = (id) => { location.hash = id ? `files/${id}` : 'files'; };

let loginTicket = '';
$('#code-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('#code-error').textContent = '';
  try {
    await api('POST', '/api/login/2fa', { ticket: loginTicket, code: e.target.code.value });
    $('#code-form').hidden = true; $('#login-form').reset(); $('#login-form').hidden = false; init();
  } catch (err) {
    $('#code-error').textContent = err.message;
    if (/sign in again|too long/.test(err.message)) { $('#code-form').hidden = true; $('#login-form').hidden = false; }
  }
});
$('#code-back').addEventListener('click', () => { $('#code-form').hidden = true; $('#login-form').hidden = false; });

$('#login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  $('#login-error').textContent = '';
  try {
    const r = await api('POST', '/api/login', { username: fd.get('username'), password: fd.get('password') });
    if (r && r.two_factor) {
      loginTicket = r.ticket;
      $('#login-form').hidden = true; $('#code-form').hidden = false; $('#code-error').textContent = '';
      $('#code-form').code.value = ''; $('#code-form').code.focus();
      return;
    }
    e.target.reset(); init();
  } catch (err) { $('#login-error').textContent = err.message; }
});

// ---------- account ----------
$('#username').addEventListener('click', () => { location.hash = 'account'; });
function loadAccount() {
  const u = config.user, f = $('#account-form');
  $('#account-who').textContent = `Signed in as ${u.username}` + (u.auth_source !== 'local' ? ' through single sign-on' : '');
  f.display_name.value = u.display_name || '';
  f.email.value = u.email || '';
  f.n_uploads.checked = u.notify.uploads; f.n_downloads.checked = u.notify.downloads;
  f.n_storage.checked = u.notify.storage; f.n_security.checked = u.notify.security;
  $('#n-security-admin').hidden = !u.is_admin;
  $('#account-mail-off').hidden = !!config.email_enabled;
  $('#account-error').textContent = ''; $('#account-status').textContent = '';
  $('#password-card').hidden = !u.has_password; $('#password-card').reset();
  $('#password-error').textContent = ''; $('#password-status').textContent = '';
  $('#token-new').hidden = true;
  loadTokens();
  load2FA();
  RVEnc.loadCard();
  $('#dav-url').textContent = `${baseURL()}/dav/`;
  $('#dav-user').textContent = u.username;
  $('#dav-pass-note').hidden = !u.has_password;
  if (window.RVAccountExtra) window.RVAccountExtra.forEach((fn) => fn());
}
$('#account-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const f = e.target;
  $('#account-error').textContent = '';
  try {
    config.user = await api('PATCH', '/api/me', {
      display_name: f.display_name.value, email: f.email.value,
      notify: { uploads: f.n_uploads.checked, downloads: f.n_downloads.checked, storage: f.n_storage.checked, security: f.n_security.checked },
    });
    $('#username').textContent = config.user.display_name || config.user.username;
    $('#account-status').textContent = 'Saved ✓'; $('#account-status').className = 'small ok';
  } catch (err) { $('#account-error').textContent = err.message; }
});

$('#password-card').addEventListener('submit', async (e) => {
  e.preventDefault();
  const f = e.target, error = $('#password-error');
  error.textContent = ''; $('#password-status').textContent = '';
  if (f.next.value !== f.again.value) { error.textContent = "The new passwords don't match."; return; }
  try {
    await api('POST', '/api/me/password', { current: f.current.value, new: f.next.value });
    f.reset(); $('#password-status').textContent = 'Changed ✓';
  } catch (err) { error.textContent = err.message; }
});

// ---------- two-factor ----------
async function load2FA() {
  let st;
  try { st = await api('GET', '/api/me/2fa'); } catch (err) { report(err); return; }
  $('#tfa-sso').hidden = st.applies || st.enabled;
  $('#tfa-off').hidden = st.enabled || !st.applies;
  $('#tfa-on').hidden = !st.enabled;
  $('#tfa-setup').hidden = true; $('#tfa-codes').hidden = true;
  $('#tfa-left').textContent = `${st.recovery_left} recovery code${st.recovery_left === 1 ? '' : 's'} left.`;
}
function showCodes(codes) {
  $('#tfa-code-list').textContent = codes.join('\n'); $('#tfa-codes').hidden = false;
}
$('#tfa-start').addEventListener('click', async () => {
  try {
    const s = await api('POST', '/api/me/2fa/setup');
    $('#tfa-qr').src = s.qr; $('#tfa-secret').textContent = s.secret.replace(/(.{4})/g, '$1 ').trim();
    $('#tfa-off').hidden = true; $('#tfa-setup').hidden = false; $('#tfa-error').textContent = '';
    $('#tfa-enable-form').code.focus();
  } catch (err) { report(err); }
});
$('#tfa-enable-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    const r = await api('POST', '/api/me/2fa/enable', { code: e.target.code.value });
    e.target.reset(); await load2FA(); showCodes(r.recovery_codes);
  } catch (err) { $('#tfa-error').textContent = err.message; }
});
$('#tfa-copy-codes').addEventListener('click', (e) => copy($('#tfa-code-list').textContent, e.target));
$('#tfa-disable').addEventListener('click', async () => {
  const password = prompt('Enter your password (or a current code) to turn off two-factor sign-in');
  if (!password) return;
  const body = /^\d{6}$/.test(password.trim()) ? { code: password } : { password };
  await api('POST', '/api/me/2fa/disable', body).then(load2FA).catch(report);
});
$('#tfa-new-codes').addEventListener('click', async () => {
  const password = prompt('Enter your password (or a current code) to make new recovery codes. The old ones stop working.');
  if (!password) return;
  const body = /^\d{6}$/.test(password.trim()) ? { code: password } : { password };
  try { const r = await api('POST', '/api/me/2fa/recovery-codes', body); await load2FA(); showCodes(r.recovery_codes); } catch (err) { report(err); }
});

async function loadTokens() {
  let list;
  try { list = await api('GET', '/api/tokens'); } catch (err) { report(err); return; }
  const tbody = $('#tokens tbody'); tbody.replaceChildren();
  for (const t of list) {
    const expired = t.expires_at && t.expires_at <= nowSec();
    tbody.append(el('tr', { class: expired ? 'inactive' : '' },
      el('td', {}, el('strong', {}, t.name), ' ', el('span', { class: 'badge' }, t.read_only ? 'read-only' : 'full access'),
        el('div', { class: 'muted small' }, `made ${fmtTime(t.created_at)} · last used ${t.last_used_at ? fmtTime(t.last_used_at) : 'never'} · ${expired ? 'expired' : `expires ${fmtTime(t.expires_at)}`}`)),
      menu(el('button', { class: 'danger small', onclick: async () => {
        if (!confirm(`Revoke "${t.name}"? Anything using it stops working.`)) return;
        await api('DELETE', `/api/tokens/${t.id}`).catch(report); loadTokens();
      } }, 'Revoke'))));
  }
  $('#tokens-empty').hidden = list.length > 0; $('#tokens').hidden = !list.length;
}
$('#new-token').addEventListener('click', () => { $('#token-form').reset(); $('#token-dialog').showModal(); });
$('#token-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const f = e.target;
  try {
    const t = await api('POST', '/api/tokens', { name: f.name.value, read_only: f.access.value === 'read', expires_in_days: Number(f.days.value) });
    $('#token-dialog').close();
    $('#token-value').textContent = t.token; $('#token-new').hidden = false;
    loadTokens();
  } catch (err) { report(err); }
});
$('#dav-copy').addEventListener('click', (e) => copy($('#dav-url').textContent, e.target));
$('#dav-token-link').addEventListener('click', (e) => { e.preventDefault(); $('#new-token').scrollIntoView({ behavior: 'smooth', block: 'center' }); });
$('#token-copy').addEventListener('click', (e) => copy($('#token-value').textContent, e.target));

$('#logout').addEventListener('click', async () => {
  await api('POST', '/api/logout').catch(() => {});
  if (config.user && config.user.auth_source === 'proxy' && config.logout_url) { location.href = config.logout_url; return; }
  showLogin();
});

// ---------- files view ----------
async function loadFiles() {
  const params = new URLSearchParams(sorting);
  const searching = searchText !== '';
  if (searching) params.set('q', searchText);
  else if (currentFolder) params.set('folder', currentFolder);
  let data;
  try { data = await api('GET', `/api/${searching ? 'search' : 'browse'}?${params}`); }
  catch (err) { if (currentFolder && !searching) { openFolder(''); } report(err); return; }
  if (searching && data.query !== searchText) return; // a newer search is on its way
  const crumbs = $('#crumbs'); crumbs.replaceChildren(el('a', { href: '#files', onclick: () => clearSearch(true) }, 'Files'));
  if (searching) {
    const n = data.folders.length + data.files.length;
    crumbs.append(el('span', { class: 'sep' }, '/'), el('span', {}, `Search: “${searchText}”`),
      el('span', { class: 'muted small result-count' }, data.truncated ? `first ${n} matches` : `${n} ${n === 1 ? 'match' : 'matches'}`));
  } else {
    for (const c of data.breadcrumbs) crumbs.append(el('span', { class: 'sep' }, '/'), el('a', { href: `#files/${c.id}` }, c.name));
  }
  const tbody = $('#files tbody'); tbody.replaceChildren();
  for (const d of data.folders) tbody.append(folderRow(d, searching));
  for (const f of data.files) tbody.append(fileRow(f, searching));
  if (window.RVEnc) RVEnc.revealNames(data.files);
  const empty = !data.folders.length && !data.files.length;
  $('#empty').textContent = searching ? `Nothing named like “${searchText}”. Search looks at file and folder names in all your folders (not the trash).` : 'This folder is empty.';
  $('#empty').hidden = !empty; $('#files').hidden = empty;
  $$('#files th.sortable').forEach((th) => {
    th.classList.toggle('sorted', th.dataset.sort === sorting.sort);
    th.dataset.dir = th.dataset.sort === sorting.sort ? sorting.order : '';
  });
}

// Where a search result lives, linked to that folder.
function locationLine(folderID, path) {
  return el('div', { class: 'via muted' }, 'in ', el('a', { href: folderID ? `#files/${folderID}` : '#files', onclick: () => clearSearch(false) }, path ? `📁 ${path}` : 'Files (top level)'));
}

// ---------- search & sorting ----------
let searchTimer;
$('#search').addEventListener('input', (e) => {
  clearTimeout(searchTimer);
  searchTimer = setTimeout(() => { searchText = e.target.value.trim(); loadFiles(); }, 250);
});
$('#search').addEventListener('keydown', (e) => { if (e.key === 'Escape') clearSearch(true); });
function clearSearch(reload) {
  clearTimeout(searchTimer);
  const was = searchText;
  searchText = ''; $('#search').value = '';
  if (reload && was) loadFiles();
}
$$('#files th.sortable').forEach((th) => th.addEventListener('click', () => {
  const s = th.dataset.sort;
  // Name sorts A-Z first; size and date sort biggest / newest first.
  sorting = sorting.sort === s ? { sort: s, order: sorting.order === 'asc' ? 'desc' : 'asc' } : { sort: s, order: s === 'name' ? 'asc' : 'desc' };
  localStorage.setItem('rv-sort', JSON.stringify(sorting));
  loadFiles();
}));

function peopleLine(people) {
  return people && people.length ? el('div', { class: 'via muted' }, `👥 shared with ${people.join(', ')}`) : null;
}

function sharesBlock(shares) {
  const box = el('div', { class: 'shares' });
  for (const sh of shares) box.append(shareRow(sh));
  return box;
}

function menu(...items) {
  return el('td', { class: 'actions' }, ...items.filter(Boolean).flatMap((i) => [i, ' ']));
}

function folderRow(d, searching) {
  return el('tr', {},
    el('td', { class: 'name' },
      el('a', { href: `#files/${d.id}`, class: 'folder-link', onclick: () => clearSearch(false) }, '📁 ', d.name),
      searching ? locationLine(d.parent_id, d.path) : null, peopleLine(d.people), sharesBlock(d.shares)),
    el('td', {}, '—'), el('td', {}, fmtTime(d.created_at)), el('td', {}, ''),
    menu(
      el('button', { class: 'small', onclick: () => openShare('folders', d.id, d.name) }, 'Share'),
      el('a', { class: 'button small secondary', href: `/api/folders/${d.id}/zip` }, 'Zip'),
      el('button', { class: 'small secondary', onclick: () => renameItem('folders', d) }, 'Rename'),
      el('button', { class: 'small secondary', onclick: () => openMove('folders', d) }, 'Move'),
      el('button', { class: 'danger small', onclick: () => trashItem('folders', d) }, 'Delete')));
}

function fileRow(f, searching) {
  const blocked = f.scan_status === 'infected';
  const enc = window.RVEnc && RVEnc.isEnc(f);
  const name = enc ? RVEnc.nameCell(f) : f.preview && !blocked
    ? el('button', { class: 'link file-link', onclick: () => openPreview(f) }, f.name)
    : el('span', {}, f.name);
  const thumb = f.thumb === 1 && !blocked
    ? el('img', { class: 'thumb', src: `/api/files/${f.id}/thumb?v=${f.sha256.slice(0, 8)}`, alt: '', loading: 'lazy' })
    : el('span', { class: 'thumb icon' }, blocked ? '⚠️' : '📄');
  const badges = el('span', { class: 'badges' });
  if (f.version > 1) badges.append(el('button', { class: 'badge', onclick: () => openVersions(f), title: 'Show versions' }, `v${f.version}`));
  if (f.scan_status === 'pending') badges.append(el('span', { class: 'badge muted' }, 'scanning…'));
  if (f.scan_status === 'error') badges.append(el('span', { class: 'badge muted', title: f.scan_detail }, 'scan failed'));
  if (blocked) badges.append(el('span', { class: 'badge bad', title: f.scan_detail }, `blocked: ${f.scan_detail}`));
  const via = f.request_id ? el('div', { class: 'via muted' }, `received via request${f.uploader ? ` from ${f.uploader}` : ''}`) : null;
  return el('tr', {},
    el('td', { class: 'name' }, el('div', { class: 'file-line' }, thumb, el('div', {}, el('div', {}, name, badges), via,
      searching ? locationLine(f.folder_id, f.path) : null, peopleLine(f.people), sharesBlock(f.shares)))),
    el('td', { class: 'nowrap' }, humanSize(f.size)),
    el('td', {}, fmtTime(f.created_at)),
    el('td', {}, fmtTime(f.expires_at)),
    menu(
      enc ? el('button', { class: 'small', onclick: (e) => RVEnc.decryptFile(f, e.target) }, 'Decrypt') : null,
      enc ? null : el('button', { class: 'small', onclick: () => openShare('files', f.id, f.name) }, 'Share'),
      el('a', { class: 'button small secondary', href: `/api/files/${f.id}/download`, title: enc ? 'The encrypted file as stored' : null }, enc ? 'Encrypted copy' : 'Download'),
      el('button', { class: 'small secondary', onclick: () => renameItem('files', f) }, 'Rename'),
      el('button', { class: 'small secondary', onclick: () => openMove('files', f) }, 'Move'),
      enc ? null : el('button', { class: 'small secondary', onclick: () => openVersions(f) }, 'Versions'),
      el('button', { class: 'danger small', onclick: () => trashItem('files', f) }, 'Delete')));
}

// ---------- versions ----------
async function openVersions(f) {
  $('#versions-name').textContent = f.name;
  const tbody = $('#versions tbody'); tbody.replaceChildren(el('tr', {}, el('td', {}, 'Loading…')));
  $('#versions-dialog').showModal();
  let vs;
  try { vs = await api('GET', `/api/files/${f.id}/versions`); } catch (err) { report(err); return; }
  tbody.replaceChildren();
  for (const v of vs) {
    const dl = v.current ? `/api/files/${f.id}/download` : `/api/versions/${v.id}/download`;
    tbody.append(el('tr', {},
      el('td', {}, el('strong', {}, `v${v.version}`), v.current ? el('span', { class: 'badge' }, 'current') : null),
      el('td', {}, fmtTime(v.created_at), v.uploader ? el('div', { class: 'muted small' }, `from ${v.uploader}`) : null),
      el('td', { class: 'nowrap' }, humanSize(v.size)),
      menu(el('a', { class: 'button small secondary', href: dl }, 'Download'),
        v.current ? null : el('button', { class: 'small', onclick: async () => {
          await api('POST', `/api/versions/${v.id}/restore`).catch(report); $('#versions-dialog').close(); loadFiles();
        } }, 'Restore'),
        v.current ? null : el('button', { class: 'danger small', onclick: async () => {
          if (!confirm(`Delete version ${v.version} permanently?`)) return;
          await api('DELETE', `/api/versions/${v.id}`).catch(report); openVersions(f);
        } }, 'Delete'))));
  }
  if (vs.length === 1) tbody.append(el('tr', {}, el('td', { colspan: '4', class: 'muted' }, 'No older versions yet. Uploading a file with the same name into the same folder adds a new version and keeps its share links.')));
}

function shareRow(sh) {
  const expired = sh.expires_at && sh.expires_at <= nowSec();
  const used = sh.max_downloads && sh.download_count >= sh.max_downloads;
  const bits = [];
  if (sh.has_password) bits.push('🔒');
  bits.push(expired ? 'expired' : `expires ${fmtTime(sh.expires_at)}`);
  bits.push(sh.max_downloads ? `${sh.download_count}/${sh.max_downloads} downloads` : `${sh.download_count} downloads`);
  const url = `${baseURL()}/s/${sh.token}`;
  return el('div', { class: 'share' + (expired || used ? ' inactive' : '') },
    el('code', {}, url),
    el('button', { class: 'link', onclick: (e) => copy(url, e.target) }, 'copy'),
    el('span', {}, bits.join(' · ')),
    el('button', { class: 'danger small', onclick: () => revokeShare(sh) }, 'revoke'));
}

async function revokeShare(sh) {
  if (!confirm('Revoke this link? It will stop working immediately.')) return;
  await api('DELETE', `/api/shares/${sh.id}`).catch(report); loadFiles();
}

async function trashItem(kind, item) {
  const what = kind === 'folders' ? `folder "${item.name}" and everything in it` : `"${item.name}"`;
  if (!confirm(`Move ${what} to the trash? Share links stop working until it's restored.`)) return;
  await api('DELETE', `/api/${kind}/${item.id}`).catch(report); loadFiles();
}

async function renameItem(kind, item) {
  const name = prompt('New name', item.name);
  if (!name || name === item.name) return;
  await api('PATCH', `/api/${kind}/${item.id}`, { name }).catch(report); loadFiles();
}

$('#new-folder').addEventListener('click', async () => {
  const name = prompt('Folder name');
  if (!name) return;
  await api('POST', '/api/folders', { name, parent_id: currentFolder }).catch(report); loadFiles();
});

// Folder picker options as indented paths.
async function folderOptions(select, excludeID) {
  allFolders = await api('GET', '/api/folders');
  const byParent = {};
  for (const d of allFolders) (byParent[d.parent_id || ''] ||= []).push(d);
  select.replaceChildren(el('option', { value: '' }, 'Files (top level)'));
  const walk = (parent, depth) => {
    for (const d of byParent[parent] || []) {
      if (d.id === excludeID) continue; // can't move a folder into itself
      select.append(el('option', { value: d.id }, `${'  '.repeat(depth + 1)}📁 ${d.name}`));
      walk(d.id, depth + 1);
    }
  };
  walk('', 0);
}

let moving = null;
async function openMove(kind, item) {
  moving = { kind, item };
  $('#move-target').textContent = item.name;
  await folderOptions($('#move-dest'), kind === 'folders' ? item.id : null).catch(report);
  $('#move-dest').value = (kind === 'folders' ? item.parent_id : item.folder_id) || '';
  $('#move-dialog').showModal();
}
$('#move-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const dest = $('#move-dest').value;
  const body = moving.kind === 'folders' ? { parent_id: dest } : { folder_id: dest };
  try { await api('PATCH', `/api/${moving.kind}/${moving.item.id}`, body); $('#move-dialog').close(); loadFiles(); }
  catch (err) { report(err); }
});

// ---------- share dialog ----------
let sharing = null;
// opts.url / opts.extra / opts.after let other views (the library) reuse the dialog.
function openShare(kind, id, name, opts = {}) {
  sharing = { kind, id, ...opts };
  $('#share-target').textContent = kind === 'folders' ? `📁 ${name} (with everything inside)` : name;
  $('#share-form').reset();
  window.RVPeople && RVPeople.open(sharing);
  $('#share-dialog').showModal();
}
$('#share-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  try {
    const sh = await api('POST', sharing.url || `/api/${sharing.kind}/${sharing.id}/shares`, {
      ...(sharing.extra || {}),
      expires_in_hours: Number(fd.get('expires_in_hours')),
      password: fd.get('password') || '',
      max_downloads: Number(fd.get('max_downloads') || 0),
    });
    $('#share-dialog').close();
    navigator.clipboard?.writeText(`${baseURL()}/s/${sh.token}`).catch(() => {});
    (sharing.after || loadFiles)();
  } catch (err) { report(err); }
});

// ---------- paste text ----------
function openPaste(text = '') {
  const f = $('#paste-form');
  f.reset(); f.hidden = false; $('#paste-done').hidden = true;
  f.text.value = text;
  $('#paste-dialog').showModal();
  if (text) f.name.focus(); else f.text.focus();
}
$('#new-paste').addEventListener('click', () => openPaste());
$('#paste-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const f = e.target;
  try {
    const r = await api('POST', '/api/pastes', {
      text: f.text.value, name: f.name.value.trim(),
      expires_in_hours: Number(f.expires_in_hours.value), password: f.password.value,
      max_downloads: Number(f.max_downloads.value), keep: f.keep.checked,
    });
    const url = r.url || `${baseURL()}${r.path}`;
    $('#paste-url').textContent = url; $('#paste-open').href = url;
    const views = Number(f.max_downloads.value);
    $('#paste-done-note').textContent = `Saved as Pastes/${r.file.name}. Copied to your clipboard.` +
      (views === 1 ? ' Opening it yourself uses up the one view.' : '');
    f.hidden = true; $('#paste-done').hidden = false;
    navigator.clipboard?.writeText(url).catch(() => {});
    if (!$('#files-view').hidden) loadFiles();
  } catch (err) { report(err); }
});
$('#paste-copy').addEventListener('click', (e) => copy($('#paste-url').textContent, e.target));
// Pasting plain text on the Files page (outside a text box) offers to make a link.
document.addEventListener('paste', (e) => {
  if ($('#files-view').hidden || document.querySelector('dialog[open]')) return;
  const t = e.target;
  if (t && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName))) return;
  const cd = e.clipboardData;
  if (!cd || [...(cd.items || [])].some((i) => i.kind === 'file')) return;
  const text = cd.getData('text/plain');
  if (!text || !text.trim()) return;
  e.preventDefault();
  openPaste(text);
});

// ---------- previews ----------
async function openPreview(f, base = '/api/files') {
  const url = `${base}/${f.id}/preview`;
  if (f.preview === 'pdf') { window.open(url, '_blank', 'noopener'); return; }
  $('#preview-name').textContent = f.name;
  $('#preview-download').href = `${base}/${f.id}/download`;
  const body = $('#preview-body'); body.replaceChildren();
  if (f.preview === 'image') body.append(el('img', { src: url, alt: f.name }));
  if (f.preview === 'video') body.append(el('video', { src: url, controls: true, autoplay: true }));
  if (f.preview === 'audio') body.append(el('audio', { src: url, controls: true, autoplay: true }));
  if (f.preview === 'text') {
    const limit = 512 * 1024;
    const pre = el('pre', {}, 'Loading…'); body.append(pre);
    fetch(url, { headers: { Range: `bytes=0-${limit - 1}` }, credentials: 'same-origin' })
      .then((r) => r.text())
      .then((t) => { pre.textContent = t + (f.size > limit ? '\n\n… (preview truncated, download for the full file)' : ''); })
      .catch(() => { pre.textContent = 'Could not load preview.'; });
  }
  $('#preview-dialog').showModal();
}
$('#preview-dialog').addEventListener('close', () => $('#preview-body').replaceChildren());

// ---------- uploads ----------
const dz = $('#dropzone');
['dragenter', 'dragover'].forEach((t) => dz.addEventListener(t, (e) => { e.preventDefault(); dz.classList.add('over'); }));
['dragleave', 'drop'].forEach((t) => dz.addEventListener(t, (e) => {
  if (t === 'dragleave' && dz.contains(e.relatedTarget)) return;
  e.preventDefault(); dz.classList.remove('over');
}));
dz.addEventListener('drop', (e) => uploadAll([...e.dataTransfer.files]));
$('#file-input').addEventListener('change', (e) => { uploadAll([...e.target.files]); e.target.value = ''; });

// Paste (Ctrl+V / Cmd+V) uploads copied photos, screenshots and files into the open folder.
$$('.paste-key').forEach((k) => (k.textContent = RVUpload.pasteKey));
RVUpload.onPaste((files) => {
  if ($('#files-view').hidden || document.querySelector('dialog[open]')) return false;
  flashDropzone(dz);
  uploadAll(files);
});
function flashDropzone(z) { z.classList.add('pasted'); setTimeout(() => z.classList.toggle('pasted', false), 600); }

let queue = Promise.resolve();
function uploadAll(files, folder = currentFolder) {
  const expiry = Number($('#file-expiry').value);
  for (const f of files) {
    const row = uploadRow(f);
    queue = queue.then(() => uploadOne(f, folder, expiry, row)).then(() => { if (currentFolder === folder) loadFiles(); });
  }
}

function uploadRow(file) {
  const label = el('div', { class: 'upload-label' }, `${file.name} (${humanSize(file.size)}) · waiting`);
  const bar = el('progress', { max: '100', value: '0' });
  const cancel = { cancelled: false };
  const btn = el('button', { class: 'link', onclick: () => {
    cancel.cancelled = true; cancel.current && cancel.current.abort && cancel.current.abort();
    if (cancel.id) api('DELETE', `/api/uploads/${cancel.id}`).catch(() => {});
    row.remove();
  } }, 'cancel');
  const row = el('div', { class: 'upload' }, el('div', { class: 'upload-head' }, label, btn), bar);
  $('#uploads').append(row);
  return { row, label, bar, cancel };
}

async function uploadOne(file, folder, expiry, ui) {
  if (ui.cancel.cancelled) return;
  if (config.max_upload_bytes && file.size > config.max_upload_bytes) {
    ui.label.textContent = `${file.name}: larger than the ${humanSize(config.max_upload_bytes)} limit`;
    ui.label.className = 'error'; ui.bar.remove(); return;
  }
  const started = Date.now();
  try {
    await RVUpload.upload('/api/uploads', file, { folder_id: folder, expires_in_hours: expiry }, {
      cancelRef: ui.cancel,
      onProgress: (n) => {
        ui.bar.value = file.size ? (n / file.size) * 100 : 100;
        const secs = (Date.now() - started) / 1000;
        const rate = secs > 1 ? ` · ${humanSize(n / secs)}/s` : '';
        ui.label.textContent = `${file.name} · ${humanSize(n)} of ${humanSize(file.size)}${rate}`;
      },
      onRetry: (n) => { ui.label.textContent = `${file.name} · connection lost, retrying (${n})…`; },
    });
    ui.row.remove();
    updateUsage();
  } catch (err) {
    if (err.message === 'cancelled') return;
    ui.label.textContent = `${file.name}: ${err.message}`; ui.label.className = 'error'; ui.bar.remove();
  }
}

// ---------- my shares view ----------
const shareStatus = {
  active: ['working', 'ok'], expired: ['expired', 'muted'], used_up: ['limit reached', 'muted'], trashed: ['in trash', 'bad'],
  missing: ['moved or deleted', 'bad'], turned_off: ['sharing turned off', 'bad'],
};
async function loadShares() {
  let list;
  try { list = await api('GET', '/api/shares'); } catch (err) { report(err); return; }
  const filter = $('#shares-filter').value;
  const shown = list.filter((s) => filter === 'all' || (filter === 'active') === (s.status === 'active'));
  const tbody = $('#shares tbody'); tbody.replaceChildren();
  for (const s of shown) {
    const url = `${baseURL()}/s/${s.token}`;
    let where = s.location ? `#files/${s.location}` : '#files';
    if (s.kind === 'library') {
      const parent = s.library_path.includes('/') ? s.library_path.slice(0, s.library_path.lastIndexOf('/')) : '';
      where = `#library/${s.library_id}${parent ? `/${parent.split('/').map(encodeURIComponent).join('/')}` : ''}`;
    }
    const [label, cls] = shareStatus[s.status] || [s.status, 'muted'];
    const bits = [];
    if (s.has_password) bits.push('🔒 password');
    if (s.size) bits.push(humanSize(s.size));
    bits.push(`made ${fmtTime(s.created_at)}`);
    tbody.append(el('tr', { class: s.status === 'active' ? '' : 'inactive' },
      el('td', { class: 'name' },
        el('div', {}, el('a', { href: where, class: 'folder-link' }, { folder: '📁 ', library: '🗄️ ' }[s.kind] || '📄 ', s.name)),
        el('div', { class: 'share' }, el('code', {}, url), el('button', { class: 'link', onclick: (e) => copy(url, e.target) }, 'copy')),
        el('div', { class: 'muted small' }, bits.join(' · '))),
      el('td', { class: 'nowrap' }, s.max_downloads ? `${s.download_count} of ${s.max_downloads}` : String(s.download_count)),
      el('td', {}, fmtTime(s.expires_at)),
      el('td', {}, el('span', { class: `badge ${cls}` }, label)),
      menu(
        el('a', { class: 'button small secondary', href: where }, 'Open folder'),
        el('button', { class: 'danger small', onclick: async () => {
          if (!confirm(`Revoke the link to "${s.name}"? It stops working immediately.`)) return;
          await api('DELETE', `/api/shares/${s.id}`).catch(report); loadShares();
        } }, 'Revoke'))));
  }
  $('#shares-empty').hidden = shown.length > 0; $('#shares').hidden = shown.length === 0;
  $('#shares-cleanup').hidden = !list.some((s) => s.status === 'expired' || s.status === 'used_up');
}
$('#shares-filter').addEventListener('change', loadShares);
$('#shares-cleanup').addEventListener('click', async () => {
  if (!confirm('Delete all expired and used-up links? Links to items in the trash are kept.')) return;
  await api('POST', '/api/shares/cleanup').catch(report); loadShares();
});

// ---------- requests view ----------
async function loadRequests() {
  let reqs;
  try { reqs = await api('GET', '/api/requests'); allFolders = await api('GET', '/api/folders'); }
  catch (err) { report(err); return; }
  const names = Object.fromEntries(allFolders.map((d) => [d.id, d.name]));
  const tbody = $('#requests tbody'); tbody.replaceChildren();
  for (const r of reqs) {
    const url = `${baseURL()}/r/${r.token}`;
    const closed = (r.expires_at && r.expires_at <= nowSec()) || (r.max_files && r.file_count >= r.max_files);
    tbody.append(el('tr', { class: closed ? 'inactive' : '' },
      el('td', { class: 'name' }, el('div', {}, r.title, r.encrypted ? el('span', { class: 'badge ok', title: 'Files are encrypted in the uploader\'s browser' }, '🔒 encrypted') : null),
        el('div', { class: 'share' }, el('code', {}, url), el('button', { class: 'link', onclick: (e) => copy(url, e.target) }, 'copy'))),
      el('td', {}, r.folder_id ? el('a', { href: `#files/${r.folder_id}` }, `📁 ${names[r.folder_id] || 'folder'}`) : el('a', { href: '#files' }, 'Files')),
      el('td', {}, r.max_files ? `${r.file_count}/${r.max_files}` : String(r.file_count)),
      el('td', {}, closed ? 'closed' : fmtTime(r.expires_at)),
      menu(el('button', { class: 'danger small', onclick: async () => {
        if (!confirm('Delete this request link? Files already uploaded are kept.')) return;
        await api('DELETE', `/api/requests/${r.id}`).catch(report); loadRequests();
      } }, 'Delete'))));
  }
  $('#requests-empty').hidden = reqs.length > 0; $('#requests').hidden = reqs.length === 0;
}

$('#new-request').addEventListener('click', async () => {
  $('#request-form').reset();
  await folderOptions($('#request-folder')).catch(report);
  await RVEnc.requestOptions();
  $('#request-dialog').showModal();
});
$('#request-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  try {
    const r = await api('POST', '/api/requests', {
      title: fd.get('title'), message: fd.get('message'), folder_id: fd.get('folder_id'),
      expires_in_hours: Number(fd.get('expires_in_hours')), max_files: Number(fd.get('max_files') || 0),
      encrypted: fd.get('encrypted') === 'on',
    });
    $('#request-dialog').close();
    navigator.clipboard?.writeText(`${baseURL()}/r/${r.token}`).catch(() => {});
    loadRequests();
  } catch (err) { report(err); }
});

// ---------- trash view ----------
async function loadTrash() {
  let data;
  try { data = await api('GET', '/api/trash'); } catch (err) { report(err); return; }
  $('#trash-note').textContent = data.trash_days > 0
    ? `Items in the trash are deleted for good after ${data.trash_days} days.` : 'Items stay in the trash until you empty it.';
  const tbody = $('#trash tbody'); tbody.replaceChildren();
  const row = (kind, item, icon, size) => el('tr', {},
    el('td', { class: 'name' }, `${icon}${item.name}`),
    el('td', { class: 'nowrap' }, size),
    el('td', {}, fmtTime(item.deleted_at)),
    menu(
      el('button', { class: 'small', onclick: () => trashAction('restore', kind, item) }, 'Restore'),
      el('button', { class: 'danger small', onclick: () => trashAction('purge', kind, item) }, 'Delete forever')));
  for (const d of data.folders) tbody.append(row('folders', d, '📁 ', '—'));
  for (const f of data.files) tbody.append(row('files', f, '', humanSize(f.size)));
  const empty = !data.folders.length && !data.files.length;
  $('#trash-empty').hidden = !empty; $('#trash').hidden = empty; $('#empty-trash').hidden = empty;
}

async function trashAction(action, kind, item) {
  if (action === 'purge' && !confirm(`Permanently delete "${item.name}"? This can't be undone.`)) return;
  await api('POST', `/api/trash/${action}`, { [kind]: [item.id] }).catch(report); loadTrash();
}
$('#empty-trash').addEventListener('click', async () => {
  if (!confirm("Permanently delete everything in the trash? This can't be undone.")) return;
  await api('POST', '/api/trash/purge', { all: true }).catch(report); loadTrash();
});

init();

window.RV = { api, el, $, $$, humanSize, fmtTime, report, copy, menu, folderOptions, openShare, sharesBlock, baseURL, nowSec, openPreview };
window.RV.sorting = () => sorting;
