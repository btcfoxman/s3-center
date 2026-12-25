(() => {
  'use strict';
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
  function fillRule(index) {
    ruleIndex = index;
    const isNew = index === null;
    const rule = isNew ? {AllowedMethods:['PUT'], AllowedHeaders:['Content-Type','x-amz-meta-upload-id'], ExposeHeaders:['ETag'], MaxAgeSeconds:600} : cors.rules[index];
    if (isNew) clearSelection('ss-cors-list');
    el('ss-cors-form').hidden = false;
    const editable = cors.source === 'live' || cors.source === 'shared';
    el('ss-cors-heading').textContent = editable ? (isNew ? '新增规则' : '编辑规则') : '规则详情';
    for (const field of el('ss-cors-form').querySelectorAll('input,textarea')) field.disabled = !editable;
    el('ss-cors-actions').hidden = !editable;
    el('ss-cors-delete').hidden = isNew;
    el('ss-origins').value = (rule.AllowedOrigins || []).join('\n');
    check('ss-methods', rule.AllowedMethods);
    el('ss-headers').value = (rule.AllowedHeaders || []).join(', ');
    el('ss-expose').value = (rule.ExposeHeaders || []).join(', ');
    el('ss-age').value = rule.MaxAgeSeconds ?? '';
    el('ss-rule-id').value = rule.ID ?? '';
    el('ss-rule-id').parentElement.hidden = cors.source === 'shared';
    if (editable) el('ss-origins').focus();
  }
  function corsRequest(action, extra = {}) {
    return request('bucket-cors', {backend:bucket.value, cloudflare_token:el('ss-cf-token').value, action, ...extra});
  }
  async function readRules() {
    const shared = bucket.value === '@all';
    el('ss-cf-auth').hidden = shared;
    el('ss-cors-sync').hidden = !sharedAvailable;
    const targets = el('ss-cors-targets');
    targets.replaceChildren();
    targets.hidden = true;
    cors = undefined;
    el('ss-cors-form').hidden = true;
    el('ss-cors-new').disabled = true;
    const list = el('ss-cors-list');
    list.replaceChildren();
    el('ss-cors-source').textContent = '';
    if (!bucket.value) return '没有可管理的实际存储桶。';
    cors = await corsRequest('read');
    const editable = cors.source === 'live' || cors.source === 'shared';
    const observed = cors.observed_at && new Date(cors.observed_at).toLocaleString();
    el('ss-cors-source').textContent = shared ? '共享规则适用于所有已接入的存储桶，新桶接入时自动同步。'
      : editable ? '已从存储桶读取实时规则。'
      : observed ? '只读 · 最近同步于 ' + observed + '。连接管理凭据可刷新并编辑。'
      : '连接管理凭据后，可查看和编辑这个桶的跨域规则。';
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
    }
    cors.rules.forEach((rule,index) => {
      const detail = [(rule.AllowedMethods || []).join(' / '), (rule.ExposeHeaders || []).join(', ')].filter(Boolean).join(' · ');
      row(list, rule.AllowedOrigins.join(', '), detail, () => fillRule(index));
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
    if (sharedAvailable) bucket.add(new Option('所有桶（含后续新增）', '@all'));
    result.backends.forEach(b => bucket.add(new Option(b.bucket + ' · ' + b.name, b.name)));
    return readRules();
  }
  const sections = {
    'ss-cors':'ss-cors-tab', 'ss-tokens':'ss-token-tab', 'ss-life':'ss-life-tab',
    'ss-general':'ss-general-tab', 'presign-settings-dialog':'presign-settings-btn'
  };
  function tab(current) {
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
    await corsRequest(bucket.value === '@all' ? 'sync' : 'sync_shared');
    await readRules();
    return bucket.value === '@all' ? '已检查各桶同步状态。' : '已回读并核验共享规则。';
  });
  el('ss-cf-connect').onclick = () => {
    if (!el('ss-cf-token').value.trim()) { el('ss-cf-token').focus(); return; }
    run(readRules);
  };
  el('ss-cors-new').onclick = () => fillRule(null);
  async function saveRule(action, rule) {
    await corsRequest(action, {revision:cors.revision, index:ruleIndex, rule});
    try { await readRules(); }
    catch (error) { throw new Error('已提交，请重新读取规则。' + error.message); }
    return bucket.value === '@all' ? '已保存共享规则，各桶的核验结果见上方。' : '已更新桶 CORS。';
  }
  el('ss-cors-form').onsubmit = event => {
    event.preventDefault();
    if (!['live','shared'].includes(cors?.source)) return;
    const rule = {
      AllowedOrigins:lines(el('ss-origins').value), AllowedMethods:values('ss-methods'),
      AllowedHeaders:headers(el('ss-headers').value), ExposeHeaders:headers(el('ss-expose').value),
      MaxAgeSeconds:el('ss-age').value === '' ? null : Number(el('ss-age').value),
      ID:el('ss-rule-id').value || null
    };
    run(() => saveRule(ruleIndex === null ? 'create' : 'update', rule));
  };
  el('ss-cors-delete').onclick = () => {
    if (confirm('从 ' + bucket.selectedOptions[0].text + ' 删除这条 CORS 规则？')) run(() => saveRule('delete'));
  };

  if (!tokenTab) return;
  function renderTokens(result) {
    tokens = result;
    const list = el('ss-token-list');
    list.replaceChildren();
    for (const policy of tokens.tokens) {
      row(list, policy.name, (policy.buckets || []).join(', ') || '全部逻辑 Bucket', () => editToken(policy));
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
    renderTokens(await request('token-settings'));
  }
  function editToken(policy) {
    originalName = policy?.name ?? null;
    if (!policy) clearSelection('ss-token-list');
    el('ss-token-form').hidden = false;
    el('ss-token-heading').textContent = policy ? '编辑 Token' : '新增 Token';
    el('ss-name').value = originalName || '';
    el('ss-secret').value = '';
    el('ss-secret').required = !policy;
    el('ss-secret-hint').textContent = policy ? '留空沿用当前密钥，填写新值即轮换' : '保存前请复制密钥，之后仅显示名称';
    el('ss-prefixes').value = (policy?.prefixes || []).join('\n');
    check('ss-scopes', policy?.scopes);
    check('ss-buckets', policy?.buckets);
    el('ss-token-delete').hidden = !policy;
    el('ss-name').focus();
  }
  tokenTab.onclick = () => run(() => { tab('ss-tokens'); return readTokens(); });
  el('ss-token-read').onclick = () => run(readTokens);
  el('ss-token-new').onclick = () => editToken(null);
  el('ss-generate').onclick = () => {
    const bytes = crypto.getRandomValues(new Uint8Array(32));
    el('ss-secret').value = Array.from(bytes, b => b.toString(16).padStart(2,'0')).join('');
    message('已生成密钥，请在保存前复制到调用方的密钥配置。');
  };
  el('ss-copy').onclick = () => run(async () => {
    const secret = el('ss-secret').value;
    if (!secret) throw new Error('请先生成或填写新密钥。');
    await navigator.clipboard.writeText(secret);
    return '密钥已复制。';
  });
  async function saveToken(action, policy) {
    const result = await request('token-settings', {action, policy, original_name:originalName || '', revision:tokens.revision, secret: action === 'delete' ? '' : el('ss-secret').value});
    renderTokens(result);
    return '已更新直传 API 权限。';
  }
  el('ss-token-form').onsubmit = event => {
    event.preventDefault();
    const policy = {name:el('ss-name').value.trim(), scopes:values('ss-scopes'), buckets:values('ss-buckets'), prefixes:lines(el('ss-prefixes').value)};
    run(() => saveToken(originalName === null ? 'create' : 'update',policy));
  };
  el('ss-token-delete').onclick = () => {
    if (confirm('删除 Token “' + originalName + '”？使用它的后续 API 请求将失效。')) run(() => saveToken('delete'));
  };
})();
