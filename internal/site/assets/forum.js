import { api, notice } from './site.js';

const post = document.querySelector('[data-forum-post]')?.dataset.forumPost;
const encode = encodeURIComponent;
const endpoint = (type, id) => `/api/forum/${type}/${encode(id)}`;
const postURL = (slug, id) => `/forum/${encode(slug)}/${encode(id)}`;
const field = (form, name) => form.elements.namedItem(name);
const favorite = document.querySelector('[data-forum-favorite]');
const reportDialog = document.querySelector('[data-forum-report-dialog]');
const favoriteDialog = document.querySelector('[data-forum-fav-dialog]');

// Keep a failed request local to its form, especially in modal dialogs. Locks
// are per form, so upload, save and publish cannot race with one another.
async function run(element, work) {
  if (element.hasAttribute('aria-busy')) return;
  const form = element instanceof HTMLFormElement;
  const controls = form ? [...element.elements].filter(el => !el.disabled) : [element];
  element.setAttribute('aria-busy', 'true');
  element.querySelector('[data-forum-error]')?.remove();
  controls.forEach(el => { el.disabled = true; });
  try {
    await work();
  } catch (error) {
    if (form) {
      const message = document.createElement('p');
      message.dataset.forumError = '';
      message.setAttribute('role', 'alert');
      message.className = 'notice danger';
      message.textContent = error.message;
      element.prepend(message);
    } else notice(error.message, true);
  } finally {
    controls.forEach(el => { el.disabled = false; });
    if (form && element.dataset.boardLocked) field(element, 'boardSlug').disabled = true;
    element.removeAttribute('aria-busy');
  }
}

async function upload(form, file) {
  const status = form.querySelector('[data-forum-file-status]');
  status.textContent = '';
  if (!['image/png','image/jpeg','image/webp'].includes(file.type)) throw new Error('只支持 PNG / JPEG / WebP。');
  if (file.size > 10 * 1024 * 1024) throw new Error('单张图片最多 10MB。');
  if (form.querySelectorAll('[name="attachmentIds"]').length >= 9) throw new Error('最多只能带 9 张图片。');
  status.textContent = '上传中…';
  try {
    const registered = await api('/api/forum/attachments', 'POST', { originalFilename: file.name });
    let image = await api(registered.uploadUrl, 'PUT', file);
    for (let i = 0; i < 10 && ['pending', 'processing'].includes(image.processingState); i++) {
      await new Promise(resolve => setTimeout(resolve, 1000));
      image = await api(`/api/attachments/${encode(registered.attachmentId)}`);
    }
    if (image.processingState === 'failed') throw new Error('图片处理失败，请换一张。');
    if (image.processingState !== 'ready' || !image.displayUrl || !image.displayFileId) {
      throw new Error('图片尚未就绪，未插入正文。请稍后重试。');
    }
    const text = field(form, 'bodyMd');
    const name = file.name.replace(/[\[\]\\\r\n]/g, '_');
    const next = `${text.value}${text.value ? '\n\n' : ''}![${name}](${image.displayUrl})`;
    if (text.maxLength >= 0 && next.length > text.maxLength) throw new Error('插入图片后正文超过字数限制，请先精简正文。');
    const input = document.createElement('input');
    input.type = 'hidden'; input.name = 'attachmentIds'; input.value = image.displayFileId;
    form.append(input);
    text.value = next;
    text.dispatchEvent(new Event('input', { bubbles: true }));
    status.textContent = '图片已插入正文。';
  } catch (err) {
    status.textContent = '';
    throw err;
  }
}

async function writePost(form, values, save) {
  const option = field(form, 'boardSlug').selectedOptions[0];
  if (!option?.value) throw new Error('请先选择分区。');
  const content = { title: values.get('title').trim(), bodyMd: values.get('bodyMd').trim(), attachmentIds: values.getAll('attachmentIds') };
  if (!save && (!content.title || !content.bodyMd)) throw new Error('请填写标题和正文。');
  let draft = form.dataset.draft;
  if (save || draft) {
    const saved = await api('/api/forum/drafts', 'POST', { ...content, draftId: draft || undefined, boardId: option.dataset.id });
    draft = saved.draftId;
    form.dataset.draft = draft;
    form.dataset.boardLocked = 'true';
    history.replaceState(null, '', `/forum/new?draft=${encode(draft)}`);
    form.querySelector('[value="save"]').textContent = '更新草稿';
    form.querySelector('[data-forum-saved]').textContent = '已存草稿，可在「我的帖子」里继续写';
    if (save) return;
  }
  // Publishing a saved draft consumes the draft and creates the post atomically.
  const result = draft ? await api(endpoint('drafts', draft), 'POST')
    : await api('/api/forum/posts', 'POST', { ...content, boardSlug: option.value });
  location.assign(postURL(option.value, result.postId));
}

async function chooseFavorite() {
  const result = await api('/api/me/favorites/folders?kind=post');
  const form = favoriteDialog.querySelector('form');
  form.reset();
  const select = field(form, 'folderId');
  select.replaceChildren(...result.folders.map(folder => new Option(`${folder.name}（${folder.count}）`, folder.folderId)));
  if (favorite.dataset.forumFavorite) select.value = favorite.dataset.forumFavorite;
  form.querySelector('[data-forum-unfavorite]').hidden = !favorite.dataset.forumFavorite;
  favoriteDialog.showModal();
}

