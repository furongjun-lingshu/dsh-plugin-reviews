import {api, notice} from './site.js';
import './directory.js';

const esc = encodeURIComponent;
const key = () => crypto.randomUUID?.() ?? crypto.getRandomValues(new Uint32Array(4)).join('-');
const plainClick = e => !e.defaultPrevented && !e.button && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey;

function tabs(panel) {
  const reduce = matchMedia('(prefers-reduced-motion: reduce)');
  const storageKey = 'reviews-switch-dir';
  try {
    const [dir, at] = (sessionStorage.getItem(storageKey) || '').split('|');
    sessionStorage.removeItem(storageKey);
    if (!reduce.matches && ['fwd', 'back'].includes(dir) && Date.now() - Number(at) < 2000) {
      panel.classList.add(`reviews-tab-in-${dir}`);
      setTimeout(() => panel.classList.remove(`reviews-tab-in-${dir}`), 600);
    }
  } catch { /* Storage is optional. */ }
  addEventListener('pageshow', () => panel.classList.remove('reviews-tab-out-fwd', 'reviews-tab-out-back'));
  for (const link of panel.querySelectorAll('.reviews-switch-head [data-dir]')) {
    link.addEventListener('click', e => {
      if (!plainClick(e) || reduce.matches) return;
      try { sessionStorage.setItem(storageKey, `${link.dataset.dir}|${Date.now()}`); } catch {}
    });
  }
}

async function action(button, task) {
  button.disabled = true;
  try { await task(); }
  catch (err) { notice(err.message, true); }
  finally { button.disabled = false; }
}

function detail(container) {
  const id = esc(container.dataset.reviewDetail);
  const version = Number(container.dataset.controlVersion);
  const helpful = container.querySelector('[data-helpful]');
  helpful?.addEventListener('click', () => action(helpful, async () => {
    const data = await api(`/api/reviews/${id}/helpful`, 'POST', {});
    helpful.setAttribute('aria-pressed', String(data.helpful));
    const count = helpful.querySelector('.count-value');
    count.textContent = data.count;
    if (!matchMedia('(prefers-reduced-motion: reduce)').matches) {
      count.classList.add('is-tick');
      count.addEventListener('animationend', () => count.classList.remove('is-tick'), {once: true});
    }
  }));
  const edit = container.querySelector('[data-review-edit]');
  edit?.addEventListener('click', () => action(edit, async () => {
    const draft = await api(`/api/reviews/${id}/edit-draft`, 'POST', {});
    location.assign(`/me/drafts/${esc(draft.draftId)}`);
  }));
  for (const form of container.querySelectorAll('form[data-control]')) {
    form.querySelector('[data-cancel]').onclick = () => { form.closest('details').open = false; };
    form.onsubmit = e => {
      e.preventDefault();
      action(form.querySelector('[type=submit]'), async () => {
        const reason = form.elements.reason.value.trim();
        const body = {reason, requestKey: key()};
        if (form.dataset.control === 'withdraw') {
          await api(`/api/reviews/${id}/withdraw`, 'POST', {...body, expectedControlVersion: version});
        } else {
          await api(`/api/admin/content/${id}/visibility`, 'POST', {...body, action: form.dataset.control, expectedVisibilityControlVersion: version});
        }
        location.reload();
      });
    };
  }
}

function choose(container) {
  const draftId = container.dataset.reviewsPicker;
  const picks = container.querySelectorAll('[data-pick]');
  for (const button of picks) button.onclick = async () => {
    for (const pick of picks) pick.disabled = true;
    try {
      await api('/api/drafts/plugin', 'POST', {draftId, pluginId: button.dataset.pick});
      location.replace(`/me/drafts/${esc(draftId)}`);
    } catch (err) {
      for (const pick of picks) pick.disabled = false;
      notice(err.message, true);
    }
  };
}

function parseEvidence(text) {
  return text.split('\n').map(line => line.trim()).filter(Boolean).map(line => {
    const [url, ...note] = line.split('|');
    return {url: url.trim(), note: note.join('|').trim() || null};
  });
}
const conclusive = v => ['helpful', 'harmful', 'no-difference'].includes(v);

