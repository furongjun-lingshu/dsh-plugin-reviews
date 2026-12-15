import {api,notice} from './site.js';

const enc = encodeURIComponent;
const key = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2,'0')).join('');
const version = (text, source) => text.trim() ? {kind:'known', value:text.trim(), source:source||undefined} : {kind:'unknown'};
const releaseURL = id => `/api/pack-releases/${enc(id)}`;
const favorites = '/api/me/favorites';
const node = (tag, text, cls) => {
  const element = document.createElement(tag);
  if (text) element.textContent = text;
  if (cls) element.className = cls;
  return element;
};
function button(text, cls='button') {
  const b = node('button',text,cls);
  b.type = 'button';
  return b;
}
function showError(target,e) {
  const form = target.closest('form,dialog');
  if (!form) return notice(e.message,true);
  let msg = form.querySelector('[data-directory-error]');
  if (!msg) {
    msg = node('p','','notice error');
    msg.setAttribute('role','alert');
    msg.dataset.directoryError = '';
    form.append(msg);
  }
  msg.textContent = e.message;
}
async function run(target,fn) {
  if (target.dataset.running) return;
  target.dataset.running='true';
  if (target.tagName==='BUTTON') target.disabled=true;
  target.closest('form,dialog')?.querySelector('[data-directory-error]')?.remove();
  try {await fn();} catch(e) {showError(target,e);} finally {
    delete target.dataset.running;
    if (target.tagName==='BUTTON') target.disabled=false;
  }
}
function dialog(title) {
  const popup = node('dialog','','panel directory-dialog');
  popup.style.cssText='width:min(440px,92vw);max-height:85dvh;overflow:auto;margin:auto;color:inherit';
  popup.append(node('h3',title));
  popup.addEventListener('close',()=>popup.remove(),{once:true});
  document.body.append(popup);
  return popup;
}
function actions(popup,buttons) {
  const row = node('div');
  row.style.cssText='display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin-top:12px';
  for(const [text,fn,cls] of buttons) {
    const b=button(text,cls);
    b.onclick=()=>run(row,fn);
    row.append(b);
  }
  const close = button('关闭','link-btn');
  close.onclick=()=>popup.close();
  row.append(close);
  popup.append(row);
  return row;
}
async function pickFavorite(toggle) {
  const {directoryFavorite:kind,target:targetId,folder} = toggle.dataset;
  const active = toggle.getAttribute('aria-pressed')==='true';
  const data=await api(`${favorites}${active?'':'/folders'}?kind=${enc(kind)}`);
  if (!data.authenticated) throw Error('请先登录。');
  const current=(kind==='plugin'?data.plugins:data.items)?.find(item=>item[kind+'Id']===targetId);
  const popup=dialog('收藏到哪个夹？');
  const list=node('div');
  list.style.cssText='display:grid;gap:8px;overflow-wrap:anywhere';
  popup.append(list);
  const addFolder=(item,selected)=>{
    const label=node('label');
    const radio=node('input');
    radio.name='folderId'; radio.type='radio'; radio.value=item.folderId;
    label.append(radio,` ${item.name}${item.isDefault?'（默认）':''} · ${item.count}`);
    list.append(label);
    if (selected || !list.querySelector(':checked')) radio.checked=true;
  };
  for (const item of data.folders) addFolder(item,item.folderId===(current?.folderId||folder));
  const input=node('input'); input.placeholder='新建收藏夹';input.maxLength=40;
  const create=actions(popup,[['新建',async()=>{
    const item=await api(favorites+'/folders','POST',{name:input.value.trim(),kind});
    addFolder(item,true);input.value='';
  }]]);
  create.lastElementChild.remove();create.prepend(input);
  const update=(on,id)=>{
    toggle.dataset.folder=id||'';
    toggle.setAttribute('aria-pressed',String(on));
    toggle.textContent=on?'★ 已收藏':'☆ 收藏';
    popup.close();notice(on?'已收藏。':'已取消收藏。');
  };
  const buttons=[['确定收藏',async()=>{
    const folderId=list.querySelector(':checked')?.value;
    await api(favorites,'POST',{kind,targetId,folderId}); update(true,folderId);
  },'button primary']];
  if (active) buttons.push(['取消收藏',async()=>{
    await api(`${favorites}?${new URLSearchParams({kind,targetId})}`,'DELETE'); update(false);
  }]);
  actions(popup,buttons);popup.showModal();
}
function report(toggle) {
  const popup=dialog('举报');
  const reason=node('select');reason.setAttribute('aria-label','举报原因');
  for (const [id,title] of Object.entries({spam:'垃圾信息',abuse:'辱骂或骚扰',misinformation:'不实信息',copyright:'侵权',other:'其他'})) reason.add(new Option(title,id));
  const detail=node('textarea'); detail.rows=4;detail.maxLength=2000;detail.placeholder='补充说明（可选）';detail.style.cssText='width:100%;margin-top:10px';
  popup.append(reason,detail);
  actions(popup,[['提交举报',async()=>{
    await api('/api/reports','POST',{targetKind:toggle.dataset.directoryReport,targetId:toggle.dataset.target,reason:reason.value,detail:detail.value});
    popup.close();notice('举报已提交。');
  },'button primary']]);
  popup.showModal();
}
function renderComment(item,user) {
  const el=node('article','','panel');el.style.marginBottom='12px';el.dataset.comment=item.commentId;el.id=`comment-${item.commentId}`;
  const act=(label,action)=>{
    const b=button(label,'link-btn');b.dataset.commentAction=action;el.append(b,' ');return b;
  };
  el.append(node('div',`${item.authorId} · ${new Date(item.createdAt).toLocaleString('zh-CN',{timeZone:'Asia/Shanghai'})}${item.editedAt?' · 已编辑':''}`,'muted'));
  if (item.deletedAt) el.append(node('div','该评论已删除','muted'));
  else {
    const p=node('p',item.body); p.dataset.body='';p.style.cssText='white-space:pre-wrap;overflow-wrap:anywhere';el.append(p);
    if (user) {
      act('回复','reply');
      if (item.authorId===user) {act('编辑','edit');act('删除','delete');}
      else {const b=button('举报','link-btn');b.dataset.directoryReport='comment';b.dataset.target=item.commentId;el.append(b);}
    }
  }
  if (item.replyCount) {
    const replies=node('div');replies.dataset.replies='';replies.style.paddingLeft='16px';el.append(replies);
    act(`展开回复（${item.replyCount}）`,'expand').dataset.page='1';
  }
  return el;
}
const commentURL = section => `/api/content/${enc(section.dataset.directoryComments)}/comments`;
async function commentAction(b) {
  const section=b.closest('[data-directory-comments]');
  const action=b.dataset.commentAction;
  const thread=b.closest('[data-comment]');
  const id=thread?.dataset.comment;
  const url=commentURL(section);
  const {user}=section.dataset;
  if(action==='next'||action==='previous') {
    const page=Number(section.dataset.page||1)+(action==='next'?1:-1);
    const data=await api(`${url}?page=${page}`);
    section.querySelector('[data-threads]').replaceChildren(...data.items.map(item=>renderComment(item,user)));
    section.dataset.page=data.page;
    section.querySelector('[data-page-label]').textContent=`第 ${data.page} / ${data.total_pages} 页`;
    section.querySelector('[data-comment-action="previous"]').disabled=!data.has_previous;
    section.querySelector('[data-comment-action="next"]').disabled=!data.has_next;
    section.scrollIntoView();return;
  }
  if(action==='expand') {
    const replies=thread.querySelector('[data-replies]');
    if (b.dataset.page==='0') {replies.hidden=!replies.hidden;b.textContent=replies.hidden?'展开回复':'收起回复';return;}
    const data=await api(`${url}/${enc(id)}/replies?page=${b.dataset.page}`);
    replies.append(...data.items.map(item=>renderComment(item,user)));
    b.dataset.page=data.has_next?data.page+1:0;
    b.textContent=data.has_next?'加载更多回复':'收起回复';return;
  }
  if(action==='delete') {
    if(confirm('确认删除这条评论？')){await api(`${url}/${enc(id)}`,'DELETE');location.reload();}return;
  }
  const form=section.querySelector('form');
  if(form.elements.body.value && !confirm('替换当前输入的内容？')) return;
  form.reset();form.dataset.mode=action;form.dataset.id=id;
  const context=form.querySelector('[data-context]');context.hidden=false;
  context.querySelector('span').textContent=action==='edit'?'编辑评论':'回复：'+thread.querySelector('[data-body]').textContent.slice(0,60);
  if(action==='edit') form.elements.body.value=thread.querySelector('[data-body]').textContent;
  form.querySelector('[type=submit]').textContent=action==='edit'?'保存修改':'提交回复';
  form.elements.body.focus();
}
async function releaseAction(toggle) {
  const {release,pack}=toggle.closest('[data-release]').dataset;
  const action=toggle.dataset.directoryRelease;
  const prompts={submit:'提交审核？通过自动检查会直接发布；资料不足会提示补充；有疑问会转人工。',delete:'确认删除整合包草稿？此操作无法撤销。',withdraw:'撤回这个已发布版本？撤回后读者看不到它，历史快照保留。'};
  if (!confirm(prompts[action])) return;
  if(action==='withdraw') await api(`/api/packs/${enc(pack)}/releases/${enc(release)}/withdraw`,'POST',{});
  else if(action==='delete') await api(releaseURL(release),'DELETE');
  else await api(releaseURL(release)+'/submit','POST');
  location.reload();
}
async function click(b) {
  const d=b.dataset;
  if ('directorySignin' in d) return notice('请使用页面顶部的登录入口登录。');
  if (d.directoryOpen) return document.getElementById(d.directoryOpen).showModal();
  if ('directoryClose' in d) return b.closest('dialog').close();
  if (d.directoryFavorite) return pickFavorite(b);
  if (d.directoryReport) return report(b);
  if (d.directoryRelease) return releaseAction(b);
  if (d.commentAction) return commentAction(b);
  if (d.directoryCopy) {
    if(!navigator.clipboard) throw Error('当前环境不支持剪贴板，请手动复制。');
    await navigator.clipboard.writeText(d.directoryCopy);notice('已复制。');return;
  }
  if (d.directoryHelpful) {
    const data=await api(releaseURL(d.directoryHelpful)+'/helpful','POST');
    b.setAttribute('aria-pressed',String(data.helpful));b.textContent=`${data.helpful?'已标记':''}有帮助（${data.count}）`;return;
  }
  if (d.directoryDraft) {
    const data=await api('/api/drafts','POST',{pluginId:d.directoryDraft,requestKey:d.requestKey ||= key()});
    location.assign(`/me/drafts/${enc(data.draftId)}`);return;
  }
  if (d.directoryView) {
    const tabs=b.closest('.home-view-switch');
    tabs.querySelectorAll('button').forEach(tab=>tab.setAttribute('aria-pressed',String(tab===b)));
    tabs.querySelector('.home-view-thumb').classList.toggle('is-right',d.directoryView==='plugins');
    Object.assign(document.querySelector('#home-feed .twocol').dataset,{view:d.directoryView,touched:'true'});
  }
}
document.addEventListener('click',event=>{
  const b=event.target.closest('button');
  if (!b || !Object.keys(b.dataset).some(k=>k.startsWith('directory')||k==='commentAction')) return;
  if (b.dataset.directoryView) { click(b); return; }
  const group=b.closest('.comment-section .pagination,[data-pack][data-release]');
  run(group||b,()=>click(b));
});
async function submit(form,action) {
  const {directoryForm:type,id,mode}=form.dataset;
  const body=Object.fromEntries(new FormData(form));
  switch(type) {
    case 'plugin': {
      form.dataset.requestKey ||= key();
      form.elements.url.readOnly=true;
      const data=await api('/api/plugins','POST',{url:body.url.trim(),requestKey:form.dataset.requestKey});
      notice(data.created?'已提交收录，正在打开插件页…':'这个插件已经在目录里了，正在打开它的页面…');
      location.assign(`/plugins/${enc(data.pluginId)}`);return;
    }
    case 'correct': {
      const proposed={};for(const k of ['display_name','description']) if(body[k].trim()) proposed[k]=body[k].trim();
      if(!Object.keys(proposed).length) throw Error('至少填写一项建议修改。');
      await api(`/api/plugins/${enc(id)}/corrections`,'POST',{proposed,description:body.reason,referenceUrl:body.referenceUrl});
      form.reset();form.closest('dialog').close();notice('已提交资料反馈。');return;
    }
    case 'review': {
      const data=await api(releaseURL(id)+'/reviews','POST',{...body,dshVersion:JSON.stringify(version(body.dshVersion))});
      location.assign(`/reviews/${enc(data.reviewId)}`);return;
    }
    case 'appeal': await api(releaseURL(id)+'/appeals','POST',body);form.closest('dialog').close();notice('复核申请已提交。');return;
    case 'moderate': await api(releaseURL(id)+'/review','POST',{action,note:body.note});break;
    case 'resolve': await api(`/api/admin/pack-appeals/${enc(id)}`,'POST',{decision:action,note:body.note});break;
    case 'comment': {
      const url=commentURL(form.closest('[data-directory-comments]'));
      const data={body:body.body,requestKey:form.dataset.requestKey ||= key()};
      if(mode==='reply') data.replyToCommentId=id;
      if(mode==='edit') await api(`${url}/${enc(id)}`,'PUT',data);else await api(url,'POST',data);
      form.reset();notice('已提交，通过检查后才会公开显示。');return;
    }
    default:return;
  }
  location.reload();
}
function initEditor(form) {
  const inputs=form.elements;
  const {release,pack,autosave}=form.dataset;
  const delay=Number(autosave)*1000;
  const status=form.querySelector('[data-save-status]');
  const rows=[...form.querySelectorAll('[data-plugin]')];
  const chosen=row=>row.querySelector('[data-chosen]').checked;
  const read=(row,k)=>row.querySelector(`[data-key="${k}"]`).value.trim();
  function refresh() {
    const tested=inputs.testStatus.value==='tested';
    form.querySelector('[data-tested]').hidden=!tested;
    inputs.testTask.required=inputs.testResult.required=tested;
    for (const row of rows) {
      const {folder}=row.dataset;
      row.hidden=!!folder && inputs.folder.value!==folder && !chosen(row);
      row.querySelector('[data-options]').hidden=!chosen(row);
      for (const target of row.querySelectorAll('[data-kind]')) target.hidden=target.dataset.kind!==read(row,'kind');
    }
    form.querySelector('[data-count]').textContent=rows.filter(chosen).length;
  }
  function itemData(row) {
    const get=k=>read(row,k);
    const kind=get('kind');
    let installTarget=null;
    if(kind==='npm') installTarget={kind,packageName:get('packageName'),version:get('npmVersion')};
    if(kind==='github') installTarget={kind,repository:get('repository'),commit:get('commit'),pluginPath:get('path')||'.'};
    return {pluginId:row.dataset.plugin,purpose:get('purpose')||null,
      pluginVersion:version(get('version'),row.querySelector('[data-key="version"]').dataset.source),
      installTarget,sourceUrl:get('sourceUrl')||null};
  }
  function payload() {
    const body=Object.fromEntries(new FormData(form));
    delete body.folder;
    body.dshVersion=version(body.dshVersion,inputs.dshVersion.dataset.source);
    if(body.testStatus!=='tested') body.testTask=body.testResult=null;
    body.items=rows.filter(chosen).map(itemData);
    if(!body.items.length || body.items.length>50) throw Error('整合包必须包含 1–50 个插件。');
    return body;
  }
  let timer,revision=0,saved=0,writing=false,queued=false,leave=false;
  // Serialize manual and timed saves; input arriving during PATCH stays dirty.
  async function save(exit=false) {
    clearTimeout(timer);
    if(writing) {if(release){queued=true;leave ||= exit;}return;}
    const snapshot=revision;
    writing=true;leave ||= exit;
    status.textContent='保存中…';
    form.querySelector('[data-directory-error]')?.remove();
    try {
      const body=payload();
      if (release) await api(releaseURL(release),'PATCH',body);
      else await api(pack?`/api/packs/${enc(pack)}/releases`:'/api/packs','POST',body);
      saved=snapshot;
      status.textContent=saved===revision?'已保存':'有未保存的修改';
      if(!release || (leave && saved===revision)) {saved=revision;location.assign('/me/packs');return;}
      if(leave) queued=true;
    } catch(e) {
      leave=false;status.textContent='保存失败';showError(form,e);
    } finally {
      writing=false;
      if (queued && saved!==revision) {queued=false;void save(leave);} else queued=false;
    }
  }
  refresh();
  form.addEventListener('change',refresh);
  form.addEventListener('input',e=>{
    if(e.target===inputs.folder) return;
    revision++;clearTimeout(timer);
    status.textContent=delay?`（${delay/1000} 秒后自动保存）`:'有未保存的修改';
    if(release && delay) timer=setTimeout(()=>{
      if(form.checkValidity()) void save();
      else status.textContent='当前修改未保存，请补全必填项。';
    },delay);
  });
  form.addEventListener('submit',e=>{e.preventDefault();void save(e.submitter?.value!=='stay');});
  window.addEventListener('beforeunload',e=>{if(revision!==saved){e.preventDefault();e.returnValue=true;}});
}
for (const form of document.querySelectorAll('[data-directory-editor]')) initEditor(form);

