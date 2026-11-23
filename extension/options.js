'use strict';

// options.js —— 设置页：服务地址、API Token、历史同步开关、连接测试、域名授权。

const el = function (id) {
  return document.getElementById(id);
};

const ui = {};
let statusTimer = 0;

document.addEventListener('DOMContentLoaded', function () {
  ui.baseUrl = el('baseUrl');
  ui.token = el('token');
  ui.toggleToken = el('toggleToken');
  ui.historySync = el('historySync');
  ui.saveBtn = el('saveBtn');
  ui.testBtn = el('testBtn');
  ui.status = el('status');
  ui.syncInfo = el('syncInfo');
  ui.resetBtn = el('resetBtn');
  ui.originText = el('originText');
  ui.permState = el('permState');
  ui.authBtn = el('authBtn');
  ui.shortcutLink = el('shortcutLink');

  bindEvents();
  init().catch(function (err) {
    setStatus('初始化失败：' + errText(err), 'err');
  });
});

function bindEvents() {
  ui.saveBtn.addEventListener('click', onSave);
  ui.testBtn.addEventListener('click', onTest);
  ui.authBtn.addEventListener('click', onAuthorize);
  ui.resetBtn.addEventListener('click', onReset);
  ui.toggleToken.addEventListener('click', toggleTokenVisibility);
  ui.baseUrl.addEventListener('input', refreshPermissionState);
  ui.shortcutLink.addEventListener('click', function (event) {
    event.preventDefault();
    chrome.tabs.create({ url: 'chrome://extensions/shortcuts' });
  });
}

async function init() {
  const settings = await getSettings();
  ui.baseUrl.value = settings.baseUrl;
  ui.token.value = settings.token;
  ui.historySync.checked = settings.historySync;
  await refreshPermissionState();
  await renderSyncInfo();
  if (settings.token) {
    await onTest(true);
  }
}

// ---------------------------------------------------------------- 状态提示

function setStatus(text, kind) {
  ui.status.textContent = text;
  ui.status.className = 'status ' + (kind || '');
  clearTimeout(statusTimer);
  if (kind !== 'err') {
    statusTimer = setTimeout(function () {
      ui.status.className = 'status hidden';
    }, 5000);
  }
}

function validateBaseUrl() {
  const raw = String(ui.baseUrl.value || '').trim();
  if (!raw) return { error: '请填写服务地址' };
  const candidate = /^[a-z][a-z0-9+.-]*:\/\//i.test(raw) ? raw : 'https://' + raw;
  let parsed;
  try {
    parsed = new URL(candidate);
  } catch (err) {
    return { error: '服务地址格式不正确' };
  }
  if (/(^|\.)example\.com$/i.test(parsed.hostname)) {
    return { error: '默认地址只是占位符，请填写你自己部署的服务地址' };
  }
  if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') {
    return { error: '服务地址仅支持 http/https' };
  }
  return { value: normalizeBaseUrl(candidate) };
}

async function settingsFromForm() {
  const checked = ui.historySync.checked;
  const base = validateBaseUrl();
  return {
    baseUrl: base.value || normalizeBaseUrl(ui.baseUrl.value),
    token: String(ui.token.value || '').trim(),
    historySync: checked,
  };
}

// ---------------------------------------------------------------- 保存 / 测试

async function onSave() {
  const base = validateBaseUrl();
  if (base.error) {
    setStatus(base.error, 'err');
    ui.baseUrl.focus();
    return;
  }
  ui.saveBtn.disabled = true;
  try {
    const saved = await saveSettings({
      baseUrl: base.value,
      token: ui.token.value,
      historySync: ui.historySync.checked,
    });
    ui.baseUrl.value = saved.baseUrl;
    ui.token.value = saved.token;
    try {
      await chrome.runtime.sendMessage({ type: 'settings-changed' });
    } catch (err) {
      /* service worker 会被消息唤醒，失败不影响保存结果 */
    }
    setStatus('设置已保存', 'ok');
    await refreshPermissionState();
    await renderSyncInfo();
  } catch (err) {
    setStatus('保存失败：' + errText(err), 'err');
  } finally {
    ui.saveBtn.disabled = false;
  }
}

