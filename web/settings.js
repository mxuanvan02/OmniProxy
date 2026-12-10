'use strict';

// State — Settings tab
let promptRules = [];

  // Settings
  async function loadSettings() {
    const res = await api('/settings');
    const d = await res.json();
    $('requireApiKey').checked = d.requireApiKey;
    $('allowOverUsage').checked = d.allowOverUsage || false;
    $('promptCacheFamilyAware').checked = d.promptCacheFamilyAware || false;
    await Promise.all([loadThinkingConfig(), loadEndpointConfig(), loadProxyConfig(), loadPromptFilter(), loadApiKeys(), loadAntigravityIntegration()]);
    refreshCustomSelects();
  }
  async function loadThinkingConfig() {
    const res = await api('/thinking');
    const d = await res.json();
    $('thinkingSuffix').value = d.suffix || '-thinking';
    $('openaiThinkingFormat').value = d.openaiFormat || 'reasoning_content';
    $('claudeThinkingFormat').value = d.claudeFormat || 'thinking';
  }
  async function saveThinkingConfig() {
    const res = await api('/thinking', {
      method: 'POST', body: JSON.stringify({
        suffix: $('thinkingSuffix').value || '-thinking',
        openaiFormat: $('openaiThinkingFormat').value,
        claudeFormat: $('claudeThinkingFormat').value
      })
    });
    const d = await res.json();
    if (d.success) toast(t('settings.thinkingSaved'), 'success');
    else toast(t('common.saveFailed') + ': ' + (d.error || ''), 'error');
  }
  async function loadEndpointConfig() {
    const res = await api('/endpoint');
    const d = await res.json();
    $('preferredEndpoint').value = d.preferredEndpoint || 'auto';
    $('endpointFallback').checked = d.endpointFallback !== false;
  }
  async function saveEndpointConfig() {
    const res = await api('/endpoint', {
      method: 'POST', body: JSON.stringify({
        preferredEndpoint: $('preferredEndpoint').value,
        endpointFallback: $('endpointFallback').checked
      })
    });
    const d = await res.json();
    if (d.success) toast(t('settings.endpointSaved'), 'success');
    else toast(t('common.saveFailed') + ': ' + (d.error || ''), 'error');
  }
  async function loadProxyConfig() {
    const res = await api('/proxy');
    const d = await res.json();
    const url = d.proxyURL || '';
    if (!url) {
      $('proxyType').value = 'none';
      $('proxyFields').classList.add('hidden');
      return;
    }
    try {
      const u = new URL(url);
      const scheme = u.protocol.replace(':', '');
      $('proxyType').value = scheme.startsWith('socks5') ? 'socks5' : 'http';
      $('proxyHost').value = u.hostname;
      $('proxyPort').value = u.port;
      $('proxyUsername').value = decodeURIComponent(u.username);
      $('proxyPassword').value = decodeURIComponent(u.password);
      $('proxyFields').classList.remove('hidden');
    } catch (e) {
      $('proxyType').value = 'none';
      $('proxyFields').classList.add('hidden');
    }
  }
  function onProxyTypeChange() {
    const type = $('proxyType').value;
    $('proxyFields').classList.toggle('hidden', type === 'none');
  }
  async function saveProxyConfig() {
    const type = $('proxyType').value;
    let url = '';
    if (type !== 'none') {
      const host = $('proxyHost').value.trim();
      const port = $('proxyPort').value.trim();
      if (!host || !port) { toast(t('settings.proxyHostRequired'), 'warning'); return; }
      const u = $('proxyUsername').value.trim();
      const p = $('proxyPassword').value.trim();
      const auth = u ? (p ? encodeURIComponent(u) + ':' + encodeURIComponent(p) + '@' : encodeURIComponent(u) + '@') : '';
      url = type + '://' + auth + host + ':' + port;
    }
    const res = await api('/proxy', { method: 'POST', body: JSON.stringify({ proxyURL: url }) });
    const d = await res.json();
    if (d.success) toast(t('settings.proxySaved'), 'success');
    else toast(t('common.saveFailed') + ': ' + (d.error || ''), 'error');
  }
  async function saveRequireApiKey() {
    try {
      const requireApiKey = $('requireApiKey').checked;
      if (requireApiKey) {
        const hasEnabledKey = Array.isArray(apiKeysCache) && apiKeysCache.some(k => k && k.enabled);
        if (!hasEnabledKey) {
          if (!confirm(t('apiKeys.requireWithoutEnabledKeyWarning'))) {
            $('requireApiKey').checked = false;
            return;
          }
        }
      }
      const res = await api('/settings', { method: 'POST', body: JSON.stringify({ requireApiKey }) });
      const d = await res.json().catch(() => ({}));
      if (!res.ok || d.success === false) throw new Error(d.error || t('common.saveFailed'));
      toast(t('detail.saved'), 'success');
    } catch (e) {
      toast((e && e.message) || t('common.saveFailed'), 'error');
    }
  }
  async function saveOverUsageConfig() {
    const allowOverUsage = $('allowOverUsage').checked;
    await api('/settings', { method: 'POST', body: JSON.stringify({ allowOverUsage }) });
    toast(t('settings.overUsageSaved'), 'success');
  }
  async function savePromptCacheConfig() {
    const promptCacheFamilyAware = $('promptCacheFamilyAware').checked;
    const res = await api('/settings', { method: 'POST', body: JSON.stringify({ promptCacheFamilyAware }) });
    const d = await res.json().catch(() => ({}));
    if (!res.ok || d.success === false) {
      toast(t('common.saveFailed') + ': ' + (d.error || ''), 'error');
      return;
    }
    toast(t('settings.promptCacheSaved'), 'success');
  }
  async function changePassword() {
    const np = $('newPassword').value;
    if (!np) return toast(t('settings.passwordRequired'), 'warning');
    try {
      const res = await api('/settings', { method: 'POST', body: JSON.stringify({ password: np }) });
      const d = await res.json().catch(() => ({}));
      if (!res.ok || d.success === false) throw new Error(d.error || t('common.saveFailed'));
      await exchangePassword(np, localStorage.getItem('kiro_remember') === '1');
      toast(t('settings.passwordChanged'), 'success');
      $('newPassword').value = '';
    } catch (e) {
      toast((e && e.message) || t('common.saveFailed'), 'error');
    }
  }
  async function resetStats() {
    const ok = await confirmAction(t('settings.confirmReset'), {
      title: t('settings.statistics'),
      confirmText: t('settings.resetStats'),
      variant: 'danger'
    });
    if (!ok) return;
    try {
      const res = await api('/stats/reset', { method: 'POST' });
      if (!res.ok) throw new Error(t('common.failed'));
      loadStats();
      toastPrimary(t('settings.statsReset'));
    } catch (e) {
      toastError((e && e.message) || t('common.failed'));
    }
  }
  // Multi API Key management
  let apiKeysCache = [];
  let apiKeyEditingId = '';
  let apiKeyModalSubmitting = false;
  let apiKeysLoadError = false;

  async function loadApiKeys() {
    try {
      const res = await api('/api-keys');
      if (!res.ok) throw new Error('http ' + res.status);
      const d = await res.json();
      apiKeysCache = Array.isArray(d.apiKeys) ? d.apiKeys : [];
      apiKeysLoadError = false;
    } catch (e) {
      apiKeysLoadError = true;
      toastError(t('apiKeys.loadFailed'));
    }
    const list = $('apiKeysList');
    if (list) renderApiKeys();
  }

  function formatNumber(n) {
    if (n == null || isNaN(n)) return '0';
    if (Math.abs(n) >= 1 && Math.floor(n) === n) return Number(n).toLocaleString('en-US');
    return Number(n).toLocaleString('en-US', { maximumFractionDigits: 4 });
  }

  function usageBar(used, limit) {
    if (!limit || limit <= 0) return '';
    const ratio = Math.max(0, Math.min(1, used / limit));
    const pct = (ratio * 100).toFixed(1);
    let color = '#3b82f6';
    if (ratio >= 0.95) color = '#ef4444';
    else if (ratio >= 0.8) color = '#f59e0b';
    return '<div style="height:6px;background:rgba(127,127,127,0.2);border-radius:3px;overflow:hidden;margin-top:4px;">' +
      '<div style="height:100%;width:' + pct + '%;background:' + color + ';transition:width 0.3s;"></div>' +
      '</div>';
  }

  function usageLine(label, used, limit, options) {
    options = options || {};
    const fmt = options.fmt || formatNumber;
    if (!limit || limit <= 0) {
      return '<div class="text-xs muted-text">' + escapeHtml(label) + ': ' + escapeHtml(fmt(used)) + ' / ' + escapeHtml(t('apiKeys.unlimited')) + '</div>';
    }
    return '<div class="text-xs muted-text">' + escapeHtml(label) + ': ' + escapeHtml(fmt(used)) + ' / ' + escapeHtml(fmt(limit)) + '</div>' + usageBar(used, limit);
  }

  function renderApiKeys() {
    const list = $('apiKeysList');
    if (!list) return;
    if (apiKeysLoadError) {
      list.innerHTML = '<div class="text-xs" style="padding:0.5rem 0;color:#ef4444;">' + escapeHtml(t('apiKeys.loadFailed')) + '</div>';
      return;
    }
    if (!apiKeysCache.length) {
      list.innerHTML = '<div class="muted-text" style="padding:0.5rem 0;">' + escapeHtml(t('apiKeys.empty')) + '</div>';
      return;
    }
    const html = apiKeysCache.map(item => {
      const id = escapeAttr(item.id || '');
      const name = item.name ? escapeHtml(item.name) : '<span class="muted-text">' + escapeHtml(t('apiKeys.unnamed')) + '</span>';
      const masked = escapeHtml(item.keyMasked || '');
      const migrated = item.migrated
        ? '<span class="text-xs" style="background:rgba(59,130,246,0.15);color:#3b82f6;padding:1px 6px;border-radius:4px;">' + escapeHtml(t('apiKeys.migrated')) + '</span>'
        : '';
      const status = item.status || (item.enabled ? 'active' : 'disabled');
      const statusLabel = t('apiKeys.status.' + status);
      const statusColor = status === 'active' ? '#16a34a' : status === 'error' ? '#dc2626' : '#b45309';
      const statusBadge = '<span class="text-xs" style="background:' + statusColor + '1f;color:' + statusColor + ';padding:1px 6px;border-radius:4px;">' + escapeHtml(statusLabel) + '</span>';
      const issue = item.issue
        ? '<div class="text-xs" style="color:#dc2626;overflow-wrap:anywhere;">' + escapeHtml(item.issue) + (item.lastErrorAt ? ' <span class="muted-text">(' + escapeHtml(new Date(item.lastErrorAt * 1000).toLocaleString()) + ')</span>' : '') + '</div>'
        : '';
      const tokensLine = usageLine(t('apiKeys.tokens'), item.tokensUsed || 0, item.tokenLimit || 0);
      const creditsLine = usageLine(t('apiKeys.credits'), item.creditsUsed || 0, item.creditLimit || 0);
      const requestsLine = '<div class="text-xs muted-text">' + escapeHtml(t('apiKeys.requests')) + ': ' + escapeHtml(formatNumber(item.requestsCount || 0)) + '</div>';
      return '<div class="card" data-apikey-id="' + id + '" style="margin-top:0.5rem;padding:0.75rem;">' +
        '<div class="flex items-center gap-2" style="flex-wrap:wrap;justify-content:space-between;">' +
          '<div class="flex items-center gap-2" style="flex-wrap:wrap;">' +
            '<span class="font-semibold">' + name + '</span>' +
            migrated +
            statusBadge +
            '<span class="text-xs muted-text font-mono">' + masked + '</span>' +
          '</div>' +
          '<div class="flex items-center gap-2">' +
            '<label class="switch" title="' + escapeAttr(item.enabled ? t('accounts.disable') : t('accounts.enable')) + '">' +
              '<input type="checkbox" data-apikey-action="toggle" data-id="' + id + '"' + (item.enabled ? ' checked' : '') + ' />' +
              '<span class="slider"></span>' +
            '</label>' +
            '<button class="btn btn-outline btn-sm" type="button" data-apikey-action="edit" data-id="' + id + '">' + escapeHtml(t('apiKeys.actionEdit')) + '</button>' +
            '<button class="btn btn-outline btn-sm" type="button" data-apikey-action="reset" data-id="' + id + '">' + escapeHtml(t('apiKeys.actionReset')) + '</button>' +
            '<button class="btn btn-danger btn-sm" type="button" data-apikey-action="delete" data-id="' + id + '">' + escapeHtml(t('apiKeys.actionDelete')) + '</button>' +
          '</div>' +
        '</div>' +
        '<div style="margin-top:0.5rem;display:grid;gap:0.35rem;">' +
          tokensLine +
          creditsLine +
          requestsLine +
          issue +
        '</div>' +
      '</div>';
    }).join('');
    list.innerHTML = html;
  }

  function openApiKeyModal(entry) {
    apiKeyEditingId = entry ? (entry.id || '') : '';
    const titleEl = $('apiKeyModalTitle');
    titleEl.textContent = t(apiKeyEditingId ? 'apiKeys.modalTitleEdit' : 'apiKeys.modalTitleCreate');
    $('apiKeyForm_name').value = entry ? (entry.name || '') : '';
    const keyEl = $('apiKeyForm_key');
    if (apiKeyEditingId) {
      keyEl.value = entry.keyMasked || '';
      keyEl.readOnly = true;
    } else {
      keyEl.value = '';
      keyEl.readOnly = false;
    }
    $('apiKeyForm_enabled').checked = entry ? !!entry.enabled : true;
    $('apiKeyForm_tokenLimit').value = entry ? String(entry.tokenLimit || 0) : '0';
    $('apiKeyForm_creditLimit').value = entry ? String(entry.creditLimit || 0) : '0';
    apiKeyModalSubmitting = false;
    $('apiKeyModalSaveBtn').disabled = false;
    openDialog('apiKeyModal');
  }

  function closeApiKeyModal() {
    closeDialog('apiKeyModal');
    apiKeyEditingId = '';
    apiKeyModalSubmitting = false;
    $('apiKeyModalSaveBtn').disabled = false;
  }

  async function submitApiKeyModal() {
    if (apiKeyModalSubmitting) return;
    apiKeyModalSubmitting = true;
    const saveBtn = $('apiKeyModalSaveBtn');
    saveBtn.disabled = true;
    try {
      const name = $('apiKeyForm_name').value.trim();
      const enabled = $('apiKeyForm_enabled').checked;
      const tokenLimit = parseInt($('apiKeyForm_tokenLimit').value, 10);
      const creditLimit = parseFloat($('apiKeyForm_creditLimit').value);
      const payload = {
        name: name,
        enabled: enabled,
        tokenLimit: isNaN(tokenLimit) || tokenLimit < 0 ? 0 : tokenLimit,
        creditLimit: isNaN(creditLimit) || creditLimit < 0 ? 0 : creditLimit
      };
      let res, d;
      if (apiKeyEditingId) {
        res = await api('/api-keys/' + encodeURIComponent(apiKeyEditingId), { method: 'PUT', body: JSON.stringify(payload) });
        d = await res.json().catch(() => ({}));
        if (!res.ok || d.success === false) throw new Error(d.error || t('common.saveFailed'));
        toast(t('apiKeys.updated'), 'success');
        closeApiKeyModal();
        await loadApiKeys();
      } else {
        const keyVal = $('apiKeyForm_key').value.trim();
        if (keyVal) payload.key = keyVal;
        res = await api('/api-keys', { method: 'POST', body: JSON.stringify(payload) });
        d = await res.json().catch(() => ({}));
        if (!res.ok || d.success === false) throw new Error(d.error || t('common.saveFailed'));
        toast(t('apiKeys.created'), 'success');
        closeApiKeyModal();
        await loadApiKeys();
        if (d.key) showNewApiKey(d.key);
      }
    } catch (e) {
      toast((e && e.message) || t('common.saveFailed'), 'error');
      apiKeyModalSubmitting = false;
      saveBtn.disabled = false;
    }
  }

  async function toggleApiKeyEntry(id, enabled) {
    try {
      const res = await api('/api-keys/' + encodeURIComponent(id), { method: 'PUT', body: JSON.stringify({ enabled }) });
      const d = await res.json().catch(() => ({}));
      if (!res.ok || d.success === false) throw new Error(d.error || t('common.saveFailed'));
      const item = apiKeysCache.find(x => x.id === id);
      if (item) item.enabled = enabled;
      renderApiKeys();
    } catch (e) {
      toast((e && e.message) || t('common.saveFailed'), 'error');
      await loadApiKeys();
    }
  }

  async function deleteApiKeyEntry(id, name) {
    const ok = await confirmAction(t('apiKeys.confirmDelete', name || t('apiKeys.unnamed')), {
      title: t('apiKeys.actionDelete'),
      confirmText: t('apiKeys.actionDelete'),
      variant: 'danger'
    });
    if (!ok) return;
    try {
      const res = await api('/api-keys/' + encodeURIComponent(id), { method: 'DELETE' });
      const d = await res.json().catch(() => ({}));
      if (!res.ok || d.success === false) throw new Error(d.error || t('common.failed'));
      toast(t('apiKeys.deleteSuccess'), 'success');
      await loadApiKeys();
    } catch (e) {
      toast((e && e.message) || t('common.failed'), 'error');
    }
  }

  async function resetApiKeyUsageEntry(id, name) {
    const ok = await confirmAction(t('apiKeys.confirmReset', name || t('apiKeys.unnamed')), {
      title: t('apiKeys.actionReset'),
      confirmText: t('apiKeys.actionReset')
    });
    if (!ok) return;
    try {
      const res = await api('/api-keys/' + encodeURIComponent(id) + '/reset-usage', { method: 'POST' });
      const d = await res.json().catch(() => ({}));
      if (!res.ok || d.success === false) throw new Error(d.error || t('common.failed'));
      toast(t('apiKeys.usageReset'), 'success');
      await loadApiKeys();
    } catch (e) {
      toast((e && e.message) || t('common.failed'), 'error');
    }
  }

  function showNewApiKey(plaintext) {
    $('apiKeyShowValue').value = plaintext || '';
    openDialog('apiKeyShowModal');
    setTimeout(() => {
      const el = $('apiKeyShowValue');
      if (el) { try { el.select(); } catch (_) { } }
    }, 0);
  }

  function closeShowApiKeyModal() {
    closeDialog('apiKeyShowModal');
    $('apiKeyShowValue').value = '';
  }

  async function copyNewApiKey() {
    const val = $('apiKeyShowValue').value;
    if (!val) return;
    try {
      await copyText(val);
      toast(t('apiKeys.copySuccess'), 'success');
    } catch (e) {
      toast(t('common.failed'), 'error');
    }
  }

  function bindApiKeyEvents() {
    const list = $('apiKeysList');
    if (list) {
      list.addEventListener('click', e => {
        const btn = e.target.closest('[data-apikey-action]');
        if (!btn) return;
        const action = btn.dataset.apikeyAction;
        const id = btn.dataset.id;
        if (!id) return;
        const entry = apiKeysCache.find(x => x.id === id);
        const name = entry ? entry.name : '';
        if (action === 'edit') openApiKeyModal(entry);
        else if (action === 'delete') deleteApiKeyEntry(id, name);
        else if (action === 'reset') resetApiKeyUsageEntry(id, name);
      });
      list.addEventListener('change', e => {
        const cb = e.target.closest('input[data-apikey-action="toggle"]');
        if (!cb) return;
        const id = cb.dataset.id;
        if (!id) return;
        toggleApiKeyEntry(id, cb.checked);
      });
    }
    const addBtn = $('addApiKeyBtn');
    if (addBtn) addBtn.addEventListener('click', () => openApiKeyModal(null));
    const saveBtn = $('apiKeyModalSaveBtn');
    if (saveBtn) saveBtn.addEventListener('click', submitApiKeyModal);
    const cancelBtn = $('apiKeyModalCancelBtn');
    if (cancelBtn) cancelBtn.addEventListener('click', closeApiKeyModal);
    const closeBtn = $('apiKeyModalClose');
    if (closeBtn) closeBtn.addEventListener('click', closeApiKeyModal);
    const showCloseBtn = $('apiKeyShowCloseBtn');
    if (showCloseBtn) showCloseBtn.addEventListener('click', closeShowApiKeyModal);
    const showCloseX = $('apiKeyShowClose');
    if (showCloseX) showCloseX.addEventListener('click', closeShowApiKeyModal);
    const copyBtn = $('apiKeyShowCopyBtn');
    if (copyBtn) copyBtn.addEventListener('click', copyNewApiKey);
    bindDialogBackdropClose('apiKeyModal', closeApiKeyModal);
    bindDialogBackdropClose('apiKeyShowModal', closeShowApiKeyModal);
  }


  // Prompt filter rules
  async function loadPromptFilter() {
    const res = await api('/prompt-filter');
    const d = await res.json();
    $('filterClaudeCode').checked = !!d.filterClaudeCode;
    $('filterEnvNoise').checked = !!d.filterEnvNoise;
    $('filterStripBoundaries').checked = !!d.filterStripBoundaries;
    promptRules = d.rules || [];
    renderPromptRules();
  }
  async function savePromptFilter() {
    const res = await api('/prompt-filter', {
      method: 'POST', body: JSON.stringify({
        filterClaudeCode: $('filterClaudeCode').checked,
        filterEnvNoise: $('filterEnvNoise').checked,
        filterStripBoundaries: $('filterStripBoundaries').checked,
        rules: promptRules
      })
    });
    const d = await res.json();
    if (d.success) toast(t('settings.promptFilterSaved'), 'success');
    else toast(t('common.saveFailed') + ': ' + (d.error || ''), 'error');
  }
  function renderPromptRules() {
    const c = $('promptFilterRules');
    if (!c) return;
    if (!promptRules.length) {
      c.innerHTML = '<small class="text-xs muted-text">' + escapeHtml(t('promptFilter.noRules')) + '</small>';
      return;
    }
    c.innerHTML = promptRules.map((r, i) => {
      const isContains = r.type === 'lines-containing';
      const typeLabel = isContains ? t('promptFilter.typeContains') : t('promptFilter.typeRegex');
      const matchPh = isContains ? t('promptFilter.matchPlaceholderContains') : t('promptFilter.matchPlaceholderRegex');
      const replaceRow = !isContains
        ? '<div class="rule-field"><label>' + escapeHtml(t('promptFilter.replace')) + '</label>' +
        '<input value="' + escapeAttr(r.replace || '') + '" data-rule-idx="' + i + '" data-rule-field="replace" placeholder="' + escapeAttr(t('promptFilter.emptyRemove')) + '" />' +
        '</div>'
        : '';
      return '<div class="rule-card' + (r.enabled ? '' : ' disabled') + '">' +
        '<div class="rule-header">' +
        '<label class="switch"><input type="checkbox" ' + (r.enabled ? 'checked' : '') + ' data-rule-toggle="' + i + '" /><span class="slider"></span></label>' +
        '<div class="rule-meta">' +
        '<input class="rule-name-input" value="' + escapeAttr(r.name || '') + '" data-rule-idx="' + i + '" data-rule-field="name" placeholder="' + escapeAttr(t('promptFilter.unnamed')) + '" />' +
        '<span class="rule-type">' + escapeHtml(typeLabel) + '</span>' +
        '</div>' +
        '<button class="rule-remove" data-rule-remove="' + i + '" type="button" aria-label="' + escapeAttr(t('common.remove')) + '">&times;</button>' +
        '</div>' +
        '<div class="rule-body">' +
        '<div class="rule-field"><label>' + escapeHtml(t('promptFilter.match')) + '</label>' +
        '<input value="' + escapeAttr(r.match || '') + '" data-rule-idx="' + i + '" data-rule-field="match" placeholder="' + escapeAttr(matchPh) + '" />' +
        '</div>' +
        replaceRow +
        '</div>' +
        '</div>';
    }).join('');
  }
  function addPromptRule(type) {
    promptRules.push({ id: 'rule-' + Date.now(), name: '', type, match: '', replace: '', enabled: true });
    renderPromptRules();
  }

  // State - Antigravity Integration
  let agCustomModels = [];
  let agPoolModels = [];

  function standardizeDisplayName(target) {
    if (!target) return '';
    target = target.trim();
    const map = {
      'qwen3.8-max': 'Qwen 3.8 Max (OmniProxy)',
      'qwen3.7-plus': 'Qwen 3.7 Plus (OmniProxy)',
      'qwen4-max': 'Qwen 4 Max (OmniProxy)',
      'qwen-max': 'Qwen Max (OmniProxy)',
      'qwen-plus': 'Qwen Plus (OmniProxy)',
      'qwen-turbo': 'Qwen Turbo (OmniProxy)',
      'deepseek-v4.1-flash-1017': 'DeepSeek V4.1 Flash (OmniProxy)',
      'deepseek-chat': 'DeepSeek Chat (OmniProxy)',
      'deepseek-reasoner': 'DeepSeek R1 (OmniProxy)',
      'glm-4': 'GLM-4 (OmniProxy)',
      'glm-4-plus': 'GLM-4 Plus (OmniProxy)',
      'glm-5.3-flash-max': 'GLM 5.3 Flash Max (OmniProxy)',
      'MiniMax-M3': 'MiniMax M3 (OmniProxy)',
      'minimax-m3': 'MiniMax M3 (OmniProxy)',
      'claude-3-5-sonnet-20241022': 'Claude 3.5 Sonnet (OmniProxy)',
      'claude-3-5-haiku-20241022': 'Claude 3.5 Haiku (OmniProxy)',
      'claude-3-opus-20240229': 'Claude 3 Opus (OmniProxy)',
      'gpt-4o': 'GPT-4o (OmniProxy)',
      'gpt-4o-mini': 'GPT-4o Mini (OmniProxy)',
    };
    if (map[target]) return map[target];

    let clean = target
      .replace(/^models\//i, '')
      .replace(/[-_]/g, ' ')
      .replace(/\b([a-z])/g, m => m.toUpperCase())
      .replace(/\bQwen\b/gi, 'Qwen')
      .replace(/\bDeepseek\b/gi, 'DeepSeek')
      .replace(/\bGlm\b/gi, 'GLM')
      .replace(/\bMinimax\b/gi, 'MiniMax')
      .replace(/\bGpt\b/gi, 'GPT')
      .replace(/\bClaude\b/gi, 'Claude');
    return clean + ' (OmniProxy)';
  }
  window.standardizeDisplayName = standardizeDisplayName;

  async function loadAntigravityIntegration() {
    try {
      const res = await api('/antigravity/status');
      const d = await res.json();
      const badge = $('agStatusBadge');
      const statusText = $('agStatusText');
      if (badge && statusText) {
        if (d.asarStatus === 'patched') {
          badge.textContent = 'CONNECTED (PATCHED)';
          badge.className = 'badge badge-success';
          statusText.innerHTML = '<strong>Antigravity is connected to OmniProxy!</strong><br><small class="muted-text">ASAR: ' + escapeHtml(d.asarPath) + ' · Backup: ' + (d.backupExists ? 'Available' : 'None') + '</small>';
        } else {
          badge.textContent = 'ORIGINAL (UNPATCHED)';
          badge.className = 'badge badge-secondary';
          statusText.innerHTML = '<strong>Antigravity is in original state.</strong> Click "Connect Antigravity (Patch)" to enable custom models.<br><small class="muted-text">ASAR: ' + escapeHtml(d.asarPath) + '</small>';
        }
      }
      agPoolModels = d.poolModels || window.__availableModels || [];
      agCustomModels = d.customModels || [];
      renderAgCustomModels();
    } catch (e) {
      console.error('loadAntigravityIntegration error:', e);
    }
  }

  function renderAgCustomModels() {
    const container = $('agCustomModelsList');
    if (!container) return;
    if (!agCustomModels.length) {
      container.innerHTML = '<small class="muted-text">No custom models configured. Using default lineup.</small>';
      return;
    }

    // Build unified model list for select
    const poolSet = new Set(agPoolModels);
    agCustomModels.forEach(m => {
      const t = m.target || m.id;
      if (t) poolSet.add(t);
    });
    const allOptions = Array.from(poolSet);

    const header = `
      <div style="display: flex; align-items: center; gap: 10px; margin-bottom: 6px; padding: 0 8px; font-size: 11px; font-weight: 600; color: var(--text-muted, #64748b); text-transform: uppercase;">
        <span style="width: 44px; flex-shrink: 0; text-align: center;">Active</span>
        <div style="flex: 1; display: grid; grid-template-columns: 1fr 1fr; gap: 10px; min-width: 0;">
          <span>Model in OmniProxy Pool</span>
          <span>Display Name in Antigravity (Auto-Formatted)</span>
        </div>
        <span style="width: 32px; flex-shrink: 0;"></span>
      </div>
    `;

    const rows = agCustomModels.map((m, i) => {
      const curTarget = m.target || m.id || '';
      const optionsHtml = allOptions.map(opt => `<option value="${escapeAttr(opt)}" ${opt === curTarget ? 'selected' : ''}>${escapeHtml(opt)}</option>`).join('');
      const dispName = m.displayName || standardizeDisplayName(curTarget);

      return `
      <div class="rule-card" style="display: flex; align-items: center; gap: 10px; margin-bottom: 8px; padding: 8px; border: 1px solid var(--border-color, #e2e8f0); border-radius: 6px; background: var(--card-bg, #ffffff);">
        <label class="switch" style="flex-shrink: 0; width: 44px; margin: 0;" title="Toggle model visibility in Antigravity dropdown"><input type="checkbox" ${m.enabled ? 'checked' : ''} data-ag-toggle="${i}" /><span class="slider"></span></label>
        <div style="flex: 1; display: grid; grid-template-columns: 1fr 1fr; gap: 10px; min-width: 0;">
          <select data-native-select="true" class="input" style="width: 100%; min-width: 0; padding: 6px 10px; font-family: monospace; font-size: 13px;" data-ag-field="target" data-ag-idx="${i}">
            ${optionsHtml}
          </select>
          <input type="text" class="input" style="width: 100%; min-width: 0; padding: 6px 10px; font-size: 13px;" value="${escapeAttr(dispName)}" data-ag-field="displayName" data-ag-idx="${i}" placeholder="Display Name in Antigravity" />
        </div>
        <button type="button" class="btn btn-outline" data-ag-remove="${i}" title="Remove model" style="flex-shrink: 0; width: 32px; height: 32px; padding: 0; display: inline-flex; align-items: center; justify-content: center; color: var(--danger, #ef4444); border-color: rgba(239, 68, 68, 0.2); font-size: 18px; line-height: 1;">&times;</button>
      </div>
    `;
    }).join('');

    container.innerHTML = header + rows;
  }

  function addAgModel() {
    // Pick first pool model not already in list
    const existing = new Set(agCustomModels.map(m => m.target || m.id));
    let nextTarget = agPoolModels.find(m => !existing.has(m)) || 'qwen3.8-max';
    const nextDisp = standardizeDisplayName(nextTarget);
    agCustomModels.push({ target: nextTarget, displayName: nextDisp, enabled: true, index: agCustomModels.length });
    renderAgCustomModels();
  }

  async function saveAgCustomModels() {
    try {
      const res = await api('/custom-models', {
        method: 'POST',
        body: JSON.stringify({ models: agCustomModels })
      });
      const d = await res.json();
      if (d.success) {
        toast('Custom models saved! Reload Antigravity Window to see changes.', 'success');
        loadAntigravityIntegration();
      } else {
        toast('Failed to save custom models: ' + (d.error || ''), 'error');
      }
    } catch (e) {
      toast('Error saving custom models: ' + e.message, 'error');
    }
  }

  async function patchAntigravity() {
    if (!confirm('This will patch Antigravity app.asar to connect with OmniProxy. Original file will be backed up. Proceed?')) return;
    try {
      const res = await api('/antigravity/patch', { method: 'POST' });
      const d = await res.json();
      if (d.success) {
        toast('Antigravity patched successfully! Please restart Antigravity IDE.', 'success');
        loadAntigravityIntegration();
        return;
      }
      showAgError('Patch failed', d);
    } catch (e) {
      toast('Error patching Antigravity: ' + e.message, 'error');
    }
  }

  // showAgError renders a bridge failure with the real cause. A refused write is
  // not a code bug: macOS App Management blocks every write inside an .app
  // bundle, so the operator needs the remedy, not a generic "failed" line.
  function showAgError(prefix, d) {
    const detail = d.error || d.output || '';
    if (d.needsPrivilege) {
      toast(prefix + ': macOS refused the write to the Antigravity bundle.\n' +
        'Grant "App Management" to the process running OmniProxy in\n' +
        'System Settings > Privacy & Security, then retry.', 'error', { duration: 12000 });
      return;
    }
    toast(prefix + ': ' + detail, 'error', { duration: 8000 });
  }

  async function restoreAntigravity() {
    if (!confirm('This will restore original app.asar from backup and revert settings.json. Proceed?')) return;
    try {
      const res = await api('/antigravity/restore', { method: 'POST' });
      const d = await res.json();
      if (d.success) {
        toast('Antigravity restored to original! Please restart Antigravity IDE.', 'success');
        loadAntigravityIntegration();
        return;
      }
      // settings.json is reverted before the bundle write, so a failed restore
      // still leaves the IDE disconnected from the proxy. Say so explicitly.
      const prefix = d.settings_restored
        ? 'Restore incomplete (settings.json reverted, app.asar unchanged)'
        : 'Restore failed';
      showAgError(prefix, d);
      loadAntigravityIntegration();
    } catch (e) {
      toast('Error restoring Antigravity: ' + e.message, 'error');
    }
  }
