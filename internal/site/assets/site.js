// Browser-native ES module. No frontend build or runtime dependency.
export async function api(path, method = 'GET', body) {
  const url = new URL(path, location.href);
  if (url.origin !== location.origin || !url.pathname.startsWith('/api/')) throw new Error('无效的接口地址。');
  const options = { method, credentials: 'same-origin', cache: 'no-store', headers: {Accept: 'application/json'} };
  if (body instanceof Blob || body instanceof FormData || body instanceof ArrayBuffer) options.body = body;
  else if (body !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  const response = await fetch(url, options);
  const result = await response.json().catch(() => null);
  if (!response.ok || !result?.ok) {
    const error = new Error(result?.error?.message || `请求失败（${response.status}）`);
    Object.assign(error, { status: response.status, code: result?.error?.code, context: result?.error?.context, fields: result?.error?.fields, requestId: result?.request_id });
    throw error;
  }
  return result.data;
}
let dismiss;
export function notice(message, isError = false) {
  const target = document.getElementById('site-notice');
  target.textContent = String(message);
  target.className = isError ? 'notice error' : 'notice';
  target.hidden = false;
  clearTimeout(dismiss);
  dismiss = setTimeout(() => { target.hidden = true; }, isError ? 7500 : 4200);
}
const menu = document.querySelector('.site-account');
const theme = document.querySelector('#switch-theme');
const themeLabel = theme?.querySelector('.menu-row-label') || theme;
function updateTheme() { if (themeLabel) themeLabel.textContent = document.documentElement.dataset.theme === 'dark' ? '切换至浅色模式' : '切换至深色模式'; }
updateTheme();
theme.onclick = () => {
  const mode = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
  document.documentElement.dataset.theme = mode;
  try { localStorage.setItem('dsh-theme', mode); } catch {}
  updateTheme();
};
menu?.querySelector('[data-drawer-close]')?.addEventListener('click', () => { menu.open = false; });
document.addEventListener('click', e => {
  if (!menu?.open) return;
  if (!menu.contains(e.target) || e.target === menu) menu.open = false;
});
document.addEventListener('keydown', e => { if (e.key === 'Escape' && menu?.open) { menu.open = false; menu.querySelector('summary')?.focus(); } });
document.getElementById('logout')?.addEventListener('click', async () => {
  try { await api('/api/session', 'DELETE'); location.replace('/'); } catch (e) { notice(e.message, true); }
});
const topButton = document.querySelector('#top-button');
const reduced = matchMedia('(prefers-reduced-motion: reduce)');
// Clear the one-shot selector before restoring a cached page or adding new rows.
const clearEntry = () => { delete document.documentElement.dataset.entry; };
const scheduleClear = () => {
  if (document.documentElement.dataset.entry) {
    setTimeout(clearEntry, 600);
    reduced.addEventListener('change', clearEntry, {once: true});
  }
};
if (document.prerendering) document.addEventListener('prerenderingchange', scheduleClear, {once: true});
else scheduleClear();
addEventListener('pagehide', () => {
  clearEntry();
  menu.open = false;
});
// Instant visual highlight when tapping primary nav tabs so switching feels immediate.
for (const sel of ['.nav-bar-item', '.main-nav a']) {
  document.querySelectorAll(sel).forEach(link => {
    link.addEventListener('click', e => {
      if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
      if (link.href === location.href) return;
      document.querySelectorAll(sel).forEach(other => other.classList.toggle('active', other === link));
    });
  });
}
function scrollState() { topButton.hidden = scrollY < innerHeight; }
scrollState();
addEventListener('scroll', scrollState, {passive: true});
topButton.onclick = () => scrollTo({top: 0, behavior: reduced.matches ? 'instant' : 'smooth'});
// Only run ripple on explicit styled buttons (never classless buttons or segmented tabs).
document.addEventListener('pointerdown', e => {
  if (reduced.matches || e.button !== 0 || matchMedia('(pointer: coarse)').matches) return;
  const el = e.target.closest('button.button:not(:disabled):not(.back-to-top),a.button,a.menu-row,.main-nav a,.filters a,.reviews-switch-hint');
  if (!el || el.getAttribute('aria-disabled') === 'true') return;
  const rect = el.getBoundingClientRect();
  const size = Math.max(rect.width, rect.height) * 2;
  const dot = document.createElement('span');
  dot.className = 'ripple'; dot.setAttribute('aria-hidden','true');
  Object.assign(dot.style, {width: `${size}px`,height: `${size}px`,left: `${e.clientX - rect.left - size/2}px`,top: `${e.clientY - rect.top - size/2}px`});
  el.classList.add('ripple-host'); el.append(dot);
  setTimeout(() => { dot.remove(); if (!el.querySelector('.ripple')) el.classList.remove('ripple-host'); }, 700);
}, {passive:true});

// Click x / y pagination indicator to type a page number inline.
document.querySelectorAll('[data-page-jump]').forEach(wrap => {
  const trigger = wrap.querySelector('.page-jump-trigger');
  const form = wrap.querySelector('.page-jump-form');
  const input = form?.querySelector('input[name="page"]');
  if (!trigger || !form || !input) return;
  const current = parseInt(wrap.dataset.page, 10) || 1;
  const total = parseInt(wrap.dataset.total, 10) || 1;
  let cancelled = false;
  let submitted = false;
  const close = (refocus = false) => {
    form.hidden = true;
    trigger.hidden = false;
    input.value = String(current);
    if (refocus) trigger.focus();
  };
  const go = () => {
    const raw = input.value.trim();
    const target = parseInt(raw, 10);
    if (!raw || Number.isNaN(target) || target === current) { close(); return; }
    input.value = String(Math.min(total, Math.max(1, target)));
    submitted = true;
    form.submit();
  };
  trigger.addEventListener('click', () => {
    cancelled = false;
    submitted = false;
    trigger.hidden = true;
    form.hidden = false;
    input.value = String(current);
    input.focus();
    input.select();
  });
  input.addEventListener('keydown', e => {
    if (e.key === 'Escape') { e.preventDefault(); cancelled = true; close(true); }
  });
  form.addEventListener('submit', e => {
    e.preventDefault();
    go();
  });
  input.addEventListener('blur', () => {
    if (cancelled || submitted) { cancelled = false; return; }
    go();
  });
});
