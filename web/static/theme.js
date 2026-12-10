'use strict';
// Applies the saved theme before the page paints. "auto" (default) follows
// the device's light or dark setting.
(function () {
  const root = document.documentElement;
  function apply(t) {
    if (t === 'light' || t === 'dark') root.dataset.theme = t; else delete root.dataset.theme;
    const light = t === 'light' || (t !== 'dark' && window.matchMedia && matchMedia('(prefers-color-scheme: light)').matches);
    const meta = document.querySelector('meta[name=theme-color]');
    if (meta) meta.content = light ? '#f4f5f8' : '#15171f';
  }
  let saved = 'auto';
  try { saved = localStorage.getItem('rv-theme') || 'auto'; } catch (_) {}
  apply(saved);
  document.addEventListener('DOMContentLoaded', () => apply(saved));
  if (window.matchMedia) matchMedia('(prefers-color-scheme: light)').addEventListener('change', () => apply(saved));
  window.RVTheme = {
    get: () => saved,
    set(t) { saved = t; try { localStorage.setItem('rv-theme', t); } catch (_) {} apply(t); },
  };
})();
