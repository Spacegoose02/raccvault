'use strict';
// Browser encryption for encrypted request links (.rvenc files).
//
// Key setup: an ECDH P-256 key pair. The private key is exported (PKCS#8)
// and encrypted with AES-256-GCM under a key derived from the passphrase
// (PBKDF2-SHA256, 600,000 rounds). Only the public key and that wrapped
// blob are sent to the server.
//
// File format:
//   "RVENC01\n" | u32 header length | header JSON | u32 meta length | meta | chunks
//   header: {v:1, epk:{x,y}, salt, cs}
//   key:    HKDF-SHA256(ECDH(ephemeral, owner), salt, "raccvault rvenc v1") -> AES-256-GCM
//   nonce:  12 bytes, bytes 4-7 = chunk index (big endian), byte 11 = 1 on the
//           last chunk, 2 for the metadata. The last-chunk flag stops truncation.
//   meta:   encrypted JSON {name, size, type, mtime}
//   chunks: each cs bytes of the file (the last may be shorter or empty),
//           encrypted with its 16-byte tag.
window.RVCrypto = (function () {
  const MAGIC = new TextEncoder().encode('RVENC01\n');
  const CS = 1 << 20;
  const TAG = 16;
  const ITER = 600000;
  const te = new TextEncoder(), td = new TextDecoder();
  const subtle = window.crypto && window.crypto.subtle;
  const EC = { name: 'ECDH', namedCurve: 'P-256' };

  function b64u(buf) {
    const b = new Uint8Array(buf); let s = '';
    for (let i = 0; i < b.length; i++) s += String.fromCharCode(b[i]);
    return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  }
  function unb64u(s) {
    const t = atob(s.replace(/-/g, '+').replace(/_/g, '/') + '==='.slice((s.length + 3) % 4));
    return Uint8Array.from(t, (c) => c.charCodeAt(0));
  }
  function nonce(i, flag) {
    const n = new Uint8Array(12);
    new DataView(n.buffer).setUint32(4, i);
    n[11] = flag;
    return n;
  }
  const u32 = (b) => new DataView(b.buffer, b.byteOffset, 4).getUint32(0);

  function supported() { return !!subtle && window.isSecureContext; }

  async function passKey(pass, salt, iter) {
    const base = await subtle.importKey('raw', te.encode(pass), 'PBKDF2', false, ['deriveKey']);
    return subtle.deriveKey({ name: 'PBKDF2', hash: 'SHA-256', salt, iterations: iter }, base,
      { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt']);
  }

  // createKey(passphrase) -> {public, wrapped}, ready for PUT /api/me/encryption.
  async function createKey(pass) {
    const kp = await subtle.generateKey(EC, true, ['deriveBits']);
    const pub = await subtle.exportKey('jwk', kp.publicKey);
    const pkcs8 = await subtle.exportKey('pkcs8', kp.privateKey);
    const salt = crypto.getRandomValues(new Uint8Array(16)), iv = crypto.getRandomValues(new Uint8Array(12));
    const data = await subtle.encrypt({ name: 'AES-GCM', iv }, await passKey(pass, salt, ITER), pkcs8);
    return {
      public: { kty: 'EC', crv: 'P-256', x: pub.x, y: pub.y },
      wrapped: { v: 1, kdf: 'PBKDF2-SHA256', iter: ITER, salt: b64u(salt), iv: b64u(iv), data: b64u(data) },
    };
  }

  // unlock(keyRecord, passphrase) -> private CryptoKey (not extractable).
  async function unlock(key, pass) {
    const w = key.wrapped;
    let pkcs8;
    try {
      pkcs8 = await subtle.decrypt({ name: 'AES-GCM', iv: unb64u(w.iv) }, await passKey(pass, unb64u(w.salt), w.iter), unb64u(w.data));
    } catch (_) { throw new Error('Wrong passphrase'); }
    return subtle.importKey('pkcs8', pkcs8, EC, false, ['deriveBits']);
  }

  async function fileKey(priv, pubXY, salt) {
    const pub = await subtle.importKey('jwk', { kty: 'EC', crv: 'P-256', x: pubXY.x, y: pubXY.y, ext: true }, EC, false, []);
    const bits = await subtle.deriveBits({ name: 'ECDH', public: pub }, priv, 256);
    const hk = await subtle.importKey('raw', bits, 'HKDF', false, ['deriveKey']);
    return subtle.deriveKey({ name: 'HKDF', hash: 'SHA-256', salt, info: te.encode('raccvault rvenc v1') }, hk,
      { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt']);
  }

  // encryptFile(file, ownerPublicJwk) returns a file-like object for
  // RVUpload: {name, size, sliceAsync(start, end)}. Chunks are encrypted on
  // demand; encryption is deterministic for a given file key, so a retried
  // range gets the same bytes.
  async function encryptFile(file, ownerPub) {
    const eph = await subtle.generateKey(EC, true, ['deriveBits']);
    const epk = await subtle.exportKey('jwk', eph.publicKey);
    const salt = crypto.getRandomValues(new Uint8Array(16));
    const key = await fileKey(eph.privateKey, ownerPub, salt);
    const header = te.encode(JSON.stringify({ v: 1, epk: { x: epk.x, y: epk.y }, salt: b64u(salt), cs: CS }));
    const meta = new Uint8Array(await subtle.encrypt({ name: 'AES-GCM', iv: nonce(0, 2) }, key,
      te.encode(JSON.stringify({ name: file.name, size: file.size, type: file.type || '', mtime: file.lastModified || 0 }))));
    const prefix = new Uint8Array(MAGIC.length + 4 + header.length + 4 + meta.length);
    const dv = new DataView(prefix.buffer);
    let o = 0;
    prefix.set(MAGIC, o); o += MAGIC.length;
    dv.setUint32(o, header.length); o += 4;
    prefix.set(header, o); o += header.length;
    dv.setUint32(o, meta.length); o += 4;
    prefix.set(meta, o);
    const n = Math.max(1, Math.ceil(file.size / CS));
    const stride = CS + TAG;
    async function chunk(i) {
      const plain = await file.slice(i * CS, Math.min(file.size, (i + 1) * CS)).arrayBuffer();
      return new Uint8Array(await subtle.encrypt({ name: 'AES-GCM', iv: nonce(i, i === n - 1 ? 1 : 0) }, key, plain));
    }
    return {
      name: `encrypted-${b64u(crypto.getRandomValues(new Uint8Array(6)))}.rvenc`,
      size: prefix.length + file.size + n * TAG,
      lastModified: Date.now(),
      async sliceAsync(a, b) {
        const parts = [];
        if (a < prefix.length) parts.push(prefix.subarray(a, Math.min(b, prefix.length)));
        const start = Math.max(a, prefix.length) - prefix.length, end = b - prefix.length;
        for (let i = Math.floor(start / stride); end > start && i < n && i * stride < end; i++) {
          const c = await chunk(i), at = i * stride;
          parts.push(c.subarray(Math.max(0, start - at), Math.min(c.length, end - at)));
        }
        return new Blob(parts);
      },
    };
  }

  // A small buffered reader over a ReadableStream.
  function reader(stream) {
    const r = stream.getReader();
    const pieces = []; let have = 0, done = false;
    async function more() {
      const x = await r.read();
      if (x.done) done = true; else { pieces.push(x.value); have += x.value.length; }
    }
    async function take(n, allowShort) {
      while (have < n && !done) await more();
      if (have < n && !allowShort) throw new Error('The file is incomplete');
      const m = Math.min(n, have), out = new Uint8Array(m);
      let o = 0;
      while (o < m) {
        const p = pieces[0], k = Math.min(p.length, m - o);
        out.set(p.subarray(0, k), o); o += k;
        if (k === p.length) pieces.shift(); else pieces[0] = p.subarray(k);
      }
      have -= m;
      return out;
    }
    async function atEnd() {
      while (!have && !done) await more();
      return !have && done;
    }
    return { take, atEnd, cancel: () => r.cancel().catch(() => {}) };
  }

  async function head(rd, priv) {
    const magic = await rd.take(MAGIC.length);
    if (magic.length !== MAGIC.length || magic.some((b, i) => b !== MAGIC[i])) throw new Error("This isn't a RaccVault encrypted file");
    const hl = u32(await rd.take(4));
    if (hl > 65536) throw new Error('The file header is damaged');
    const header = JSON.parse(td.decode(await rd.take(hl)));
    if (header.v !== 1) throw new Error('This file needs a newer RaccVault');
    const ml = u32(await rd.take(4));
    if (ml > 65536) throw new Error('The file header is damaged');
    const metaCipher = await rd.take(ml);
    const key = await fileKey(priv, header.epk, unb64u(header.salt));
    let meta;
    try {
      meta = JSON.parse(td.decode(await subtle.decrypt({ name: 'AES-GCM', iv: nonce(0, 2) }, key, metaCipher)));
    } catch (_) { throw new Error("This file wasn't encrypted for your current key, or it's damaged"); }
    return { header, key, meta };
  }

  // readMeta(bytes, priv) -> {name, size, type} from the first bytes of a file.
  async function readMeta(bytes, priv) {
    return (await head(reader(new Blob([bytes]).stream()), priv)).meta;
  }

  // decrypt(stream, priv, onProgress) -> {meta, blob}. Every chunk is
  // authenticated; a damaged, reordered or cut-off file fails.
  async function decrypt(stream, priv, onProgress) {
    const rd = reader(stream);
    const { header, key, meta } = await head(rd, priv);
    const stride = header.cs + TAG;
    const parts = []; let done = 0;
    for (let i = 0; ; i++) {
      const c = await rd.take(stride, true);
      const last = await rd.atEnd();
      let p;
      try {
        p = await subtle.decrypt({ name: 'AES-GCM', iv: nonce(i, last ? 1 : 0) }, key, c);
      } catch (_) { rd.cancel(); throw new Error('The file is damaged or was changed after it was uploaded'); }
      parts.push(p); done += p.byteLength;
      onProgress && onProgress(done, meta.size);
      if (last) break;
    }
    return { meta, blob: new Blob(parts, { type: meta.type || 'application/octet-stream' }) };
  }

  return { supported, createKey, unlock, encryptFile, readMeta, decrypt };
})();
