import {api, notice} from './site.js';
const root = document.querySelector('.community');
const admin = '/api/admin/';
const post = (path, body) => api(admin + path, 'POST', body);
const encode = encodeURIComponent;
const errorNotice = error => notice([error.message, ...(error.fields ?? []).slice(0, 4).map(f => f.message)].join(' '), true);
const keys = new WeakMap();
function requestKey(form, values) {
  const payload = JSON.stringify(values);
  if (keys.get(form)?.payload !== payload) {
    const key = Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, '0')).join('');
    keys.set(form, {key, payload});
  }
  return keys.get(form).key;
}
function refresh(message, url) {
  try { sessionStorage.setItem('community-result', message); } catch { notice(message); }
  if (url) location.assign(url); else location.reload();
}
try {
  const message = sessionStorage.getItem('community-result');
  if (message) { sessionStorage.removeItem('community-result'); notice(message); }
} catch { /* Storage is optional. */ }

async function submit(form, button) {
  const fields = Object.fromEntries(new FormData(form));
  const {cm, id, version} = form.dataset;
  const choice = button?.value;
  const key = () => requestKey(form, [choice, fields]);
  switch (cm) {
    case 'feedback': {
      const contextJson = JSON.stringify({ua: navigator.userAgent.slice(0, 300), lang: navigator.language,
        screen: `${screen.width}x${screen.height}`, tz: Intl.DateTimeFormat().resolvedOptions().timeZone,
        ua_platform: navigator.userAgentData?.platform?.slice(0, 40)});
      const ticket = await api('/api/feedback', 'POST', {...fields, contextJson});
      return refresh(ticket.created ? '已收到，处理结果将通过站内通知发给你。' : '同类问题今天已提交，已关联原反馈。', `/feedback/${encode(ticket.ticketId)}`);
    }
    case 'handleFeedback':
      await post(`feedback/${encode(id)}/handle`, fields);
      break;
    case 'createIssue': {
      const draft = await post('featured', {...fields, requestKey: key()});
      return refresh('草稿已创建。', `/admin/featured/${draft.issueNumber}/edit`);
    }
    case 'editIssue': return saveIssue(form, choice === 'publish');
    case 'createBatch': {
      const batch = await post('imports', {...fields, requestKey: key()});
      return refresh(`已创建批次，合并 ${batch.mergedDuplicates} 项重复记录。`, `/admin/imports/${encode(batch.batchId)}`);
    }
    case 'runBatch': {
      const run = await post(`imports/${encode(id)}/run`, {itemId: choice || ''});
      return refresh(`完成 ${run.done} 项，失败 ${run.failed} 项，待处理 ${run.pending} 项。${run.budgetExhausted ? '本轮预算已用尽。' : ''}`);
    }
    case 'decide':
      await post(`submissions/${encode(id)}/decisions`, {...fields, decision: choice, expectedStateVersion: Number(version), requestKey: key()});
      break;
    case 'appeal':
      if (choice === 'overturn' && !confirm('改判会直接发布此版本，确定继续？')) return;
      await post(`pack-appeals/${encode(id)}`, {...fields, decision: choice});
      break;
    case 'report': case 'correction':
      if (choice === 'hide' && !confirm('确定隐藏被举报的内容？')) return;
      await post(`${cm}s/${encode(id)}/handle`, {...fields, action: choice});
      break;
    case 'discover':
      await post('discovery', {maxPlugins: Number(fields.maxPlugins), requestKey: key()});
      return refresh('发现任务已加入队列。');
    case 'backup': {
      const result = await post('backups');
      if (!result.ok) throw new Error('备份已生成，但自检未通过，请查看服务端日志。');
      return refresh(`备份完成，用时 ${result.durationMs} ms。`);
    }
    case 'settings': {
      const changes = {};
      for (const input of form.querySelectorAll('[data-setting]')) {
        const original = input instanceof HTMLSelectElement ? [...input.options].find(o => o.defaultSelected)?.value : input.defaultValue;
        if (original === input.value) continue;
        changes[input.name] = input.dataset.setting === 'integer' ? input.valueAsNumber : input.dataset.setting === 'boolean' ? input.value === 'true' : input.value;
      }
      if (!Object.keys(changes).length) throw new Error('没有修改设置。');
      await api(admin + 'settings', 'PUT', {changes, reason: fields.reason, requestKey: key()});
      break;
    }
    case 'category':
      if (choice === 'delete') {
        if (!confirm(`确定删除分类「${fields.slug}」？`)) return;
        await api(admin + 'categories?slug=' + encode(fields.slug), 'DELETE');
      } else {
        await post('categories', {...fields, topics: fields.topics.split(/[,，\s]+/).filter(Boolean), sortOrder: Number(fields.sortOrder), isVisible: !!fields.isVisible});
      }
      break;
    case 'user': {
      const change = ['admin', 'user'].includes(choice)
        ? {action: 'set_role', role: choice, expected_management_version: Number(form.dataset.roleVersion)}
        : {action: 'set_status', account_status: choice, expected_account_status_version: Number(form.dataset.statusVersion)};
      if (change.action === 'set_status' && !fields.reason.trim()) throw new Error('请填写账户状态变更原因。');
      if (!confirm(`确定对「${form.closest('tr').dataset.account.trim()}」执行「${button.textContent}」？`)) return;
      await api(admin + 'users/' + encode(id), 'PATCH', {...change, reason: fields.reason, request_key: key()});
      break;
    }
    default: return;
  }
  refresh('操作成功。');
}

