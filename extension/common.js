'use strict';

// common.js —— background / popup / options 三者共用的设置读取与 HTTP 层。
// 由 background.js 通过 importScripts 加载，也由 popup.html / options.html 以 <script> 引入。
// 约束：纯原生 JS，无构建步骤、无第三方依赖、无远程代码、无 eval。

const DEFAULT_BASE_URL = 'https://bookmark.example.com';

const STORAGE_SETTINGS = 'settings';
const STORAGE_HISTORY_CURSOR = 'historyCursor';
const STORAGE_LAST_SYNC = 'lastSync';
const STORAGE_SYNC_RETRY = 'syncRetry';
const STORAGE_AUTH_ERROR = 'authError';
const STORAGE_DEVICE_ID = 'deviceId';
const STORAGE_SERVER_STATE = 'serverState';
const STORAGE_BOOKMARK_MAP = 'bookmarkMap';
const STORAGE_HISTORY_INDEX = 'historyImportIndex';

// 云端书签落到浏览器「其他书签」下的统一文件夹名。
const CLOUD_FOLDER_TITLE = '我的书签（云同步）';

const DEFAULT_SETTINGS = Object.freeze({
  baseUrl: DEFAULT_BASE_URL,
  token: '',
  historySync: true,
});

// ---------------------------------------------------------------- 设置

// 接受 'bookmark.example.com'、'https://x/y/' 等写法，返回规范化后的 base（无末尾斜杠）。
function normalizeBaseUrl(value) {
  var raw = String(value == null ? '' : value).trim();
  if (!raw) return DEFAULT_BASE_URL;
  if (!/^[a-z][a-z0-9+.-]*:\/\//i.test(raw)) raw = 'https://' + raw;
  var parsed;
  try {
    parsed = new URL(raw);
  } catch (e) {
    return DEFAULT_BASE_URL;
  }
  if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') return DEFAULT_BASE_URL;
  // 除本机调试外强制 https：Token 会放在 Authorization 头里，明文传输等于泄露
  var isLocal = parsed.hostname === 'localhost' || parsed.hostname === '127.0.0.1' || parsed.hostname === '[::1]';
  if (parsed.protocol === 'http:' && !isLocal) return DEFAULT_BASE_URL;
  var path = parsed.pathname.replace(/\/+$/, '');
  return parsed.origin + path;
}

function originPattern(baseUrl) {
  try {
    return new URL(normalizeBaseUrl(baseUrl)).origin + '/*';
  } catch (e) {
    return null;
  }
}

function isDefaultBase(baseUrl) {
  return normalizeBaseUrl(baseUrl) === DEFAULT_BASE_URL;
}

async function getSettings() {
  var stored = {};
  try {
    var got = await chrome.storage.local.get(STORAGE_SETTINGS);
    stored = got[STORAGE_SETTINGS] || {};
  } catch (e) {
    stored = {};
  }
  var merged = Object.assign({}, DEFAULT_SETTINGS, stored);
  merged.baseUrl = normalizeBaseUrl(merged.baseUrl);
  merged.token = String(merged.token || '').trim();
  merged.historySync = merged.historySync !== false;
  return merged;
}

async function saveSettings(patch) {
  var current = await getSettings();
  var next = Object.assign({}, current, patch || {});
  next.baseUrl = normalizeBaseUrl(next.baseUrl);
  next.token = String(next.token || '').trim();
  next.historySync = next.historySync !== false;
  await chrome.storage.local.set({ settings: next });
  if (next.token) {
    try {
      await chrome.storage.local.remove(STORAGE_AUTH_ERROR);
    } catch (e) {
      /* ignore */
    }
  }
  return next;
}

// ---------------------------------------------------------------- 设备标识

// 16 字节 UUID v4：优先用 crypto.randomUUID，老内核走 getRandomValues 兜底。
function randomUUID() {
  try {
    if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
      return crypto.randomUUID();
    }
  } catch (e) {
    /* 继续走兜底 */
  }
  var bytes = new Uint8Array(16);
  var ok = false;
  try {
    if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
      crypto.getRandomValues(bytes);
      ok = true;
    }
  } catch (e) {
    ok = false;
  }
  if (!ok) {
    for (var i = 0; i < 16; i += 1) bytes[i] = Math.floor(Math.random() * 256);
  }
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  var hex = [];
  for (var j = 0; j < 16; j += 1) hex.push((bytes[j] + 0x100).toString(16).slice(1));
  return (
    hex.slice(0, 4).join('') + '-' + hex.slice(4, 6).join('') + '-' +
    hex.slice(6, 8).join('') + '-' + hex.slice(8, 10).join('') + '-' +
    hex.slice(10, 16).join('')
  );
}

