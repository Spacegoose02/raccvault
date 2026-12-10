'use strict';
// Library view: browse folders that already exist on the server (Unraid shares).
window.RVLibrary = (() => {
  const { api, el, $, $$, humanSize, fmtTime, report, menu, openShare, sharesBlock } = window.RV;
  let libs = [];
  let cur = { id: '', path: '' };
  let sort = { sort: 'name', order: 'asc' };

  const enc = (p) => p.split('/').map(encodeURIComponent).join('/');
  const href = (id, p) => `#library/${id}${p ? `/${enc(p)}` : ''}`;
  const q = (p) => `path=${encodeURIComponent(p)}`;

  async function show(id, path) {
    try { libs = await api('GET', '/api/libraries'); } catch (err) { report(err); return; }
    if (!libs.length) { location.hash = 'files'; return; }
    if (!libs.some((l) => l.id === id)) { location.replace(href(libs[0].id, '')); return; }
    cur = { id, path: path || '' };
    const pick = $('#lib-picker');
    pick.replaceChildren(...libs.map((l) => el('option', { value: l.id }, l.name)));
    pick.value = id; pick.hidden = libs.length < 2;
    load();
  }

  async function load() {
    const params = new URLSearchParams({ path: cur.path, ...sort });
    let d;
    try { d = await api('GET', `/api/libraries/${cur.id}/browse?${params}`); } catch (err) { report(err); location.hash = href(cur.id, ''); return; }
    const lib = d.library;
    const crumbs = $('#lib-crumbs'); crumbs.replaceChildren(el('a', { href: href(lib.id, '') }, `🗄️ ${lib.name}`));
    for (const c of d.breadcrumbs) crumbs.append(el('span', { class: 'sep' }, '/'), el('a', { href: href(lib.id, c.path) }, c.name));
    $('#lib-zip').href = `/api/libraries/${lib.id}/zip?${q(d.path)}`;
    $('#lib-share-note').hidden = !lib.allow_shares;
    const tbody = $('#lib tbody'); tbody.replaceChildren();
    const after = () => load();
    for (const f of d.folders) {
      tbody.append(el('tr', {},
        el('td', { class: 'name' }, el('a', { href: href(lib.id, f.path), class: 'folder-link' }, '📁 ', f.name), sharesBlock(f.shares)),
        el('td', {}, '—'), el('td', {}, fmtTime(f.modified)),
        menu(
          lib.allow_shares ? el('button', { class: 'small', onclick: () => openShare('library', lib.id, f.name + ' (with everything inside)',
            { url: `/api/libraries/${lib.id}/shares`, extra: { path: f.path }, after }) }, 'Share') : null,
          el('a', { class: 'button small secondary', href: `/api/libraries/${lib.id}/zip?${q(f.path)}` }, 'Zip'))));
    }
    for (const f of d.files) {
      const name = f.preview
        ? el('button', { class: 'link file-link', onclick: () => preview(lib.id, f) }, f.name)
        : el('span', {}, f.name);
      tbody.append(el('tr', {},
        el('td', { class: 'name' }, el('div', { class: 'file-line' }, el('span', { class: 'thumb icon' }, '📄'), el('div', {}, name, sharesBlock(f.shares)))),
        el('td', { class: 'nowrap' }, humanSize(f.size)), el('td', {}, fmtTime(f.created_at)),
        menu(
          lib.allow_shares ? el('button', { class: 'small', onclick: () => openShare('library', lib.id, f.name,
            { url: `/api/libraries/${lib.id}/shares`, extra: { path: f.path }, after }) }, 'Share') : null,
          el('a', { class: 'button small secondary', href: `/api/libraries/${lib.id}/download?${q(f.path)}` }, 'Download'))));
    }
    const empty = !d.folders.length && !d.files.length;
    $('#lib-empty').hidden = !empty; $('#lib').hidden = empty; $('#lib-truncated').hidden = !d.truncated;
    $$('#lib th.sortable').forEach((th) => {
      th.classList.toggle('sorted', th.dataset.sort === sort.sort);
      th.dataset.dir = th.dataset.sort === sort.sort ? sort.order : '';
    });
  }

  function preview(libID, f) {
    const url = `/api/libraries/${libID}/preview?${q(f.path)}`;
    if (f.preview === 'pdf') { window.open(url, '_blank', 'noopener'); return; }
    $('#preview-name').textContent = f.name;
    $('#preview-download').href = `/api/libraries/${libID}/download?${q(f.path)}`;
    const body = $('#preview-body'); body.replaceChildren();
    if (f.preview === 'image') body.append(el('img', { src: url, alt: f.name }));
    if (f.preview === 'video') body.append(el('video', { src: url, controls: true, autoplay: true }));
    if (f.preview === 'audio') body.append(el('audio', { src: url, controls: true, autoplay: true }));
    if (f.preview === 'text') {
      const pre = el('pre', {}, 'Loading…'); body.append(pre);
      fetch(url, { headers: { Range: 'bytes=0-524287' }, credentials: 'same-origin' })
        .then((r) => r.text()).then((t) => { pre.textContent = t; }).catch(() => { pre.textContent = 'Could not load preview.'; });
    }
    $('#preview-dialog').showModal();
  }

  $('#lib-picker').addEventListener('change', (e) => { location.hash = href(e.target.value, ''); });
  $$('#lib th.sortable').forEach((th) => th.addEventListener('click', () => {
    const s = th.dataset.sort;
    sort = sort.sort === s ? { sort: s, order: sort.order === 'asc' ? 'desc' : 'asc' } : { sort: s, order: s === 'name' ? 'asc' : 'desc' };
    load();
  }));
  return { show };
})();
