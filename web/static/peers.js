'use strict';
// Sharing with other users: the People part of the share dialog, and the
// Shared with me tab.
window.RVPeople = (function () {
  const { api, el, $, humanSize, fmtTime, report, menu, openPreview } = window.RV;
  let item = null; // {kind: 'files'|'folders', id}
  let peopleLoaded = false;

  // ---------- share dialog ----------
  function renderPeers(peers) {
    const ul = $('#people-current'); ul.replaceChildren();
    for (const p of peers) {
      ul.append(el('li', {},
        el('span', {}, p.display_name ? `${p.display_name} (${p.username})` : p.username,
          item.kind === 'folders' ? el('span', { class: 'muted small' }, p.can_edit ? ' · can upload' : ' · view only') : null),
        el('button', { type: 'button', class: 'danger small', onclick: async () => {
          try { await api('DELETE', `/api/people-shares/${p.id}`); load(); refreshOwner(); } catch (err) { report(err); }
        } }, 'Remove')));
    }
  }
  async function load() {
    try { renderPeers(await api('GET', `/api/${item.kind}/${item.id}/people`)); } catch (err) { report(err); }
  }
  async function open(sharing) {
    const box = $('#people-box');
    box.hidden = !!sharing.url || (sharing.kind !== 'files' && sharing.kind !== 'folders');
    if (box.hidden) return;
    item = { kind: sharing.kind, id: sharing.id };
    $('#people-name').value = ''; $('#people-edit').checked = false; $('#people-error').textContent = '';
    $('#people-edit-row').hidden = item.kind !== 'folders';
    $('#people-current').replaceChildren();
    if (!peopleLoaded) {
      try {
        const people = await api('GET', '/api/people');
        $('#people-list').replaceChildren(...people.map((p) => el('option', { value: p.username }, p.display_name || p.username)));
        peopleLoaded = true;
      } catch (_) {}
    }
    load();
  }
  async function add() {
    const name = $('#people-name').value.trim();
    if (!name) return;
    $('#people-error').textContent = '';
    try {
      renderPeers(await api('POST', `/api/${item.kind}/${item.id}/people`, { username: name, can_edit: $('#people-edit').checked }));
      $('#people-name').value = '';
      refreshOwner();
    } catch (err) { $('#people-error').textContent = err.message; }
  }
  $('#people-add').addEventListener('click', add);
  $('#people-name').addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); add(); } });
  function refreshOwner() { if (!$('#files-view').hidden) loadFiles(); }

  // ---------- shared with me ----------
  let current = '';
  async function show(folder) {
    current = folder;
    const tbody = $('#withme tbody'); tbody.replaceChildren();
    const crumbs = $('#withme-crumbs');
    crumbs.replaceChildren(el('a', { href: '#withme' }, 'Shared with me'));
    $('#withme-zip').hidden = true; $('#withme-upload').hidden = true; $('#withme-note').textContent = '';
    try {
      if (!folder) {
        const items = await api('GET', '/api/shared-with-me');
        for (const p of items) tbody.append(p.folder ? folderRow(p.folder, p.owner, p) : fileRow(p.file, p.owner, p));
        $('#withme-empty').hidden = items.length > 0; $('#withme').hidden = items.length === 0;
        $('#withme-note').textContent = items.length ? 'Files and folders other people on this server have shared with you. They stay theirs; remove one to stop seeing it.' : '';
        return;
      }
      const d = await api('GET', `/api/shared/browse?folder=${encodeURIComponent(folder)}`);
      for (const c of d.breadcrumbs) crumbs.append(el('span', { class: 'sep' }, '/'), el('a', { href: `#withme/${c.id}` }, c.name));
      for (const f of d.folders) tbody.append(folderRow(f, d.owner));
      for (const f of d.files) tbody.append(fileRow(f, d.owner));
      $('#withme-zip').hidden = false; $('#withme-zip').href = `/api/shared/folders/${folder}/zip`;
      $('#withme-upload').hidden = !d.can_edit;
      $('#withme-note').textContent = `${d.owner} shared this folder with you${d.can_edit ? '. You can upload into it; uploads use their storage.' : ' to view and download.'}`;
      $('#withme-empty').hidden = true; $('#withme').hidden = false;
      if (!d.folders.length && !d.files.length) tbody.append(el('tr', {}, el('td', { class: 'muted' }, 'This folder is empty.')));
    } catch (err) { report(err); }
  }
  function leave(p) {
    return p ? el('button', { class: 'danger small', onclick: async () => {
      if (!confirm('Stop seeing this? The owner keeps it and can share it again.')) return;
      try { await api('DELETE', `/api/people-shares/${p.id}`); show(''); } catch (err) { report(err); }
    } }, 'Remove') : null;
  }
  function folderRow(d, owner, p) {
    return el('tr', {},
      el('td', { class: 'name' }, el('a', { href: `#withme/${d.id}`, class: 'folder-link' }, '📁 ', d.name),
        p && p.can_edit ? el('span', { class: 'badge' }, 'can upload') : null),
      el('td', {}, '—'), el('td', {}, owner),
      menu(el('a', { class: 'button small secondary', href: `/api/shared/folders/${d.id}/zip` }, 'Zip'), leave(p)));
  }
  function fileRow(f, owner, p) {
    const base = '/api/shared/files';
    const name = f.preview && f.scan_status !== 'infected'
      ? el('button', { class: 'link file-link', onclick: () => openPreview(f, base) }, f.name)
      : el('span', {}, f.name);
    return el('tr', {},
      el('td', { class: 'name' }, el('div', { class: 'file-line' }, el('span', { class: 'thumb icon' }, '📄'), el('div', {}, name,
        el('div', { class: 'via muted' }, fmtTime(f.created_at))))),
      el('td', { class: 'nowrap' }, humanSize(f.size)), el('td', {}, owner),
      menu(el('a', { class: 'button small secondary', href: `${base}/${f.id}/download` }, 'Download'), leave(p)));
  }

  $('#withme-input').addEventListener('change', async (e) => {
    const files = [...e.target.files]; e.target.value = '';
    const folder = current;
    for (const f of files) {
      const label = el('div', {}, `${f.name} (${humanSize(f.size)})`), bar = el('progress', { max: '100', value: '0' });
      const row = el('div', { class: 'upload' }, label, bar); $('#withme-uploads').append(row);
      try {
        await RVUpload.upload('/api/shared/uploads', f, { folder_id: folder }, { onProgress: (n) => { bar.value = f.size ? (n / f.size) * 100 : 100; } });
        row.remove();
      } catch (err) { label.textContent = `${f.name}: ${err.message}`; label.className = 'error'; bar.remove(); }
    }
    if (current === folder) show(folder);
  });

  return { open, show };
})();
