'use strict';
// RaccVault service worker. It does two small things and never caches app
// data, so an update can't leave you on stale pages:
//  1. Files and text shared to RaccVault from another app (Android share
//     sheet) are held here briefly and handed to the page, which uploads them.
//  2. If the server can't be reached, page loads show a short offline note.
const SHARE_CACHE = 'rv-shared';

self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', (e) => e.waitUntil(self.clients.claim()));

self.addEventListener('fetch', (e) => {
  const url = new URL(e.request.url);
  if (url.origin !== location.origin) return;
  if (e.request.method === 'POST' && url.pathname === '/share-target') {
    e.respondWith(receiveShare(e.request));
    return;
  }
  if (e.request.mode === 'navigate' && e.request.method === 'GET') {
    e.respondWith(fetch(e.request).catch(() => new Response(OFFLINE, { headers: { 'Content-Type': 'text/html; charset=utf-8' } })));
  }
});

async function receiveShare(req) {
  const form = await req.formData();
  const cache = await caches.open(SHARE_CACHE);
  for (const k of await cache.keys()) await cache.delete(k);
  let n = 0;
  for (const f of form.getAll('files')) {
    if (!(f instanceof File) || !f.size) continue;
    await cache.put(`/shared/${n++}`, new Response(f, { headers: {
      'Content-Type': f.type || 'application/octet-stream', 'X-Name': encodeURIComponent(f.name || `shared-${n}`) } }));
  }
  const text = [form.get('title'), form.get('text'), form.get('url')].filter((x) => typeof x === 'string' && x.trim()).join('\n');
  if (text) await cache.put('/shared/text', new Response(text));
  return Response.redirect('/#shared', 303);
}

const OFFLINE = `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>RaccVault</title><body style="font:16px system-ui;background:#15171f;color:#e8eaf0;display:grid;place-items:center;height:100vh;margin:0">
<div style="text-align:center;padding:24px"><h2>Can't reach RaccVault</h2><p style="color:#9ba1b4">Check your connection (or VPN) and try again.</p>
<p><a href="/" style="color:#e0704a">Retry</a></p></div>`;