for (const f of document.querySelectorAll('[data-directory-form]')) {
  f.addEventListener('reset',()=>{
    delete f.dataset.requestKey;
    f.querySelector('[data-directory-error]')?.remove();
    if(f.dataset.directoryForm==='plugin') {
      f.elements.url.readOnly=false;f.querySelector('[data-directory-retry]').hidden=true;f.querySelector('[type=submit]').textContent='提交收录';
    }
    if(f.dataset.directoryForm==='comment') {
      delete f.dataset.id;delete f.dataset.mode;f.querySelector('[data-context]').hidden=true;f.querySelector('[type=submit]').textContent='提交评论';
    }
  });
  f.addEventListener('input',()=>{if(f.dataset.directoryForm==='comment') delete f.dataset.requestKey;});
  f.addEventListener('submit',event=>{
    event.preventDefault();
    run(f,async()=>{
      const buttons=f.querySelectorAll('button');buttons.forEach(b=>b.disabled=true);
      try {await submit(f,event.submitter?.value);} catch(e){
        if (f.dataset.directoryForm==='plugin') {
          f.querySelector('[data-directory-retry]').hidden=false;f.querySelector('[type=submit]').textContent='重试提交';
        }
        throw e;
      } finally {buttons.forEach(b=>b.disabled=false);}
    });
  });
}
