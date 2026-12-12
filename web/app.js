'use strict';

// State
const baseUrl = location.origin;
// Legacy storage kept the admin password in cleartext. Purge those keys on
// every load; auth is a session token now.
['admin_password', 'kiro_remembered_pwd'].forEach(function (k) {
  sessionStorage.removeItem(k);
  localStorage.removeItem(k);
});
const localAdminHost = /^(localhost|127\.0\.0\.1|\[::1\])$/i.test(location.hostname);
if (!localAdminHost && localStorage.getItem('kiro_remember') !== '1') {
  localStorage.removeItem('admin_token');
  localStorage.removeItem('admin_login_time');
  localStorage.removeItem('admin_expires_at');
}
let adminToken = sessionStorage.getItem('admin_token') || localStorage.getItem('admin_token') || '';
let currentLang = localStorage.getItem('kiro_lang') || 'en';
const dict = { en: null, zh: null };
let privacyModeEnabled = true;
let currentVersion = '';
let customSelectUid = 0;
let customSelectObserver = null;
let customSelectRefreshQueued = false;


  // DOM helpers
  const $ = (id) => document.getElementById(id);
  const qsa = (sel, root) => Array.from((root || document).querySelectorAll(sel));
  // escapeHtml / escapeAttr live in escape.js (loaded first in index.html).
  async function copyText(input) {
    const isPromise = input && typeof input.then === 'function';
    if (isPromise && typeof ClipboardItem !== 'undefined' && navigator.clipboard && navigator.clipboard.write) {
      const blobPromise = Promise.resolve(input).then(t => new Blob([String(t == null ? '' : t)], { type: 'text/plain' }));
      await navigator.clipboard.write([new ClipboardItem({ 'text/plain': blobPromise })]);
      return;
    }
    const text = isPromise ? await input : input;
    const str = String(text == null ? '' : text);
    if (navigator.clipboard && navigator.clipboard.writeText) {
      try {
        await navigator.clipboard.writeText(str);
        return;
      } catch (e) { }
    }
    const ta = document.createElement('textarea');
    ta.value = str;
    ta.readOnly = true;
    ta.className = 'clipboard-proxy';
    document.body.appendChild(ta);
    const range = document.createRange();
    range.selectNodeContents(ta);
    const sel = window.getSelection();
    sel.removeAllRanges();
    sel.addRange(range);
    ta.setSelectionRange(0, str.length);
    document.execCommand('copy');
    sel.removeAllRanges();
    document.body.removeChild(ta);
  }
  function renderEndpointCode(id, value) {
    const el = $(id);
    if (!el) return;
    const raw = String(value || '');
    el.dataset.rawValue = raw;
    try {
      const url = new URL(raw);
      const path = url.pathname + url.search + url.hash;
      el.innerHTML =
        '<span class="api-code-protocol">' + escapeHtml(url.protocol + '//') + '</span>' +
        '<span class="api-code-host">' + escapeHtml(url.host) + '</span>' +
        '<span class="api-code-path">' + escapeHtml(path) + '</span>';
    } catch (e) {
      el.textContent = raw;
    }
  }

  // i18n
  async function loadLocale(lang) {
    if (dict[lang]) return dict[lang];
    try {
      const res = await fetch('/admin/locales/' + lang + '.json?v=' + Date.now(), { cache: 'no-store' });
      dict[lang] = await res.json();
    } catch (e) {
      dict[lang] = {};
    }
    return dict[lang];
  }
  function t(key, ...args) {
    const active = dict[currentLang] || {};
    const fallback = dict.zh || {};
    let text = active[key] || fallback[key] || key;
    args.forEach((arg, idx) => { text = text.replace('{' + idx + '}', arg); });
    return text;
  }
  // Expose t() globally so dynamically-rendered modules (quota.js, usage.js) can use it
  window.t = t;
  function applyTranslations() {
    qsa('[data-i18n]').forEach(el => { el.textContent = t(el.dataset.i18n); });
    qsa('[data-i18n-placeholder]').forEach(el => { el.placeholder = t(el.dataset.i18nPlaceholder); });
    qsa('[data-i18n-title]').forEach(el => { el.title = t(el.dataset.i18nTitle); });
    qsa('[data-i18n-aria-label]').forEach(el => { el.setAttribute('aria-label', t(el.dataset.i18nAriaLabel)); });
    document.title = t('app.title');
    document.documentElement.lang = currentLang;
    updateLangButtons();
    applyTheme(getThemePref());
    refreshCustomSelects();
  }
  async function setLang(lang) {
    currentLang = lang;
    localStorage.setItem('kiro_lang', lang);
    await loadLocale(lang);
    applyTranslations();
    renderVersionBadge();
    renderAccounts();
    renderPromptRules();
    if (typeof renderApiKeys === 'function') renderApiKeys();
    // Re-render usage page if it's visible
    var usageTab = document.getElementById('tabUsage');
    if (usageTab && !usageTab.classList.contains('hidden') && typeof renderUsagePage === 'function') {
      renderUsagePage();
    }
    // Re-render combos if accounts tab is visible
    var accountsTab = document.getElementById('tabAccounts');
    if (accountsTab && !accountsTab.classList.contains('hidden') && typeof loadCombos === 'function') {
      loadCombos();
    }
    // Re-render API/CLI tools if api tab is visible
    var apiTab = document.getElementById('tabApi');
    if (apiTab && !apiTab.classList.contains('hidden') && typeof renderCliTools === 'function') {
      renderCliTools();
    }
  }
  function updateLangButtons() {
    qsa('.lang-btn').forEach(btn => btn.classList.toggle('active', btn.dataset.lang === currentLang));
    qsa('.lang-toggle').forEach(btn => {
      const label = btn.querySelector('.lang-toggle-label');
      if (label) label.textContent = currentLang === 'zh' ? t('lang.zh') : currentLang === 'vi' ? t('lang.vi') : t('lang.en');
    });
  }
  function toggleLang() {
    const order = ['en', 'vi', 'zh'];
    const idx = order.indexOf(currentLang);
    setLang(order[(idx + 1) % order.length]);
  }

  // Custom select
  function getCustomSelectLabel(select) {
    const option = select.selectedOptions && select.selectedOptions[0];
    return ((option && option.textContent) || select.value || '').trim();
  }
  function syncCustomSelect(select) {
    const wrap = select && select.__customSelect;
    if (!wrap) return;
    const value = wrap.querySelector('.custom-select-value');
    const trigger = wrap.querySelector('.custom-select-trigger');
    if (value) value.textContent = getCustomSelectLabel(select);
    if (trigger) trigger.disabled = select.disabled;
    wrap.classList.toggle('is-disabled', select.disabled);
    qsa('.custom-select-option', wrap).forEach(option => {
      const selected = option.dataset.index === String(select.selectedIndex);
      option.classList.toggle('is-selected', selected);
      option.setAttribute('aria-selected', String(selected));
    });
  }
  function renderCustomSelectOptions(select) {
    const wrap = select && select.__customSelect;
    if (!wrap) return;
    const content = wrap.querySelector('.custom-select-content');
    const trigger = wrap.querySelector('.custom-select-trigger');
    if (!content) return;
    if (trigger) labelCustomSelect(select, trigger, content, select.id);
    content.innerHTML = '';
    Array.from(select.options).forEach((option, index) => {
      const item = document.createElement('button');
      item.type = 'button';
      item.className = 'custom-select-option';
      item.setAttribute('role', 'option');
      item.dataset.index = String(index);
      item.disabled = option.disabled;
      item.textContent = (option.textContent || option.value || '').trim();
      content.appendChild(item);
    });
    syncCustomSelect(select);
  }
  function placeCustomSelectContent(select) {
    const wrap = select && select.__customSelect;
    if (!wrap || !wrap.classList.contains('is-open')) return;
    const trigger = wrap.querySelector('.custom-select-trigger');
    const content = wrap.querySelector('.custom-select-content');
    if (!trigger || !content) return;
    const rect = trigger.getBoundingClientRect();
    const gap = 4;
    const below = window.innerHeight - rect.bottom - gap;
    const above = rect.top - gap;
    const openUp = below < 180 && above > below;
    const available = Math.max(96, Math.min(224, (openUp ? above : below) - 4));
    content.style.left = Math.round(rect.left) + 'px';
    content.style.width = Math.round(rect.width) + 'px';
    content.style.maxHeight = Math.round(available) + 'px';
    content.style.top = openUp ? 'auto' : Math.round(rect.bottom + gap) + 'px';
    content.style.bottom = openUp ? Math.round(window.innerHeight - rect.top + gap) + 'px' : 'auto';
    content.dataset.side = openUp ? 'top' : 'bottom';
  }
  function setCustomSelectOpen(select, open) {
    const wrap = select && select.__customSelect;
    if (!wrap) return;
    const trigger = wrap.querySelector('.custom-select-trigger');
    const content = wrap.querySelector('.custom-select-content');
    if (!trigger || !content) return;
    if (open && !select.disabled) {
      closeAllCustomSelects(select);
      renderCustomSelectOptions(select);
      wrap.classList.add('is-open');
      trigger.setAttribute('aria-expanded', 'true');
      content.hidden = false;
      placeCustomSelectContent(select);
      requestAnimationFrame(() => placeCustomSelectContent(select));
      const selected = content.querySelector('.custom-select-option.is-selected:not(:disabled)') || content.querySelector('.custom-select-option:not(:disabled)');
      if (selected) selected.focus({ preventScroll: true });
    } else {
      wrap.classList.remove('is-open');
      trigger.setAttribute('aria-expanded', 'false');
      content.hidden = true;
    }
  }
  function closeAllCustomSelects(except) {
    qsa('select.custom-select-native').forEach(select => {
      if (select !== except) setCustomSelectOpen(select, false);
    });
  }
  function chooseCustomSelectOption(select, index) {
    const option = select.options[index];
    if (!option || option.disabled) return;
    select.value = option.value;
    select.dispatchEvent(new Event('input', { bubbles: true }));
    select.dispatchEvent(new Event('change', { bubbles: true }));
    syncCustomSelect(select);
    setCustomSelectOpen(select, false);
    const trigger = select.__customSelect && select.__customSelect.querySelector('.custom-select-trigger');
    if (trigger && trigger.isConnected) trigger.focus({ preventScroll: true });
  }
  function focusSiblingCustomOption(current, dir) {
    const options = qsa('.custom-select-option:not(:disabled)', current.parentElement);
    const index = options.indexOf(current);
    const next = options[(index + dir + options.length) % options.length];
    if (next) next.focus({ preventScroll: true });
  }
  function getCustomSelectLabelElement(select) {
    const explicit = qsa('label').find(label => label.htmlFor === select.id);
    if (explicit) return explicit;
    const group = select.closest('.form-group');
    return group ? group.querySelector('label') : null;
  }
  function labelCustomSelect(select, trigger, content, id) {
    trigger.id = id + '-trigger';
    const valueId = id + '-value';
    const value = trigger.querySelector('.custom-select-value');
    if (value) value.id = valueId;
    const label = getCustomSelectLabelElement(select);
    if (label) {
      if (!label.id) label.id = id + '-label';
      trigger.removeAttribute('aria-label');
      trigger.setAttribute('aria-labelledby', label.id + ' ' + valueId);
    } else {
      trigger.removeAttribute('aria-labelledby');
      trigger.setAttribute('aria-label', select.getAttribute('aria-label') || getCustomSelectLabel(select));
    }
    content.setAttribute('aria-labelledby', trigger.id);
  }
  function enhanceCustomSelect(select) {
    if (!select || select.__customSelect || select.dataset.nativeSelect === 'true') return;

    const id = select.id || 'custom-select-' + (++customSelectUid);
    if (!select.id) select.id = id;

    const wrap = document.createElement('div');
    wrap.className = 'custom-select';
    wrap.dataset.customSelect = 'true';
    if (select.id === 'filterStatusSelect') wrap.classList.add('custom-select-filter');

    const trigger = document.createElement('button');
    trigger.type = 'button';
    trigger.className = 'custom-select-trigger';
    trigger.setAttribute('aria-haspopup', 'listbox');
    trigger.setAttribute('aria-expanded', 'false');
    trigger.setAttribute('aria-controls', id + '-menu');
    trigger.innerHTML =
      '<span class="custom-select-value"></span>' +
      '<i class="fa-solid fa-chevron-down custom-select-icon" aria-hidden="true"></i>';

    const content = document.createElement('div');
    content.id = id + '-menu';
    content.className = 'custom-select-content';
    content.setAttribute('role', 'listbox');
    content.hidden = true;
    labelCustomSelect(select, trigger, content, id);

    wrap.appendChild(trigger);
    wrap.appendChild(content);
    select.insertAdjacentElement('afterend', wrap);
    select.classList.add('custom-select-native');
    select.setAttribute('aria-hidden', 'true');
    select.tabIndex = -1;
    select.__customSelect = wrap;
    wrap.__nativeSelect = select;

    trigger.addEventListener('click', () => setCustomSelectOpen(select, !wrap.classList.contains('is-open')));
    trigger.addEventListener('keydown', e => {
      if (['ArrowDown', 'ArrowUp', 'Enter', ' '].includes(e.key)) {
        e.preventDefault();
        setCustomSelectOpen(select, true);
      }
    });
    content.addEventListener('click', e => {
      const option = e.target.closest('.custom-select-option');
      if (!option) return;
      chooseCustomSelectOption(select, parseInt(option.dataset.index, 10));
    });
    content.addEventListener('keydown', e => {
      const option = e.target.closest('.custom-select-option');
      if (!option) return;
      if (e.key === 'ArrowDown') { e.preventDefault(); focusSiblingCustomOption(option, 1); }
      else if (e.key === 'ArrowUp') { e.preventDefault(); focusSiblingCustomOption(option, -1); }
      else if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); chooseCustomSelectOption(select, parseInt(option.dataset.index, 10)); }
      else if (e.key === 'Escape') { e.preventDefault(); setCustomSelectOpen(select, false); trigger.focus({ preventScroll: true }); }
    });
    select.addEventListener('change', () => syncCustomSelect(select));
    renderCustomSelectOptions(select);
  }
  function enhanceCustomSelects(root) {
    qsa('select:not(.custom-select-native)', root || document).forEach(enhanceCustomSelect);
  }
  function refreshCustomSelects(root) {
    enhanceCustomSelects(root);
    qsa('select.custom-select-native', root || document).forEach(renderCustomSelectOptions);
  }
  function positionOpenCustomSelects() {
    qsa('select.custom-select-native').forEach(placeCustomSelectContent);
  }
  function queueCustomSelectRefresh() {
    if (customSelectRefreshQueued) return;
    customSelectRefreshQueued = true;
    requestAnimationFrame(() => {
      customSelectRefreshQueued = false;
      refreshCustomSelects();
      positionOpenCustomSelects();
    });
  }
  function initCustomSelectObserver() {
    if (customSelectObserver || !document.body || typeof MutationObserver === 'undefined') return;
    customSelectObserver = new MutationObserver(mutations => {
      let shouldRefresh = false;
      for (const mutation of mutations) {
        const target = mutation.target;
        if (target && target.closest && target.closest('.custom-select')) continue;
        if (target && target.matches && target.matches('select')) {
          shouldRefresh = true;
          break;
        }
        for (const node of mutation.addedNodes || []) {
          if (node.nodeType !== 1) continue;
          if ((node.matches && node.matches('select')) || (node.querySelector && node.querySelector('select'))) {
            shouldRefresh = true;
            break;
          }
        }
        if (shouldRefresh) break;
      }
      if (shouldRefresh) queueCustomSelectRefresh();
    });
    customSelectObserver.observe(document.body, {
      childList: true,
      subtree: true,
      attributes: true,
      attributeFilter: ['disabled', 'class', 'id', 'data-native-select']
    });
  }

  // Theme
  const THEME_ORDER = ['system', 'light', 'dark'];
  const themeMQ = window.matchMedia('(prefers-color-scheme: dark)');
  function resolveTheme(pref) {
    if (pref === 'dark') return 'dark';
    if (pref === 'light') return 'light';
    return themeMQ.matches ? 'dark' : 'light';
  }
  function applyTheme(pref) {
    const resolved = resolveTheme(pref);
    const root = document.documentElement;
    root.classList.toggle('dark', resolved === 'dark');
    root.dataset.themePref = pref;
    qsa('.theme-toggle').forEach(btn => {
      btn.dataset.theme = pref;
      const themeLabel = t('theme.status', t('theme.' + pref));
      btn.setAttribute('aria-label', themeLabel);
      btn.setAttribute('title', themeLabel);
    });
  }
  function getThemePref() {
    const saved = localStorage.getItem('kiro_theme');
    return THEME_ORDER.includes(saved) ? saved : 'system';
  }
  function initTheme() {
    applyTheme(getThemePref());
    themeMQ.addEventListener('change', () => {
      if (getThemePref() === 'system') applyTheme('system');
    });
  }
  function toggleTheme() {
    const cur = getThemePref();
    const next = THEME_ORDER[(THEME_ORDER.indexOf(cur) + 1) % THEME_ORDER.length];
    localStorage.setItem('kiro_theme', next);
    applyTheme(next);
  }

  // Privacy and email mask
  function initPrivacyMode() {
    const saved = localStorage.getItem('privacyMode');
    privacyModeEnabled = saved === null ? true : saved === 'true';
    const toggle = $('privacyModeToggle');
    if (toggle) toggle.checked = privacyModeEnabled;
  }
  function maskEmail(email) {
    if (!privacyModeEnabled || !email || email.indexOf('@') === -1) return email;
    const [local, domain] = email.split('@');
    const maskedLocal = local.length <= 2 ? local : local.substring(0, 2) + '***';
    const parts = domain.split('.');
    if (parts.length >= 2) {
      const tld = parts[parts.length - 1];
      const sld = parts[parts.length - 2];
      const maskedSld = sld.length <= 2 ? sld : sld.substring(0, 2) + '***';
      const subs = parts.slice(0, -2).map(s => s.length <= 2 ? s : s.substring(0, 2) + '***');
      return maskedLocal + '@' + [...subs, maskedSld, tld].join('.');
    }
    return maskedLocal + '@' + domain;
  }
  function getDisplayEmail(email, id) {
    const raw = email || (id ? id.substring(0, 12) + '...' : '-');
    return maskEmail(raw);
  }

  // Toast bridge
  const toast = function (msg, variant, opts) {
    if (typeof window.toast === 'function') return window.toast(msg, variant, opts);
    try { console.warn('[toast missing]', variant, msg); } catch (_) { }
    return function () {};
  };
  const toastPrimary = (msg, opts) => toast(msg, 'primary', opts);
  const toastWarning = (msg, opts) => toast(msg, 'warning', opts);
  const toastError = (msg, opts) => toast(msg, 'error', opts);

  // Modal helpers
  let modalScrollY = 0;
  let confirmResolve = null;
  const modalFocusStack = [];
  function lockModalScroll() {
    if (document.body.classList.contains('modal-open')) return;
    modalScrollY = window.scrollY || document.documentElement.scrollTop || 0;
    document.body.style.top = '-' + modalScrollY + 'px';
    document.body.classList.add('modal-open');
  }
  function unlockModalScrollIfIdle() {
    if (qsa('.modal.active').length > 0) return;
    if (!document.body.classList.contains('modal-open')) return;
    document.body.classList.remove('modal-open');
    document.body.style.top = '';
    window.scrollTo(0, modalScrollY);
  }
  function getModalFocusable(modal) {
    return qsa('a[href], button:not([disabled]), input:not([disabled]), textarea:not([disabled]), select:not([disabled]), [tabindex]:not([tabindex="-1"])', modal)
      .filter(el => !el.closest('[hidden]'));
  }
  function prepareDialog(modal) {
    modal.setAttribute('role', 'dialog');
    modal.setAttribute('aria-modal', 'true');
    modal.setAttribute('aria-hidden', 'false');
    if (!modal.hasAttribute('tabindex')) modal.tabIndex = -1;
    const title = modal.querySelector('.modal-title');
    if (title) {
      if (!title.id) title.id = modal.id + 'Title';
      modal.setAttribute('aria-labelledby', title.id);
    }
  }
  function focusDialog(modal) {
    if (modal.contains(document.activeElement) && document.activeElement !== modal) return;
    const focusable = getModalFocusable(modal);
    const target = focusable[0] || modal;
    if (target && target.focus) target.focus({ preventScroll: true });
  }
  function trapDialogFocus(e) {
    const modal = e.currentTarget;
    if (e.key !== 'Tab' || !modal.classList.contains('active')) return;
    const focusable = getModalFocusable(modal);
    if (!focusable.length) {
      e.preventDefault();
      modal.focus({ preventScroll: true });
      return;
    }
    const first = focusable[0];
    const last = focusable[focusable.length - 1];
    if (e.shiftKey && document.activeElement === first) {
      e.preventDefault();
      last.focus({ preventScroll: true });
    } else if (!e.shiftKey && document.activeElement === last) {
      e.preventDefault();
      first.focus({ preventScroll: true });
    }
  }
  function openDialog(id) {
    const modal = $(id);
    if (!modal) return;
    prepareDialog(modal);
    modalFocusStack.push({ id, el: document.activeElement });
    modal.removeEventListener('keydown', trapDialogFocus);
    modal.addEventListener('keydown', trapDialogFocus);
    modal.classList.add('active');
    lockModalScroll();
    focusDialog(modal);
    setTimeout(() => focusDialog(modal), 0);
  }
  function closeDialog(id) {
    const modal = $(id);
    if (!modal) return;
    modal.classList.remove('active');
    modal.setAttribute('aria-hidden', 'true');
    const stackIndex = modalFocusStack.map(item => item.id).lastIndexOf(id);
    const previous = stackIndex >= 0 ? modalFocusStack.splice(stackIndex, 1)[0].el : null;
    unlockModalScrollIfIdle();
    if (previous && previous.isConnected && previous.focus) {
      requestAnimationFrame(() => previous.focus({ preventScroll: true }));
    }
  }
  function bindDialogBackdropClose(id, closeFn) {
    const modal = $(id);
    if (!modal) return;
    let startedOnBackdrop = false;
    modal.addEventListener('pointerdown', e => {
      startedOnBackdrop = e.target === modal;
    });
    modal.addEventListener('click', e => {
      if (startedOnBackdrop && e.target === modal) closeFn();
      startedOnBackdrop = false;
    });
  }
  function closeConfirm(value) {
    if (!confirmResolve) return;
    const resolve = confirmResolve;
    confirmResolve = null;
    closeDialog('confirmModal');
    resolve(!!value);
  }
  function confirmAction(message, opts) {
    opts = opts || {};
    if (confirmResolve) closeConfirm(false);
    const modal = $('confirmModal');
    const title = $('confirmTitle');
    const msg = $('confirmMessage');
    const ok = $('confirmOk');
    const cancel = $('confirmCancel');
    const close = $('confirmClose');
    if (!modal || !title || !msg || !ok || !cancel || !close) {
      return Promise.resolve(false);
    }
    title.textContent = opts.title || t('common.confirm');
    msg.textContent = message || '';
    ok.textContent = opts.confirmText || t('common.confirm');
    cancel.textContent = opts.cancelText || t('common.cancel');
    ok.className = 'btn ' + (opts.variant === 'danger' ? 'btn-danger' : 'btn-primary');
    cancel.className = 'btn btn-secondary';
    ok.onclick = () => closeConfirm(true);
    cancel.onclick = () => closeConfirm(false);
    close.onclick = () => closeConfirm(false);
    const pending = new Promise(resolve => { confirmResolve = resolve; });
    openDialog('confirmModal');
    ok.focus({ preventScroll: true });
    return pending;
  }

  // Fetch wrapper
  function api(path, opts) {
    opts = opts || {};
    opts.headers = Object.assign({ 'X-Admin-Token': adminToken }, opts.headers || {});
    if (opts.body && !opts.headers['Content-Type']) opts.headers['Content-Type'] = 'application/json';
    return fetch('/admin/api' + path, opts).then(function(res) {
      var backupFile = res.headers.get('X-Cli-Backup');
      if (backupFile) {
        setTimeout(function() {
          toast(t('cliTools.backupCreated') + '\n' + backupFile, 'info', { duration: 6000 });
        }, 100);
      }
      return res;
    });
  }

  // Login
  function clearActiveToken() {
    sessionStorage.removeItem('admin_token');
    sessionStorage.removeItem('admin_login_time');
    sessionStorage.removeItem('admin_expires_at');
    localStorage.removeItem('admin_token');
    localStorage.removeItem('admin_login_time');
    localStorage.removeItem('admin_expires_at');
    adminToken = '';
  }
  function getActiveLoginTime() {
    const storage = sessionStorage.getItem('admin_token') ? sessionStorage : localStorage;
    return parseInt(storage.getItem('admin_login_time') || '0', 10);
  }
  function getActiveExpiresAt() {
    const storage = sessionStorage.getItem('admin_token') ? sessionStorage : localStorage;
    return parseInt(storage.getItem('admin_expires_at') || '0', 10);
  }
  function setActiveToken(token, remember, expiresIn) {
    const now = Date.now();
    const ttlMs = (Number(expiresIn) > 0 ? Number(expiresIn) : (localAdminHost ? 30 : 12) * 3600) * 1000;
    const expiresAt = String(now + ttlMs);
    adminToken = token;
    sessionStorage.setItem('admin_token', token);
    sessionStorage.setItem('admin_login_time', String(now));
    sessionStorage.setItem('admin_expires_at', expiresAt);
    if (remember || localAdminHost) {
      localStorage.setItem('admin_token', token);
      localStorage.setItem('admin_login_time', String(now));
      localStorage.setItem('admin_expires_at', expiresAt);
      if (remember) localStorage.setItem('kiro_remember', '1');
    } else {
      localStorage.removeItem('admin_token');
      localStorage.removeItem('admin_login_time');
      localStorage.removeItem('admin_expires_at');
      localStorage.removeItem('kiro_remember');
    }
  }
  // Exchanges the password for a session token. The password is sent exactly
  // once and never stored.
  async function exchangePassword(pw, remember) {
    const res = await fetch('/admin/api/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: pw }),
    });
    if (!res.ok) return false;
    const d = await res.json().catch(() => ({}));
    if (!d.token) return false;
    setActiveToken(d.token, remember, d.expiresIn);
    return true;
  }
  async function tryAutoLogin() {
    if (!adminToken) return;
    const expiresAt = getActiveExpiresAt();
    const loginTime = getActiveLoginTime();
    if ((expiresAt && Date.now() > expiresAt) ||
        (!expiresAt && loginTime && Date.now() - loginTime > (localAdminHost ? 30 : 3) * 24 * 3600 * 1000)) {
      clearActiveToken();
      return;
    }
    try {
      const res = await api('/status');
      if (res.ok) { showMain(); loadData(); setTimeout(function() { switchTab(localStorage.getItem('kiro_activeTab') || 'accounts'); }, 100); }
      else clearActiveToken();
    } catch (e) { }
  }
  async function login() {
    const remember = $('rememberPwd');
    try {
      const ok = await exchangePassword($('pwdField').value, !!(remember && remember.checked));
      if (ok) {
        $('pwdField').value = '';
        showMain(); loadData();
        setTimeout(function() { switchTab(localStorage.getItem('kiro_activeTab') || 'accounts'); }, 100);
      } else {
        toast(t('login.error'), 'error');
      }
    } catch (e) {
      toast(t('login.connectError'), 'error');
    }
  }
  function initRememberMe() {
    const remember = $('rememberPwd');
    if (!remember) return;
    if (localStorage.getItem('kiro_remember') === '1') remember.checked = true;
  }
  function logout() {
    if (adminToken) api('/logout', { method: 'POST' }).catch(function () {});
    clearActiveToken();
    location.reload();
  }
  function toggleModelsPanel() {
    const panel = $('modelsPanel');
    if (!panel) return;
    if (panel.classList.contains('hidden')) {
      const list = $('modelsPanelList');
      const models = window.__availableModels || [];
      if (list) {
        const chip = function (id) {
          const cls = id === 'auto' ? ' models-panel-chip models-panel-chip--auto' : ' models-panel-chip';
          return '<span class="' + cls.trim() + '">' + escapeHtml(id) + '</span>';
        };
        if (models.length === 0) {
          list.innerHTML = '<span class="empty-state">No models</span>';
        } else if (typeof window.groupModelsByKind === 'function') {
          list.innerHTML = window.groupModelsByKind(models).map(function (g) {
            return '<div class="model-kind-header" style="font-weight:600;margin:0.6rem 0 0.25rem;opacity:0.75;width:100%">' +
              escapeHtml(g.label) + ' (' + g.ids.length + ')</div>' +
              g.ids.map(chip).join('');
          }).join('');
        } else {
          list.innerHTML = models.map(chip).join('');
        }
      }
      panel.classList.remove('hidden');
    } else {
      panel.classList.add('hidden');
    }
  }
  function showMain() {
    $('loginPage').classList.add('hidden');
    $('mainPage').classList.remove('hidden');
  }

  // Data loaders
  async function loadData() {
    await Promise.all([loadStats(), loadAccounts(), loadSettings(), loadVersion(), loadApiKeys()]);
    if (typeof loadCombos === 'function') loadCombos();
    renderEndpointCode('claudeEndpoint', baseUrl + '/v1/messages');
    renderEndpointCode('openaiEndpoint', baseUrl + '/v1/chat/completions');
    renderEndpointCode('openaiResponsesEndpoint', baseUrl + '/v1/responses');
    renderEndpointCode('modelsEndpoint', baseUrl + '/v1/models');
    renderEndpointCode('statsEndpoint', baseUrl + '/v1/stats');
    setTimeout(checkUpdate, 2000);
  }
  async function loadStats() {
    const res = await api('/status');
    const d = await res.json();
    $('statAccounts').textContent = d.accounts || 0;
    $('statRequests').textContent = d.totalRequests || 0;
    $('statSuccess').textContent = d.successRequests || 0;
    $('statFailed').textContent = d.failedRequests || 0;
    $('statTokens').textContent = formatNum(d.totalTokens || 0);
    $('statCredits').textContent = (d.totalCredits || 0).toFixed(1);
    // Available models
    const modelIds = d.modelIds || [];
    const modelCount = d.availableModels != null ? d.availableModels : modelIds.length;
    const statModelsEl = $('statModels');
    if (statModelsEl) statModelsEl.textContent = modelCount;
    const previewEl = $('statModelsPreview');
    if (previewEl) {
      const preview = modelIds.slice(0, 3).join(', ');
      previewEl.textContent = preview + (modelIds.length > 3 ? ' +' + (modelIds.length - 3) : '');
    }
    // Store for panel toggle
    window.__availableModels = modelIds;
  }
  // Version and update
  function renderVersionBadge() {
    const badge = $('versionBadge');
    if (badge && currentVersion) badge.textContent = currentVersion.replace(/^v/i, '');
  }
  async function loadVersion() {
    try {
      const res = await api('/version');
      const d = await res.json();
      currentVersion = d.version || '';
      renderVersionBadge();
    } catch (e) { }
  }
  function compareVersions(a, b) {
    const pa = a.split('.').map(Number);
    const pb = b.split('.').map(Number);
    for (let i = 0; i < Math.max(pa.length, pb.length); i++) {
      const na = pa[i] || 0, nb = pb[i] || 0;
      if (na > nb) return 1;
      if (na < nb) return -1;
    }
    return 0;
  }
  function setUpdateButtonLoading(loading) {
    const btn = $('checkUpdateBtn');
    if (!btn) return;
    btn.disabled = loading;
    if (loading) btn.setAttribute('aria-busy', 'true');
    else btn.removeAttribute('aria-busy');
    const label = btn.querySelector('[data-update-label]');
    const icon = btn.querySelector('i');
    if (label) label.textContent = t(loading ? 'update.checking' : 'update.check');
    if (icon) icon.classList.toggle('fa-spin', loading);
  }
  async function checkUpdate(manual) {
    if (manual) setUpdateButtonLoading(true);
    try {
      if (!currentVersion) await loadVersion();
      const current = currentVersion.replace(/^v/i, '');
      if (!current) throw new Error('Current version missing');
      const res = await fetch('https://raw.githubusercontent.com/mxuanvan02/OmniProxy/main/version.json?t=' + Date.now());
      if (!res.ok) throw new Error('Fetch failed');
      const d = await res.json();
      const latest = (d.version || '').replace(/^v/i, '');
      if (!latest) throw new Error('Latest version missing');
      if (latest && latest !== current && compareVersions(latest, current) > 0) {
        if (manual) showUpdateModal(latest, d.download, d.changelog);
        else showUpdateToast('available', current, latest);
      } else if (manual) {
        showUpdateToast('current', current, latest || current);
      }
    } catch (e) {
      if (manual) showUpdateToast('error', '', '');
    } finally {
      if (manual) setUpdateButtonLoading(false);
    }
  }
  function showUpdateToast(status, current, latest) {
    if (status === 'available') {
      toast(t('update.availableToast') + (latest ? ': ' + latest : ''), 'warning', {
        icon: 'fa-solid fa-arrow-up',
        duration: 5200,
        onClick: function () { checkUpdate(true); }
      });
      return;
    }
    if (status === 'current') {
      toast(t('update.noUpdatesToast'), 'success', {
        icon: 'fa-solid fa-circle-check',
        duration: 3600
      });
      return;
    }
    toast(t('update.checkFailed'), 'error', {
      icon: 'fa-solid fa-triangle-exclamation',
      duration: 4200
    });
  }
  function showUpdateModal(version, url, changelog) {
    const current = currentVersion.replace(/^v/i, '');
    $('updateBody').innerHTML =
      '<div class="update-shell">' +
      '<div class="update-hero">' +
      '<div class="update-result-icon update-result-info"><i class="fa-solid fa-arrow-up"></i></div>' +
      '<div>' +
      '<h3 class="update-hero-title">' + escapeHtml(t('update.newVersion')) + '</h3>' +
      '<p class="update-hero-copy">' + escapeHtml(t('update.newVersionMessage')) + '</p>' +
      '</div>' +
      '</div>' +
      '<div class="update-version-grid">' +
      '<div class="update-version-card update-version-card-current"><p class="update-version-label">' + escapeHtml(t('update.current')) + '</p><p class="update-version-value update-version-value-current">' + escapeHtml(current) + '</p></div>' +
      '<div class="update-version-card update-version-card-latest"><p class="update-version-label">' + escapeHtml(t('update.latest')) + '</p><p class="update-version-value update-version-value-success">' + escapeHtml(version) + '</p></div>' +
      '</div>' +
      (changelog ? '<div class="update-notes"><p class="update-notes-title">' + escapeHtml(t('update.changelog')) + '</p><p class="update-notes-body">' + escapeHtml(changelog) + '</p></div>' : '') +
      '<div class="update-actions">' +
      '<button type="button" class="btn btn-primary" id="updateNowBtn"><i class="fa-solid fa-cloud-arrow-down"></i> ' + escapeHtml(t('update.installNow')) + '</button>' +
      '</div>' +
      '</div>';
    openDialog('updateModal');
    const btn = $('updateNowBtn');
    if (btn) btn.addEventListener('click', function () { runUpdate(version); });
  }

  // Drives the one-click update. The proxy restarts mid-flight, so this polls
  // the status endpoint instead of holding a stream open: a poll that fails is
  // simply the restart happening, and the next one lands on the new process,
  // which reads the same on-disk log and keeps answering. State lives on disk
  // for exactly this reason — nothing here can outlive the restart.
  let updatePoller = null;
  function renderUpdateProgress(logText, statusText, state) {
    const log = $('updateLogArea');
    if (log) {
      log.textContent = logText || '';
      log.scrollTop = log.scrollHeight;
    }
    const status = $('updateStatusLine');
    if (status) {
      status.textContent = statusText || '';
      status.className = 'update-progress-status' + (state ? ' update-progress-' + state : '');
    }
  }
  function runUpdate(latestVersion) {
    $('updateBody').innerHTML =
      '<div class="update-shell">' +
      '<div class="update-hero">' +
      '<div class="update-result-icon update-result-info"><i class="fa-solid fa-cloud-arrow-down"></i></div>' +
      '<div>' +
      '<h3 class="update-hero-title">' + escapeHtml(t('update.installing')) + '</h3>' +
      '<p class="update-hero-copy">' + escapeHtml(t('update.installingHint')) + '</p>' +
      '</div>' +
      '</div>' +
      '<pre class="update-progress-log" id="updateLogArea" aria-live="polite"></pre>' +
      '<p class="update-progress-status" id="updateStatusLine"></p>' +
      '</div>';
    renderUpdateProgress('', t('update.starting'), null);

    fetch('/admin/api/update/start', {
      method: 'POST',
      headers: { 'X-Admin-Token': adminToken },
    }).then(function (res) {
      // 409 = another run is already in flight (a second tab, a double click).
      // Attaching to it and watching is what the operator wanted anyway.
      if (res.status === 409) return { attached: true };
      if (!res.ok) {
        return res.json().catch(function () { return {}; }).then(function (b) {
          throw new Error(b.error || ('HTTP ' + res.status));
        });
      }
      return res.json();
    }).then(function () {
      pollUpdateStatus(latestVersion);
    }).catch(function (err) {
      renderUpdateProgress('', t('update.startFailed') + ': ' + err.message, 'error');
    });
  }
  function pollUpdateStatus(latestVersion) {
    if (updatePoller) clearInterval(updatePoller);
    // `misses` lives here, in the closure the interval callback owns — not as a
    // parameter, which would pass a copy and reset on every tick.
    let misses = 0;
    updatePoller = setInterval(function () {
      fetch('/admin/api/update/status', { headers: { 'X-Admin-Token': adminToken } })
        .then(function (res) { return res.ok ? res.json() : null; })
        .then(function (st) {
          if (!st) { misses = noteUpdateUnreachable(misses); return; }
          misses = 0;
          if (st.running) {
            renderUpdateProgress(st.log, t('update.running'), null);
            return;
          }
          stopUpdatePolling();
          renderUpdateProgress(st.log, '', null);
          finishUpdate(st);
        })
        .catch(function () { misses = noteUpdateUnreachable(misses); });
    }, 1500);
  }
  function stopUpdatePolling() {
    if (updatePoller) { clearInterval(updatePoller); updatePoller = null; }
  }
  // A poll that fails means the proxy is restarting, not that the update broke:
  // keep waiting, and only call it a failure once the service stays silent well
  // past any plausible restart. Returns the updated miss count for the caller to
  // keep, since a parameter would not survive the next tick.
  function noteUpdateUnreachable(misses) {
    misses += 1;
    const logText = $('updateLogArea') ? $('updateLogArea').textContent : '';
    if (misses > 40) { // ~60s of silence
      stopUpdatePolling();
      renderUpdateProgress(logText, t('update.unreachable'), 'error');
      return misses;
    }
    renderUpdateProgress(logText, t('update.restarting'), null);
    return misses;
  }
  function finishUpdate(st) {
    if (st.exitCode === 0) {
      renderUpdateProgress(st.log, t('update.reloadHint'), 'ok');
      setTimeout(function () { location.reload(); }, 1500);
      return;
    }
    renderUpdateProgress(st.log, t('update.failedHint'), 'error');
  }
  function showUpdateStatusModal(status, title, message, latest) {
    const current = currentVersion.replace(/^v/i, '');
    const isError = status === 'error';
    $('updateBody').innerHTML =
      '<div class="update-shell">' +
      '<div class="text-center mb-5">' +
      '<div class="update-result-icon update-status-icon update-result-' + (isError ? 'error' : 'success') + '">' +
      '<i class="fa-solid ' + (isError ? 'fa-triangle-exclamation' : 'fa-circle-check') + '"></i>' +
      '</div>' +
      '<p class="text-base font-semibold ' + (isError ? 'danger-text' : 'success-text') + '">' + escapeHtml(title) + '</p>' +
      '<p class="text-sm mt-2 muted-text">' + escapeHtml(message) + '</p>' +
      '</div>' +
      '<div class="update-version-grid">' +
      '<div class="update-version-card update-version-card-current"><p class="update-version-label">' + escapeHtml(t('update.current')) + '</p><p class="update-version-value update-version-value-current">' + escapeHtml(current || '-') + '</p></div>' +
      '<div class="update-version-card' + (!isError ? ' update-version-card-latest' : '') + '"><p class="update-version-label">' + escapeHtml(t('update.latest')) + '</p><p class="update-version-value' + (!isError ? ' update-version-value-success' : '') + '">' + escapeHtml(latest || '-') + '</p></div>' +
      '</div>' +
      '</div>';
    openDialog('updateModal');
  }
  function closeUpdateModal() { closeDialog('updateModal'); }

  // Tabs
  function switchTab(tab) {
    // The identity forensics panel now lives inside the model-check tab; map a
    // stale persisted tab name so an existing session does not blank the view.
    if (tab === 'identity') tab = 'svgtest';
    localStorage.setItem('kiro_activeTab', tab);
    qsa('.tab').forEach(el => el.classList.toggle('active', el.dataset.tab === tab));
    qsa('.tab-content').forEach(c => c.classList.add('hidden'));
    $('tab' + tab.charAt(0).toUpperCase() + tab.slice(1)).classList.remove('hidden');
    if (tab === 'usage') { if (typeof initUsagePage === 'function') initUsagePage(); }
    else { if (typeof destroyUsagePage === 'function') destroyUsagePage(); }
    if (tab === 'quota') { if (typeof initQuotaPage === 'function') initQuotaPage(); }
    else { if (typeof destroyQuotaPage === 'function') destroyQuotaPage(); }
    if (tab === 'logs') { if (typeof initLogsPage === 'function') initLogsPage(); }
    else { if (typeof destroyLogsPage === 'function') destroyLogsPage(); }
    if (tab === 'svgtest') {
      if (typeof initSvgTestPage === 'function') initSvgTestPage();
      if (typeof initIdentityPage === 'function') initIdentityPage();
    }
    if (tab === 'accounts') { if (typeof loadCombos === 'function') loadCombos(); }
    if (tab === 'capabilities') { if (typeof initCapabilitiesPage === 'function') initCapabilitiesPage(); }
    if (tab === 'api') { renderCliTools(); if (apiKeysCache.length === 0) loadApiKeys(); loadCliToolStatus(); }
  }
  // Event wiring
  function bindLoginEvents() {
    $('loginBtn').addEventListener('click', login);
    $('pwdField').addEventListener('keypress', e => { if (e.key === 'Enter') login(); });

    const pwdToggle = $('pwdToggle');
    if (pwdToggle) {
      pwdToggle.addEventListener('click', () => {
        const f = $('pwdField');
        const willShow = f.type === 'password';
        f.type = willShow ? 'text' : 'password';
        pwdToggle.dataset.shown = String(willShow);
        pwdToggle.setAttribute('aria-label', willShow ? t('login.hidePassword') : t('login.showPassword'));
        pwdToggle.innerHTML = willShow
          ? '<i class="fa-solid fa-eye-slash"></i>'
          : '<i class="fa-solid fa-eye"></i>';
      });
    }
  }

  function bindCliToolEvents() {
    $('cliManualConfigClose').addEventListener('click', () => closeDialog('cliManualConfigModal'));
    bindDialogBackdropClose('cliManualConfigModal', () => closeDialog('cliManualConfigModal'));
  }

  function bindShellEvents() {
    const checkUpdateBtn = $('checkUpdateBtn');
    if (checkUpdateBtn) checkUpdateBtn.addEventListener('click', () => checkUpdate(true));

    const shutdownBtn = $('shutdownBtn');
    if (shutdownBtn) shutdownBtn.addEventListener('click', async () => {
      if (!confirm(t('footer.shutdownConfirm'))) return;
      shutdownBtn.disabled = true;
      try {
        await api('/shutdown', { method: 'POST' });
        toast(t('footer.shutdownSent'), 'primary');
      } catch (e) {
        toast(t('footer.shutdownSent'), 'primary');
      }
    });

    document.body.addEventListener('click', e => {
      if (!e.target.closest('.custom-select')) closeAllCustomSelects();
      const lb = e.target.closest('.lang-btn');
      if (lb) setLang(lb.dataset.lang);
      const lt = e.target.closest('.lang-toggle');
      if (lt) toggleLang();
    });
    window.addEventListener('resize', positionOpenCustomSelects);
    window.addEventListener('scroll', positionOpenCustomSelects, true);

    $('loginThemeToggle').addEventListener('click', toggleTheme);
    $('mainThemeToggle').addEventListener('click', toggleTheme);
    $('logoutBtn').addEventListener('click', logout);
    var brandWrap = $('brandWrap');
    if (brandWrap) brandWrap.addEventListener('click', function() { switchTab('accounts'); });
    // Also watch for clicks on brand inside brandWrap (favicon + text)
    document.querySelectorAll('.brand').forEach(function(el) {
      if (!el.closest('#brandWrap')) {
        el.addEventListener('click', function() { switchTab('accounts'); });
      }
    });

    qsa('#tabBar .tab').forEach(tab => tab.addEventListener('click', () => switchTab(tab.dataset.tab)));

    qsa('[data-copy]').forEach(btn => btn.addEventListener('click', async () => {
      const id = btn.dataset.copy;
      const target = $(id);
      if (!target) return;
      try {
        await copyText(target.dataset.rawValue || target.textContent);
        toast(t('common.copied'), 'primary');
      } catch (e) {
        toast(t('common.failed'), 'error');
      }
    }));
  }

  function bindAccountEvents() {
    $('privacyModeToggle').addEventListener('change', e => {
      privacyModeEnabled = e.target.checked;
      localStorage.setItem('privacyMode', privacyModeEnabled);
      renderAccounts();
    });

    $('exportBtn').addEventListener('click', showExportModal);
    $('refreshAllModelsBtn').addEventListener('click', refreshAllModels);
    $('refreshAllAccountsBtn').addEventListener('click', refreshAllAccounts);
    $('reauthAllBannedBtn').addEventListener('click', reauthAllBanned);
    $('addAccountBtn').addEventListener('click', () => showModal('add'));

    // Available models card → toggle panel
    const statModelsCard = $('statModelsCard');
    if (statModelsCard) statModelsCard.addEventListener('click', toggleModelsPanel);
    const modelsPanelClose = $('modelsPanelClose');
    if (modelsPanelClose) modelsPanelClose.addEventListener('click', () => {
      const p = $('modelsPanel'); if (p) p.classList.add('hidden');
    });

    $('selectAllCheckbox').addEventListener('change', e => toggleSelectAll(e.target.checked));
    qsa('[data-batch]').forEach(b => b.addEventListener('click', () => {
      const a = b.dataset.batch;
      if (a === 'refreshModels') batchRefreshModels();
      else if (a === 'delete') batchDelete();
      else batchAction(a);
    }));

    // Free-text input is debounced (one event per keystroke, full list rebuild);
    // the select is a discrete choice and renders immediately.
    $('filterSearch').addEventListener('input', () => onFilterChange({ debounce: true }));
    $('filterStatusSelect').addEventListener('change', () => onFilterChange());
    // The category select was rendered and kept in visual sync by the custom
    // select layer, but never wired to the filter: onFilterChange reads its
    // value, so nothing re-read it after a choice and the list stayed
    // unfiltered. Same discrete-choice contract as the status select.
    const filterCategoryEl = $('filterCategorySelect');
    if (filterCategoryEl) filterCategoryEl.addEventListener('change', () => onFilterChange());

    $('accountsList').addEventListener('click', e => {
      // Section headers are checked before the card controls: a header contains
      // no card, but a click inside a collapsed/expanded section must not be
      // read as a header toggle either.
      const deleteBtn = e.target.closest('[data-group-delete]');
      if (deleteBtn) { deleteGroupAccounts(deleteBtn.dataset.groupDelete); return; }
      const header = e.target.closest('[data-group-toggle]');
      if (header) { toggleGroupCollapsed(header.dataset.groupToggle); return; }
      const cb = e.target.closest('.account-checkbox');
      if (cb) {
        toggleSelectAccount(cb.dataset.id);
        const card = cb.closest('.account-card');
        if (card) card.classList.toggle('selected', cb.checked);
        return;
      }
      const btn = e.target.closest('button[data-action]');
      if (!btn) return;
      const id = btn.dataset.id;
      const action = btn.dataset.action;
      if (action === 'refresh') refreshAccount(id, btn.closest('.account-card'));
      else if (action === 'detail') showDetail(id);
      else if (action === 'copyJSON') copyAccountJSON(id, btn);
      else if (action === 'copyVerifyLink') copyVerifyLink(btn.dataset.copyVerifyLink, btn);
      else if (action === 'toggle') toggleAccount(id, btn.dataset.enabled === 'true');
      else if (action === 'test') testAccount(id);
      else if (action === 'delete') deleteAccount(id);
      else if (action === 'refreshCredits') refreshAccountCredits(id, btn.closest('.account-card'));
      else if (action === 'refreshToken') refreshAccountToken(id);
      else if (action === 'resetQuota') resetAccountQuota(id, btn.closest('.account-card'));
      else if (action === 'probeCapabilities') probeAccountCapabilities(id, btn);
      else if (action === 'loginAgain') loginCodexAgain(id);
      else if (action === 'changeCodexPassword') changeCodexPassword(id);
      else if (action === 'gommoPlayground') gommoPlayground(id);
    });

    // Section headers are focusable, so they must answer the keyboard too:
    // reaching one by Tab and pressing Enter should collapse it.
    $('accountsList').addEventListener('keydown', e => {
      if (e.key !== 'Enter' && e.key !== ' ') return;
      const header = e.target.closest('[data-group-toggle]');
      if (!header) return;
      e.preventDefault();
      toggleGroupCollapsed(header.dataset.groupToggle);
    });
  }

  function bindSettingsEvents() {
    $('saveRequireApiKeyBtn').addEventListener('click', saveRequireApiKey);
    $('saveOverUsageBtn').addEventListener('click', saveOverUsageConfig);
    $('savePromptCacheBtn').addEventListener('click', savePromptCacheConfig);
    $('saveThinkingBtn').addEventListener('click', saveThinkingConfig);
    $('saveEndpointBtn').addEventListener('click', saveEndpointConfig);
    $('changePasswordBtn').addEventListener('click', changePassword);
    $('proxyType').addEventListener('change', onProxyTypeChange);
    $('saveProxyBtn').addEventListener('click', saveProxyConfig);
    $('resetStatsBtn').addEventListener('click', resetStats);
    bindApiKeyEvents();

    if ($('agPatchBtn')) $('agPatchBtn').addEventListener('click', patchAntigravity);
    if ($('agRestoreBtn')) $('agRestoreBtn').addEventListener('click', restoreAntigravity);
    if ($('addAgModelBtn')) $('addAgModelBtn').addEventListener('click', addAgModel);
    if ($('saveAgModelsBtn')) $('saveAgModelsBtn').addEventListener('click', saveAgCustomModels);

    if ($('agCustomModelsList')) {
      $('agCustomModelsList').addEventListener('input', e => {
        const idx = e.target.dataset.agIdx;
        const field = e.target.dataset.agField;
        if (idx != null && field && agCustomModels[idx]) agCustomModels[idx][field] = e.target.value;
      });
      $('agCustomModelsList').addEventListener('change', e => {
        if (e.target.dataset.agToggle != null) {
          const idx = parseInt(e.target.dataset.agToggle, 10);
          if (agCustomModels[idx]) agCustomModels[idx].enabled = e.target.checked;
        }
        if (e.target.dataset.agField === 'target') {
          const idx = parseInt(e.target.dataset.agIdx, 10);
          if (agCustomModels[idx]) {
            const val = e.target.value;
            agCustomModels[idx].target = val;
            const stdFn = window.standardizeDisplayName || (typeof standardizeDisplayName === 'function' ? standardizeDisplayName : null);
            const newDisp = stdFn ? stdFn(val) : val;
            agCustomModels[idx].displayName = newDisp;
            const row = e.target.closest('.rule-card');
            if (row) {
              const nameInput = row.querySelector('[data-ag-field="displayName"]');
              if (nameInput) nameInput.value = newDisp;
            }
          }
        }
      });
      $('agCustomModelsList').addEventListener('click', e => {
        const rm = e.target.closest('[data-ag-remove]');
        if (rm) {
          const idx = parseInt(rm.dataset.agRemove, 10);
          agCustomModels.splice(idx, 1);
          renderAgCustomModels();
        }
      });
    }
  }

  function bindPromptFilterEvents() {
    $('savePromptFilterBtn').addEventListener('click', savePromptFilter);
    $('addRuleRegexBtn').addEventListener('click', () => addPromptRule('regex'));
    $('addRuleContainsBtn').addEventListener('click', () => addPromptRule('lines-containing'));

    $('promptFilterRules').addEventListener('input', e => {
      const idx = e.target.dataset.ruleIdx;
      const field = e.target.dataset.ruleField;
      if (idx != null && field) promptRules[idx][field] = e.target.value;
    });
    $('promptFilterRules').addEventListener('change', e => {
      if (e.target.dataset.ruleToggle != null) {
        promptRules[e.target.dataset.ruleToggle].enabled = e.target.checked;
        renderPromptRules();
      }
    });
    $('promptFilterRules').addEventListener('click', e => {
      const rm = e.target.closest('[data-rule-remove]');
      if (rm) { promptRules.splice(parseInt(rm.dataset.ruleRemove, 10), 1); renderPromptRules(); }
    });
  }

  function bindModalEvents() {
    $('addModalClose').addEventListener('click', closeModal);
    $('detailModalClose').addEventListener('click', closeDetailModal);
    $('exportModalClose').addEventListener('click', closeExportModal);
    $('testModalClose').addEventListener('click', closeTestModal);
    $('gommoModalClose').addEventListener('click', closeGommoModal);
    $('updateModalClose').addEventListener('click', closeUpdateModal);
    [
      ['addModal', closeModal],
      ['detailModal', closeDetailModal],
      ['exportModal', closeExportModal],
      ['testModal', closeTestModal],
      ['gommoModal', closeGommoModal],
      ['updateModal', closeUpdateModal],
      ['confirmModal', () => closeConfirm(false)],
    ].forEach(([id, fn]) => bindDialogBackdropClose(id, fn));

    $('modalBody').addEventListener('click', e => {
      const m = e.target.closest('[data-method]');
      if (m) { showModal(m.dataset.method); return; }
      const g = e.target.closest('[data-modal-goto]');
      if (g) { showModal(g.dataset.modalGoto); return; }
      if (e.target.dataset.closeAdd) closeModal();
    });
  }

  function bindDetailEvents() {
    $('detailBody').addEventListener('click', e => {
      if (e.target.id === 'generateMachineIdBtn') { generateMachineId(); return; }
      const b = e.target.closest('[data-detail-action]');
      if (!b) return;
      const id = b.dataset.id;
      const a = b.dataset.detailAction;
      if (a === 'saveNickname') saveNickname(id);
      else if (a === 'saveMachineId') saveMachineId(id);
      else if (a === 'saveWeight') saveWeight(id);
      else if (a === 'toggleOverage') toggleOverageSwitch(id, b);
      else if (a === 'refreshOverage') refreshAccountOverage(id);
      else if (a === 'saveProxyURL') saveProxyURL(id);
      else if (a === 'loadModels') loadModels(id);
      else if (a === 'refreshModels') refreshAccountModels(id);
      else if (a === 'refreshCredits') refreshAccountCredits(id);
      else if (a === 'refreshToken') refreshAccountToken(id);
      else if (a === 'restoreCodexRefreshToken') restoreCodexRefreshToken(id);
      else if (a === 'saveCodexImageModel') saveCodexImageModel(id);
      else if (a === 'saveImageModel') saveImageModel(id);
      else if (a === 'saveGommoSettings') saveGommoSettings(id);
      else if (a === 'loadAllowedModels') loadAllowedModelsCatalog(id, true);
      else if (a === 'allowedModelsNone') clearAllowedModels();
      else if (a === 'saveAllowedModels') saveAllowedModels(id);
      else if (a === 'refresh') refreshAccount(id);
    });
    // Checkbox state lives in the DOM between renders; mirror it into the
    // picker state on every toggle so the summary line and the eventual save
    // cannot drift from what the operator sees.
    $('detailBody').addEventListener('change', e => {
      if (e.target && e.target.classList && e.target.classList.contains('allowedModelBox')) {
        syncAllowedModelsFromDom();
      }
    });
  }

  function bindTestEvents() {
    $('testBody').addEventListener('click', e => {
      if (e.target.id === 'testLogClear') { clearTestLog(); return; }
      if (e.target.id === 'testModalCancelBtn') { closeTestModal(); return; }
      // Same copy action as the account card's, reached from the test log's
      // verification link.
      const copyLink = e.target.closest('[data-action="copyVerifyLink"]');
      if (copyLink) { copyVerifyLink(copyLink.dataset.copyVerifyLink, copyLink); return; }
      const mode = e.target.closest('[data-test-mode]');
      if (mode) {
        testModalMode = mode.dataset.testMode === 'image' ? 'image' : mode.dataset.testMode === 'search' ? 'search' : 'chat';
        renderTestModal();
        return;
      }
      const action = e.target.closest('[data-test-action]');
      if (action && action.dataset.testAction === 'refresh-image-models') {
        refreshTestImageModels(testModalAccountId);
        return;
      }
      const run = e.target.closest('#testRunBtn');
      if (run) runTestAccount(run.dataset.id, getTestRequest());
    });
    $('testBody').addEventListener('keydown', e => {
      if (e.key !== 'Enter') return;
      if (!e.target.closest('#testModelChoice, #testSearchQuery, #testSearchURL, #testImageModelCustom')) return;
      const run = $('testRunBtn');
      if (!run || run.disabled) return;
      e.preventDefault();
      runTestAccount(run.dataset.id, getTestRequest());
    });
  }

  function wireEvents() {
    bindLoginEvents();
    bindShellEvents();
    bindAccountEvents();
    bindSettingsEvents();
    bindPromptFilterEvents();
    bindComboEvents();
    bindModalEvents();
    bindDetailEvents();
    bindTestEvents();
    bindCliToolEvents();
  }

  // Init
  async function init() {
    initTheme();
    await loadLocale(currentLang);
    if (currentLang !== 'zh') await loadLocale('zh');
    applyTranslations();
    initCustomSelectObserver();
    initPrivacyMode();
    initRememberMe();
    const yr = $('footerYear');
    if (yr) yr.textContent = new Date().getFullYear();
    wireEvents();
    if (adminToken) tryAutoLogin();
    startStatsPolling();
  }

  // Header stats polling. Previously a bare setInterval with no clearInterval
  // anywhere, so it kept firing on a hidden/background tab forever — the exact
  // pattern that pins a browser's CPU on a dashboard left open overnight.
  let statsTimer = null;

  function statsPollDue() {
    // Skip while the tab is hidden: the header is not visible, so the fetch is
    // pure waste. The visibilitychange handler does one catch-up fetch on
    // return, so the numbers are never stale once the tab is looked at again.
    if (document.hidden) return false;
    return !$('mainPage').classList.contains('hidden');
  }

  function startStatsPolling() {
    stopStatsPolling();
    statsTimer = setInterval(() => {
      if (statsPollDue()) loadStats();
    }, 10000);
  }

  function stopStatsPolling() {
    if (statsTimer) {
      clearInterval(statsTimer);
      statsTimer = null;
    }
  }

  document.addEventListener('visibilitychange', () => {
    if (document.hidden) return;
    // Catch up immediately instead of waiting out the remaining interval.
    if (!$('mainPage').classList.contains('hidden')) loadStats();
  });

  window.addEventListener('pagehide', stopStatsPolling);

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
