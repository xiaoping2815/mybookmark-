'use strict';

// background.js —— MV3 service worker。
// 职责：1) 每 5 分钟增量同步浏览历史到 POST /api/v1/history/batch；
//       2) 右键菜单 / 快捷键收藏当前页到 POST /api/v1/bookmarks。
// 所有请求带 Authorization: Bearer <token>；游标只在服务端 2xx 后推进。

importScripts('common.js');

const ALARM_NAME = 'history-sync';
const MENU_ID = 'bookmark-current-page';
const SYNC_PERIOD_MINUTES = 5;
const MAX_RESULTS = 1000; // chrome.history.search 单次上限
const BATCH_SIZE = 500; // 单次上报上限，避免请求过大
const MAX_ITEMS_PER_RUN = 5000; // 单轮最多处理条数，剩余交给下一轮
const INITIAL_LOOKBACK_MS = 7 * 24 * 60 * 60 * 1000; // 首次同步只回溯 7 天
const MIN_WINDOW_MS = 1; // 极端密集时才细分到毫秒，正常窗口很快收敛
const MAX_WINDOW_MS = 6 * 60 * 60 * 1000;
const SYNC_LOCK = 'syncLock';
const SYNC_LOCK_TTL_MS = 2 * 60 * 1000;
const CHUNK_DELAY_MS = 120;

let syncing = false;

// ---------------------------------------------------------------- 安装 / 生命周期

chrome.runtime.onInstalled.addListener(function () {
  setupMenus();
  syncAlarmEnabled().catch(function (err) {
    console.warn('[bookmark] alarm setup failed', err);
  });
});

chrome.runtime.onStartup.addListener(function () {
  setupMenus();
  syncAlarmEnabled().catch(function (err) {
    console.warn('[bookmark] alarm setup failed', err);
  });
});

function setupMenus() {
  chrome.contextMenus.removeAll(function () {
    void chrome.runtime.lastError; // 无菜单时 removeAll 会设置 lastError，忽略
    chrome.contextMenus.create(
      { id: MENU_ID, title: '收藏到我的书签', contexts: ['page', 'link', 'selection'] },
      function () {
        void chrome.runtime.lastError;
      }
    );
  });
}

async function syncAlarmEnabled() {
  const settings = await getSettings();
  if (settings.historySync) {
    const existing = await chrome.alarms.get(ALARM_NAME);
    if (!existing) {
      await chrome.alarms.create(ALARM_NAME, { delayInMinutes: 1, periodInMinutes: SYNC_PERIOD_MINUTES });
    }
  } else {
    await chrome.alarms.clear(ALARM_NAME);
  }
}

chrome.alarms.onAlarm.addListener(function (alarm) {
  if (alarm.name !== ALARM_NAME) return;
  runHistorySync({ manual: false }).catch(function (err) {
    console.warn('[bookmark] auto sync failed', err);
  });
});

// ---------------------------------------------------------------- 收藏

async function bookmarkPage(url, title, tab) {
  if (!url || !/^https?:\/\//i.test(String(url))) {
    await notify('无法收藏', '只能收藏 http/https 页面');
    return { ok: false, error: '不支持的页面地址' };
  }
  const settings = await getSettings();
  if (!settings.token) {
    await notify('未配置 API Token', '请打开扩展设置填入 API Token 后再收藏');
    return { ok: false, error: '未配置 API Token' };
  }
  // 浏览器本地抓取描述：读当前已打开标签页的 meta 描述，不发网络请求
  let description = '';
  try {
    if (chrome.scripting && tab && tab.id) {
      const results = await chrome.scripting.executeScript({
        target: { tabId: tab.id },
        func: function () {
          const m = document.querySelector('meta[property="og:description"]') ||
                    document.querySelector('meta[name="description"]');
          return m && m.content ? m.content.trim() : '';
        },
      });
      if (results && results[0] && results[0].result) { description = results[0].result; }
    }
  } catch (err) {
    /* 受限页面无权限：描述留空 */
  }
  const res = await apiCreateBookmark(url, title || url, settings, description);
  if (res.ok) {
    await flashBadge('✓', '#52c41a');
    await notify('已收藏', title || url);
    return { ok: true, status: res.status, data: res.data };
  }
  if (res.unauthorized) {
    await markAuthError(res.error);
    await flashBadge('!', '#ff4d4f');
    await notify('Token 无效', '请打开扩展设置重新填写 API Token');
  } else {
    await flashBadge('!', '#ff4d4f');
    await notify('收藏失败', res.error || '未知错误');
  }
  return { ok: false, status: res.status, error: res.error, unauthorized: res.unauthorized };
}

