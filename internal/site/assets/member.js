import {api,notice} from './site.js';

const enc = encodeURIComponent;
const apps = '/api/me/roles/applications';
const favorites = '/api/me/favorites';
const folders = favorites + '/folders';

for (const form of document.querySelectorAll('form[data-member]')) {
  const all = form.querySelector('[data-select-all]');
  const choices = [...form.querySelectorAll('input[name=selected]')];
  const sync = () => {
    if (!all) return;
    const count = choices.filter(c => c.checked).length;
    all.checked = count === choices.length;
    all.indeterminate = count > 0 && !all.checked;
    form.querySelector('[data-selected]').textContent = `已选 ${count} 项`;
    for (const button of form.querySelectorAll('[data-selection]')) button.disabled = !count;
  };
  all?.addEventListener('change', () => { for (const c of choices) c.checked = all.checked; });
  form.addEventListener('change', sync);
  sync();
  form.addEventListener('submit', async event => {
    event.preventDefault();
    if (form.ariaBusy === 'true') return;
    const b = new FormData(form);
    const get = name => String(b.get(name) || '').trim();
    const {member, id, kind, role, route} = form.dataset;
    const action = event.submitter?.value;
    const buttons = [...form.querySelectorAll('button:not(:disabled)')];
    for (const btn of buttons) btn.disabled = true;
    form.ariaBusy = 'true';
    try {
      switch (member) {
        case 'profile': {
          await api('/api/me/profile', 'PATCH', {nickname: get('nickname')});
          const dest = new URL(form.dataset.return, location.origin);
          location.assign(dest.origin === location.origin ? dest.href : '/');
          return;
        }
        case 'read': await api('/api/me/notifications/read', 'POST', id ? {ids:[id]} : {all:true}); break;
        case 'folder':
          await api(id ? `${folders}/${enc(id)}` : folders, id ? 'PATCH' : 'POST', {name:get('name'), kind}); break;
        case 'delete-folder':
          if (!confirm(`确定删除「${form.dataset.name}」？其中的收藏将移回默认收藏夹。`)) return;
          await api(`${folders}/${enc(id)}`, 'DELETE'); break;
        case 'unfavorite':
          if (!confirm('确定取消这项收藏？')) return;
          await api(`${favorites}?kind=${enc(kind)}&targetId=${enc(id)}`, 'DELETE'); break;
        case 'batch': {
          const pluginIds = b.getAll('selected');
          if (action !== 'move' && action !== 'remove') return;
          if (action === 'move' && !get('folderId')) throw Error('请选择目标收藏夹。');
          if (!confirm(`确定${action === 'move' ? '移动' : '取消收藏'}选中的 ${pluginIds.length} 个插件？`)) return;
          await api(favorites + '/batch', 'POST', {pluginIds, action, folderId:get('folderId')}); break;
        }
        case 'draft-delete': {
          const draftIds = b.getAll('selected');
          if (draftIds.length > 50) throw Error('一次最多删除 50 份草稿。');
          if (!draftIds.length || !confirm(`确定删除选中的 ${draftIds.length} 份草稿？草稿无法恢复，已发布的内容不会撤回。`)) return;
          await api('/api/drafts/batch-delete', 'POST', {draftIds}); break;
        }
        case 'claim': {
          const raw = get('plugin');
          const plugin = raw.match(/\/plugins\/([^/?#]+)/)?.[1] || raw;
          if (!plugin) throw Error('请填写插件链接或 ID。');
          await api(`/api/me/plugins/${enc(plugin)}/claim`, 'POST', {note:get('note')}); break;
        }
        case 'apply': await api(apps, 'POST', {roleType:role}); break;
        case 'withdraw':
          if (!confirm('确定撤回这次身份申请？')) return;
          await api(`${apps}/${enc(id)}`, 'DELETE'); break;
        case 'review': {
          const note = get('note');
          if (!action) return;
          if (action === 'reject' && !note) throw Error('驳回时必须填写理由。');
          await api(`/api/admin/${route}/${enc(id)}`, 'POST', {decision:action, note}); break;
        }
        default: return;
      }
      location.reload();
    } catch (err) { notice(err.message, true); }
    finally {
      form.ariaBusy = 'false';
      for (const btn of buttons) btn.disabled = false;
      sync();
    }
  });
}

for (const select of document.querySelectorAll('[data-member-autosave]')) {
  let previous = select.value;
  select.addEventListener('change', async () => {
    select.disabled = true;
    try {
      const saved = await api('/api/me/preferences','PATCH',{editorAutosaveSeconds:Number(select.value)});
      previous = String(saved.editorAutosaveSeconds);
      notice('自动保存设置已更新。');
    } catch (err) { select.value = previous; notice(err.message, true); }
    finally { select.disabled = false; }
  });
}
// Resolve images only among the user-selected files. Ambiguous names are never guessed.
const filePath = f => (f.webkitRelativePath || f.name).replaceAll('\\','/');
function imageIndex(files) {
  const paths = new Map(), names = new Map();
  for (const file of files) {
    if (!/\.(png|jpe?g|webp|gif|bmp|svg|avif|heic|heif)$/i.test(file.name)) continue;
    const path = filePath(file).toLowerCase(), name = file.name.toLowerCase();
    paths.set(path, paths.has(path) ? null : file);
    names.set(name, names.has(name) ? null : file);
  }
  return (source, reference) => {
    if (/^(?:[a-z][\w+.-]*:|\/|#)/i.test(reference)) return null;
    let path = reference.split(/[?#]/)[0];
    try { path = decodeURIComponent(path); } catch { return null; }
    const parts = filePath(source).split('/').slice(0,-1);
    for (const part of path.replaceAll('\\','/').split('/')) {
      if (part === '..') parts.pop();
      else if (part && part !== '.') parts.push(part);
    }
    return paths.get(parts.join('/').toLowerCase()) || names.get(parts.at(-1)?.toLowerCase());
  };
}
async function uploadImage(draftId, file) {
  const mime = {jpg:'image/jpeg',jpeg:'image/jpeg',png:'image/png',webp:'image/webp'}[file.name.split('.').at(-1).toLowerCase()];
  if (!mime) throw Error('仅支持 PNG、JPEG、WebP');
  if (file.size > 10*1024*1024) throw Error('单张图片超过 10MB');
  const {attachmentId} = await api(`/api/drafts/${enc(draftId)}/attachments`, 'POST', {originalFilename:file.name,usage:'body'});
  const ready = await api(`/api/attachments/${enc(attachmentId)}/file`, 'PUT', file.slice(0,file.size,mime));
  if (ready.processingState !== 'ready' || !ready.displayUrl) throw Error(ready.lastErrorCode || '图片尚未就绪');
  return ready.displayUrl;
}
const requestKey = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2,'0')).join('');
async function importArticle(file, resolve, limit, created, result) {
  if (file.size > limit) throw Error(`文件超过 ${Math.floor(limit/1024)}KB`);
  const text = await file.text();
  if (!text.trim()) throw Error('文件是空的');
  const {draftId,saveVersion} = await api('/api/drafts','POST',{requestKey:requestKey(),pluginId:null,fresh:true});
  if (!draftId || saveVersion !== 0 || created.has(draftId)) throw Error('没有取得独立新草稿，已停止写入。');
  created.add(draftId);
  const link = document.createElement('a');
  link.href = '/me/drafts/' + enc(draftId);
  link.textContent = '打开草稿';
  result.append(link);
  const title = (text.match(/^#{1,2}\s+(.+)$/m)?.[1]?.trim() || file.name.replace(/\.[^.]+$/,'')).slice(0,80);
  const save = (markdown,expectedVersion) => api('/api/drafts','PUT',{
    draftId, expectedVersion, requestKey:requestKey(), title, pluginId:null,
    pluginVersion:{kind:'unknown'},dshVersion:{kind:'unknown'},verdict:null,evidenceRefs:[],assessmentLevel:null,
    body:markdown.split(/(?:\r?\n){2,}/).map((markdown,i)=>({key:`p${i}`,markdown}))
  });
  // Save the original first. An upload failure must not lose the text.
  const saved = await save(text,saveVersion);
  const refs = /(!\[[^\]\n]*\]\(\s*)(?:<([^>\n]+)>|([^\s)]+))(?=(?:\s+["'][^\n]*?["'])?\s*\))/g;
  const urls = new Map(), warnings = [];
  let uploaded = 0;
  for (const [, ,bracketed,plain] of text.matchAll(refs)) {
    const ref = bracketed || plain;
    if (/^(?:[a-z][\w+.-]*:|\/|#)/i.test(ref)) continue;
    const image = resolve(file,ref);
    if (!image) { warnings.push(`未匹配：${ref}`); continue; }
    if (urls.has(image)) continue;
    urls.set(image,null);
    if (uploaded >= 20) { warnings.push('每篇最多 20 张图片'); continue; }
    try { urls.set(image, await uploadImage(draftId,image)); uploaded++; }
    catch (err) { warnings.push(`${image.name}：${err.message}`); }
  }
  if (uploaded) {
    const updated = text.replace(refs,(full,prefix,bracketed,plain) => {
      const url = urls.get(resolve(file,bracketed || plain));
      return url ? prefix+url : full;
    });
    await save(updated,saved.saveVersion);
  }
  result.append(` · 已保存，上传 ${uploaded} 张图片`, ...warnings.map(w => ` · ${w}`));
}
for (const box of document.querySelectorAll('[data-member-import]')) {
  const output = box.querySelector('[data-import-results]');
  const inputs = box.querySelectorAll('input[type=file]');
  for (const input of inputs) input.addEventListener('change', async () => {
    const files = [...input.files];
    const articles = files.filter(f=>/\.(md|markdown|txt)$/i.test(f.name));
    if (!articles.length) { notice('请至少选择一份 Markdown 文件。',true); return; }
    for (const picker of inputs) picker.disabled = true;
    output.replaceChildren();
    const resolve = imageIndex(files), created = new Set();
    try {
      for (const file of articles) {
        const row = document.createElement('p');
        row.textContent = `${filePath(file)} · `;
        output.append(row);
        try { await importArticle(file,resolve,Number(box.dataset.limit),created,row); }
        catch (err) { row.append(` 导入失败：${err.message}`); }
      }
      const refresh = document.createElement('a');
      refresh.href = '/me?tab=drafts'; refresh.textContent = '刷新草稿列表'; output.append(refresh);
    } finally {
      input.value = '';
      for (const picker of inputs) picker.disabled = false;
    }
  });
}
