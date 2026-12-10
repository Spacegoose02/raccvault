'use strict';
// Share pages: copy button for text shown inline.
(function () {
  const btn = document.getElementById('copy-text');
  if (!btn) return;
  btn.addEventListener('click', async () => {
    const text = document.getElementById('paste-text').textContent;
    try {
      await navigator.clipboard.writeText(text);
    } catch (_) {
      const r = document.createRange(); r.selectNodeContents(document.getElementById('paste-text'));
      const s = getSelection(); s.removeAllRanges(); s.addRange(r);
      document.execCommand('copy');
    }
    btn.textContent = 'Copied ✓';
    setTimeout(() => (btn.textContent = 'Copy'), 1500);
  });
})();
