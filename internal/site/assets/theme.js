try {
  const mode = localStorage.getItem('dsh-theme');
  document.documentElement.dataset.theme = (mode === 'dark' || mode === 'light') ? mode : (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
} catch { /* storage may be disabled */ }

// Decide before first paint. A full document load replaces the old route listener.
// Only animate internal navigation, never a refresh or an external landing.
if (document.referrer && performance.getEntriesByType('navigation')[0]?.type === 'navigate' &&
    !matchMedia('(prefers-reduced-motion: reduce)').matches && !location.hash) {
  const previous = new URL(document.referrer);
  if (previous.origin === location.origin && previous.pathname !== location.pathname) {
    const sections = ['plugins', 'packs', 'reviews', 'featured', 'forum', 'spec'];
    const from = sections.indexOf(previous.pathname.split('/')[1]);
    const to = sections.indexOf(location.pathname.split('/')[1]);
    document.documentElement.dataset.entry = from >= 0 && to >= 0 && from !== to
      ? (to > from ? 'right' : 'left') : 'rise';
  }
}
