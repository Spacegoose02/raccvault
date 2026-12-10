// Round-trip tests for web/static/rvcrypto.js. Run with: node tools/rvcrypto_test.js (Node 20+).
global.window = { crypto: globalThis.crypto, isSecureContext: true };
eval(require('fs').readFileSync(require('path').join(__dirname, '..', 'web', 'static', 'rvcrypto.js'), 'utf8'));
const C = window.RVCrypto;
(async () => {
  const k = await C.createKey('correct horse');
  try { await C.unlock(k, 'wrong'); throw new Error('wrong passphrase accepted'); } catch (e) { if (e.message.startsWith('wrong passphrase accepted')) throw e; }
  const priv = await C.unlock(k, 'correct horse');
  for (const size of [0, 5, (1 << 20), (1 << 20) + 7, 3 * (1 << 20) + 12345]) {
    const data = new Uint8Array(size); for (let i = 0; i < size; i++) data[i] = (i * 31 + 7) & 255;
    const file = new File([data], 'photo ' + size + '.jpg', { type: 'image/jpeg' });
    const ef = await C.encryptFile(file, k.public);
    // assemble via odd-sized slices like the uploader would (and overlapping retries)
    const step = 700001; const parts = [];
    for (let a = 0; a < ef.size; a += step) parts.push(await ef.sliceAsync(a, Math.min(ef.size, a + step)));
    const again = await ef.sliceAsync(0, Math.min(ef.size, step));
    const whole = new Uint8Array(await new Blob(parts).arrayBuffer());
    if (whole.length !== ef.size) throw new Error('size mismatch ' + whole.length + ' ' + ef.size);
    if (Buffer.compare(Buffer.from(await again.arrayBuffer()), Buffer.from(whole.subarray(0, again.size)))) throw new Error('nondeterministic');
    const meta = await C.readMeta(whole.subarray(0, 4096), priv);
    const { blob } = await C.decrypt(new Blob([whole]).stream(), priv);
    const out = new Uint8Array(await blob.arrayBuffer());
    const ok = out.length === size && Buffer.compare(Buffer.from(out), Buffer.from(data)) === 0;
    // truncation at a chunk boundary and bit flip
    let trunc = 'n/a';
    if (size > (1 << 20)) {
      const cut = whole.length - (size % (1 << 20) + 16);
      try { await C.decrypt(new Blob([whole.subarray(0, cut)]).stream(), priv); trunc = 'FAIL'; } catch (e) { trunc = 'caught'; }
    }
    const flipped = whole.slice(); flipped[flipped.length - 5] ^= 1;
    let flip; try { await C.decrypt(new Blob([flipped]).stream(), priv); flip = 'FAIL'; } catch (e) { flip = 'caught'; }
    const other = await C.unlock(await C.createKey('x'), 'x').catch(() => null);
    let wrongKey; try { await C.decrypt(new Blob([whole]).stream(), other); wrongKey = 'FAIL'; } catch (e) { wrongKey = 'caught'; }
    if (!ok || trunc === 'FAIL' || flip === 'FAIL' || wrongKey === 'FAIL' || meta.name !== file.name) throw new Error('size ' + size + ': ' + [ok, trunc, flip, wrongKey, meta.name]);
    console.log('ok', size);
  }
})().catch((e) => { console.error('ERR', e); process.exit(1); });
