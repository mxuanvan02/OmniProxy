'use strict';

// OmniProxy — Model identity forensics panel.
//
// Two operator actions, both explicitly manual because each one spends real
// tokens (one upstream request per probe per model):
//
//   capture — run the probes against a trusted account and freeze the scores as
//             the baseline for that model
//   audit   — run the same probes against a suspect account and compare
//
// Nothing here runs on a timer, and nothing runs on tab load. Opening the tab
// only reads the stored baselines.

const identityState = {
  accounts: [],
  running: false,
  bound: false,
  loaded: false,
};

function identityEl(id) {
  return document.getElementById(id);
}

function identityEscape(value) {
  if (typeof window.escapeHtml === 'function') return window.escapeHtml(String(value == null ? '' : value));
  return String(value == null ? '' : value)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;');
}

async function loadIdentityAccounts() {
  const sel = identityEl('identityAccount');
  if (!sel) return;
  try {
    const res = await api('/accounts');
    const d = await res.json();
    const list = Array.isArray(d) ? d : (Array.isArray(d.accounts) ? d.accounts : []);
    identityState.accounts = list.filter(a => a && a.id && a.enabled !== false);
  } catch (e) {
    identityState.accounts = [];
  }

  sel.innerHTML = '';
  if (identityState.accounts.length === 0) {
    const opt = document.createElement('option');
    opt.value = '';
    opt.textContent = t('identity.noAccounts');
    sel.appendChild(opt);
    return;
  }
  identityState.accounts.forEach(a => {
    const opt = document.createElement('option');
    opt.value = a.id;
    const label = a.nickname || a.email || a.id;
    opt.textContent = a.provider ? label + ' — ' + a.provider : label;
    sel.appendChild(opt);
  });
}

function identitySelectedModel() {
  const el = identityEl('identityModel');
  return el ? String(el.value || '').trim() : '';
}

function identitySelectedAccount() {
  const el = identityEl('identityAccount');
  return el ? String(el.value || '').trim() : '';
}

function identityProbeRows(probes) {
  if (!Array.isArray(probes) || probes.length === 0) {
    return '<p class="muted-text">' + identityEscape(t('identity.noProbes')) + '</p>';
  }
  let html = '<table class="table"><thead><tr>' +
    '<th>' + identityEscape(t('identity.probe')) + '</th>' +
    '<th>' + identityEscape(t('identity.score')) + '</th>' +
    '<th>' + identityEscape(t('identity.tokens')) + '</th>' +
    '<th>' + identityEscape(t('identity.latency')) + '</th>' +
    '</tr></thead><tbody>';
  probes.forEach(p => {
    const tokens = (p.promptTokens || 0) + (p.outputTokens || 0);
    html += '<tr>' +
      '<td>' + identityEscape(p.probeId) + '</td>' +
      '<td>' + identityEscape(p.score) + ' / ' + identityEscape(p.maxScore) + '</td>' +
      '<td>' + identityEscape(tokens) + '</td>' +
      '<td>' + identityEscape(p.latencyMs) + ' ms</td>' +
      '</tr>';
  });
  return html + '</tbody></table>';
}

function identityVerdictClass(verdict) {
  if (verdict === 'drift') return 'message-error';
  if (verdict === 'match') return 'message-success';
  return 'message-warning';
}

function renderIdentityVerdict(data) {
  const box = identityEl('identityVerdict');
  if (!box) return;

  const v = data.verdict || {};
  const cls = identityVerdictClass(v.verdict);
  const deltaPct = (typeof v.scoreDelta === 'number') ? (v.scoreDelta * 100).toFixed(1) : '0.0';

  let html = '<div class="message ' + cls + '"><p><strong>' +
    identityEscape(t('identity.verdictLabel')) + ' ' +
    identityEscape(String(v.verdict || 'inconclusive').toUpperCase()) +
    '</strong> — ' + identityEscape(t('identity.lossLabel')) + ' ' + identityEscape(deltaPct) + '%</p>';
  if (Array.isArray(v.reasons) && v.reasons.length > 0) {
    html += '<ul>' + v.reasons.map(r => '<li>' + identityEscape(r) + '</li>').join('') + '</ul>';
  }
  html += '</div>';

  html += '<p class="muted-text">' + identityEscape(t('identity.baselineFrom')) + ': ' +
    identityEscape(data.baselineAccount || '—') + '</p>';

  html += identityProbeRows(data.probes);
  box.innerHTML = html;
}

