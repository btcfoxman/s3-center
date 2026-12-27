(() => {
  'use strict';
  const cloudLabels={cloudflare_r2:'Cloudflare R2',aliyun_oss:'阿里云 OSS',tencent_cos:'腾讯云 COS'};
  const el = id => document.getElementById(id);
  const dialog = el('storage-settings');
  const trigger = el('storage-settings-btn');
  const controls = el('ss-controls');
  const bucket = el('ss-backend');
  const tokenTab = el('ss-token-tab');
  const status = el('ss-status');
  let cors, tokens, ruleIndex, originalName;
  let sharedAvailable = false;

  const lines = text => text.split(/\r?\n/).map(s => s.trim()).filter(Boolean);
  const headers = text => text.split(',').map(s => s.trim()).filter(Boolean);
  const values = group => Array.from(el(group).querySelectorAll('input:checked'), box => box.value);
  function check(group, selected) {
    for (const box of el(group).querySelectorAll('input')) box.checked = (selected || []).includes(box.value);
  }
  function message(text, error = false) {
    status.textContent = text;
    status.classList.toggle('error', error);
  }
  async function run(work) {
    if (controls.disabled) return;
    controls.disabled = trigger.disabled = true;
    message('正在读取或保存…');
    try { message((await work()) || ''); }
    catch (error) { message(error.message, true); }
    finally { controls.disabled = trigger.disabled = false; }
  }
  async function request(path, data) {
    const options = {cache: 'no-store', headers: {Accept: 'application/json'}};
    if (data) {
      const csrf = /(?:^|;\s*)s3orch_csrf=([^;]*)/.exec(document.cookie);
      options.method = 'POST';
      options.headers['Content-Type'] = 'application/json';
      options.headers['X-CSRF-Token'] = csrf ? decodeURIComponent(csrf[1]) : '';
      options.body = JSON.stringify(data);
    }
    const res = await fetch('api/' + path, options);
    if (res.status === 204) return;
    const body = await res.json().catch(() => ({}));
    if (!res.ok) {
      throw new Error(body.error || '请求失败（HTTP ' + res.status + '）');
    }
    return body;
  }
  function row(container, title, detail, edit) {
    const button = document.createElement('button');
    button.type = 'button';
    const name = document.createElement('strong');
    const meta = document.createElement('small');
    name.textContent = title;
    meta.textContent = detail;
    button.append(name, meta);
    button.onclick = () => {
      for (const b of container.children) b.removeAttribute('aria-current');
      button.setAttribute('aria-current', 'true');
      message('');
      edit();
    };
    container.append(button);
  }
  function clearSelection(list) {
    for (const b of el(list).children) b.removeAttribute('aria-current');
  }
  const copyOptions = el('ss-copy-options');
  const copyTarget = el('ss-copy-target');
  const copyCredential = el('ss-copy-credential');
  function resetCopy() {
    copyOptions.hidden = copyOptions.disabled = true;
    copyTarget.replaceChildren();
    copyCredential.value = '';
  }
  function fillRule(index, copying = false) {
    resetCopy();
    ruleIndex = index;
    const isNew = index === null;
    const rule = isNew ? {AllowedMethods:['PUT'], AllowedHeaders:['Content-Type','x-amz-meta-upload-id','x-oss-meta-upload-id','x-cos-meta-upload-id'], ExposeHeaders:['ETag'], MaxAgeSeconds:600} : cors.rules[index];
    if (isNew) clearSelection('ss-cors-list');
    el('ss-cors-form').hidden = false;
    const editable = copying || cors.source === 'live' || cors.source === 'shared';
    el('ss-cors-heading').textContent = copying ? '复制跨域规则' : editable ? (isNew ? '新增规则' : '编辑规则') : '规则详情';
    for (const field of el('ss-cors-form').querySelectorAll('input,textarea')) field.disabled = !editable;
    el('ss-cors-actions').hidden = !editable;
    el('ss-cors-delete').hidden = isNew || copying;
    el('ss-copy-cancel').hidden = !copying;
    el('ss-cors-save').textContent = copying ? '确认复制' : '保存规则';
    el('ss-origins').value = (rule.AllowedOrigins || []).join('\n');
    check('ss-methods', rule.AllowedMethods);
    el('ss-headers').value = (rule.AllowedHeaders || []).join(', ');
    el('ss-expose').value = (rule.ExposeHeaders || []).join(', ');
    el('ss-age').value = rule.MaxAgeSeconds ?? '';
    el('ss-rule-id').value = copying ? '' : (rule.ID ?? '');
    el('ss-rule-id').parentElement.hidden = copying || cors.source === 'shared';
    if (copying) {
      copyOptions.hidden = copyOptions.disabled = false;
      copyTarget.add(new Option('请选择目标范围', ''));
      for (const option of bucket.options) {
        if (option.value !== bucket.value) copyTarget.append(option.cloneNode(true));
      }
      copyTarget.value = '';
      copyTarget.onchange();
      copyTarget.focus();
    } else if (editable) el('ss-origins').focus();
  }
  function corsRequest(action, extra = {}) {
    return request('bucket-cors', {backend:bucket.value, cloudflare_token:el('ss-cf-token').value, action, ...extra});
  }
  async function readRules() {
    resetCopy();
    const shared = bucket.value.startsWith('@');
    el('ss-cf-auth').hidden = shared || ['aliyun_oss','tencent_cos'].includes(bucket.selectedOptions[0]?.dataset.provider);
    el('ss-cors-sync').hidden = !sharedAvailable;
    const targets = el('ss-cors-targets');
    targets.replaceChildren();
    targets.hidden = true;
    el('ss-oss-native').hidden = true;
    cors = undefined;
    el('ss-cors-form').hidden = true;
    el('ss-cors-new').disabled = true;
    const list = el('ss-cors-list');
    list.replaceChildren();
    el('ss-cors-source').textContent = '';
    if (!bucket.value) return '没有可管理的实际存储桶。';
    cors = await corsRequest('read');
    const editable = cors.source === 'live' || cors.source === 'shared';
    const option = bucket.selectedOptions[0];
    const domain = option?.dataset.customDomain;
    if (domain && cors.source === 'live') {
      const origin = (cors.rules || []).filter(r=>r.AllowedMethods?.includes('PUT'))
        .flatMap(r=>r.AllowedOrigins || []).find(o=>o.startsWith('https://') && !o.includes('*'));
      const switchButton = el('ss-oss-native');
      switchButton.hidden = false;
      switchButton.onclick = () => {
        if (!origin) return message('请先为明确的 HTTPS 来源配置 PUT、GET 和 HEAD 跨域规则。',true);
        if (!confirm('将以 '+origin+' 为来源验证 OSS 原生域名。会写入、读取并删除一个随机测试对象。成功后清除 '+domain+'，新签名使用原生域名。确认切换？')) return;
        run(async () => {
          await request('oss-native-endpoint',{backend:option.value,expected_domain:domain,origin});
          delete option.dataset.customDomain;
          switchButton.hidden = true;
          return '验证完成，已切换到 OSS 原生域名。';
        });
      };
    }
    const observed = cors.observed_at && new Date(cors.observed_at).toLocaleString();
    el('ss-cors-source').textContent = shared ? '共享规则适用于所选范围，新桶接入时自动同步。'
      : editable ? '已从存储桶读取实时规则。'
      : observed ? '只读 · 最近同步于 ' + observed + '。请在「账号与配置」中为 R2 账号补充或更新管理授权。'
      : '请在「账号与配置」中为 R2 账号补充或更新管理授权，再读取跨域规则。';
    el('ss-cors-list').hidden = cors.source === 'authorization_required';
    if (shared && cors.targets.length) {
      const states = {pending:'待同步', verified:'已回读存储桶', browser_verified:'跨域读取已实测', authorization_required:'待账号授权', failed:'同步失败'};
      for (const t of cors.targets) {
        const item = document.createElement('div');
        const name = document.createElement('strong');
        const state = document.createElement('span');
        name.textContent = t.bucket;
        state.textContent = states[t.state] || '待同步';
        if (t.observed_at) state.textContent += ' · ' + new Date(t.observed_at).toLocaleString();
        item.append(name, state);
        targets.append(item);
      }
      targets.hidden = false;
      if (cors.targets.some(t => !['verified','browser_verified'].includes(t.state))) {
        el('ss-cors-source').textContent += ' 部分桶尚未完成核验，仍可申请上传地址。请在浏览器直传前确认来源和请求头已放行。';
      }
    }
    cors.rules.forEach((rule,index) => {
      const detail = [(rule.AllowedMethods || []).join(' / '), (rule.ExposeHeaders || []).join(', ')].filter(Boolean).join(' · ');
      const origin = rule.AllowedOrigins.join(', ');
      row(list, origin, detail, () => fillRule(index));
      const source = list.lastElementChild;
      const copy = document.createElement('button');
      copy.type = 'button';
      copy.className = 'ss-copy-rule';
      copy.textContent = '复制到…';
      copy.setAttribute('aria-label', '复制到其他范围 · '+origin+' · '+detail);
      copy.disabled = bucket.options.length < 2;
      copy.onclick = () => {
        clearSelection('ss-cors-list');
        source.setAttribute('aria-current', 'true');
        message('');
        fillRule(index, true);
      };
      list.append(copy);
    });
    el('ss-cors-new').disabled = !editable;
    if (!cors.rules.length) list.textContent = shared ? '尚未设置共享规则。' : '当前桶还没有 CORS 规则。';
  }
  async function openCORS() {
    tab('ss-cors');
    bucket.replaceChildren();
    el('ss-cors-list').replaceChildren();
    el('ss-cors-form').hidden = true;
    el('ss-cors-new').disabled = true;
    const result = await request('bucket-cors');
    sharedAvailable = result.shared;
    if (sharedAvailable) {bucket.add(new Option('所有桶（含后续新增）', '@all'));for(const [id,label] of Object.entries(cloudLabels))bucket.add(new Option(label+' · 所有桶','@'+id));}
    result.backends.forEach(b => {const o=new Option((cloudLabels[b.provider]||'S3')+' · '+b.bucket + ' · ' + b.name, b.name);o.dataset.provider=b.provider;o.dataset.bucket=b.bucket;if(b.custom_domain)o.dataset.customDomain=b.custom_domain;bucket.add(o)});
    return readRules();
  }
  const sections = {
    'ss-cors':'ss-cors-tab', 'ss-tokens':'ss-token-tab','ss-pools':'ss-pool-tab', 'ss-life':'ss-life-tab',
    'ss-general':'ss-general-tab', 'presign-settings-dialog':'presign-settings-btn'
  };
  function tab(current) {
    resetCopy();
    for (const [section,button] of Object.entries(sections)) {
      if (!el(button)) continue;
      el(button).setAttribute('aria-pressed', String(current === section));
      el(section).hidden = current !== section;
    }
    message('');
    if (tokenTab) el('ss-secret').value = '';
    el('ss-cf-token').value = '';
    el('ss-cf-auth').open = false;
    dialog.scrollTop = 0;
  }
  for (const section of ['ss-life','ss-general','presign-settings-dialog']) {
    const button = el(sections[section]);
    if (button) button.onclick = () => { tab(section); el(section).dispatchEvent(new Event('settings-open')); };
  }
  trigger.onclick = () => { dialog.showModal(); run(openCORS); };
  el('ss-close').onclick = () => dialog.close();
  dialog.addEventListener('close', () => {
    resetCopy();
    el('ss-cf-token').value = '';
    if (tokenTab) el('ss-secret').value = '';
  });
  el('ss-cors-tab').onclick = () => run(openCORS);
  bucket.onchange = () => {
    el('ss-cf-token').value = '';
    run(readRules);
  };
  el('ss-cors-read').onclick = () => run(readRules);
  el('ss-cors-sync').onclick = () => run(async () => {
    await corsRequest(bucket.value.startsWith('@') ? 'sync' : 'sync_shared');
    await readRules();
    return bucket.value.startsWith('@') ? '已检查各桶同步状态。' : '已回读并核验共享规则。';
  });
  el('ss-cf-connect').onclick = () => {
    if (!el('ss-cf-token').value.trim()) { el('ss-cf-token').focus(); return; }
    run(readRules);
  };
  el('ss-cors-new').onclick = () => fillRule(null);
  const uploadMarkers = {
    aliyun_oss:'x-oss-meta-upload-id', tencent_cos:'x-cos-meta-upload-id', cloudflare_r2:'x-amz-meta-upload-id'
  };
  function missingMarkers() {
    if (!copyTarget.value || !values('ss-methods').includes('PUT')) return [];
    const allowed = headers(el('ss-headers').value.toLowerCase());
    const provider = copyTarget.selectedOptions[0].dataset.provider || copyTarget.value.slice(1);
    const required = copyTarget.value === '@all' ? Object.values(uploadMarkers)
      : [uploadMarkers[provider] || uploadMarkers.cloudflare_r2];
    return required.filter(name => !allowed.some(h => h === name || (h.endsWith('*') && name.startsWith(h.slice(0,-1)))));
  }
  function showMarkers() {
    const missing = missingMarkers();
    const hint = el('ss-copy-markers');
    hint.hidden = !missing.length;
    hint.querySelector('span').textContent = '目标直传可能需要 '+missing.join(', ')+'。';
  }
  el('ss-copy-add-headers').onclick = () => {
    const input = el('ss-headers');
    input.value = [...headers(input.value), ...missingMarkers()].join(', ');
    showMarkers();
  };
  el('ss-methods').onchange = el('ss-headers').oninput = showMarkers;
  copyTarget.onchange = () => {
    const target = copyTarget.value;
    const provider = copyTarget.selectedOptions[0]?.dataset.provider;
    copyCredential.value = '';
    copyCredential.parentElement.hidden = provider !== 'cloudflare_r2';
    const from = cors.source === 'snapshot' ? '从最近的只读快照复制。' : '';
    let scope = target ? '仅向选中的桶添加规则。' : '可先调整下方副本，原规则保持不变。';
    if (target.startsWith('@')) {
      const affected = Array.from(bucket.options)
        .filter(o => o.dataset.bucket && (target === '@all' || o.dataset.provider === target.slice(1)))
        .map(o => o.dataset.bucket);
      scope = affected.length
        ? '会同步至 '+affected.length+' 个桶（'+affected.join('、')+'）及此范围后续新增的桶。'
        : '当前没有匹配的桶，后续新增的桶将自动同步。';
    }
    el('ss-copy-scope').textContent = from + scope;
    showMarkers();
  };
  el('ss-copy-cancel').onclick = () => {
    resetCopy();
    clearSelection('ss-cors-list');
    el('ss-cors-form').hidden = true;
    message('');
  };
  // Match the service's rule equivalence. IDs are owned by the destination.
  function ruleKey(rule) {
    const sorted = (items, fold = false) => (items || []).map(v => fold ? v.toLowerCase() : v).sort();
    return JSON.stringify([sorted(rule.AllowedOrigins), sorted(rule.AllowedMethods),
      sorted(rule.AllowedHeaders,true), sorted(rule.ExposeHeaders,true), rule.MaxAgeSeconds ?? 0]);
  }
  async function copyRule(rule) {
    const backend = copyTarget.value;
    if (!backend || backend === bucket.value) throw new Error('请选择其他目标范围。');
    const label = copyTarget.selectedOptions[0].text;
    const shared = backend.startsWith('@');
    const token = copyCredential.parentElement.hidden ? '' : copyCredential.value.trim();
    const destination = {backend, cloudflare_token:token};
    const state = await request('bucket-cors', {...destination, action:'read'});
    if (state.source !== (shared ? 'shared' : 'live') || !state.revision) {
      throw new Error('目标范围当前只读。请检查目标桶权限，R2 可在「账号与配置」中补充管理授权。');
    }
    const key = ruleKey(rule);
    if (state.rules.some(r => ruleKey(r) === key)) return label+' 已有相同规则，未重复添加。';
    await request('bucket-cors', {...destination, action:'create', revision:state.revision, rule});
    bucket.value = backend;
    el('ss-cf-token').value = token;
    el('ss-cf-auth').open = false;
    try { await readRules(); }
    catch { throw new Error('已提交到 '+label+'，请重新读取以核对结果。'); }
    if (!cors.rules.some(r => ruleKey(r) === key)) throw new Error('目标范围暂未读到副本，请重新读取。');
    if (shared && cors.targets.some(t => !['verified','browser_verified'].includes(t.state))) {
      return '已复制到 '+label+'，部分桶尚未同步，请查看上方状态。';
    }
    return '已复制到 '+label+'，原规则已保留。';
  }
  async function saveRule(action, rule) {
    await corsRequest(action, {revision:cors.revision, index:ruleIndex, rule});
    try { await readRules(); }
    catch (error) { throw new Error('已提交，请重新读取规则。' + error.message); }
    return bucket.value.startsWith('@') ? '已保存共享规则，各桶的核验结果见上方。' : '已更新桶 CORS。';
  }
  el('ss-cors-form').onsubmit = event => {
    event.preventDefault();
    const copying = !copyOptions.hidden;
    if (!copying && !['live','shared'].includes(cors?.source)) return;
    const rule = {
      AllowedOrigins:lines(el('ss-origins').value), AllowedMethods:values('ss-methods'),
      AllowedHeaders:headers(el('ss-headers').value), ExposeHeaders:headers(el('ss-expose').value),
      MaxAgeSeconds:el('ss-age').value === '' ? null : Number(el('ss-age').value),
      ID:el('ss-rule-id').value || null
    };
    if (copying) {
      delete rule.ID;
      run(() => copyRule(rule));
    } else {
      run(() => saveRule(ruleIndex === null ? 'create' : 'update', rule));
    }
  };
  el('ss-cors-delete').onclick = () => {
    if (confirm('从 ' + bucket.selectedOptions[0].text + ' 删除这条 CORS 规则？')) run(() => saveRule('delete'));
  };

  if (!tokenTab) return;
  let catalog, editing, legacyToken;
  function choices(id,items,selected) {
    const field=el(id);
    field.querySelectorAll('label').forEach(n=>n.remove());
    for(const [value,title] of items) {
      const label=document.createElement('label'), input=document.createElement('input');
      input.type='checkbox'; input.value=value; label.append(input,title); field.append(label);
    }
    check(id,selected);
  }
  const members=p=>(catalog.backends||[]).filter(b=>p?.providers?.includes(b.provider)||p?.backends?.includes(b.name));
  const users=p=>catalog.tokens.filter(t=>t.pools?.includes(p.id)).map(t=>t.name);
  const backendTitle=b=>[cloudLabels[b.provider]||'S3',b.account_label||b.account_id,b.region,b.bucket,b.paused?'已暂停':'',b.admissible_bytes?Math.round(b.admissible_bytes/1048576)+' MiB':'不限额'].filter(Boolean).join(' · ');
  function preview(){
    const matched=members({[el('pool-mode').value]:values('pool-members')});
    el('pool-preview').textContent='匹配 '+matched.length+' 个桶 · '+(matched.map(backendTitle).join('，')||'当前无法分配');
  }
  function editPool(p){
    editing=p;
    const fixed=!!catalog.readonly[p?.id];
    el('pool-form').hidden=false;
    el('pool-id').value=p?.id||'';el('pool-id').readOnly=!!p;
    el('pool-name').value=p?.name||'';el('pool-name').readOnly=fixed;
    el('pool-mode').value=p?.backends?.length?'backends':'providers';
    el('pool-mode').disabled=el('pool-members').disabled=fixed;
    el('pool-actions').hidden=fixed;
    el('pool-remove').hidden=!p;
    el('pool-users').textContent='关联 Token · '+(p&&users(p).join('，')||'无');
    el('pool-mode').onchange();
  }
  el('pool-mode').onchange=()=>{
    const key=el('pool-mode').value;
    choices('pool-members',key==='providers'?Object.entries(cloudLabels):(catalog.backends||[]).map(b=>[b.name,backendTitle(b)]),editing?.[key]);
    preview();
  };
  el('pool-members').onchange=preview;
  async function refreshPools(data){
    catalog=await request('bucket-pools',data);
    const list=el('pool-list');list.replaceChildren();el('pool-form').hidden=true;
    for(const p of Object.values(catalog.pools)) row(list,p.name,p.id+' · '+members(p).length+' 个桶 · '+users(p).length+' 个 Token',()=>editPool(p));
  }
  el('ss-pool-tab').onclick=()=>run(()=>{tab('ss-pools');return refreshPools()});
  el('pool-add').onclick=()=>editPool(null);
  el('pool-remove').onclick=()=>{if(confirm('确认删除桶池？不会删除物理桶。'))run(()=>refreshPools({action:'delete',revision:catalog.revision,pool:editing}))};
  el('pool-form').onsubmit=e=>{
    e.preventDefault();
    const pool={id:el('pool-id').value,name:el('pool-name').value,[el('pool-mode').value]:values('pool-members')};
    if(editing&&users(editing).length&&!confirm('将立即影响 '+users(editing).join('，')+'，确认保存？'))return;
    run(()=>refreshPools({action:editing?'update':'create',revision:catalog.revision,pool}));
  };
  el('ss-token-pools').onchange=()=>{
    const selected=values('ss-token-pools');
    const original=legacyToken && !selected.length;
    const buckets=original ? (catalog.backends||[]).filter(b=>!['aliyun_oss','tencent_cos'].includes(b.provider)) : selected.flatMap(id=>members(catalog.pools[id]));
    const names=new Set(buckets.map(b=>b.bucket+' ('+b.name+')'));
    el('ss-token-preview').textContent=(original?'未选池，保留原有 R2 和 S3 · ':'授权物理桶 · ')+([...names].join('，')||'无匹配桶');
  };
  function renderTokens(result) {
    tokens = result;
    const list = el('ss-token-list');
    list.replaceChildren();
    for (const policy of tokens.tokens) {
      row(list, policy.name+' · '+(policy.pools?.join(' + ')||'原有存储'), (policy.buckets || []).join(', ') || '全部逻辑 Bucket', () => editToken(policy));
    }
    if (!tokens.tokens.length) list.textContent = '当前没有可用的直传 Token。';
    const group = el('ss-buckets');
    group.querySelectorAll('label').forEach(label => label.remove());
    for (const b of tokens.buckets) {
      const label = document.createElement('label');
      const box = document.createElement('input');
      box.type = 'checkbox';
      box.value = b;
      label.append(box, b);
      group.append(label);
    }
    el('ss-secret').value = '';
    el('ss-token-form').hidden = true;
    el('ss-token-new').disabled = false;
  }
  async function readTokens() {
    el('ss-token-form').hidden = true;
    el('ss-token-new').disabled = true;
    el('ss-token-list').replaceChildren();
    await refreshPools();renderTokens(await request('token-settings'));
  }
  function editToken(policy) {
    originalName = policy?.name ?? null;
    legacyToken = !!policy && !policy.pools?.length;
    if (!policy) clearSelection('ss-token-list');
    el('ss-token-form').hidden = false;
    el('ss-token-heading').textContent = policy ? '编辑 Token' : '新增 Token';
    el('ss-name').value = originalName || '';
    el('ss-secret').value = '';
    el('ss-secret').required = !policy;
    const hint = savedHint();
    el('ss-secret').placeholder = hint || (policy ? '留空沿用当前密钥' : '填写或生成密钥');
    el('ss-secret-hint').textContent = policy
      ? (hint ? '留空保留原值，填写新值并保存后轮换。' : '当前原值不可用，留空可保留现有密钥。')
      : (tokens.can_store_secret ? '保存后可复制原值。' : '请在保存前复制，当前环境仅保存摘要。');
    updateCopyButton();
    el('ss-prefixes').value = (policy?.prefixes || []).join('\n');
    check('ss-scopes', policy?.scopes);
    check('ss-buckets', policy?.buckets);
    choices('ss-token-pools',Object.values(catalog.pools).map(p=>[p.id,p.name]),policy?.pools||[]);
    el('ss-token-pools').onchange();
    el('ss-token-delete').hidden = !policy;
    el('ss-name').focus();
  }
  tokenTab.onclick = () => run(() => { tab('ss-tokens'); return readTokens(); });
  el('ss-token-read').onclick = () => run(readTokens);
  el('ss-token-new').onclick = () => editToken(null);
  function savedHint() {
    const hints = tokens?.secret_hints;
    return originalName !== null && hints && Object.hasOwn(hints, originalName) ? hints[originalName] : '';
  }
  function updateCopyButton() {
    const draft = el('ss-secret').value;
    const button = el('ss-copy');
    button.textContent = originalName === null ? '复制' : draft ? '复制新值' : '复制原值';
    button.disabled = !draft && !savedHint();
  }
  el('ss-secret').oninput = updateCopyButton;
  el('ss-generate').onclick = () => {
    const bytes = crypto.getRandomValues(new Uint8Array(32));
    el('ss-secret').value = Array.from(bytes, b => b.toString(16).padStart(2,'0')).join('');
    updateCopyButton();
    message('已生成新密钥，保存后生效。');
  };
  el('ss-copy').onclick = () => run(async () => {
    const draft = el('ss-secret').value;
    const clipboard = navigator.clipboard;
    if (!clipboard) throw new Error('请通过 HTTPS 打开后台并允许写入剪贴板。');
    if (draft) {
      await clipboard.writeText(draft);
      return '已复制新密钥。';
    }
    if (!savedHint()) throw new Error('当前密钥原值不可用。');
    const original = request('token-secret', {name:originalName, revision:tokens.revision}).then(data => {
      if (!data?.secret) throw new Error('未能读取密钥原值。');
      return data.secret;
    });
    // Begin the clipboard write in the click event for browsers requiring a user gesture.
    if (window.ClipboardItem && clipboard.write) {
      const text = original.then(value => new Blob([value], {type:'text/plain'}));
      await Promise.all([original, clipboard.write([new ClipboardItem({'text/plain':text})])]);
    } else {
      await clipboard.writeText(await original);
    }
    return '已复制密钥原值。';
  });
  async function saveToken(action, policy) {
    const result = await request('token-settings', {action, policy, original_name:originalName || '', revision:tokens.revision, secret: action === 'delete' ? '' : el('ss-secret').value});
    renderTokens(result);
    return '已更新直传 API 权限。';
  }
  el('ss-token-form').onsubmit = event => {
    event.preventDefault();
    const pools=values('ss-token-pools');
    if(!legacyToken && !pools.length)return message('请选择物理桶池',true);
    const policy = {pools:pools.length?pools:undefined,name:el('ss-name').value.trim(), scopes:values('ss-scopes'), buckets:values('ss-buckets'), prefixes:lines(el('ss-prefixes').value)};
    run(() => saveToken(originalName === null ? 'create' : 'update',policy));
  };
  el('ss-token-delete').onclick = () => {
    if (confirm('删除 Token “' + originalName + '”？使用它的后续 API 请求将失效。')) run(() => saveToken('delete'));
  };
})();
