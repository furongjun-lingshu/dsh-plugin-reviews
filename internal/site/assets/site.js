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
  if (method !== 'GET' && method !== 'HEAD') navCache.clear();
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
let entryTimer;
const clearEntry = () => { delete document.documentElement.dataset.entry; };
const scheduleClear = () => {
  clearTimeout(entryTimer);
  if (document.documentElement.dataset.entry) {
    entryTimer = setTimeout(clearEntry, 480);
    reduced.addEventListener('change', clearEntry, {once: true});
  }
};
if (document.prerendering) document.addEventListener('prerenderingchange', scheduleClear, {once: true});
else scheduleClear();
addEventListener('pagehide', () => {
  clearEntry();
  if (menu) menu.open = false;
});
function scrollState() { if (topButton) topButton.hidden = scrollY < innerHeight; }
scrollState();
addEventListener('scroll', scrollState, {passive: true});
if (topButton) topButton.onclick = () => scrollTo({top: 0, behavior: reduced.matches ? 'instant' : 'smooth'});

// Desktop-only subtle ripple on explicit styled controls (never touch devices or segmented tabs).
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
function bindPageJumps(root = document) {
  root.querySelectorAll('[data-page-jump]').forEach(wrap => {
    if (wrap.dataset.jumpBound) return;
    wrap.dataset.jumpBound = '1';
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
      const dest = new URL(form.action || location.href, location.href);
      for (const [k, v] of new FormData(form).entries()) dest.searchParams.set(k, String(v));
      if (canSoftNav(dest)) softNavigate(dest.href, true);
      else form.submit();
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
}
bindPageJumps();

// Lightweight PJAX soft navigation + prefetch cache for ~2-5ms in-site tab/page switching.
const navCache = new Map();
const navInflight = new Map();
const NAV_TTL_MS = 30000;
const NAV_MAX = 24;
const SECTIONS = ['plugins', 'packs', 'reviews', 'featured', 'forum', 'spec'];
let navSeq = 0;

function canSoftNav(u) {
  if (!u || u.origin !== location.origin || u.hash) return false;
  const p = u.pathname;
  if (p === '/' || p === '/plugins' || p === '/packs' || p === '/reviews' || p === '/featured' || p === '/spec') return true;
  if (p.startsWith('/plugins/') && p !== '/plugins/new') return true;
  if (p.startsWith('/reviews/') && !p.endsWith('/edit')) return true;
  if (p.startsWith('/packs/') && !p.includes('/review/')) return true;
  if (p.startsWith('/featured/')) return true;
  return false;
}

function cacheKey(href) {
  const u = new URL(href, location.href);
  return u.pathname + u.search;
}

const preloadedAssets = new Set();

function preloadAssetsFromHTML(html) {
  for (const m of html.matchAll(/<link\s+rel="stylesheet"\s+href="(\/assets\/[^"]+)"/g)) {
    const href = m[1];
    if (preloadedAssets.has(href) || document.head.querySelector(`link[href="${CSS.escape(href)}"]`)) continue;
    preloadedAssets.add(href);
    const el = document.createElement('link');
    el.rel = 'preload';
    el.as = 'style';
    el.href = href;
    document.head.append(el);
  }
  for (const m of html.matchAll(/<script\s+type="module"\s+src="(\/assets\/[^"]+)"/g)) {
    const src = m[1];
    if (src.endsWith('/site.js') || preloadedAssets.has(src) || document.head.querySelector(`link[href="${CSS.escape(src)}"],script[src="${CSS.escape(src)}"]`)) continue;
    preloadedAssets.add(src);
    const el = document.createElement('link');
    el.rel = 'modulepreload';
    el.href = src;
    document.head.append(el);
  }
}

function prefetch(href) {
  let u;
  try { u = new URL(href, location.href); } catch { return null; }
  if (!canSoftNav(u)) return null;
  const key = cacheKey(u.href);
  const hit = navCache.get(key);
  if (hit && Date.now() - hit.at < NAV_TTL_MS) return Promise.resolve(hit.html);
  if (navInflight.has(key)) return navInflight.get(key);
  const p = fetch(u.href, { credentials: 'same-origin', headers: { 'X-DSH-Soft-Nav': '1' } })
    .then(async res => {
      if (!res.ok) return null;
      const finalUrl = new URL(res.url, location.href);
      if (!canSoftNav(finalUrl)) return null;
      const ct = res.headers.get('content-type') || '';
      if (!ct.includes('text/html')) return null;
      const html = await res.text();
      if (navCache.size >= NAV_MAX) navCache.delete(navCache.keys().next().value);
      navCache.set(key, { html, at: Date.now() });
      preloadAssetsFromHTML(html);
      return html;
    })
    .catch(() => null)
    .finally(() => { navInflight.delete(key); });
  navInflight.set(key, p);
  return p;
}