root?.addEventListener('submit', async event => {
  const form = event.target;
  if (!form.dataset.cm) return;
  event.preventDefault();
  if (form.inert) return;
  form.inert = true;
  form.setAttribute('aria-busy', 'true');
  try { await submit(form, event.submitter); }
  catch (error) { errorNotice(error); }
  finally { form.inert = false; form.removeAttribute('aria-busy'); }
});
root?.querySelector('[data-users]')?.addEventListener('input', e => {
  for (const row of root.querySelectorAll('[data-account]')) row.hidden = !row.dataset.account.toLowerCase().includes(e.target.value.trim().toLowerCase());
});
root?.querySelector('[name="kind"]')?.addEventListener('change', e => {
  const hints = {bug: '请说明所在页面、操作步骤、实际情况和预期结果。', feature: '希望增加什么能力？它可以解决什么困难？',
    account: '描述登录、个人资料或权限问题，不要填写密码或令牌。', content: '请说明是哪一处内容有问题，以及正确的内容。', other: '请描述你的问题。'};
  root.querySelector('#cm-hint').textContent = hints[e.target.value];
});
const handle = root?.querySelector('[data-cm="handleFeedback"]');
if (handle) {
  const action = handle.elements.namedItem('action');
  const duplicate = handle.elements.namedItem('duplicateOf');
  function update() {
    duplicate.disabled = duplicate.parentElement.hidden = action.value !== 'duplicate';
    duplicate.required = !duplicate.disabled;
  }
  action.addEventListener('change', update);
  update();
}
root?.querySelector('[data-subscribe]')?.addEventListener('click', async e => {
  const button = e.currentTarget;
  button.disabled = true;
  try {
    const {subscribed} = await api('/api/featured/subscription', button.getAttribute('aria-pressed') === 'true' ? 'DELETE' : 'POST');
    button.setAttribute('aria-pressed', String(subscribed));
    button.textContent = subscribed ? '已订阅 · 取消订阅' : '订阅精选';
    notice(subscribed ? '新一期发布时将收到站内通知。' : '已取消订阅。');
  } catch (error) { errorNotice(error); } finally { button.disabled = false; }
});
for (const button of root?.querySelectorAll('[data-delete-issue]') ?? []) {
  button.addEventListener('click', async () => {
    if (!confirm('确定永久删除本期草稿？')) return;
    button.disabled = true;
    try { await api(admin + 'featured/' + button.dataset.deleteIssue, 'DELETE'); refresh('草稿已删除。'); }
    catch (error) { errorNotice(error); button.disabled = false; }
  });
}

async function saveIssue(form, publish) {
  const items = [...form.querySelectorAll('[data-plugin]')].map(row => {
    const item = {pluginId: row.dataset.plugin};
    for (const field of row.elements) if (field.name) item[field.name] = field.type === 'number' ? field.valueAsNumber : field.value;
    return item;
  });
  const {title, theme, prefaceMd} = Object.fromEntries(new FormData(form));
  if (publish && (!items.length || !prefaceMd.trim())) throw new Error('发布前请填写前言并添加至少一个插件。');
  if (publish && !confirm('确定发布并通知所有订阅者？发布后无法删除。')) return;
  const path = 'featured/' + form.dataset.issue;
  const {stateVersion} = await api(admin + path, 'PATCH', {title, theme, prefaceMd, items, expectedVersion: Number(form.dataset.version)});
  form.dataset.version = stateVersion;
  if (!publish) return notice('已保存。');
  const result = await post(path + '/publish', {expectedVersion: stateVersion});
  refresh(`已发布，通知 ${result.notified} 位订阅者。`, '/featured/' + form.dataset.issue);
}
const editor = root?.querySelector('[data-cm="editIssue"]');
if (editor) {
  const list = editor.querySelector('[data-items]');
  const picks = editor.querySelector('[data-picks]');
  const query = editor.querySelector('[data-query]');
  const count = () => { editor.querySelector('[data-count]').textContent = list.childElementCount; };
  list.addEventListener('click', event => {
    const button = event.target.closest('[data-move]');
    if (!button) return;
    const row = button.closest('fieldset');
    switch (button.dataset.move) {
      case 'up': row.previousElementSibling?.before(row); break;
      case 'down': row.nextElementSibling?.after(row); break;
      case 'remove': if (confirm('从本期移除此插件？')) row.remove(); break;
    }
    count();
  });
  query.addEventListener('keydown', e => {
    if (e.key === 'Enter' && !e.isComposing) { e.preventDefault(); editor.querySelector('[data-find="search"]').click(); }
  });
  let searchId = 0;
  for (const trigger of editor.querySelectorAll('[data-find]')) trigger.addEventListener('click', async () => {
    const current = ++searchId;
    picks.textContent = '读取中…';
    try {
      const rows = trigger.dataset.find === 'favorites' ? (await api('/api/me/favorites?kind=plugin')).plugins : (await api('/api/plugins/search?q=' + encode(query.value))).items;
      if (current !== searchId) return;
      picks.textContent = rows.length ? '' : '未找到插件。';
      for (const row of rows) {
        const pick = document.createElement('button');
        const label = [row.displayName, row.repositoryFullName, row.pluginPath !== '.' && row.pluginPath].filter(Boolean).join(' · ');
        pick.type = 'button'; pick.className = 'button'; pick.textContent = '+ ' + label;
        pick.addEventListener('click', () => {
          if (list.childElementCount >= 40) return notice('最多添加 40 个插件。', true);
          if ([...list.children].some(el => el.dataset.plugin === row.pluginId)) return notice('插件已经添加。', true);
          const item = editor.querySelector('#cm-item').content.firstElementChild.cloneNode(true);
          item.dataset.plugin = row.pluginId;
          item.querySelector('legend').textContent = label;
          list.append(item); count(); item.querySelector('[name="summary"]').focus();
        });
        picks.append(pick);
      }
    } catch (error) { if (current === searchId) picks.textContent = error.message; }
  });
}
