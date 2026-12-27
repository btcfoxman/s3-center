(function () {
  'use strict';

  function csrfToken() {
    const match = /(?:^|; )s3orch_csrf=([^;]*)/.exec(document.cookie);
    return match ? match[1] : '';
  }

  function fetchJSON(url, options) {
    return fetch(url, options).then(function (response) {
      return response.json().catch(function () { return {}; }).then(function (body) {
        if (!response.ok) {
          const error = new Error(body.error || ('HTTP ' + response.status));
          error.status = response.status;
          throw error;
        }
        return body;
      });
    });
  }

  function postJSON(url, payload) {
    return fetchJSON(url, {
      method: 'POST',
      headers: {'Content-Type': 'application/json', 'X-CSRF-Token': csrfToken()},
      body: JSON.stringify(payload)
    });
  }

  const dialog = document.getElementById('account-dialog');
  const openButton = document.getElementById('account-add-btn');
  const cancelButton = document.getElementById('account-cancel');
  const manualForm = document.getElementById('account-form');
  let pollTimer = 0;
  const provider=document.getElementById('cloud-provider');
  function configureCloud(){
    const cloud=provider.value!=='cloudflare_r2';
    dialog.querySelectorAll('[data-cloud]').forEach(n=>{n.hidden=!cloud});
    dialog.querySelectorAll('[data-r2]').forEach(n=>{n.hidden=cloud});
    manualForm.elements.region.required=cloud;
    const badge=dialog.querySelector('.oauth-identity-mark');
    if(badge)badge.textContent=cloud?(provider.value==='aliyun_oss'?'OSS':'COS'):'CF';
  }
  function cloudFields(form){
    if(provider.value==='cloudflare_r2')return {};
    return {custom_domain:form.elements.custom_domain.value.trim(),quota_bytes:Number(form.elements.quota.value)*1073741824};
  }
  if(provider){
    configureCloud();
    provider.onchange=()=>{manualForm.reset();resetOAuthFlow();configureCloud()};
  }

  function selectTab(panelID) {
    if (!dialog) return;
    dialog.querySelectorAll('.onboarding-tab').forEach(function (tab) {
      const selected = tab.dataset.panel === panelID;
      tab.classList.toggle('active', selected);
      tab.setAttribute('aria-selected', selected ? 'true' : 'false');
    });
    dialog.querySelectorAll('.onboarding-panel').forEach(function (panel) {
      panel.classList.toggle('active', panel.id === panelID);
    });
    dialog.scrollTop = 0;
  }

  if (dialog) {
    dialog.querySelectorAll('.onboarding-tab').forEach(function (tab) {
      tab.addEventListener('click', function () { selectTab(tab.dataset.panel); });
    });
  }

  if (openButton && dialog) {
    openButton.addEventListener('click', function () {
      provider.disabled=false;configureCloud();resetOAuthFlow();
      if (dialog.dataset.oauthEnabled === 'true') selectTab('oauth-panel');
      dialog.showModal();
      dialog.scrollTop = 0;
    });
  }
  if (cancelButton && dialog) {
    cancelButton.addEventListener('click', function () {
      window.clearTimeout(pollTimer);
      dialog.close();
    });
  }

  if (manualForm) {
    const submitButton = document.getElementById('account-submit');
    const status = document.getElementById('account-add-status');
    const warning = document.getElementById('warning-percent');
    const warningOutput = document.getElementById('warning-output');
    warning.addEventListener('input', function () { warningOutput.textContent = warning.value + '%'; });

    manualForm.addEventListener('submit', function (event) {
      event.preventDefault();
      const values = new FormData(manualForm);
      submitButton.disabled = true;
      setStatus(status, 'checking', '正在通过指定出口验证 Bucket…');
      postJSON('api/r2-accounts', {
        ...cloudFields(manualForm),provider:provider.value,region:values.get('region'),name: values.get('name'), account_label: values.get('account_label'),
        account_id: values.get('account_id'), jurisdiction: values.get('jurisdiction'),
        bucket: values.get('bucket'), access_key_id: values.get('access_key_id'),
        secret_access_key: values.get('secret_access_key'), proxy_url: values.get('proxy_url'),
        cors_token: values.get('cors_token'), warning_percent: Number(values.get('warning_percent'))
      }).then(function () {
        setStatus(status, 'success', '验证通过，账号已加入调度。正在刷新额度视图…');
        manualForm.reset();
        setTimeout(function () { location.reload(); }, 700);
      }).catch(function (error) {
        setStatus(status, 'error', error.message);
      }).finally(function () { submitButton.disabled = false; });
    });
  }

  const oauthStartForm = document.getElementById('oauth-start-form');
  const oauthCompleteForm = document.getElementById('oauth-complete-form');
  const oauthSessionBox = document.getElementById('oauth-session');
  const oauthStatus = document.getElementById('oauth-status');
  const oauthStartButton = document.getElementById('oauth-start');
  const oauthLaunchButton = document.getElementById('oauth-launch');
  const oauthProfileID = document.getElementById('oauth-profile-id');
  const oauthSessionState = document.getElementById('oauth-session-state');
  const oauthRouteLabel = document.getElementById('oauth-route-label');
  const oauthExistingAccount = document.getElementById('oauth-existing-account');
  const oauthIdentityLabel = document.getElementById('oauth-identity-label');
  const oauthProxyURL = document.getElementById('oauth-proxy-url');
  const oauthAccount = document.getElementById('oauth-account');
  const oauthBucket = document.getElementById('oauth-bucket');
  const oauthWarning = document.getElementById('oauth-warning-percent');
  const oauthWarningOutput = document.getElementById('oauth-warning-output');
  const oauthCompleteButton = document.getElementById('oauth-complete');
  const ossMode = document.getElementById('oss-mode');
  const ossModeRow = document.getElementById('oss-mode-row');
  const keyNote = document.getElementById('oauth-key-note');
  let connectedBuckets = [];
  function describeKeyMode() {
    if (provider.value === 'cloudflare_r2') {
      const existing = connectedBuckets.includes(oauthBucket.value);
      keyNote.querySelector('b').textContent = existing ? '保留原桶密钥' : '每个桶使用独立密钥';
      keyNote.querySelector('span').textContent = '加密保存账号级 R2 管理令牌，用于跨域设置。该权限也允许管理本账号所有桶和对象。引导令牌将在成功后撤销。';
      oauthCompleteButton.textContent = existing ? '确认管理授权' : '授权并接入新桶';
      return;
    }
    const saving = !ossModeRow.hidden && ossMode.value === 'existing';
    const choose = !ossModeRow.hidden && !ossMode.value;
    keyNote.querySelector('b').textContent = choose ? '按密钥权限选择' : saving ? '加密保存已有密钥' : '创建桶级身份';
    keyNote.querySelector('span').textContent = choose
      ? '只有 OSS 权限时请选择已有密钥。创建新身份需要管理 RAM 用户、策略和密钥的权限。'
      : saving
        ? '仅接入所选桶。密钥自身的云端权限不会缩小，请使用仅授权目标桶的 RAM 用户长期密钥。接入后请保留该密钥。'
        : 'OSS / COS 仅用于引导的长期密钥请在完成或放弃后撤销。';
    oauthCompleteButton.textContent = choose ? '确认接入' : saving ? '保存密钥并接入' : '创建桶级凭据并接入';
  }
  function offerOSSKey(enabled) {
    ossModeRow.hidden = !enabled;
    ossMode.disabled = !enabled;
    ossMode.required = enabled;
    ossMode.value = '';
    describeKeyMode();
  }
  if (ossMode) ossMode.addEventListener('change', describeKeyMode);
  let oauthSessionID = '';
  let connectorURL = '';
  let discoveredAccounts = [];

  if (oauthWarning) oauthWarning.addEventListener('input', function () { oauthWarningOutput.textContent = oauthWarning.value + '%'; });
  if (oauthLaunchButton) {
    oauthLaunchButton.addEventListener('click', function () {
      if (!connectorURL) return;
      window.location.href = connectorURL;
      setStatus(oauthStatus, 'checking', '已请求启动 Connector，等待专用 Chrome 出口验证…');
      schedulePoll(700);
    });
  }
  if (oauthAccount) oauthAccount.addEventListener('change', renderBuckets);

  if (oauthStartForm) {
    oauthStartForm.addEventListener('submit', function (event) {
      event.preventDefault();
      oauthStartButton.disabled = true;
      setStatus(oauthStatus, 'checking', '正在创建一次性登录通道…');
      postJSON('api/cloudflare-onboarding/start', {
        provider:provider.value,account_id: oauthExistingAccount.value,
        identity_label: oauthIdentityLabel.value,
        proxy_url: oauthProxyURL.disabled ? '' : oauthProxyURL.value
      }).then(function (body) {
        oauthSessionID = body.session.id;
        connectorURL = body.connector_url;
        oauthProfileID.textContent = body.session.profile_id;
        oauthSessionBox.hidden = false;
        oauthLaunchButton.disabled = false;
        oauthSessionState.textContent = '通道已创建';
        oauthRouteLabel.textContent = body.session.proxy + ' → 官方授权';
        setStatus(oauthStatus, 'success', '通道有效期至 ' + new Date(body.session.expires_at).toLocaleTimeString() + '。点击上方按钮启动原生隔离浏览器与云平台官方页面。');
        oauthSessionBox.scrollIntoView({behavior: 'smooth', block: 'nearest'});
        schedulePoll(1200);
      }).catch(function (error) {
        setStatus(oauthStatus, 'error', error.message);
      }).finally(function () { oauthStartButton.disabled = false; });
    });
  }

  if (oauthCompleteForm) {
    oauthCompleteForm.addEventListener('submit', function (event) {
      event.preventDefault();
      const sessionID = oauthSessionID;
      if (!sessionID || oauthCompleteButton.disabled) return;
      const storeKey = provider.value === 'aliyun_oss' && !ossModeRow.hidden && ossMode.value === 'existing';
      if (storeKey && !confirm('确认将导入的 RAM 用户长期密钥加密保存在 S3 Center，用于桶「' + oauthBucket.value + '」？云端权限保持不变。请勿使用主账号或高权限引导密钥。')) return;
      ossMode.disabled = true;
      oauthCompleteButton.disabled = true;
      oauthAccount.disabled = true;
      oauthBucket.disabled = true;
      setStatus(oauthStatus, 'checking', provider.value === 'cloudflare_r2' ? '正在验证 R2 管理授权并同步共享 CORS 规则…' : storeKey ? '正在验证 OSS 密钥并同步共享 CORS 规则…' : '正在创建桶级凭据并同步共享 CORS 规则…');
      postJSON('api/cloudflare-onboarding/complete', {
        ...(storeKey ? {store_oss_key:true} : {}),
        ...cloudFields(oauthCompleteForm),session_id: sessionID, account_id: oauthAccount.value, bucket: oauthBucket.value,
        backend_name: document.getElementById('oauth-backend-name').value,
        warning_percent: Number(oauthWarning.value)
      }).then(function (body) {
        if (sessionID !== oauthSessionID) return;
        if (body.ok !== true) throw new Error('接入结果尚未确认。');
        showCompleted(body.warning);
      }).catch(function (error) {
        if (sessionID !== oauthSessionID) return;
        setStatus(oauthStatus, 'checking', '正在核对本次接入结果…');
        pollOAuth(true, error.status ? error.message : '');
      });
    });
  }

  document.querySelectorAll('.cf-oauth-reauthorize').forEach(function (button) {
    button.addEventListener('click', function () {
      if (!dialog || !oauthStartForm) return;
      resetOAuthFlow();
      connectedBuckets = (button.dataset.connectedBuckets || '').split(' ').filter(Boolean);
      oauthExistingAccount.value = button.dataset.accountId || '';
      provider.value=oauthExistingAccount.value.startsWith('oss-')?'aliyun_oss':oauthExistingAccount.value.startsWith('cos-')?'tencent_cos':'cloudflare_r2';
      provider.disabled=true;configureCloud();
      oauthIdentityLabel.value = button.dataset.accountLabel || 'Cloudflare R2 identity';
      oauthProxyURL.value = '';
      oauthProxyURL.disabled = true;
      oauthProxyURL.placeholder = '沿用账号已加密保存的代理；如需修改请先使用卡片上的代理设置';
      oauthStartButton.textContent = connectedBuckets.length ? '使用原 Profile 授权' : '重新登录 / 添加 Bucket';
      selectTab('oauth-panel');
      dialog.showModal();
      dialog.scrollTop = 0;
      setStatus(oauthStatus, '', connectedBuckets.length ? '沿用此账号的 Profile 和代理。补授权请选择已接入的桶。' : '将沿用该账号绑定的隔离 Profile 与代理出口。');
    });
  });

  function resetOAuthFlow() {
    window.clearTimeout(pollTimer);
    oauthSessionID = '';
    connectorURL = '';
    discoveredAccounts = [];
    if (!oauthStartForm) return;
    oauthStartForm.reset();oauthCompleteForm.reset();
    offerOSSKey(false);
    connectedBuckets = [];
    oauthExistingAccount.value = '';
    oauthProxyURL.disabled = false;
    oauthProxyURL.placeholder = 'http://user:pass@203.0.113.10:8080';
    oauthStartButton.textContent = '创建隔离登录';
    oauthSessionBox.hidden = true;
    oauthCompleteForm.hidden = true;
    oauthAccount.disabled = false;
    oauthBucket.disabled = false;
    oauthLaunchButton.disabled = false;
    oauthProfileID.textContent = '';
    setStatus(oauthStatus, '', '');
  }

  function schedulePoll(delay) {
    window.clearTimeout(pollTimer);
    if (oauthSessionID) pollTimer = window.setTimeout(pollOAuth, delay);
  }

  function showCompleted(warning) {
    const message = warning
      ? 'Bucket 已接入。'+warning
      : '账号已同步，所选 Bucket 已接入，引导会话已清除。正在刷新…';
    setStatus(oauthStatus, warning ? 'error' : 'success', message);
    window.clearTimeout(pollTimer);
    pollTimer = window.setTimeout(function () { location.reload(); }, warning ? 5000 : 850);
  }

  function pollOAuth(recovering, submitError, retries = 0) {
    const sessionID = oauthSessionID;
    fetchJSON('api/cloudflare-onboarding/status?id=' + encodeURIComponent(sessionID), {cache: 'no-store'})
      .then(function (body) {
        if (sessionID !== oauthSessionID) return;
        if (!body.session) throw new Error('请刷新管理页并确认登录状态。');
        if (body.session.status === 'complete') return showCompleted(body.session.error);
        if (recovering && body.session.status === 'authorized') {
          oauthAccount.disabled = false;
          oauthBucket.disabled = false;
          ossMode.disabled = ossModeRow.hidden;
          oauthCompleteButton.disabled = false;
          setStatus(oauthStatus, 'error', body.session.error || submitError || '服务端尚未完成接入，可以重试。');
          return;
        }
        if (recovering && body.session.status === 'provisioning') {
          setStatus(oauthStatus, 'checking', '服务端正在处理本次接入，正在等待确认…');
          pollTimer = window.setTimeout(() => pollOAuth(true, submitError), 1400);
          return;
        }
        updateOAuthState(body.session);
        if (!['authorized', 'complete', 'error'].includes(body.session.status)) schedulePoll(1400);
      }).catch(function (error) {
        if (sessionID !== oauthSessionID) return;
        if (recovering && error instanceof TypeError && retries < 4) {
          setStatus(oauthStatus, 'checking', '网络中断，正在重新查询接入结果…');
          pollTimer = window.setTimeout(() => pollOAuth(true, submitError, retries + 1), 2000);
          return;
        }
        const message = error.status === 410 ? '登录通道已过期，请重新创建隔离登录。'
          : recovering && error instanceof TypeError ? '暂时无法确认结果。网络恢复后请刷新管理页，查看该桶的同步状态。'
          : error.message;
        setStatus(oauthStatus, 'error', message);
      });
  }

  function updateOAuthState(session) {
    const labels = {
      waiting_connector: '等待 Connector', opening_browser: '启动浏览器', waiting_authorization: '等待引导 Token',
      discovering: '验证并发现资源', authorized: '引导完成', provisioning: '创建凭据', complete: '接入完成', error: '发生错误'
    };
    oauthSessionState.textContent = labels[session.status] || session.status;
    if (session.exit_ip) oauthRouteLabel.textContent = session.proxy + ' · EXIT ' + session.exit_ip + ' → 官方授权';
    if (session.status === 'error') {
      setStatus(oauthStatus, 'error', session.error || '授权失败，请重试。');
      return;
    }
    if (session.status === 'waiting_authorization') setStatus(oauthStatus, 'checking', session.error || '专用 Chrome 出口验证成功。请在云官网登录，按照本机控制页提示导入引导凭据。');
    if (session.status === 'discovering') setStatus(oauthStatus, 'checking', '正在经同一代理验证引导 Token，并读取账号与 Bucket…');
    if (session.status === 'authorized') {
      offerOSSKey(provider.value === 'aliyun_oss' && session.can_store_oss_key === true);
      discoveredAccounts = session.accounts || [];
      renderAccounts();
      oauthCompleteForm.hidden = false;
      oauthLaunchButton.disabled = true;
      setStatus(oauthStatus, 'success', connectedBuckets.length ? '选择已接入的桶即可补充账号授权。选择新桶会创建独立桶密钥。' : '发现完成。请选择要接入的 Bucket。');
      oauthCompleteForm.scrollIntoView({behavior: 'smooth', block: 'nearest'});
    }
  }

  function renderAccounts() {
    oauthAccount.replaceChildren();
    discoveredAccounts.forEach(function (account) {
      const option = document.createElement('option');
      option.value = account.id;
      option.textContent = account.name + ' · ' + account.id.slice(0, 8);
      option.disabled = !account.buckets || account.buckets.length === 0;
      oauthAccount.appendChild(option);
    });
    renderBuckets();
  }

  function renderBuckets() {
    oauthBucket.replaceChildren();
    const account = discoveredAccounts.find(function (item) { return item.id === oauthAccount.value; });
    (account && account.buckets || []).forEach(function (bucket) {
      const option = document.createElement('option');
      option.value = bucket.name;
      const existing = connectedBuckets.includes(bucket.name);
      option.textContent = bucket.name + ' · ' + (bucket.location || bucket.jurisdiction || 'default') + (existing ? ' · 已接入' : '');
      oauthBucket.appendChild(option);
    });
    const firstConnected = [...oauthBucket.options].find(option => connectedBuckets.includes(option.value));
    if (firstConnected) oauthBucket.value = firstConnected.value;
    describeKeyMode();
    oauthCompleteButton.disabled = oauthBucket.options.length === 0;
  }
  if (oauthBucket) oauthBucket.addEventListener('change', describeKeyMode);

  function setStatus(element, state, message) {
    if (!element) return;
    element.className = 'account-add-status' + (state ? ' ' + state : '');
    element.textContent = message;
  }

  const accountStateDialog = document.getElementById('account-state-dialog');
  const accountStateForm = document.getElementById('account-state-form');
  const accountStateID = document.getElementById('account-state-id');
  const accountStatePaused = document.getElementById('account-state-paused');
  const accountStateLabel = document.getElementById('account-state-label');
  const accountStateTitle = document.getElementById('account-state-title');
  const accountStateDescription = document.getElementById('account-state-description');
  const accountStateStatus = document.getElementById('account-state-status');
  const accountStateSubmit = document.getElementById('account-state-submit');
  const accountStateCancel = document.getElementById('account-state-cancel');

  if (accountStateDialog && accountStateForm) {
    document.querySelectorAll('.cf-account-state').forEach(function (button) {
      button.addEventListener('click', function () {
        const shouldPause = button.dataset.paused !== 'true';
        accountStateID.value = button.dataset.accountId || '';
        accountStatePaused.value = shouldPause ? 'true' : 'false';
        accountStateLabel.textContent = button.dataset.accountLabel || button.dataset.accountId || '';
        accountStateTitle.textContent = shouldPause ? '暂停账号写入' : '恢复账号写入';
        accountStateDescription.textContent = shouldPause
          ? '该账号下的全部 Bucket 将立即退出新对象调度。'
          : '该账号下的全部 Bucket 将重新进入新对象调度。';
        const impact = accountStateDialog.querySelectorAll('.account-state-impact div');
        const messages = shouldPause ? [
          ['停止', '新建直传、S3 写入与自动副本目标'],
          ['保留', '已有对象读取、签名、列举和上游删除'],
          ['注意', '已签发的 上游临时 URL 会持续到原过期时间，无法提前撤销']
        ] : [
          ['恢复', '新的上传请求可以再次选择该账号'],
          ['不迁移', '已有对象保持原位置，不会触发自动搬运'],
          ['校验', '实际分配仍受健康状态、安全容量与路由策略约束']
        ];
        impact.forEach(function (row, index) {
          row.querySelector('b').textContent = messages[index][0];
          row.querySelector('span').textContent = messages[index][1];
        });
        accountStateSubmit.textContent = shouldPause ? '确认暂停' : '恢复写入';
        accountStateSubmit.classList.toggle('btn-danger', shouldPause);
        accountStateSubmit.classList.toggle('btn-primary', !shouldPause);
        accountStateDialog.classList.toggle('resume-mode', !shouldPause);
        accountStateSubmit.disabled = false;
        setStatus(accountStateStatus, '', '');
        accountStateDialog.showModal();
      });
    });

    accountStateCancel.addEventListener('click', function () { accountStateDialog.close(); });
    accountStateForm.addEventListener('submit', function (event) {
      event.preventDefault();
      const shouldPause = accountStatePaused.value === 'true';
      accountStateSubmit.disabled = true;
      setStatus(accountStateStatus, 'checking', shouldPause ? '正在停止该账号的新对象分配…' : '正在恢复该账号的新对象分配…');
      postJSON('api/r2-account-state', {account_id: accountStateID.value, paused: shouldPause})
        .then(function (body) {
          const count = Array.isArray(body.accounts) ? body.accounts.length : 0;
          setStatus(accountStateStatus, 'success', (shouldPause ? '已暂停 ' : '已恢复 ') + count + ' 个 Backend，状态已持久化。');
          setTimeout(function () { location.reload(); }, 700);
        }).catch(function (error) {
          setStatus(accountStateStatus, 'error', error.message);
          accountStateSubmit.disabled = false;
        });
    });
  }

  const proxyDialog = document.getElementById('proxy-dialog');
  const proxyForm = document.getElementById('proxy-form');
  if (!proxyDialog || !proxyForm) return;
  const proxyAccountID = document.getElementById('proxy-account-id');
  const proxyAccountLabel = document.getElementById('proxy-account-label');
  const proxyCurrentValue = document.getElementById('proxy-current-value');
  const proxyURL = document.getElementById('proxy-url');
  const proxyStatus = document.getElementById('proxy-status');
  const proxySubmit = document.getElementById('proxy-submit');
  const proxyCancel = document.getElementById('proxy-cancel');

  document.querySelectorAll('.cf-proxy-edit').forEach(function (button) {
    button.addEventListener('click', function () {
      proxyAccountID.value = button.dataset.accountId || '';
      proxyAccountLabel.textContent = button.dataset.accountLabel || button.dataset.accountId || '';
      proxyCurrentValue.textContent = button.dataset.currentProxy || '直连';
      proxyURL.value = '';
      setStatus(proxyStatus, '', '');
      proxySubmit.disabled = false;
      proxySubmit.textContent = '验证并应用';
      proxyDialog.showModal();
      proxyURL.focus();
    });
  });
  proxyCancel.addEventListener('click', function () { proxyDialog.close(); });
  proxyURL.addEventListener('input', function () { proxySubmit.textContent = proxyURL.value.trim() ? '验证并应用' : '恢复服务器直连'; });
  proxyForm.addEventListener('submit', function (event) {
    event.preventDefault();
    proxySubmit.disabled = true;
    setStatus(proxyStatus, 'checking', '正在经由新出口验证该账号下全部 Bucket…');
    postJSON('api/r2-account-proxy', {account_id: proxyAccountID.value, proxy_url: proxyURL.value})
      .then(function (body) {
        const count = Array.isArray(body.accounts) ? body.accounts.length : 0;
        setStatus(proxyStatus, 'success', '验证通过，已热切换 ' + count + ' 个 Backend。浏览器接入账号会使用新的隔离 Profile。');
        setTimeout(function () { location.reload(); }, 900);
      }).catch(function (error) {
        setStatus(proxyStatus, 'error', error.message);
        proxySubmit.disabled = false;
      });
  });
})();
