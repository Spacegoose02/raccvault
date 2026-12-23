'use strict';
// Admin area: dashboard, users, activity log and settings.
window.RVAdmin = (function () {
  const { api, el, $, $$, humanSize, fmtTime, report, copy, menu } = window.RV;
  let settings = null;
  let auditBefore = 0;

  function show(sub) {
    if (!['dashboard', 'users', 'activity', 'backup', 'settings'].includes(sub)) sub = 'dashboard';
    clearTimeout(backupTimer);
    $$('.sub').forEach((s) => (s.hidden = s.id !== `sub-${sub}`));
    $$('.subtab').forEach((t) => t.classList.toggle('active', t.dataset.sub === sub));
    ({ dashboard: loadDashboard, users: loadUsers, activity: () => loadAudit(true), backup: loadBackup, settings: loadSettings })[sub]();
  }
  $$('.subtab').forEach((t) => t.addEventListener('click', () => { location.hash = `admin/${t.dataset.sub}`; }));

  // ---------- dashboard ----------
  async function loadDashboard() {
    let d;
    try { d = await api('GET', '/api/admin/stats'); } catch (err) { report(err); return; }
    const s = d.stats;
    const tile = (label, value, note) => el('div', { class: 'stat' }, el('div', { class: 'stat-value' }, value), el('div', { class: 'stat-label' }, label), note ? el('div', { class: 'stat-note' }, note) : null);
    $('#stats').replaceChildren(
      tile('Files', String(s.files), `${s.folders} folders · ${s.trash_files} in trash`),
      tile('Stored', humanSize(s.physical_bytes), `${humanSize(s.logical_bytes)} before dedup`),
      tile('Users', String(s.users)),
      tile('Active share links', String(s.active_shares), `${s.downloads} downloads total`),
      tile('Open request links', String(s.open_requests)),
      tile('Malware', s.infected ? `${s.infected} blocked` : 'none found', s.pending_scans ? `${s.pending_scans} waiting to scan` : null));
    const used = d.disk_total - d.disk_free;
    $('#disk-fill').style.width = d.disk_total ? `${(used / d.disk_total) * 100}%` : '0%';
    $('#disk-fill').className = d.disk_total && d.disk_free / d.disk_total < 0.1 ? 'warn' : '';
    $('#disk-text').textContent = d.disk_total ? `${humanSize(d.disk_free)} free of ${humanSize(d.disk_total)} on the data disk` : 'Disk size unavailable';
    const saved = s.logical_bytes - s.physical_bytes;
    $('#dedup-text').textContent = saved > 0 ? `Deduplication is saving ${humanSize(saved)}.` : 'No duplicate files so far.';
    const tbody = $('#recent tbody'); tbody.replaceChildren();
    for (const e of d.recent_uploads) {
      tbody.append(el('tr', {}, el('td', { class: 'name' }, e.target), el('td', {}, e.username || '—'), el('td', { class: 'nowrap' }, e.detail), el('td', { class: 'nowrap muted' }, fmtTime(e.at))));
    }
    if (!d.recent_uploads.length) tbody.append(el('tr', {}, el('td', { class: 'muted' }, 'Nothing uploaded yet.')));
  }

  // ---------- users ----------
  let editing = null;
  async function loadUsers() {
    let users;
    try { users = await api('GET', '/api/admin/users'); } catch (err) { report(err); return; }
    const me = window.RV_ME;
    const tbody = $('#users tbody'); tbody.replaceChildren();
    for (const u of users) {
      const pct = u.quota_bytes ? Math.min(100, (u.used_bytes / u.quota_bytes) * 100) : 0;
      const bar = el('div', { class: 'usage-bar small' }, el('div', { class: pct > 90 ? 'warn' : '' }));
      bar.firstChild.style.width = `${pct}%`;
      const source = { local: 'password', proxy: 'header SSO', oidc: 'SSO' }[u.auth_source] || u.auth_source;
      tbody.append(el('tr', { class: u.disabled ? 'inactive' : '' },
        el('td', { class: 'name' }, el('div', {}, u.display_name || u.username), el('div', { class: 'muted small' }, [u.username, u.email].filter(Boolean).join(' · '))),
        el('td', {}, u.is_admin ? el('span', { class: 'badge' }, 'admin') : 'user', u.disabled ? el('span', { class: 'badge bad' }, 'disabled') : null,
          u.two_factor ? el('span', { class: 'badge ok', title: 'Two-factor sign-in is on' }, '2FA') : null),
        el('td', {}, source, u.has_password && u.auth_source !== 'local' ? ' + password' : ''),
        el('td', { class: 'nowrap' }, `${humanSize(u.used_bytes)}${u.quota_bytes ? ` of ${humanSize(u.quota_bytes)}` : ''}`, u.quota_bytes ? bar : null),
        menu(
          el('button', { class: 'small secondary', onclick: () => openUser(u) }, 'Edit'),
          u.id === me ? null : el('button', { class: 'small secondary', onclick: () => patchUser(u, { disabled: !u.disabled }) }, u.disabled ? 'Enable' : 'Disable'),
          u.id === me ? null : el('button', { class: 'danger small', onclick: () => deleteUser(u) }, 'Delete'))));
    }
  }

  async function patchUser(u, body) {
    await api('PATCH', `/api/admin/users/${u.id}`, body).catch(report); loadUsers();
  }
  async function deleteUser(u) {
    if (!confirm(`Delete ${u.username} and all ${u.files} of their files? This can't be undone.`)) return;
    await api('DELETE', `/api/admin/users/${u.id}`).catch(report); loadUsers();
  }

  function openUser(u) {
    editing = u;
    const f = $('#user-form'); f.reset();
    $('#user-title').textContent = u ? `Edit ${u.username}` : 'Add user';
    f.username.value = u ? u.username : ''; f.username.disabled = !!u && u.auth_source === 'proxy';
    f.display_name.value = u ? (u.display_name || '') : '';
    f.email.value = u ? u.email : '';
    f.password.placeholder = u ? 'leave empty to keep' : '';
    f.quota_mb.value = u && u.quota_mb != null ? u.quota_mb : '';
    f.is_admin.checked = u ? u.is_admin : false;
    f.is_admin.disabled = u && u.id === window.RV_ME;
    $('#user-2fa').hidden = !(u && u.two_factor);
    $('#user-dialog').showModal();
  }
  $('#add-user').addEventListener('click', () => openUser(null));
  $('#user-reset-2fa').addEventListener('click', async () => {
    if (!confirm(`Turn off two-factor sign-in for ${editing.username}? They can turn it on again from their Account page.`)) return;
    await api('PATCH', `/api/admin/users/${editing.id}`, { reset_2fa: true }).catch(report);
    $('#user-dialog').close(); loadUsers();
  });
  $('#user-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const f = e.target;
    const quota = f.quota_mb.value === '' ? -1 : Number(f.quota_mb.value);
    try {
      if (editing) {
        const body = { email: f.email.value, quota_mb: quota, display_name: f.display_name.value };
        if (!f.username.disabled) body.username = f.username.value;
        if (!f.is_admin.disabled) body.is_admin = f.is_admin.checked;
        if (f.password.value) body.password = f.password.value;
        await api('PATCH', `/api/admin/users/${editing.id}`, body);
      } else {
        const nu = await api('POST', '/api/admin/users', { username: f.username.value, email: f.email.value, password: f.password.value,
          is_admin: f.is_admin.checked, quota_mb: quota < 0 ? null : quota });
        if (f.display_name.value.trim()) await api('PATCH', `/api/admin/users/${nu.id}`, { display_name: f.display_name.value });
      }
      $('#user-dialog').close(); loadUsers();
      if (editing && editing.id === window.RV_ME) $('#username').textContent = f.display_name.value.trim() || f.username.value.trim();
    } catch (err) { report(err); }
  });

  // ---------- activity ----------
  const labels = {
    'login': 'signed in', 'login.failed': 'failed sign-in', 'login.denied': 'sign-in refused',
    'file.upload': 'uploaded', 'file.download': 'downloaded', 'file.trash': 'moved to trash', 'file.restore': 'restored',
    'file.purge': 'deleted forever', 'file.rename': 'renamed', 'file.move': 'moved', 'file.restore_version': 'restored a version of',
    'file.delete_version': 'deleted a version of', 'folder.create': 'created folder', 'folder.trash': 'moved folder to trash',
    'folder.restore': 'restored folder', 'folder.purge': 'deleted folder forever', 'share.create': 'created share link for',
    'share.revoke': 'revoked share link for', 'share.download': 'downloaded via share link', 'request.create': 'created request link',
    'request.upload': 'uploaded via request link', 'user.create': 'added user', 'user.update': 'changed user', 'user.delete': 'deleted user', 'password.change': 'changed the password of',
    'settings.update': 'changed settings', 'scan.infected': 'malware found in', 'scan.error': 'scan failed for',
  };
  async function loadAudit(reset) {
    if (reset) { auditBefore = 0; $('#audit tbody').replaceChildren(); }
    const q = new URLSearchParams({ action: $('#audit-action').value, user: $('#audit-user').value.trim() });
    if (auditBefore) q.set('before', auditBefore);
    let rows;
    try { rows = await api('GET', `/api/admin/audit?${q}`); } catch (err) { report(err); return; }
    const tbody = $('#audit tbody');
    for (const e of rows) {
      tbody.append(el('tr', { class: e.action.includes('fail') || e.action.includes('infected') || e.action.includes('denied') ? 'alert' : '' },
        el('td', { class: 'nowrap muted' }, fmtTime(e.at)),
        el('td', {}, e.username || (e.action.startsWith('share.') ? 'anyone with the link' : e.action.startsWith('scan.') ? 'scanner' : '—')),
        el('td', {}, labels[e.action] || e.action),
        el('td', { class: 'name' }, e.target, e.detail ? el('div', { class: 'muted small' }, e.detail) : null),
        el('td', { class: 'muted small' }, e.ip)));
      auditBefore = e.id;
    }
    if (reset && !rows.length) tbody.append(el('tr', {}, el('td', { class: 'muted', colspan: '5' }, 'No activity matches.')));
    $('#audit-more').hidden = rows.length < 100;
  }
  $('#audit-action').addEventListener('change', () => loadAudit(true));
  let t; $('#audit-user').addEventListener('input', () => { clearTimeout(t); t = setTimeout(() => loadAudit(true), 300); });
  $('#audit-more').addEventListener('click', () => loadAudit(false));

  // ---------- backup ----------
  let backupTimer = 0;
  async function loadBackup() {
    clearTimeout(backupTimer);
    let d;
    try { d = await api('GET', '/api/admin/backup'); } catch (err) { report(err); return; }
    if (location.hash !== '#admin/backup') return;
    const b = d.settings, lb = d.last_backup, running = d.running;
    const st = $('#backup-status');
    if (running === 'backup') st.textContent = `Backing up… ${d.done} of ${d.total} files`;
    else if (!b.dir && !(b.s3 && b.s3.enabled)) st.textContent = 'No backup folder yet. Set one under Schedule, or use Download backup for a one-off copy.';
    else if (!b.dir) st.textContent = 'Backups go to S3 only.';
    else if (lb) st.textContent = `Last backup ${fmtTime(d.last_backup_at)}: ${lb.copied} new ${lb.copied === 1 ? 'file' : 'files'} (${humanSize(lb.copied_bytes)}), ${lb.reused} unchanged.` +
      (b.interval_hours ? ` Next one about ${fmtTime(d.last_backup_at + b.interval_hours * 3600)}.` : '');
    else st.textContent = `Backups go to ${b.dir}. None made yet.`;
    if (b.s3 && b.s3.enabled) {
      const s3 = d.last_s3;
      st.append(el('div', {}, s3 ? `Offsite (S3): last copy ${fmtTime(d.last_s3_at)}, ${s3.copied} new ${s3.copied === 1 ? 'file' : 'files'} (${humanSize(s3.copied_bytes)}), ${(s3.snapshots || []).length} kept in ${b.s3.bucket}.`
        : `Offsite (S3): nothing sent to ${b.s3.bucket} yet.`));
    }
    if (d.last_error) st.append(el('div', { class: 'error' }, `The last run failed: ${d.last_error}`));
    if (lb && lb.problems && lb.problems.length) st.append(el('div', { class: 'error' }, `${lb.problems.length} file(s) couldn't be backed up because the original is damaged. Run an integrity check for details.`));
    const prog = $('#backup-progress');
    prog.hidden = !running;
    prog.firstChild.style.width = d.total ? `${(d.done / d.total) * 100}%` : '5%';
    $('#backup-run').disabled = !!running || (!b.dir && !(b.s3 && b.s3.enabled));
    $('#check-run').disabled = !!running;
    const tbody = $('#snapshots tbody'); tbody.replaceChildren();
    for (const s of d.snapshots.slice().reverse()) {
      tbody.append(el('tr', {}, el('td', {}, s.created_at ? fmtTime(s.created_at) : s.name, el('div', { class: 'muted small' }, s.name)),
        el('td', {}, String(s.files ?? '')), el('td', { class: 'nowrap' }, s.bytes != null ? humanSize(s.bytes) : '')));
    }
    $('#snapshots').hidden = !d.snapshots.length;
    const c = d.last_check, cs = $('#check-status'), probs = $('#check-problems');
    probs.replaceChildren();
    if (running === 'check') { cs.textContent = `Checking… ${d.done} of ${d.total} files`; cs.className = 'muted'; }
    else if (!c) { cs.textContent = 'Not checked yet.'; cs.className = 'muted'; }
    else if (!c.problems.length) { cs.textContent = `✓ All ${c.blobs} stored files (${humanSize(c.bytes)}) and the database were fine on ${fmtTime(c.at)}.`; cs.className = 'ok'; }
    else {
      cs.textContent = `${c.problems.length} problem${c.problems.length === 1 ? '' : 's'} found on ${fmtTime(c.at)}. Restore the affected files from a backup, or ask their owners to upload them again.`;
      cs.className = 'error';
      for (const p of c.problems) probs.append(el('li', {}, p));
    }
    const f = $('#backup-form');
    if (document.activeElement?.form !== f) {
      f.dir.value = b.dir; f.interval_hours.value = b.interval_hours; f.keep.value = b.keep; f.check_days.value = b.check_days;
      const s3 = b.s3 || {};
      f.s3_enabled.checked = !!s3.enabled; f.s3_endpoint.value = s3.endpoint || ''; f.s3_region.value = s3.region || '';
      f.s3_bucket.value = s3.bucket || ''; f.s3_access_key.value = s3.access_key || ''; f.s3_prefix.value = (s3.prefix || '').replace(/\/$/, '');
      f.s3_secret_key.value = ''; f.s3_secret_key.placeholder = s3.has_secret ? 'Saved. Leave empty to keep it' : '';
      f.s3_keep.value = s3.keep || 7; f.s3_path_style.checked = !!s3.path_style;
      $('#s3-fields').hidden = !s3.enabled;
    }
    if (running) backupTimer = setTimeout(loadBackup, 1000);
  }
  async function startMaint(kind) {
    try { await api('POST', `/api/admin/backup/${kind}`); } catch (err) { report(err); }
    loadBackup();
  }
  $('#backup-run').addEventListener('click', () => startMaint('backup'));
  $('#backup-form').s3_enabled.addEventListener('change', (e) => { $('#s3-fields').hidden = !e.target.checked; });
  $('#check-run').addEventListener('click', () => startMaint('check'));
  $('#backup-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const f = e.target, out = $('#backup-form-status');
    try {
      const d = await api('GET', '/api/admin/settings');
      await api('PUT', '/api/admin/settings', { ...d.settings, backup: { dir: f.dir.value.trim(),
        interval_hours: Number(f.interval_hours.value || 0), keep: Number(f.keep.value || 7), check_days: Number(f.check_days.value || 0),
        s3: { enabled: f.s3_enabled.checked, endpoint: f.s3_endpoint.value.trim(), region: f.s3_region.value.trim(), bucket: f.s3_bucket.value.trim(),
          access_key: f.s3_access_key.value.trim(), secret_key: f.s3_secret_key.value, prefix: f.s3_prefix.value.trim(),
          keep: Number(f.s3_keep.value || 7), path_style: f.s3_path_style.checked } } });
      out.textContent = 'Saved ✓'; out.className = 'small ok';
      loadBackup();
    } catch (err) { out.textContent = err.message; out.className = 'small error'; }
  });

  // ---------- settings ----------
  async function loadSettings() {
    let d;
    try { d = await api('GET', '/api/admin/settings'); } catch (err) { report(err); return; }
    settings = d.settings;
    $('#redirect-uri').textContent = d.redirect_uri;
    $('#your-ip').textContent = d.your_ip;
    $('#force-note').hidden = !d.force_password;
    const f = $('#settings-form');
    f.password_login.checked = settings.password_login;
    f.public_url.value = settings.public_url;
    f.max_upload_mb.value = settings.max_upload_mb;
    f.default_quota_mb.value = settings.default_quota_mb;
    f.trash_days.value = settings.trash_days;
    f.max_versions.value = settings.max_versions;
    f.audit_days.value = settings.audit_days;
    f.trusted_proxies.value = settings.trusted_proxies || '';
    $('#proxy-hint').hidden = !d.unknown_proxy; $('#proxy-ip').textContent = d.your_ip;
    const fa = settings.forward_auth;
    f.fa_enabled.checked = fa.enabled; f.fa_header.value = fa.header; f.fa_trusted.value = fa.trusted_proxies;
    f.fa_admin_groups.value = fa.admin_groups; f.fa_logout.value = fa.logout_url;
    const c = settings.clamav;
    f.clam_enabled.checked = c.enabled; f.clam_address.value = c.address; f.clam_on_infected.value = c.on_infected || 'block';
    const m = settings.smtp || {};
    f.smtp_enabled.checked = !!m.enabled; f.smtp_host.value = m.host || ''; f.smtp_port.value = m.port || '';
    f.smtp_security.value = m.security || 'starttls'; f.smtp_from.value = m.from || ''; f.smtp_username.value = m.username || '';
    f.smtp_password.value = ''; f.smtp_password.placeholder = m.has_password ? 'Saved. Leave empty to keep it' : '';
    $('#email-result').textContent = '';
    $('#lib-root').textContent = d.library_root; $('#lib-root2').textContent = d.library_root;
    $('#library-dirs').replaceChildren(...(d.library_dirs || []).map((p) => el('option', { value: p })));
    settings.libraries = settings.libraries || [];
    renderLibraries();
    $('#settings-status').textContent = '';
    renderProviders();
  }

  function renderProviders() {
    const box = $('#providers'); box.replaceChildren();
    for (const p of settings.providers) {
      box.append(el('div', { class: 'provider' },
        el('div', {}, el('strong', {}, p.name), el('div', { class: 'muted small' }, p.issuer),
          el('div', { class: 'muted small' }, [p.show_on_login ? 'shown on sign-in page' : 'hidden from sign-in page', p.auto_create ? 'creates accounts' : 'existing accounts only'].join(' · '))),
        el('button', { type: 'button', class: 'small secondary', onclick: () => openProvider(p) }, 'Edit')));
    }
    if (!settings.providers.length) box.append(el('p', { class: 'muted small' }, 'No providers yet.'));
  }

  function renderLibraries() {
    const box = $('#libraries'); box.replaceChildren();
    for (const l of settings.libraries) {
      box.append(el('div', { class: 'provider' },
        el('div', {}, el('strong', {}, `🗄️ ${l.name}`), el('div', { class: 'muted small' }, l.path),
          el('div', { class: 'muted small' }, [l.users ? `only ${l.users}` : 'everyone', l.allow_shares ? 'share links allowed' : 'no share links'].join(' · '))),
        el('button', { type: 'button', class: 'small secondary', onclick: () => openLibrary(l) }, 'Edit')));
    }
    if (!settings.libraries.length) box.append(el('p', { class: 'muted small' }, 'No libraries yet.'));
  }
  let editingLibrary = null;
  function openLibrary(l) {
    editingLibrary = l;
    const f = $('#library-form'); f.reset();
    $('#library-title').textContent = l ? `Edit ${l.name}` : 'Add library';
    f.name.value = l ? l.name : ''; f.path.value = l ? l.path : ''; f.users.value = l ? l.users : '';
    f.allow_shares.checked = l ? l.allow_shares : true;
    $('#library-delete').hidden = !l;
    $('#library-dialog').showModal();
  }
  $('#add-library').addEventListener('click', () => openLibrary(null));
  $('#library-form').addEventListener('submit', (e) => {
    e.preventDefault();
    const f = e.target;
    const l = editingLibrary || { id: '' };
    Object.assign(l, { name: f.name.value.trim(), path: f.path.value.trim(), users: f.users.value.trim(), allow_shares: f.allow_shares.checked });
    if (!editingLibrary) settings.libraries.push(l);
    $('#library-dialog').close(); renderLibraries();
    $('#settings-status').textContent = 'Unsaved changes';
  });
  $('#library-delete').addEventListener('click', () => {
    if (!confirm(`Remove ${editingLibrary.name}? Its share links stop working once you save. The files themselves are not touched.`)) return;
    settings.libraries = settings.libraries.filter((x) => x !== editingLibrary);
    $('#library-dialog').close(); renderLibraries();
    $('#settings-status').textContent = 'Unsaved changes';
  });

  let editingProvider = null;
  function openProvider(p) {
    editingProvider = p;
    const f = $('#provider-form'); f.reset();
    $('#provider-title').textContent = p ? `Edit ${p.name}` : 'Add provider';
    f.name.value = p ? p.name : ''; f.issuer.value = p ? p.issuer : ''; f.client_id.value = p ? p.client_id : '';
    f.client_secret.value = ''; f.client_secret.required = !(p && p.has_secret);
    f.client_secret.placeholder = p && p.has_secret ? 'Saved. Leave empty to keep it' : '';
    f.scopes.value = p ? p.scopes : ''; f.admin_groups.value = p ? p.admin_groups : '';
    f.auto_create.checked = p ? p.auto_create : false; f.show_on_login.checked = p ? p.show_on_login : true;
    f.match_accounts.checked = p ? !!p.match_accounts : false;
    $('#provider-delete').hidden = !p;
    $('#provider-dialog').showModal();
  }
  $('#add-provider').addEventListener('click', () => openProvider(null));
  $('#provider-form').addEventListener('submit', (e) => {
    e.preventDefault();
    const f = e.target;
    const p = editingProvider || { id: '' };
    Object.assign(p, { name: f.name.value.trim(), issuer: f.issuer.value.trim(), client_id: f.client_id.value.trim(),
      scopes: f.scopes.value.trim(), admin_groups: f.admin_groups.value.trim(), auto_create: f.auto_create.checked, show_on_login: f.show_on_login.checked,
      match_accounts: f.match_accounts.checked });
    if (f.client_secret.value) p.client_secret = f.client_secret.value;
    if (!editingProvider) settings.providers.push(p);
    $('#provider-dialog').close(); renderProviders();
    $('#settings-status').textContent = 'Unsaved changes';
  });
  $('#provider-delete').addEventListener('click', () => {
    if (!confirm(`Remove ${editingProvider.name}? People can no longer sign in with it once you save.`)) return;
    settings.providers = settings.providers.filter((x) => x !== editingProvider);
    $('#provider-dialog').close(); renderProviders();
    $('#settings-status').textContent = 'Unsaved changes';
  });
  $('#copy-redirect').addEventListener('click', (e) => copy($('#redirect-uri').textContent, e.target));

  $('#settings-form').addEventListener('input', () => { $('#settings-status').textContent = 'Unsaved changes'; });
  $('#settings-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const f = e.target;
    const body = {
      ...settings,
      password_login: f.password_login.checked,
      public_url: f.public_url.value.trim(),
      max_upload_mb: Number(f.max_upload_mb.value || 0),
      default_quota_mb: Number(f.default_quota_mb.value || 0),
      trash_days: Number(f.trash_days.value || 0),
      max_versions: Number(f.max_versions.value || 0),
      audit_days: Number(f.audit_days.value || 0),
      trusted_proxies: f.trusted_proxies.value.trim(),
      forward_auth: { enabled: f.fa_enabled.checked, header: f.fa_header.value.trim(), trusted_proxies: f.fa_trusted.value.trim(),
        admin_groups: f.fa_admin_groups.value.trim(), logout_url: f.fa_logout.value.trim() },
      clamav: { enabled: f.clam_enabled.checked, address: f.clam_address.value.trim(), on_infected: f.clam_on_infected.value },
      smtp: smtpFromForm(f),
    };
    try {
      await api('PUT', '/api/admin/settings', body);
      await loadSettings();
      $('#settings-status').textContent = 'Saved ✓';
    } catch (err) {
      $('#settings-status').textContent = err.message;
      $('#settings-status').className = 'small error';
      return;
    }
    $('#settings-status').className = 'small ok';
  });

  function smtpFromForm(f) {
    return { enabled: f.smtp_enabled.checked, host: f.smtp_host.value.trim(), port: Number(f.smtp_port.value || 0),
      security: f.smtp_security.value, from: f.smtp_from.value.trim(), username: f.smtp_username.value.trim(), password: f.smtp_password.value };
  }
  $('#test-email').addEventListener('click', async () => {
    const f = $('#settings-form'), out = $('#email-result');
    out.textContent = 'Sending…'; out.className = 'small muted';
    try {
      const r = await api('POST', '/api/admin/settings/test-email', { smtp: smtpFromForm(f), to: f.smtp_test_to.value.trim() });
      out.textContent = r.message; out.className = r.ok ? 'small ok' : 'small error';
    } catch (err) { out.textContent = err.message; out.className = 'small error'; }
  });

  $('#test-clam').addEventListener('click', async () => {
    const out = $('#clam-result'); out.textContent = 'Testing…'; out.className = 'small muted';
    try {
      const r = await api('POST', '/api/admin/settings/test-clamav', { address: $('#settings-form').clam_address.value.trim() });
      out.textContent = r.message; out.className = r.ok ? 'small ok' : 'small error';
    } catch (err) { out.textContent = err.message; out.className = 'small error'; }
  });

  return { show };
})();