// deviceId 首次调用时生成并落 chrome.storage.local，之后固定复用。
async function getDeviceId() {
  var got = {};
  try {
    got = await chrome.storage.local.get(STORAGE_DEVICE_ID);
  } catch (e) {
    got = {};
  }
  var id = got[STORAGE_DEVICE_ID];
  if (typeof id === 'string' && id.length >= 8) return id;
  id = randomUUID();
  try {
    await chrome.storage.local.set({ deviceId: id });
  } catch (e) {
    /* 存不下也返回本次生成的 id，至少当前会话可用 */
  }
  return id;
}

function isFirefox() {
  try {
    if (typeof browser !== 'undefined' && browser && browser.runtime) return true;
    return /firefox/i.test(String((typeof navigator !== 'undefined' && navigator.userAgent) || ''));
  } catch (e) {
    return false;
  }
}

function devicePlatform() {
  return isFirefox() ? 'firefox' : 'chrome';
}

// ---------------------------------------------------------------- 网络

function sleep(ms) {
  return new Promise(function (resolve) {
    setTimeout(resolve, ms);
  });
}

async function fetchWithTimeout(url, init, timeoutMs) {
  var controller = new AbortController();
  var timer = setTimeout(function () {
    controller.abort();
  }, timeoutMs || 20000);
  try {
    var options = Object.assign({}, init || {}, { signal: controller.signal });
    return await fetch(url, options);
  } finally {
    clearTimeout(timer);
  }
}

function httpErrorMessage(status, data, text) {
  var detail = '';
  if (data && data.error) {
    detail = data.error.message || data.error.code || '';
  }
  if (!detail && data && typeof data.message === 'string') detail = data.message;
  if (detail) return 'HTTP ' + status + '：' + detail;
  if (status === 401) return 'HTTP 401：Token 无效或已过期';
  if (status === 403) return 'HTTP 403：无权限';
  if (status === 429) return 'HTTP 429：请求过于频繁';
  if (text) return 'HTTP ' + status + '：' + String(text).slice(0, 160);
  return 'HTTP ' + status;
}

// 统一的 API 调用：自动带 Authorization: Bearer <token>，统一超时与错误归一化。
async function apiRequest(path, opts) {
  var options = opts || {};
  var settings = options.settings || (await getSettings());
  var base = normalizeBaseUrl(settings.baseUrl);
  var url = base + (path.charAt(0) === '/' ? path : '/' + path);

  var headers = { Accept: 'application/json' };
  var body;
  if (options.body !== undefined && options.body !== null) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(options.body);
  }
  if (settings.token) headers.Authorization = 'Bearer ' + settings.token;

  var res;
  try {
    res = await fetchWithTimeout(
      url,
      { method: options.method || 'GET', headers: headers, body: body, cache: 'no-store' },
      options.timeoutMs || 20000
    );
  } catch (err) {
    var aborted = err && err.name === 'AbortError';
    return {
      ok: false,
      status: 0,
      unauthorized: false,
      data: null,
      error: aborted ? '请求超时，请检查网络或服务地址' : '网络错误：' + errText(err),
    };
  }

  var text = '';
  try {
    text = await res.text();
  } catch (e) {
    text = '';
  }
  var data = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch (e) {
      data = null;
    }
  }

  if (!res.ok) {
    return {
      ok: false,
      status: res.status,
      unauthorized: res.status === 401,
      data: data,
      error: httpErrorMessage(res.status, data, text),
      rawText: String(text).slice(0, 500),
    };
  }
  return { ok: true, status: res.status, unauthorized: false, data: data, error: null };
}

async function apiHealth(settings) {
  return apiRequest('/api/v1/health', { settings: settings, timeoutMs: 8000 });
}

// PATCH /api/v1/bookmarks/{id}：只更新传入且非空的 title/description（回填用）。
async function apiUpdateBookmarkMeta(id, patch, settings) {
  return apiRequest('/api/v1/bookmarks/' + encodeURIComponent(id), {
    settings: settings,
    method: 'PATCH',
    body: patch,
    timeoutMs: 15000,
  });
}

async function apiCreateBookmark(url, title, settings, description) {
  const body = { url: url, title: title || url };
  if (description) { body.description = description; }
  return apiRequest('/api/v1/bookmarks', {
    settings: settings,
    method: 'POST',
    body: body,
    timeoutMs: 15000,
  });
}

async function apiSearchBookmarks(query, limit, settings) {
  var params = new URLSearchParams();
  if (query) params.set('q', query);
  params.set('page', '1');
  params.set('page_size', String(limit || 10));
  return apiRequest('/api/v1/bookmarks?' + params.toString(), {
    settings: settings,
    timeoutMs: 10000,
  });
}