chrome.contextMenus.onClicked.addListener(function (info, tab) {
  if (info.menuItemId !== MENU_ID) return;
  const url = info.linkUrl || info.pageUrl || (tab && tab.url) || '';
  const title = tab && tab.url === url ? tab.title || '' : '';
  bookmarkPage(url, title, tab);
});

chrome.commands.onCommand.addListener(function (command) {
  if (command !== 'quick-bookmark') return;
  chrome.tabs
    .query({ active: true, currentWindow: true })
    .then(function (tabs) {
      const tab = tabs && tabs[0];
      if (!tab) {
        return notify('收藏失败', '未找到当前标签页');
      }
      return bookmarkPage(tab.url || tab.pendingUrl || '', tab.title || '', tab);
    })
    .catch(function (err) {
      console.warn('[bookmark] quick bookmark failed', err);
    });
});

// ---------------------------------------------------------------- 历史同步

async function runHistorySync(opts) {
  const manual = !!(opts && opts.manual);
  if (syncing) {
    return { ok: true, busy: true, sent: 0, message: '已有同步任务在运行' };
  }
  if (!(await acquireSyncLock())) {
    return { ok: true, busy: true, sent: 0, message: '已有同步任务在运行' };
  }
  syncing = true;
  try {
    return await syncOnce(manual);
  } catch (err) {
    const message = errText(err);
    await recordLastSync({ ok: false, error: message, manual: manual });
    return { ok: false, sent: 0, error: message, manual: manual };
  } finally {
    syncing = false;
    await releaseSyncLock();
  }
}

async function syncOnce(manual) {
  const settings = await getSettings();
  if (!settings.token) {
    const message = '未配置 API Token';
    await recordLastSync({ ok: false, error: message, reason: 'not-configured', manual: manual });
    return { ok: false, sent: 0, error: message, reason: 'not-configured', manual: manual };
  }
  if (!settings.historySync && !manual) {
    return { ok: true, skipped: 'disabled', sent: 0, message: '历史同步已关闭' };
  }
  const retry = await getRetryState();
  if (!manual && retry.nextAt > Date.now()) {
    return { ok: true, skipped: 'backoff', sent: 0, nextAt: retry.nextAt };
  }

  const now = Date.now();
  const startCursor = await getCursor();
  const collected = await collectVisits(startCursor, now, MAX_ITEMS_PER_RUN);
  const items = prepareItems(collected.items, startCursor);

  let cursor = startCursor;
  let sent = 0;
  let batches = 0;
  const warnings = [];
  if (collected.dense) warnings.push('极端密集时间窗口已按 1000 条截断');

  try {
    for (let offset = 0; offset < items.length; offset += BATCH_SIZE) {
      const chunk = items.slice(offset, offset + BATCH_SIZE);
      const payload = chunk.map(function (item) {
        return {
          url: item.url,
          title: item.title || item.url,
          visitTime: item.lastVisitTime,
          source: 'extension',
        };
      });
      const res = await apiHistoryBatch(payload, settings);
      if (!res.ok) {
        const error = new Error(res.error || '批次上报失败');
        error.status = res.status;
        error.unauthorized = res.unauthorized;
        throw error;
      }
      // 仅在本批 2xx 之后推进游标，保证失败时游标不前进（幂等，至少一次投递）。
      // chunk 是转换后的 payload（字段是 visitTime），不是原始 history item
      cursor = payload[payload.length - 1].visitTime;
      await chrome.storage.local.set({ historyCursor: cursor });
      sent += chunk.length;
      batches += 1;
      if (offset + BATCH_SIZE < items.length) await sleep(CHUNK_DELAY_MS);
    }
  } catch (err) {
    const message = errText(err);
    const unauthorized = !!(err && err.unauthorized);
    await scheduleRetry(unauthorized);
    if (unauthorized) await markAuthError(message);
    else await flashBadge('!', '#faad14');
    await recordLastSync({
      ok: false,
      sent: sent,
      batches: batches,
      cursor: cursor,
      error: message,
      unauthorized: unauthorized,
      manual: manual,
      reason: null,
      warning: warnings.join('；'),
    });
    return {
      ok: false,
      sent: sent,
      batches: batches,
      cursor: cursor,
      error: message,
      unauthorized: unauthorized,
      manual: manual,
    };
  }

  await chrome.storage.local.remove(STORAGE_SYNC_RETRY);
  await chrome.storage.local.remove(STORAGE_AUTH_ERROR);
  if (manual) await flashBadge(sent > 999 ? '999+' : String(sent), '#52c41a');

  const summary = {
    ok: true,
    sent: sent,
    batches: batches,
    cursor: cursor,
    manual: manual,
    warning: warnings.join('；'),
    reason: null,
  };
  await recordLastSync(
    Object.assign({}, summary, { error: null, unauthorized: false, cursor: cursor })
  );
  return summary;
}