function ensureHeadAssets(doc) {
  const pending = [];
  for (const link of doc.querySelectorAll('head link[rel="stylesheet"]')) {
    const href = link.getAttribute('href');
    if (!href || document.head.querySelector(`link[rel="stylesheet"][href="${CSS.escape(href)}"]`)) continue;
    const el = document.createElement('link');
    el.rel = 'stylesheet';
    el.href = href;
    pending.push(new Promise(res => { el.onload = el.onerror = res; setTimeout(res, 250); }));
    document.head.append(el);
  }
  for (const script of doc.querySelectorAll('head script[type="module"][src]')) {
    const src = script.getAttribute('src');
    if (!src || src.endsWith('/site.js') || document.head.querySelector(`script[type="module"][src="${CSS.escape(src)}"]`)) continue;
    const el = document.createElement('script');
    el.type = 'module';
    el.src = src;
    document.head.append(el);
    pending.push(import(src).catch(() => {}));
  }
  return pending.length ? Promise.all(pending) : Promise.resolve();
}

function syncNavActive(pathname) {
  for (const sel of ['.nav-bar-item', '.main-nav a', '.forum-fab']) {
    document.querySelectorAll(sel).forEach(a => {
      const target = new URL(a.href, location.href).pathname;
      const active = pathname === target || pathname.startsWith(target + '/');
      a.classList.toggle('active', active);
      if (active) a.setAttribute('aria-current', 'page');
      else a.removeAttribute('aria-current');
    });
  }
}

async function softNavigate(href, push = true) {
  const target = new URL(href, location.href);
  if (!canSoftNav(target)) { location.assign(href); return; }
  const seq = ++navSeq;
  const fromPath = location.pathname;
  syncNavActive(target.pathname);
  if (menu) menu.open = false;

  const html = await prefetch(target.href);
  if (seq !== navSeq) return;
  if (!html) { location.assign(target.href); return; }

  const doc = new DOMParser().parseFromString(html, 'text/html');
  const nextMain = doc.querySelector('#main-content');
  const curMain = document.querySelector('#main-content');
  if (!nextMain || !curMain) { location.assign(target.href); return; }

  await ensureHeadAssets(doc);
  if (seq !== navSeq) return;

  if (!reduced.matches && fromPath !== target.pathname) {
    const from = SECTIONS.indexOf(fromPath.split('/')[1]);
    const to = SECTIONS.indexOf(target.pathname.split('/')[1]);
    document.documentElement.dataset.entry = from >= 0 && to >= 0 && from !== to
      ? (to > from ? 'right' : 'left') : 'rise';
  }
  document.title = doc.title;
  curMain.innerHTML = nextMain.innerHTML;
  if (push && target.href !== location.href) history.pushState({ soft: true }, '', target.href);
  scrollTo(0, 0);
  scrollState();
  scheduleClear();
  bindPageJumps(curMain);
  window.dispatchEvent(new CustomEvent('dsh:navigate', { detail: { pathname: target.pathname, search: target.search } }));
}

document.addEventListener('click', e => {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  const link = e.target.closest('a[href]');
  if (!link || link.target || link.hasAttribute('download') || link.dataset.noPjax !== undefined) return;
  let u;
  try { u = new URL(link.href, location.href); } catch { return; }
  if (!canSoftNav(u)) return;
  if (u.href === location.href) { e.preventDefault(); return; }
  e.preventDefault();
  void softNavigate(u.href, true);
});

// Pre-warm links on touchstart / pointerdown / hover so HTML is ready before click completes.
const warmLink = e => {
  const link = e.target.closest?.('a[href]');
  if (link && !link.target && !link.hasAttribute('download')) prefetch(link.href);
};
document.addEventListener('pointerdown', warmLink, { passive: true });
document.addEventListener('pointerenter', warmLink, { capture: true, passive: true });

addEventListener('popstate', () => {
  const u = new URL(location.href);
  if (canSoftNav(u)) void softNavigate(u.href, false);
  else location.reload();
});

// Idle pre-warm primary tabs so first bottom-bar / top-nav tap is instant (~5ms).
if (!navigator.connection?.saveData) {
  const warmTabs = () => {
    const urls = ['/', '/plugins', '/packs', '/reviews', '/featured', '/spec'];
    for (const u of urls) {
      if (u !== location.pathname) prefetch(new URL(u, location.href).href);
    }
  };
  if ('requestIdleCallback' in window) requestIdleCallback(warmTabs, { timeout: 1000 });
  else setTimeout(warmTabs, 250);
}