async function apiHistoryBatch(items, settings) {
  return apiRequest('/api/v1/history/batch', {
    settings: settings,
    method: 'POST',
    body: { items: items },
    timeoutMs: 30000,
  });
}

// ---------------------------------------------------------------- 跨端同步 API

// GET /api/v1/sync/state：首次调用会在服务端注册该设备。
async function apiSyncState(settings, device) {
  var params = new URLSearchParams();
  params.set('deviceId', device.id);
  if (device.name) params.set('name', device.name);
  if (device.platform) params.set('platform', device.platform);
  return apiRequest('/api/v1/sync/state?' + params.toString(), {
    settings: settings,
    timeoutMs: 10000,
  });
}

// POST /api/v1/sync/delta：拉取其他设备上报的历史 + 全量书签。
async function apiSyncDelta(settings, deviceId, histSince, bmSince) {
  return apiRequest('/api/v1/sync/delta', {
    settings: settings,
    method: 'POST',
    body: {
      deviceId: deviceId,
      histSince: Number(histSince) || 0,
      bmSince: Number(bmSince) || 0,
    },
    timeoutMs: 20000,
  });
}

// POST /api/v1/sync/ack：导入成功后推进服务端游标。
async function apiSyncAck(settings, deviceId, histCursor, bmCursor) {
  return apiRequest('/api/v1/sync/ack', {
    settings: settings,
    method: 'POST',
    body: {
      deviceId: deviceId,
      histCursor: Number(histCursor) || 0,
      bmCursor: Number(bmCursor) || 0,
    },
    timeoutMs: 15000,
  });
}

// ---------------------------------------------------------------- 展示辅助

// 兼容 {items:[]} / {bookmarks:[]} / {data:{items:[]}} / 纯数组 等返回形态。
function extractBookmarkList(data) {
  if (!data) return [];
  if (Array.isArray(data)) return data;
  var candidates = [data.items, data.bookmarks, data.list, data.results, data.records];
  for (var i = 0; i < candidates.length; i += 1) {
    if (Array.isArray(candidates[i])) return candidates[i];
  }
  if (data.data) {
    if (Array.isArray(data.data)) return data.data;
    if (Array.isArray(data.data.items)) return data.data.items;
    if (Array.isArray(data.data.bookmarks)) return data.data.bookmarks;
  }
  return [];
}

function extractTotal(data) {
  if (!data) return 0;
  var direct = Number(data.total != null ? data.total : data.count);
  if (isFinite(direct) && direct >= 0) return direct;
  if (data.data) return Number(data.data.total) || 0;
  return 0;
}

function normalizeBookmark(raw) {
  var item = raw && typeof raw === 'object' ? raw : {};
  var url = item.url || item.URL || item.Url || '';
  var title = item.title || item.Title || item.name || url;
  var tags = item.tags || item.Tags || [];
  if (!Array.isArray(tags)) tags = [];
  return {
    id: item.id || item.ID || '',
    url: String(url),
    title: String(title || ''),
    description: String(item.description || item.Description || ''),
    favorite: item.favorite === true || item.Favorite === true,
    tags: tags.map(function (tag) {
      return String(tag);
    }),
    updatedAt: Number(item.updatedAt || item.UpdatedAt) || 0,
  };
}

function prettyUrl(url) {
  try {
    var parsed = new URL(String(url));
    var path = parsed.pathname === '/' ? '' : parsed.pathname;
    var shown = parsed.host + path;
    if (parsed.search) shown += parsed.search;
    return shown.length > 90 ? shown.slice(0, 88) + '…' : shown;
  } catch (e) {
    return String(url || '');
  }
}

function formatTime(ms) {
  var value = Number(ms);
  if (!isFinite(value) || value <= 0) return '—';
  var d = new Date(value);
  function pad(n) {
    return n < 10 ? '0' + n : String(n);
  }
  return pad(d.getMonth() + 1) + '-' + pad(d.getDate()) + ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes());
}

function describeHealth(data) {
  if (!data || typeof data !== 'object') return '';
  var bits = [];
  var status = data.status || data.state || (data.ok === true ? 'ok' : '');
  if (status) bits.push(String(status));
  var version = data.version || (data.data && data.data.version);
  if (version) bits.push('v' + String(version));
  return bits.join(' · ');
}

function errText(err) {
  if (!err) return '未知错误';
  if (typeof err === 'string') return err;
  if (err.message) return String(err.message);
  try {
    return JSON.stringify(err);
  } catch (e) {
    return String(err);
  }
}