async function onTest(silent) {
  const settings = await settingsFromForm();
  const pattern = originPattern(settings.baseUrl);
  const granted = await hasHostPermission(pattern);
  if (!granted) {
    if (!silent) {
      setStatus('该域名未授权，请先点击下方「授权访问该域名」', 'warn');
    }
    return;
  }
  if (!silent) {
    ui.testBtn.disabled = true;
    setStatus('测试中…', 'warn');
  }
  try {
    const res = await apiHealth(settings);
    if (res.ok) {
      const detail = describeHealth(res.data);
      setStatus(detail ? '连接成功 · ' + detail : '连接成功', 'ok');
    } else if (res.unauthorized) {
      setStatus('401 未授权：请检查 API Token', 'err');
    } else {
      setStatus('连接失败：' + (res.error || '未知错误'), 'err');
    }
  } catch (err) {
    setStatus('连接失败：' + errText(err), 'err');
  } finally {
    if (!silent) ui.testBtn.disabled = false;
  }
}

// ---------------------------------------------------------------- 域名授权

async function hasHostPermission(pattern) {
  if (!pattern) return false;
  try {
    return await chrome.permissions.contains({ origins: [pattern] });
  } catch (err) {
    return false;
  }
}

async function refreshPermissionState() {
  const base = validateBaseUrl();
  const pattern = originPattern(base.value || ui.baseUrl.value);
  ui.originText.textContent = pattern || '—';
  const granted = await hasHostPermission(pattern);
  ui.permState.textContent = granted ? '已授权' : '未授权';
  ui.permState.className = 'tag ' + (granted ? 'ok' : 'err');
}

async function onAuthorize() {
  const base = validateBaseUrl();
  if (base.error) {
    setStatus(base.error, 'err');
    ui.baseUrl.focus();
    return;
  }
  const pattern = originPattern(base.value);
  if (!pattern) {
    setStatus('无法解析服务地址', 'err');
    return;
  }
  // chrome.permissions.request 必须在用户手势内调用，这里不做任何前置 await。
  try {
    const granted = await chrome.permissions.request({ origins: [pattern] });
    setStatus(granted ? '已授权 ' + pattern : '授权被取消', granted ? 'ok' : 'warn');
  } catch (err) {
    setStatus('授权失败：' + errText(err), 'err');
  }
  await refreshPermissionState();
}

// ---------------------------------------------------------------- 同步信息

async function renderSyncInfo() {
  let stored = {};
  try {
    stored = await chrome.storage.local.get([STORAGE_LAST_SYNC, STORAGE_HISTORY_CURSOR, STORAGE_SYNC_RETRY]);
  } catch (err) {
    stored = {};
  }
  const last = stored[STORAGE_LAST_SYNC] || null;
  const cursor = Number(stored[STORAGE_HISTORY_CURSOR]) || 0;
  const retry = stored[STORAGE_SYNC_RETRY] || null;
  const lines = [];
  if (last && last.at) {
    lines.push(last.ok ? '上次同步：成功' : '上次同步：失败');
    lines.push('时间：' + formatTime(last.at) + ' · 新增 ' + (last.sent || 0) + ' 条');
    if (last.error) lines.push('错误：' + last.error);
  } else {
    lines.push('上次同步：尚未同步（首次将回溯最近 7 天）');
  }
  if (cursor) lines.push('当前游标：' + formatTime(cursor));
  if (retry && retry.nextAt) lines.push('退避：' + formatTime(retry.nextAt) + ' 后重试');
  ui.syncInfo.textContent = lines.join('\n');
  ui.syncInfo.style.whiteSpace = 'pre-line';
}

async function onReset() {
  const ok = window.confirm(
    '重置同步游标？下次同步会重新上报最近 7 天的浏览历史，服务端会按 url+visitTime 去重。'
  );
  if (!ok) return;
  try {
    await chrome.storage.local.remove([STORAGE_HISTORY_CURSOR, STORAGE_SYNC_RETRY, STORAGE_LAST_SYNC]);
    setStatus('已重置同步游标与同步状态', 'ok');
    await renderSyncInfo();
  } catch (err) {
    setStatus('重置失败：' + errText(err), 'err');
  }
}

function toggleTokenVisibility() {
  if (ui.token.type === 'password') {
    ui.token.type = 'text';
    ui.toggleToken.textContent = '隐藏';
  } else {
    ui.token.type = 'password';
    ui.toggleToken.textContent = '显示';
  }
}