// chrome.history.search 单次最多 1000 条，且结果按时间倒序。
// 这里按时间窗口从游标向后推进；窗口内命中上限就把窗口对半缩小，避免漏采。
async function collectVisits(startTime, endTime, budget) {
  const out = [];
  let dense = false;
  let windowStart = startTime;
  let span = 60 * 60 * 1000;

  while (windowStart < endTime && out.length < budget) {
    const windowEnd = Math.min(windowStart + span, endTime);
    const items = await chrome.history.search({
      startTime: windowStart,
      endTime: windowEnd,
      maxResults: MAX_RESULTS,
    });
    if (items.length >= MAX_RESULTS) {
      if (span > MIN_WINDOW_MS) {
        span = Math.max(MIN_WINDOW_MS, Math.floor(span / 2));
        continue;
      }
      dense = true;
      out.push.apply(out, items);
      windowStart = windowEnd;
      continue;
    }
    out.push.apply(out, items);
    // endTime 为「早于」，下一窗口的 startTime 取同一位置（含边界重复），由去重兜住。
    windowStart = windowEnd;
    span = Math.min(MAX_WINDOW_MS, span * 2);
  }

  return { items: out, dense: dense };
}

function prepareItems(rawItems, cursor) {
  const seen = new Set();
  const out = [];
  for (let i = 0; i < rawItems.length; i += 1) {
    const item = rawItems[i];
    if (!item || typeof item.url !== 'string') continue;
    if (!/^https?:\/\//i.test(item.url)) continue; // 跳过 chrome:// 等内部页
    const visitTime = Number(item.lastVisitTime);
    if (!isFinite(visitTime) || visitTime < cursor) continue;
    const key = item.url + '\u0000' + visitTime;
    if (seen.has(key)) continue;
    seen.add(key);
    out.push({ url: item.url, title: item.title || '', lastVisitTime: visitTime });
  }
  out.sort(function (a, b) {
    return a.lastVisitTime - b.lastVisitTime;
  });
  return out;
}

async function getCursor() {
  const got = await chrome.storage.local.get(STORAGE_HISTORY_CURSOR);
  const value = Number(got[STORAGE_HISTORY_CURSOR]);
  if (isFinite(value) && value > 0) return value;
  const cursor = Date.now() - INITIAL_LOOKBACK_MS;
  await chrome.storage.local.set({ historyCursor: cursor });
  return cursor;
}

async function getRetryState() {
  const got = await chrome.storage.local.get(STORAGE_SYNC_RETRY);
  const retry = got[STORAGE_SYNC_RETRY] || {};
  return { attempts: Number(retry.attempts) || 0, nextAt: Number(retry.nextAt) || 0 };
}

async function scheduleRetry(unauthorized) {
  const current = await getRetryState();
  const attempts = current.attempts + 1;
  let base;
  if (unauthorized) {
    base = 5 * 60 * 1000; // Token 问题：固定 5 分钟后再试，等用户更新 Token
  } else {
    base = Math.min(30 * 60 * 1000, 60 * 1000 * Math.pow(2, Math.min(attempts - 1, 5)));
  }
  const delay = Math.round(base * (0.85 + Math.random() * 0.3));
  await chrome.storage.local.set({
    syncRetry: { attempts: attempts, nextAt: Date.now() + delay, lastStatus: unauthorized ? 401 : 0 },
  });
}

async function acquireSyncLock() {
  const got = await chrome.storage.local.get(SYNC_LOCK);
  const lock = got[SYNC_LOCK];
  if (lock && Number(lock.expiresAt) > Date.now()) return false;
  await chrome.storage.local.set({ syncLock: { expiresAt: Date.now() + SYNC_LOCK_TTL_MS } });
  return true;
}

async function releaseSyncLock() {
  try {
    await chrome.storage.local.remove(SYNC_LOCK);
  } catch (e) {
    /* ignore */
  }
}

async function recordLastSync(patch) {
  const got = await chrome.storage.local.get(STORAGE_LAST_SYNC);
  const prev = got[STORAGE_LAST_SYNC] || {};
  const next = Object.assign({}, prev, patch, { at: Date.now() });
  await chrome.storage.local.set({ lastSync: next });
  return next;
}

async function markAuthError(message) {
  await chrome.storage.local.set({ authError: { at: Date.now(), message: message || 'Token 无效' } });
  await flashBadge('!', '#ff4d4f');
}

// ---------------------------------------------------------------- UI 反馈

async function flashBadge(text, color) {
  try {
    await chrome.action.setBadgeBackgroundColor({ color: color || '#1677ff' });
    await chrome.action.setBadgeText({ text: String(text) });
    setTimeout(function () {
      chrome.action.setBadgeText({ text: '' }).catch(function () {});
    }, 5000);
  } catch (e) {
    /* badge 不可用不影响主流程 */
  }
}

async function notify(title, message) {
  try {
    await chrome.notifications.create('bookmark-' + Date.now(), {
      type: 'basic',
      iconUrl: 'icons/icon128.png',
      title: title,
      message: String(message).slice(0, 220),
    });
  } catch (e) {
    console.warn('[bookmark] notification failed', e);
  }
}

// ---------------------------------------------------------------- 消息

function buildStatus() {
  return Promise.all([
    getSettings(),
    chrome.storage.local.get([
      STORAGE_LAST_SYNC,
      STORAGE_HISTORY_CURSOR,
      STORAGE_AUTH_ERROR,
      STORAGE_SYNC_RETRY,
    ]),
  ]).then(function (results) {
    const settings = results[0];
    const stored = results[1] || {};
    return {
      ok: true,
      hasToken: !!settings.token,
      historySync: settings.historySync,
      baseUrl: settings.baseUrl,
      cursor: Number(stored[STORAGE_HISTORY_CURSOR]) || 0,
      lastSync: stored[STORAGE_LAST_SYNC] || null,
      authError: stored[STORAGE_AUTH_ERROR] || null,
      retry: stored[STORAGE_SYNC_RETRY] || null,
      syncing: syncing,
    };
  });
}

function respondWith(promise, sendResponse) {
  promise
    .then(function (value) {
      sendResponse(value);
    })
    .catch(function (err) {
      sendResponse({ ok: false, error: errText(err) });
    });
  return true;
}

chrome.runtime.onMessage.addListener(function (message, sender, sendResponse) {
  if (!message || typeof message.type !== 'string') return false;
  switch (message.type) {
    case 'sync-history':
      return respondWith(runHistorySync({ manual: true }), sendResponse);
    case 'bookmark-page':
      return respondWith(bookmarkPage(message.url, message.title), sendResponse);
    case 'connect': {
      // 防伪：只接受来自插件声明的服务域名的页面（经 sitesync.js 转发）
      const base = String(message.baseUrl || '');
      const tok = String(message.token || '');
      let pageOrigin = '';
      try { pageOrigin = new URL(sender && sender.url ? sender.url : '').origin; } catch (e) { pageOrigin = ''; }
      let baseOrigin = '';
      try { baseOrigin = new URL(base).origin; } catch (e) { baseOrigin = ''; }
      if (!baseOrigin || !tok.startsWith('bmt_') || pageOrigin !== baseOrigin) {
        return respondWith(Promise.resolve({ ok: false, error: '来源或参数无效' }), sendResponse);
      }
      return respondWith((async function () {
        // 先用该 Token 调真实 API 校验：无登录/无效凭据一律不落地
        const check = await apiRequest('/api/v1/sync/status', {
          settings: { baseUrl: base, token: tok },
          method: 'GET',
          timeoutMs: 8000,
        });
        if (!check.ok) {
          return { ok: false, error: check.unauthorized ? 'Token 无效或已过期' : ('校验失败：' + (check.error || ('HTTP ' + check.status))) };
        }
        const cur = await getSettings();
        await saveSettings({ baseUrl: base, token: tok, historySync: cur.historySync });
        await syncAlarmEnabled();
        return { ok: true };
      })(), sendResponse);
    }
    case 'get-status':
      return respondWith(buildStatus(), sendResponse);
    case 'settings-changed':
      return respondWith(
        (async function () {
          await syncAlarmEnabled();
          await chrome.storage.local.remove(STORAGE_SYNC_RETRY);
          await chrome.storage.local.remove(STORAGE_AUTH_ERROR);
          return { ok: true };
        })(),
        sendResponse
      );
    default:
      return false;
  }
});

// SW 每次唤醒都确保 alarm 存在（浏览器重启后 alarm 可能丢失）。
syncAlarmEnabled().catch(function (err) {
  console.warn('[bookmark] alarm ensure failed', err);
});
