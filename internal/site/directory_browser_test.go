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

// Optional real ES-module test. DSH_DIRECTORY_BROWSER is a Chromium executable,
// not a driver or a bundler. Only the isolated test site serves the probe script.
func TestDirectoryBrowser(t *testing.T) {
	browser := os.Getenv("DSH_DIRECTORY_BROWSER")
	if browser == "" {
		t.Skip("set DSH_DIRECTORY_BROWSER to a Chromium executable")
	}
	f := directoryTest(t)
	f.seed(1)
	data := f.post("/api/packs", `{"title":"整合示例","purpose":"整合包示例用途","bodyMarkdown":"这是足够长的组合使用说明，先配置环境，再进行任务编排。","dshVersion":{"kind":"unknown"},"items":[{"pluginId":"p0","pluginVersion":{"kind":"unknown"}}]}`, 201)
	edit := "/me/packs/releases/" + data["releaseId"].(string) + "/edit"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/probe.js" {
			w.Header().Set("Content-Type", "text/javascript")
			fmt.Fprint(w, `const q=s=>document.querySelector(s);
const wait=async f=>{for(let i=0;i<100;i++){if(f())return;await new Promise(resolve=>setTimeout(resolve,25))}throw Error('Timed out: '+f)};
try {
 if (location.pathname==='/') {
   q('[data-directory-view=plugins]').click();
   if (q('#home-feed .twocol').dataset.view!=='plugins' || !q('#home-feed aside').offsetWidth) throw Error('mobile tabs');
 } else if (location.pathname.startsWith('/plugins/')) {
   const favorite=q('[data-directory-favorite]');favorite.click();await wait(()=>q('dialog[open] input:checked'));
   q('dialog[open] .primary').click();await wait(()=>favorite.getAttribute('aria-pressed')==='true');
 } else if (location.pathname==='/me/packs/new') {
   q('[data-chosen]').click();if(q('[data-options]').hidden) throw Error('plugin options');
   const kind=q('[data-key=kind]');kind.value='npm';kind.dispatchEvent(new Event('change',{bubbles:true}));
   if (q('[data-kind=npm]').hidden) throw Error('target fields');
 } else {
   const title=q('[name=title]');title.value='浏览器保存';title.dispatchEvent(new Event('input',{bubbles:true}));
   q('[value=stay]').click();await wait(()=>q('[data-save-status]').textContent==='已保存');
 }
 if (document.documentElement.scrollWidth>innerWidth+1) throw Error('page overflows: '+document.documentElement.scrollWidth+' / '+innerWidth);
 document.body.textContent='BROWSER-PASS';
} catch(e) {document.body.textContent='BROWSER-FAIL '+e.message}`)
			return
		}
		r.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: "user"})
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/assets/") {
			f.app.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		f.app.ServeHTTP(rec, r)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, strings.Replace(rec.Body.String(), "</body>", `<script type="module" src="/probe.js"></script></body>`, 1))
	}))
	defer server.Close()
	for _, path := range []string{"/", "/plugins/p0", "/me/packs/new", edit} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		cmd := exec.CommandContext(ctx, browser, "--headless", "--disable-gpu", "--disable-background-networking", "--no-first-run", "--no-default-browser-check", "--user-data-dir="+t.TempDir(), "--window-size=390,844", "--virtual-time-budget=4000", "--dump-dom", server.URL+path)
		out, e := cmd.Output()
		cancel()
		if e != nil {
			t.Fatal(e)
		}
		s := string(out)
		if !strings.Contains(s, "<body>BROWSER-PASS</body>") {
			t.Fatalf("%s: %s", path, s[max(0, len(s)-550):])
		}
		t.Log(path, "passed")
	}
	f.page("user", edit, "浏览器保存")
}
