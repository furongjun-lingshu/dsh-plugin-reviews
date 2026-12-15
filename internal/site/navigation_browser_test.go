package site

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Use same-origin frames so the browser supplies a real navigation referrer.
// Only the test server permits framing the pages from the same origin.
func TestNavigationBrowser(t *testing.T) {
	browser := os.Getenv("DSH_DIRECTORY_BROWSER")
	if browser == "" {
		t.Skip("set DSH_DIRECTORY_BROWSER to a Chromium executable")
	}
	f := directoryTest(t)
	f.seed(15)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reviews/probe" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><body><script type="module">
const reduced = matchMedia('(prefers-reduced-motion: reduce)').matches;
const check = (ok, msg) => { if (!ok) throw Error(msg); };
const results = [];
try {
  for (const [width, path, slide] of [
    [1440,'/plugins','m-slide-left'], [1280,'/spec?guest=1','m-slide-right'],
    [901,'/packs','m-slide-left'], [900,'/spec','m-slide-right'],
    [800,'/',''], [390,'/plugins/p0',''], [360,'/plugins','m-slide-left'], [320,'/plugins','m-slide-left']
  ]) {
    const frame = document.createElement('iframe');
    frame.width = width; frame.height = 850;
    const loaded = new Promise(resolve => frame.onload = resolve);
    frame.src = path; document.body.append(frame); await loaded;
    const doc = frame.contentDocument, win = frame.contentWindow;
    const q = sel => doc.querySelector(sel);
    const box = el => el.getBoundingClientRect();
    const css = el => win.getComputedStyle(el);
    const singleRow = sel => {
      for (const el of doc.querySelectorAll(sel)) {
        const kids = [...el.children].filter(c => !(c.tagName === 'INPUT' && c.type === 'hidden') && box(c).width > 0.5 && box(c).height > 0.5);
        if (kids.length < 2) continue;
        const mids = kids.map(c => { const r = box(c); return (r.top + r.bottom) / 2; });
        const maxH = Math.max(...kids.map(c => box(c).height));
        check(Math.max(...mids) - Math.min(...mids) <= Math.max(16, maxH * 0.6), width + ' ' + path + ' ' + sel + ' wrapped onto multiple rows');
      }
    };
    const animation = (el, name) => {
      check(css(el).animationName === (reduced ? 'none' : name), path+' '+width+' expected '+name+' got '+css(el).animationName);
      if (!reduced && el.getClientRects().length) {
        check(el.getAnimations().some(a => a.animationName === name), 'missing keyframes for '+name);
      }
    };
    const button = q('.site-account summary'), menu = q('.account-dropdown');
    if (path.includes('guest')) {
      check(button.textContent.includes('登录') && !button.querySelector('.account-avatar'), 'unexpected guest trigger');
    } else {
      check(!!button.querySelector('.account-avatar') && !button.textContent.includes('我的'), 'expected avatar trigger when logged in');
    }
    const navLinks = [...doc.querySelectorAll('.main-nav a')].map(a => a.textContent.trim());
    check(navLinks.join(',') === '插件,整合包,评测', 'unexpected main-nav items: ' + navLinks.join(','));
    const fab = q('.forum-fab');
    check(!!fab && (width > 900 ? css(fab).display !== 'none' : css(fab).display === 'none'), width + ' unexpected forum-fab visibility');
    check(!menu.textContent.includes('浏览'), 'unexpected 浏览 subheading in menu');
    if (!path.includes('guest')) {
      check(!!menu.querySelector('a[href="/me"]') && menu.querySelector('a[href="/me"]').textContent.trim() === '空间', 'missing 空间 link in menu');
      check(!menu.querySelector('a[href="/me/posts"]'), 'redundant /me/posts link still in menu');
    }
    animation(q('.bamboo-leaf'), 'bamboo-drift');
    if (slide) animation(q('main > *'), slide);
    else if (path === '/') {
      const rows = doc.querySelectorAll('.home-plugin-list > li');
      animation(rows[0], 'm-rise');
      if (!reduced) check(parseFloat(css(rows[1]).animationDelay) > 0, 'no stagger');
    }
    singleRow('.pagination');
    singleRow('.pagination form');
    singleRow('.search');
    singleRow('.page-topbar');
    singleRow('.page-topbar-actions');
    singleRow('.section-head');
    singleRow('.filter-group');
    if (path === '/plugins') {
      const jt = q('.pagination .page-jump-trigger');
      const jf = q('.pagination .page-jump-form');
      check(!!jt && !!jf && jf.hidden && jt.textContent.trim().includes('/'), width + ' bad page jump trigger');
      jt.click();
      check(jt.hidden && !jf.hidden && doc.activeElement === jf.querySelector('input[name="page"]'), width + ' click did not open page input');
      singleRow('.pagination');
      singleRow('.pagination form');
      doc.activeElement.dispatchEvent(new win.KeyboardEvent('keydown', {key: 'Escape', bubbles: true}));
      check(!jt.hidden && jf.hidden, width + ' Escape did not close page input');
    }
    if (width <= 900) {
      check(box(q('.nav-bar')).height <= 56, width + ' nav-bar too tall: ' + box(q('.nav-bar')).height);
    }
    button.click();
    animation(menu, width > 900 ? 'm-menu-down' : 'drawer-in');
    for (const a of menu.getAnimations()) a.finish();
    const b = box(button), m = box(menu), nav = q('.header-inner');
    const right = box(nav).right - parseFloat(css(nav).paddingRight);
    check(Math.abs(b.right-right)<1, width+' trigger offset '+(b.right-right));
    if (width > 900) {
      const tabs = box(q('.main-nav'));
      check(tabs.right <= b.left && tabs.left >= box(q('.brand')).right, width+' header overlap');
    }
    const delta = m.right - (width > 900 ? b.right : width);
    check(Math.abs(delta)<1 && m.top>=b.bottom-1 && m.bottom<=win.innerHeight+1, width+' menu bounds '+JSON.stringify(m));
    check(doc.documentElement.scrollWidth<=width, width+' overflow');
    doc.dispatchEvent(new win.KeyboardEvent('keydown',{key:'Escape'}));
    check(!q('.site-account').open, 'Escape did not close menu');
    results.push(width+'px offset='+delta); frame.remove();
  }
  document.body.textContent = 'PASS '+reduced+' '+results.join(', ');
} catch (e) { document.body.textContent = 'FAIL '+e.message; }
</script>`)
			return
		}
		if r.URL.Query().Get("guest") == "" {
			r.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: "user"})
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") || strings.HasPrefix(r.URL.Path, "/api/") {
			f.app.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		f.app.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		policy := strings.Replace(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'", "frame-ancestors 'self'", 1)
		w.Header().Set("Content-Security-Policy", policy)
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	defer server.Close()
	for _, reduced := range []bool{false, true} {
		args := []string{"--headless", "--disable-gpu", "--disable-background-networking", "--no-first-run", "--user-data-dir=" + t.TempDir(), "--window-size=1600,960", "--virtual-time-budget=6000", "--dump-dom"}
		if reduced {
			args = append(args, "--force-prefers-reduced-motion")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		out, err := exec.CommandContext(ctx, browser, append(args, server.URL+"/reviews/probe")...).Output()
		cancel()
		if err != nil || !strings.Contains(string(out), fmt.Sprintf("<body>PASS %t ", reduced)) {
			t.Fatalf("Chrome %v: %s", err, out[max(0, len(out)-500):])
		}
		t.Log(string(out))
	}
}