async function saveFavorite(form, values, remove) {
  let folderId = values.get('folderId');
  if (remove) {
    await api(`/api/me/favorites?kind=post&targetId=${encode(post)}`, 'DELETE');
    folderId = '';
  } else {
    const name = values.get('folderName').trim();
    if (name) {
      const created = await api('/api/me/favorites/folders', 'POST', {kind:'post', name});
      folderId = created.folderId;
      field(form, 'folderId').add(new Option(name, folderId, false, true));
      field(form, 'folderName').value = '';
    }
    await api('/api/me/favorites', 'POST', {kind:'post', targetId:post, folderId});
  }
  favorite.dataset.forumFavorite = folderId;
  favorite.textContent = remove ? '收藏' : '已收藏';
  favoriteDialog.close();
}

async function submit(form, action, values) {
  const fields = Object.fromEntries(values);
  switch (form.dataset.forumForm) {
    case 'new': return writePost(form, values, action === 'save');
    case 'edit':
      await api(endpoint('posts', form.dataset.post), 'PATCH', fields);
      location.assign(postURL(form.dataset.slug, form.dataset.post));
      break;
    case 'reply': {
      const result = await api(`${endpoint('posts', post)}/replies`, 'POST', {
        bodyMd: fields.bodyMd.trim(), parentId: form.dataset.parent || undefined,
        attachmentIds: values.getAll('attachmentIds'),
      });
      history.replaceState(null, '', `#reply-${encode(result.replyId)}`);
      location.reload();
      break;
    }
    case 'application':
      await api('/api/forum/applications', 'POST', fields);
      history.replaceState(null, '', '#my-applications');
      location.reload();
      break;
    case 'review':
      if (action !== 'approve' && action !== 'reject') throw new Error('请选择审核结果。');
      if (action === 'reject' && !fields.note.trim()) throw new Error('拒绝时请填写审核意见。');
      await api(`/api/admin/forum/applications/${encode(form.dataset.id)}`, 'POST', { action, note: fields.note });
      location.reload();
      break;
    case 'report': {
      const result = await api('/api/reports', 'POST', {
        targetKind: form.dataset.kind, targetId: form.dataset.id, reason: fields.reason, detail: fields.detail.trim() || undefined,
      });
      reportDialog.close();
      notice(result.created ? '举报已提交。' : '你已提交过同一原因的举报。');
      break;
    }
    case 'favorite': return saveFavorite(form, values, action === 'remove');
  }
}

for (const form of document.querySelectorAll('form[data-forum-form]')) {
  const refresh = () => {
    for (const label of form.querySelectorAll('[data-forum-counter]')) {
      const input = field(form, label.dataset.forumCounter);
      label.textContent = `${input.value.length} / ${input.maxLength}`;
    }
    const saved = form.querySelector('[data-forum-saved]');
    if (saved) saved.textContent = '';
  };
  form.addEventListener('input', refresh);
  refresh();
  const file = form.querySelector('[data-forum-file]');
  form.querySelector('[data-forum-upload]')?.addEventListener('click', () => file.click());
  file?.addEventListener('change', () => {
    const image = file.files[0];
    file.value = '';
    if (image) run(form, () => upload(form, image));
  });
  form.addEventListener('submit', event => {
    event.preventDefault();
    const data = new FormData(form);
    run(form, () => submit(form, event.submitter?.value, data));
  });
}

favorite?.addEventListener('click', () => run(favorite, chooseFavorite));
for (const button of document.querySelectorAll('[data-forum-close]')) {
  button.addEventListener('click', () => button.closest('dialog').close());
}
for (const button of document.querySelectorAll('[data-forum-report]')) {
  button.addEventListener('click', () => {
    const form = reportDialog.querySelector('form');
    form.reset(); form.querySelector('[data-forum-error]')?.remove();
    form.dataset.kind = button.dataset.forumReport; form.dataset.id = button.dataset.id;
    reportDialog.showModal();
  });
}
for (const button of document.querySelectorAll('[data-forum-open-reply]')) {
  const form = document.getElementById(`form-${button.dataset.forumOpenReply}`);
  button.addEventListener('click', () => { form.hidden = false; button.hidden = true; field(form, 'bodyMd').focus(); });
  form.querySelector('[data-forum-cancel-reply]').addEventListener('click', () => { form.hidden = true; button.hidden = false; button.focus(); });
}
for (const button of document.querySelectorAll('[data-forum-like]')) {
  button.addEventListener('click', () => run(button, async () => {
    const {forumLike, id} = button.dataset;
    const {liked, count} = await api(`${endpoint(forumLike, id)}/like`, 'POST');
    button.textContent = `${liked ? '已赞' : '点赞'}（${count}）`;
    button.setAttribute('aria-pressed', String(liked));
    if (forumLike === 'posts') {
      button.classList.toggle('tonal', liked);
      document.querySelector('[data-forum-count]').textContent = `${count} 赞`;
    }
  }));
}
for (const button of document.querySelectorAll('[data-forum-delete]')) {
  button.addEventListener('click', () => {
    const {forumDelete, id} = button.dataset;
    if (!confirm(forumDelete === 'posts' ? '删除后帖子会显示「已删除」，回复与点赞记录仍保留。确认删除？' : '确认删除这条回复？')) return;
    run(button, async () => { await api(endpoint(forumDelete, id), 'DELETE'); location.reload(); });
  });
}
const pin = document.querySelector('[data-forum-pin]');
pin?.addEventListener('click', () => run(pin, async () => {
  await api(`${endpoint('posts', post)}/pin`, 'POST', { pinned: pin.dataset.forumPin !== 'true' });
  location.reload();
}));