async function identityCapture() {
  if (identityState.running) return;
  const model = identitySelectedModel();
  const accountId = identitySelectedAccount();
  if (!model) { toast(t('identity.needModel'), 'warning'); return; }
  if (!accountId) { toast(t('identity.needAccount'), 'warning'); return; }

  // Capture overwrites an existing baseline for the same model, so an
  // accidental click would silently replace a trusted reference with whatever
  // the selected account happens to serve today.
  const ok = await confirmAction(t('identity.captureConfirm', model), {
    title: t('identity.capture'),
    confirmText: t('identity.capture'),
  });
  if (!ok) return;

  identityState.running = true;
  const btn = identityEl('identityCaptureBtn');
  if (btn) btn.disabled = true;
  try {
    const noteEl = identityEl('identityNote');
    const res = await api('/identity/capture', {
      method: 'POST',
      body: JSON.stringify({ model, accountId, note: noteEl ? noteEl.value : '' }),
    });
    const d = await res.json();
    if (!res.ok || d.error) {
      toast(t('identity.captureFailed') + ': ' + (d.error || res.status), 'error', { duration: 8000 });
      return;
    }
    toast(t('identity.captureOk'), 'success');
    const box = identityEl('identityVerdict');
    if (box) {
      box.innerHTML = '<div class="message message-success"><p><strong>' +
        identityEscape(t('identity.captureOk')) + '</strong></p></div>' +
        identityProbeRows(d.probes);
    }
    await loadIdentityBaselines();
  } catch (e) {
    toast(t('identity.captureFailed') + ': ' + (e && e.message ? e.message : e), 'error', { duration: 8000 });
  } finally {
    identityState.running = false;
    if (btn) btn.disabled = false;
  }
}

async function identityAudit() {
  if (identityState.running) return;
  const model = identitySelectedModel();
  const accountId = identitySelectedAccount();
  if (!model) { toast(t('identity.needModel'), 'warning'); return; }
  if (!accountId) { toast(t('identity.needAccount'), 'warning'); return; }

  identityState.running = true;
  const btn = identityEl('identityAuditBtn');
  if (btn) btn.disabled = true;
  try {
    const res = await api('/identity/audit', {
      method: 'POST',
      body: JSON.stringify({ model, accountId }),
    });
    const d = await res.json();
    if (!res.ok || d.error) {
      toast(t('identity.auditFailed') + ': ' + (d.error || res.status), 'error', { duration: 8000 });
      return;
    }
    renderIdentityVerdict(d);
  } catch (e) {
    toast(t('identity.auditFailed') + ': ' + (e && e.message ? e.message : e), 'error', { duration: 8000 });
  } finally {
    identityState.running = false;
    if (btn) btn.disabled = false;
  }
}

async function loadIdentityBaselines() {
  const box = identityEl('identityBaselines');
  if (!box) return;
  try {
    const res = await api('/identity/baselines');
    const d = await res.json();
    const rows = Array.isArray(d.baselines) ? d.baselines : [];
    if (rows.length === 0) {
      box.innerHTML = '<p class="muted-text">' + identityEscape(t('identity.noBaselines')) + '</p>';
      return;
    }
    let html = '<table class="table"><thead><tr>' +
      '<th>' + identityEscape(t('identity.model')) + '</th>' +
      '<th>' + identityEscape(t('identity.family')) + '</th>' +
      '<th>' + identityEscape(t('identity.sourceAccount')) + '</th>' +
      '<th>' + identityEscape(t('identity.capturedAt')) + '</th>' +
      '</tr></thead><tbody>';
    rows.forEach(b => {
      const when = b.capturedAt ? new Date(b.capturedAt * 1000).toLocaleString() : '—';
      html += '<tr>' +
        '<td>' + identityEscape(b.model) + '</td>' +
        '<td>' + identityEscape(b.family) + '</td>' +
        '<td>' + identityEscape(b.sourceAccount) + '</td>' +
        '<td>' + identityEscape(when) + '</td>' +
        '</tr>';
    });
    box.innerHTML = html + '</tbody></table>';
  } catch (e) {
    box.innerHTML = '<p class="muted-text">' + identityEscape(t('identity.loadFailed')) + '</p>';
  }
}

function initIdentityPage() {
  if (!identityState.bound) {
    identityState.bound = true;
    const captureBtn = identityEl('identityCaptureBtn');
    if (captureBtn) captureBtn.addEventListener('click', identityCapture);
    const auditBtn = identityEl('identityAuditBtn');
    if (auditBtn) auditBtn.addEventListener('click', identityAudit);
    const refreshBtn = identityEl('identityRefreshBtn');
    if (refreshBtn) refreshBtn.addEventListener('click', () => { loadIdentityAccounts(); loadIdentityBaselines(); });
  }
  if (!identityState.loaded) {
    identityState.loaded = true;
    loadIdentityAccounts();
  }
  loadIdentityBaselines();
}

window.initIdentityPage = initIdentityPage;