function editor(root) {
  const find = s => root.querySelector(s);
  const form = find('form');
  const controls = find('fieldset');
  const body = find('#body');
  const status = find('[data-status]');
  const draftId = root.dataset.reviewsEditor;
  const pluginId = root.dataset.plugin || null;
  const delay = Number(root.dataset.autosave) * 1000;
  let version = Number(root.dataset.version);
  let timer, saving, retrySave, retrySubmit, pending;
  let busy = false, done = false;

  function versionField(field) {
    const {version: name, extra} = field.dataset;
    const original = JSON.parse(extra) || {};
    const kind = form.elements[name].value;
    const value = form.elements[`${name}Value`].value.trim();
    if (kind === original.kind && (kind === 'unknown' || value === original.value)) return original;
    return kind === 'known' ? {kind, value} : {kind};
  }
  function snapshot() {
    return {
      title: find('#title').value, pluginId, bodyMarkdown: body.value,
      assessmentLevel: form.elements.assessmentLevel.value || null,
      verdict: form.elements.verdict.value || null,
      evidenceRefs: parseEvidence(find('#evidence').value),
      pluginVersion: versionField(find('[data-version="pluginVersion"]')),
      dshVersion: versionField(find('[data-version="dshVersion"]')),
    };
  }
  let saved = JSON.stringify(snapshot());
  const dirty = () => JSON.stringify(snapshot()) !== saved;
  function updateLabels() {
    find('[data-stats]').textContent = `${body.value.length} 字 / ${body.value.split(/\n{2,}/).length} 段`;
    const check = find('[name=verdict]:checked');
    find('[data-verdict]').textContent = check ? `当前判定：${check.nextSibling.textContent.trim()}——${conclusive(check.value) ? '请附至少一条可复核链接。' : '证据可选。'}` : '';
    for (const field of form.querySelectorAll('[data-version]')) {
      const known = form.elements[field.dataset.version].value === 'known';
      field.querySelector('[type=text]').hidden = !known;
      field.querySelector('.muted').hidden = known;
    }
  }
  updateLabels();
  function setStatus(message, error = false) {
    status.textContent = message;
    status.classList.toggle('reviews-error', error);
  }
  function changed() {
    clearTimeout(timer);
    updateLabels();
    if (!dirty()) { setStatus('没有未保存的改动'); return; }
    setStatus(delay ? '自动保存：等待写入…' : '有未保存的改动（自动保存已关闭）');
    if (delay) timer = setTimeout(autosave, delay);
  }
  form.addEventListener('input', e => { if (e.target.type !== 'file') changed(); });
  addEventListener('beforeunload', e => {
    if (!done && (saving || busy || dirty())) { e.preventDefault(); e.returnValue = true; }
  });

  // Only one save may own a version. A retried snapshot reuses its receipt key.
  async function save(value, automatic = false) {
    const digest = JSON.stringify(value);
    if (retrySave?.digest !== digest) retrySave = {digest, requestKey: key()};
    const {bodyMarkdown, ...fields} = value;
    const segments = bodyMarkdown.split('\n\n').map((markdown, i) => ({key: `p${i}`, markdown}));
    setStatus(automatic ? '自动保存中…' : '保存中…');
    const result = await api('/api/drafts', 'PUT', {...fields, body: segments, draftId, requestKey: retrySave.requestKey, expectedVersion: version});
    retrySave = null;
    saved = digest;
    version = result.saveVersion;
    find('[data-save-version]').textContent = version;
    setStatus(automatic ? '已自动保存' : '已保存');
  }
  async function autosave() {
    if (done || busy || saving || !dirty()) return;
    const value = snapshot();
    try { saving = save(value, true); await saving; }
    catch (err) { setStatus(`自动保存失败：${err.message}`, true); }
    finally {
      saving = null;
      if (!busy && JSON.stringify(value) !== JSON.stringify(snapshot())) changed();
    }
  }
  async function exclusive(task) {
    if (busy || done) return;
    busy = controls.disabled = true;
    clearTimeout(timer);
    try {
      if (saving) await saving;
      await task();
    } catch (err) {
      setStatus(err.message, true);
      notice(err.message, true);
    } finally {
      busy = false;
      controls.disabled = done;
    }
  }
  form.onsubmit = e => {
    e.preventDefault();
    exclusive(async () => { await save(snapshot()); notice('草稿已保存。'); });
  };
  find('[data-choose]').onclick = e => {
    if (!plainClick(e)) return;
    e.preventDefault();
    if (pending) return notice('请先处理待确认的图片。', true);
    const href = e.currentTarget.href;
    exclusive(async () => {
      if (dirty()) await save(snapshot());
      // Leave after exclusive() unlocks the saved form, not during beforeunload.
      setTimeout(() => location.assign(href), 0);
    });
  };
  function hint(selector, text) {
    const field = find(selector);
    field.focus();
    field.scrollIntoView({block: 'center'});
    notice(text, true);
  }
  find('[data-submit]').onclick = () => {
    const value = snapshot();
    if (pending) return notice('请先处理待确认的图片。', true);
    if (!pluginId) return hint('[data-choose]', '请先选择所对应的插件。');
    if (!value.title.trim()) return hint('#title', '请填写评测标题。');
    if (!value.assessmentLevel) return hint('[name=assessmentLevel]', '请先选择测评档位（快测／标准测评／深度审计／仅安全审计）。');
    if (!value.verdict) return hint('[name=verdict]', '请先选择判定（五状态之一）再提交审核。');
    if (conclusive(value.verdict) && !value.evidenceRefs.length) return hint('#evidence', '这个判定需要至少一条可复核链接。');
    exclusive(async () => {
      const digest = JSON.stringify(value);
      if (digest !== retrySubmit?.digest || version !== retrySubmit?.version) {
        await save(value);
        retrySubmit = {digest, version, requestKey: key()};
      }
      await api('/api/drafts', 'PATCH', {...value, draftId, requestKey: retrySubmit.requestKey, expectedSaveVersion: version});
      done = true;
      setStatus('已提交审核');
      find('[data-choose]').hidden = true;
      find('[data-submitted]').hidden = false;
      find('[data-submitted]').scrollIntoView({block:'center'});
    });
  };
  find('[data-delete]').onclick = () => {
    if (!confirm('确定删除这份草稿？删除后无法恢复，不会撤回已公开的评测。')) return;
    exclusive(async () => {
      await api(`/api/drafts?draftId=${esc(draftId)}`, 'DELETE');
      done = true;
      location.replace('/me');
    });
  };

  async function importText(file) {
    if (!/\.(md|markdown|txt)$/i.test(file.name)) throw new Error('只支持 .md / .markdown / .txt 文件。');
    const limit = Number(root.dataset.limit);
    if (file.size > limit) throw new Error(`Markdown 文件最大 ${Math.floor(limit / 1024)}KB。`);
    const text = await file.text();
    if (body.value.trim() && !confirm('导入会覆盖当前正文，继续？')) return;
    body.value = text;
    changed();
    notice(`已导入「${file.name}」（${text.length} 字），点「保存」写入草稿。`);
  }
  function checkImage(view, usage) {
    pending = null;
    find('[data-upload]').hidden = true;
    if (view.processingState === 'failed') throw new Error(`图片处理失败：${view.lastErrorCode || '请换一张再试'}`);
    if (view.processingState !== 'ready' || !view.displayUrl) {
      pending = {id: view.attachmentId, usage};
      find('[data-upload]').hidden = false;
      return;
    }
    if (usage === 'cover') {
      find('[data-cover] img').src = view.displayUrl;
      find('[data-cover]').hidden = false;
      find('[data-file=cover]').textContent = '更换封面';
      notice('封面已设置。提交审核后，读者看到的列表与详情会显示这张图。');
    } else {
      const alt = view.originalFilename.replace(/[\\\[\]\r\n]/g, '_');
      body.setRangeText(`\n\n![${alt}](${view.displayUrl})\n\n`, body.selectionStart, body.selectionEnd, 'end');
      changed();
      requestAnimationFrame(() => body.focus());
      notice('图片已插入正文。');
    }
  }
  async function upload(file, usage) {
    if (pending) throw new Error('请先处理待确认的图片。');
    if (!['image/png', 'image/jpeg', 'image/webp'].includes(file.type)) throw new Error('只支持 PNG / JPEG / WebP。');
    if (file.size > 10 * 1024 * 1024) throw new Error('单张图片最多 10MB。');
    const {attachmentId} = await api(`/api/drafts/${esc(draftId)}/attachments`, 'POST', {originalFilename: file.name, usage});
    const query = usage === 'cover' ? `?usage=cover&draftId=${esc(draftId)}` : '';
    const view = await api(`/api/attachments/${esc(attachmentId)}/file${query}`, 'PUT', file);
    checkImage(view, usage);
  }
  for (const button of root.querySelectorAll('[data-file]')) {
    const kind = button.dataset.file;
    const input = find(`#reviews-${kind}`);
    button.onclick = () => input.click();
    input.onchange = async () => {
      const [file] = input.files;
      input.value = '';
      if (!file) return;
      const oldLabel = button.textContent;
      button.textContent = kind === 'md' ? '导入中…' : '上传中…';
      await exclusive(() => kind === 'md' ? importText(file) : upload(file, kind === 'image' ? 'body' : 'cover'));
      button.textContent = kind === 'cover' && !find('[data-cover]').hidden ? '更换封面' : oldLabel;
      if (dirty() && delay) { clearTimeout(timer); timer = setTimeout(autosave, delay); }
    };
  }
  find('[data-recheck]').onclick = () => exclusive(async () => {
    checkImage(await api(`/api/attachments/${esc(pending.id)}`), pending.usage);
  });
  find('[data-dismiss]').onclick = () => { pending = null; find('[data-upload]').hidden = true; };
}

function initReviews() {
  for (const panel of document.querySelectorAll('[data-reviews-panel]')) {
    if (panel.dataset.reviewsBound) continue;
    panel.dataset.reviewsBound = '1';
    tabs(panel);
  }
  for (const container of document.querySelectorAll('[data-review-detail]')) {
    if (container.dataset.reviewsBound) continue;
    container.dataset.reviewsBound = '1';
    detail(container);
  }
  for (const picker of document.querySelectorAll('[data-reviews-picker]')) {
    if (picker.dataset.reviewsBound) continue;
    picker.dataset.reviewsBound = '1';
    choose(picker);
  }
  for (const draft of document.querySelectorAll('[data-reviews-editor]')) {
    if (draft.dataset.reviewsBound) continue;
    draft.dataset.reviewsBound = '1';
    editor(draft);
  }
}
initReviews();
window.addEventListener('dsh:navigate', initReviews);
