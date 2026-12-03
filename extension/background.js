'use strict';

// background.js —— MV3 service worker。
// 职责：1) 每 5 分钟双向同步：先 GET /api/v1/sync/state 读云端开关与游标，
//          云端历史开关开启时才上报本地浏览历史、并导入其他设备的云端历史；
//       2) POST /api/v1/sync/delta 拉增量，写回浏览器历史与「我的书签（云同步）」文件夹；
//       3) 右键菜单 / 快捷键收藏当前页到 POST /api/v1/bookmarks。
// 所有请求带 Authorization: Bearer <token>；游标只在服务端 2xx 后推进。
//
// 约定：服务端是历史开关的权威来源（网页设置页写网盘 prefs.json），
// 扩展本地的 historySync 只表示「是否自动同步」，不能绕过服务端开关。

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
const MAX_HISTORY_IMPORT = 500; // 单轮最多写回本地的云端历史条数
const MAX_HISTORY_INDEX = 4000; // 「已导入过 URL」索引上限，超出按时间淘汰
const MAX_BOOKMARK_IMPORT = 2000; // 单轮最多创建的书签节点数
// Chrome 的 addUrl 会把访问时间写成「导入时刻」，若不排除，导入的记录会被下一轮上报，
// 再被其他设备导入再上报，形成跨设备无限回环。导入后一个时间窗内的同 URL 访问不再上报。
const ECHO_WINDOW_MS = 10 * 60 * 1000;

let syncing = false;
// 书签写回本地期间置位：任何写操作都被视为「导入中」，不再触发同步，避免回环。
let importing = false;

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
  if (settings.historySync && settings.token) {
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
  runFullSync({ manual: false }).catch(function (err) {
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

// ---------------------------------------------------------------- 被动回填
// 用户下次点击打开某条「待回填」书签时：页面加载完成那一刻读本地标题/描述，
// 自动 PATCH 回填（只补缺失字段；服务端抓取够不到的页面，本地一定能读到）。
const BACKFILL_GUARD_MS = 24 * 60 * 60 * 1000; // 同一 URL 24h 内不重复尝试

async function maybeBackfillOnNavigate(tabId, url) {
  if (!/^https?:\/\//i.test(String(url))) return;
  const got = await chrome.storage.local.get('backfillTargets');
  const targets = got.backfillTargets || {};
  const key = String(url);
  const entry = targets[key] || targets[key.replace(/\/$/, '')] || targets[key + '/'];
  if (!entry || typeof entry.id !== 'string') return;
  const now = Date.now();
  if (entry.ts && now - entry.ts < BACKFILL_GUARD_MS) return;

  // 本地读取：标题取标签页标题；描述读 DOM meta（被动导航无用户手势，靠 host 权限）
  let title = '';
  let description = '';
  try {
    const tab = await chrome.tabs.get(tabId);
    if (tab && tab.title) title = String(tab.title);
    if (chrome.scripting) {
      const results = await chrome.scripting.executeScript({
        target: { tabId: tabId },
        func: function () {
          const m = document.querySelector('meta[property="og:description"]') ||
                    document.querySelector('meta[name="description"]');
          return m && m.content ? m.content.trim() : '';
        },
      });
      if (results && results[0] && results[0].result) description = String(results[0].result);
    }
  } catch (err) {
    entry.ts = now; // 受限页面：记时间，24h 后重试
    targets[key] = entry;
    try { await chrome.storage.local.set({ backfillTargets: targets }); } catch (e) {}
    return;
  }

  const patch = {};
  // 标题：仅当云端标题缺失（=URL/空）且本地标题更好时才补
  if ((entry.title === '' || entry.title === key) && title && title !== key && title.length <= 300) {
    patch.title = title;
  }
  // 描述：仅当云端描述为空且本地读到时才补
  if (entry.description === '' && description && description.length <= 2000) {
    patch.description = description;
  }
  if (!patch.title && !patch.description) {
    entry.ts = now; // 页面没读到可补内容（如站点无 meta），24h 后不再重试
    targets[key] = entry;
    try { await chrome.storage.local.set({ backfillTargets: targets }); } catch (e) {}
    return;
  }

  const settings = await getSettings();
  if (!settings.token) return;
  try {
    const res = await apiUpdateBookmarkMeta(entry.id, patch, settings);
    if (res.ok) {
      delete targets[key]; // 回填成功：从待回填表移除
      try { await chrome.storage.local.set({ backfillTargets: targets }); } catch (e) {}
    } else {
      entry.ts = now; // 失败（PATCH 报错）记时间，避免每次导航都重试
      targets[key] = entry;
      try { await chrome.storage.local.set({ backfillTargets: targets }); } catch (e) {}
    }
  } catch (err) {
    entry.ts = now;
    targets[key] = entry;
    try { await chrome.storage.local.set({ backfillTargets: targets }); } catch (e) {}
  }
}

chrome.tabs.onUpdated.addListener(function (tabId, info, tab) {
  if (info.status !== 'complete') return;
  maybeBackfillOnNavigate(tabId, info.url || (tab && tab.url) || '');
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

// ---------------------------------------------------------------- 同步入口

// runFullSync：单轮完整同步 = state → 上报历史（开关允许时）→ 拉增量写回本地 → ack。
async function runFullSync(opts) {
  const manual = !!(opts && opts.manual);
  if (syncing) {
    return { ok: true, busy: true, sent: 0, importedHistory: 0, importedBookmarks: 0, message: '已有同步任务在运行' };
  }
  if (!(await acquireSyncLock())) {
    return { ok: true, busy: true, sent: 0, importedHistory: 0, importedBookmarks: 0, message: '已有同步任务在运行' };
  }
  syncing = true;
  try {
    return await syncOnce(manual);
  } catch (err) {
    const message = errText(err);
    const partial = (err && err.partial) || {};
    const unauthorized = !!(err && err.unauthorized);
    await scheduleRetry(unauthorized);
    if (unauthorized) await markAuthError(message);
    else await flashBadge('!', '#faad14');
    const failed = {
      ok: false,
      sent: Number(partial.sent) || 0,
      batches: Number(partial.batches) || 0,
      cursor: Number(partial.cursor) || 0,
      importedHistory: 0,
      importedBookmarks: 0,
      deletedBookmarks: 0,
      skippedBookmarks: 0,
      error: message,
      unauthorized: unauthorized,
      manual: manual,
      reason: null,
      warning: '',
    };
    await recordLastSync(failed);
    return failed;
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
    return {
      ok: false, sent: 0, importedHistory: 0, importedBookmarks: 0,
      error: message, reason: 'not-configured', manual: manual,
    };
  }
  if (!settings.historySync && !manual) {
    return {
      ok: true, skipped: 'disabled', sent: 0, importedHistory: 0, importedBookmarks: 0,
      message: '自动同步已关闭',
    };
  }
  const retry = await getRetryState();
  if (!manual && retry.nextAt > Date.now()) {
    return { ok: true, skipped: 'backoff', sent: 0, importedHistory: 0, importedBookmarks: 0, nextAt: retry.nextAt };
  }

  // 1) 先取云端状态：历史开关由服务端（网页设置页）决定，本地开关不能绕过它。
  const device = {
    id: await getDeviceId(),
    platform: devicePlatform(),
    name: isFirefox() ? 'Firefox' : 'Chrome',
  };
  const stateRes = await apiSyncState(settings, device);
  if (!stateRes.ok) {
    const error = new Error(stateRes.error || '获取同步状态失败');
    error.status = stateRes.status;
    error.unauthorized = stateRes.unauthorized;
    throw error;
  }
  const state = stateRes.data || {};
  const historyEnabled = state.historyEnabled === true;
  const serverState = {
    at: Date.now(),
    deviceId: device.id,
    deviceName: device.name,
    platform: device.platform,
    historyEnabled: historyEnabled,
    retentionDays: Number(state.retentionDays) || 0,
    histCursor: Number(state.histCursor) || 0,
    bmCursor: Number(state.bmCursor) || 0,
    serverTime: Number(state.serverTime) || 0,
  };
  await chrome.storage.local.set({ serverState: serverState });

  const summary = {
    ok: true,
    sent: 0,
    batches: 0,
    cursor: 0,
    importedHistory: 0,
    importedBookmarks: 0,
    deletedBookmarks: 0,
    skippedBookmarks: 0,
    historyEnabled: historyEnabled,
    manual: manual,
    reason: null,
    pullAt: 0,
    warning: '',
    error: null,
    unauthorized: false,
  };

  // 2) 上报本地历史：云端开关关闭时一律不上报（手动同步也不例外）
  if (historyEnabled && (settings.historySync || manual)) {
    try {
      const pushed = await pushHistory(settings);
      summary.sent = pushed.sent;
      summary.batches = pushed.batches;
      summary.cursor = pushed.cursor;
      if (pushed.warning) summary.warning = joinWarn(summary.warning, pushed.warning);
    } catch (err) {
      err.partial = { sent: summary.sent, batches: summary.batches, cursor: summary.cursor };
      throw err;
    }
  } else if (!historyEnabled) {
    summary.warning = joinWarn(summary.warning, '云端历史同步未开启：既未上报也未导入浏览历史');
  }

  // 3) 拉取云端增量并写回本地（书签同步与历史开关无关）
  let pulled;
  try {
    pulled = await pullCloud(settings, device, state, summary);
  } catch (err) {
    err.partial = { sent: summary.sent, batches: summary.batches, cursor: summary.cursor };
    throw err;
  }
  summary.pullAt = Date.now();

  // 4) 回写游标：历史关闭时 histCursor 原地不动，书签游标照常推进。
  // 以 delta 返回的开关为准（与 state 之间可能被用户切换，取更新的一次）。
  const histActive = typeof pulled.enabled === 'boolean' ? pulled.enabled : historyEnabled;
  const ackHist = histActive ? (Number(pulled.nextHist) || serverState.histCursor) : serverState.histCursor;
  const ackBm = Number(pulled.nextBm) || Math.floor(Date.now() / 1000);
  const ackRes = await apiSyncAck(settings, device.id, ackHist, ackBm);
  if (ackRes.ok) {
    serverState.histCursor = ackHist;
    serverState.bmCursor = ackBm;
    serverState.ackAt = Date.now();
    await chrome.storage.local.set({ serverState: serverState });
  } else {
    summary.ok = false;
    summary.unauthorized = !!ackRes.unauthorized;
    summary.error = ackRes.error || '游标回写失败';
    summary.warning = joinWarn(summary.warning, '游标回写失败，下次会重复拉取（本地已去重）：' + summary.error);
    if (ackRes.unauthorized) await markAuthError(summary.error);
  }

  if (summary.ok) {
    await chrome.storage.local.remove(STORAGE_SYNC_RETRY);
    await chrome.storage.local.remove(STORAGE_AUTH_ERROR);
  }
  if (manual) await flashBadge(summary.sent > 999 ? '999+' : String(summary.sent), '#52c41a');
  await recordLastSync(summary);
  return summary;
}

// ---------------------------------------------------------------- 上报历史

async function pushHistory(settings) {
  const now = Date.now();
  const startCursor = await getCursor();
  const collected = await collectVisits(startCursor, now, MAX_ITEMS_PER_RUN);
  const importIndex = await getHistoryImportIndex();
  // 过滤掉「刚从云端写回本地」的 URL，断掉 导入 → 上报 → 其他设备导入 的回环
  const items = prepareItems(collected.items, startCursor).filter(function (item) {
    const importedAt = Number(importIndex[item.url]) || 0;
    return !(importedAt > 0 && item.lastVisitTime <= importedAt + ECHO_WINDOW_MS);
  });

  let cursor = startCursor;
  let sent = 0;
  let batches = 0;
  const warnings = [];
  if (collected.dense) warnings.push('极端密集时间窗口已按 1000 条截断');

  for (let offset = 0; offset < items.length; offset += BATCH_SIZE) {
    const chunk = items.slice(offset, offset + BATCH_SIZE);
    const payload = chunk.map(function (item) {
      return {
        url: item.url,
        title: item.title || item.url,
        // lastVisitTime 是浮点毫秒，取整后再报，避免服务端拒绝带小数的数字
        visitTime: Math.round(Number(item.lastVisitTime) || 0),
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
    // 仅在本批 2xx 之后推进游标，保证失败时游标不前进（幂等，至少一次投递）
    cursor = payload[payload.length - 1].visitTime;
    await chrome.storage.local.set({ historyCursor: cursor });
    sent += chunk.length;
    batches += 1;
    if (offset + BATCH_SIZE < items.length) await sleep(CHUNK_DELAY_MS);
  }

  return { sent: sent, batches: batches, cursor: cursor, warning: warnings.join('；') };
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
    // text 是必填字段（可传空串表示不限关键词），漏掉会直接抛 Missing required property 'text'
    const items = await searchHistory({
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

// ---------------------------------------------------------------- 拉取并写回本地

async function pullCloud(settings, device, state, summary) {
  const histSince = Number(state.histCursor) || 0;
  const bmSince = Number(state.bmCursor) || 0;
  const res = await apiSyncDelta(settings, device.id, histSince, bmSince);
  if (!res.ok) {
    const error = new Error(res.error || '拉取云端增量失败');
    error.status = res.status;
    error.unauthorized = res.unauthorized;
    throw error;
  }
  const data = res.data || {};
  const history = Array.isArray(data.history) ? data.history : [];
  const bookmarks = Array.isArray(data.bookmarks) ? data.bookmarks : [];
  const enabled = data.historyEnabled === true;
  const pulled = {
    nextHist: Number(data.nextHist) || histSince,
    nextBm: Number(data.nextBm) || Math.floor(Date.now() / 1000),
    enabled: enabled,
  };

  // 历史：云端开关关闭时不吃增量，游标也不前进
  if (enabled) {
    const imported = await importHistory(history, summary);
    summary.importedHistory = imported.added;
    if (imported.truncated) {
      summary.warning = joinWarn(summary.warning, '历史导入达到单轮上限，剩余下一轮继续');
      if (imported.lastVisitTime > 0) pulled.nextHist = Math.min(pulled.nextHist, imported.lastVisitTime);
    }
  } else {
    pulled.nextHist = histSince;
  }

  // 书签：与历史开关无关，每次全量比对
  const bm = await importBookmarks(bookmarks);
  summary.importedBookmarks = bm.added;
  summary.deletedBookmarks = bm.deleted;
  summary.skippedBookmarks = bm.skipped;
  if (bm.busy) summary.warning = joinWarn(summary.warning, '书签导入正在运行，本轮跳过');

  return pulled;
}

// 写回历史：先精确比对本地是否存在同一 URL，缺了才 addUrl；
// Firefox 额外带上 title / visitTime（可保留原始时间），Chrome 只接受 url。
async function importHistory(items, summary) {
  const result = { added: 0, lastVisitTime: 0, truncated: false };
  if (!Array.isArray(items) || !items.length) return result;

  const index = await getHistoryImportIndex();
  let added = 0;
  for (let i = 0; i < items.length; i += 1) {
    const item = items[i];
    if (!item || typeof item.url !== 'string') continue;
    const url = String(item.url);
    if (!/^https?:\/\//i.test(url)) continue;

    if (added >= MAX_HISTORY_IMPORT) {
      result.truncated = true;
      break;
    }

    // 映射表兜底：同一 URL 本地只导一次，避免反复 search / add
    if (Object.prototype.hasOwnProperty.call(index, url)) {
      const vt = Number(item.visitTime) || 0;
      if (vt > result.lastVisitTime) result.lastVisitTime = vt;
      continue;
    }

    let ok = await localHistoryHas(url);
    if (!ok) {
      try {
        await addHistoryEntry(item);
        ok = true;
        added += 1;
      } catch (err) {
        summary.warning = joinWarn(summary.warning, '历史写入本地失败：' + errText(err));
      }
    }
    if (ok) {
      index[url] = Date.now();
      const vt = Number(item.visitTime) || 0;
      if (vt > result.lastVisitTime) result.lastVisitTime = vt;
    }
  }
  result.added = added;
  await saveHistoryImportIndex(index);
  return result;
}

// 统一的 history.search 封装：text 是 Chrome 的必填字段（可空串），
// 直接传对象漏掉它会抛 "Missing required property 'text'"，这里强制补齐。
function searchHistory(query) {
  const q = Object.assign({ text: '', maxResults: 100 }, query || {});
  if (typeof q.text !== 'string') q.text = '';
  return chrome.history.search(q);
}

// 精确比对：chrome.history.search 的 text 是模糊匹配，必须逐条比较 url 原文。
// startTime: 0 表示不限时间（默认只搜最近 24 小时，老链接会被误判成「本地没有」）。
async function localHistoryHas(url) {
  try {
    const hits = await searchHistory({ text: url, startTime: 0, maxResults: 5 });
    for (let i = 0; i < hits.length; i += 1) {
      if (hits[i] && hits[i].url === url) return true;
    }
    return false;
  } catch (err) {
    return false;
  }
}

async function addHistoryEntry(item) {
  const url = String(item.url);
  const title = item.title ? String(item.title) : url;
  const visitTime = Number(item.visitTime) || Date.now();
  if (isFirefox()) {
    try {
      await callBrowser(chrome.history.addUrl, chrome.history, [
        { url: url, title: title, visitTime: visitTime },
      ]);
      return;
    } catch (err) {
      /* 旧版 Firefox 不接受 title/visitTime，退回只传 url */
    }
  }
  await callBrowser(chrome.history.addUrl, chrome.history, [{ url: url }]);
}

async function getHistoryImportIndex() {
  try {
    const got = await chrome.storage.local.get(STORAGE_HISTORY_INDEX);
    const raw = got[STORAGE_HISTORY_INDEX];
    return raw && typeof raw === 'object' && !Array.isArray(raw) ? raw : {};
  } catch (err) {
    return {};
  }
}

async function saveHistoryImportIndex(index) {
  const keys = Object.keys(index);
  if (keys.length > MAX_HISTORY_INDEX) {
    keys.sort(function (a, b) {
      return (Number(index[a]) || 0) - (Number(index[b]) || 0);
    });
    const drop = keys.length - MAX_HISTORY_INDEX;
    for (let i = 0; i < drop; i += 1) delete index[keys[i]];
  }
  try {
    await chrome.storage.local.set({ historyImportIndex: index });
  } catch (err) {
    /* 配额不足时忽略：本地比对仍能兜住重复 */
  }
}

// ---------------------------------------------------------------- 书签写回

async function importBookmarks(items) {
  const result = { added: 0, deleted: 0, skipped: 0, busy: false };
  if (importing) {
    result.busy = true;
    return result;
  }
  importing = true;
  try {
    const list = Array.isArray(items) ? items : [];
    const index = await bookmarkIndex();
    const root = await ensureCloudRoot(index);
    const map = await getBookmarkMap();
    const serverIds = Object.create(null);
    const folderCache = Object.create(null);

    for (let i = 0; i < list.length; i += 1) {
      const raw = list[i];
      if (!raw || typeof raw.id !== 'string' || !raw.id) continue;
      const serverId = raw.id;
      serverIds[serverId] = true;

      const url = String(raw.url || '');
      if (!/^https?:\/\//i.test(url)) continue;

      const entry = map[serverId];
      if (entry && entry.ext) continue; // 本地本来就有同 URL 的书签，不归我们管
      if (entry && entry.id) {
        if (index.ids[entry.id]) continue; // 映射仍在且节点未被删：已存在，跳过
        delete map[serverId]; // 用户删掉了本地节点：重新导入
      }
      if (result.added >= MAX_BOOKMARK_IMPORT) continue;
      if (index.byUrl[url]) {
        map[serverId] = { ext: true };
        result.skipped += 1;
        continue;
      }

      const parentId = await ensureFolderPath(index, root.id, raw.folderPath, folderCache);
      const node = await callBrowser(chrome.bookmarks.create, chrome.bookmarks, [
        { parentId: parentId, title: raw.title ? String(raw.title) : url, url: url },
      ]);
      index.ids[node.id] = true;
      index.byId[node.id] = node;
      index.byUrl[url] = node;
      attachChild(index, parentId, node.id);
      map[serverId] = { id: node.id };
      result.added += 1;
    }

    // 服务端已删除的书签：删掉本地对应节点（只删我们自己建的，不动用户原有书签）
    const stale = Object.keys(map).filter(function (sid) {
      return !serverIds[sid];
    });
    for (let i = 0; i < stale.length; i += 1) {
      const sid = stale[i];
      const entry = map[sid];
      if (entry && entry.id) {
        const node = index.byId[entry.id];
        try {
          if (node && !node.url) {
            await callBrowser(chrome.bookmarks.removeTree, chrome.bookmarks, [entry.id]);
            result.deleted += 1;
          } else if (node && node.url) {
            await callBrowser(chrome.bookmarks.remove, chrome.bookmarks, [entry.id]);
            result.deleted += 1;
          }
        } catch (err) {
          /* 节点已不存在：忽略并丢弃映射 */
        }
      }
      delete map[sid];
    }

    await saveBookmarkMap(map);

    // 维护「待回填」表：标题缺失（=URL）或描述为空的书签，
    // 等用户下次点击打开该页时由本地回填（服务端够不到的页面本地能读到）。
    const targets = {};
    for (let i = 0; i < list.length; i += 1) {
      const raw = list[i];
      if (!raw || typeof raw.id !== 'string' || !raw.id) continue;
      const url = String(raw.url || '');
      if (!/^https?:\/\//i.test(url)) continue;
      const t = String(raw.title || '');
      const d = String(raw.description || '');
      if (t === '' || t === url || d === '') {
        targets[url] = { id: raw.id, title: t, description: d, ts: 0 };
      }
    }
    try { await chrome.storage.local.set({ backfillTargets: targets }); } catch (err) { /* 配额不足：下轮同步重建 */ }
  } finally {
    importing = false;
  }
  return result;
}

// 一次性读取整棵书签树建索引，避免逐条调用 bookmarks.search/get。
function collectNodes(nodes, out) {
  if (!nodes || !nodes.length) return;
  for (let i = 0; i < nodes.length; i += 1) {
    const node = nodes[i];
    if (!node || !node.id) continue;
    out.byId[node.id] = node;
    out.ids[node.id] = true;
    if (node.url) out.byUrl[node.url] = node;
    if (node.children && node.children.length) collectNodes(node.children, out);
  }
}

async function bookmarkIndex() {
  const tree = await callBrowser(chrome.bookmarks.getTree, chrome.bookmarks, []);
  const out = { byId: Object.create(null), ids: Object.create(null), byUrl: Object.create(null), root: (tree && tree[0]) || null };
  collectNodes(tree, out);
  return out;
}

function attachChild(index, parentId, childId) {
  const parent = index.byId[parentId];
  if (!parent) return;
  if (!parent.children) parent.children = [];
  parent.children.push({ id: childId });
}

// 「其他书签」在 Chrome/Firefox、不同语言下 id 与标题都不同，按优先级依次尝试。
function findOtherBookmarksFolder(index) {
  const root = index.root;
  if (!root) throw new Error('未找到书签根目录');
  const tops = root.children || [];
  for (let i = 0; i < tops.length; i += 1) {
    const node = index.byId[tops[i].id];
    if (node && !node.url && node.folderType === 'other') return node;
  }
  if (index.ids.unfiled && index.byId.unfiled) return index.byId.unfiled; // Firefox
  const titles = ['其他书签', '其他書籤', 'Other bookmarks', 'Other Bookmarks'];
  for (let i = 0; i < tops.length; i += 1) {
    const node = index.byId[tops[i].id];
    if (!node || node.url) continue;
    if (titles.indexOf(String(node.title || '').trim()) >= 0) return node;
  }
  // 兜底：实在认不出就放在根节点下，至少保证云同步文件夹可见
  if (!root.url) return root;
  throw new Error('未找到可用的书签目录');
}

async function ensureCloudRoot(index) {
  const other = findOtherBookmarksFolder(index);
  const children = other.children || [];
  for (let i = 0; i < children.length; i += 1) {
    const node = index.byId[children[i].id];
    if (node && !node.url && String(node.title || '').trim() === CLOUD_FOLDER_TITLE) return node;
  }
  const node = await callBrowser(chrome.bookmarks.create, chrome.bookmarks, [
    { parentId: other.id, title: CLOUD_FOLDER_TITLE },
  ]);
  index.byId[node.id] = node;
  index.ids[node.id] = true;
  attachChild(index, other.id, node.id);
  return node;
}

// 按 folderPath（服务端用 / 拼接）逐级建目录，同一路径只建一次。
async function ensureFolderPath(index, rootId, rawPath, cache) {
  const parts = String(rawPath || '')
    .split('/')
    .map(function (part) {
      return String(part).trim();
    })
    .filter(function (part) {
      return part !== '';
    });
  let parentId = rootId;
  let acc = '';
  for (let i = 0; i < parts.length; i += 1) {
    const part = parts[i];
    acc += '/' + part;
    if (cache[acc]) {
      parentId = cache[acc];
      continue;
    }
    const parent = index.byId[parentId];
    const children = (parent && parent.children) || [];
    let found = null;
    for (let j = 0; j < children.length; j += 1) {
      const node = index.byId[children[j].id];
      if (node && !node.url && String(node.title || '') === part) {
        found = node;
        break;
      }
    }
    if (!found) {
      found = await callBrowser(chrome.bookmarks.create, chrome.bookmarks, [
        { parentId: parentId, title: part },
      ]);
      index.byId[found.id] = found;
      index.ids[found.id] = true;
      attachChild(index, parentId, found.id);
    }
    cache[acc] = found.id;
    parentId = found.id;
  }
  return parentId;
}

async function getBookmarkMap() {
  try {
    const got = await chrome.storage.local.get(STORAGE_BOOKMARK_MAP);
    const raw = got[STORAGE_BOOKMARK_MAP];
    return raw && typeof raw === 'object' && !Array.isArray(raw) ? raw : {};
  } catch (err) {
    return {};
  }
}

async function saveBookmarkMap(map) {
  try {
    await chrome.storage.local.set({ bookmarkMap: map });
  } catch (err) {
    console.warn('[bookmark] 保存书签映射失败', err);
  }
}

// chrome.* 在 Chrome MV3 返回 Promise，在 Firefox 的 chrome 命名空间是回调式。
// 统一封装成 Promise：优先回调式（兼容两边的 chrome.*），失败退回纯 Promise 调用。
function callBrowser(fn, thisArg, args) {
  return new Promise(function (resolve, reject) {
    let settled = false;
    function finish(err, value) {
      if (settled) return;
      settled = true;
      if (err) reject(err);
      else resolve(value);
    }
    function cb(value) {
      let runtimeErr = null;
      try {
        runtimeErr = chrome.runtime && chrome.runtime.lastError;
      } catch (e) {
        runtimeErr = null;
      }
      finish(runtimeErr ? new Error(runtimeErr.message || '浏览器 API 调用失败') : null, value);
    }
    let ret = null;
    let threw = null;
    try {
      ret = fn.apply(thisArg, args.concat([cb]));
    } catch (e) {
      threw = e;
    }
    if (threw) {
      try {
        ret = fn.apply(thisArg, args);
      } catch (e2) {
        finish(e2);
        return;
      }
    }
    if (ret && typeof ret.then === 'function') {
      ret.then(
        function (value) {
          finish(null, value);
        },
        function (err) {
          finish(err);
        }
      );
    }
  });
}

// ---------------------------------------------------------------- 游标 / 退避 / 锁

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

function joinWarn(a, b) {
  if (!a) return b || '';
  if (!b) return a;
  return a + '；' + b;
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
      STORAGE_SERVER_STATE,
      STORAGE_DEVICE_ID,
      STORAGE_BOOKMARK_MAP,
      STORAGE_HISTORY_INDEX,
    ]),
  ]).then(function (results) {
    const settings = results[0];
    const stored = results[1] || {};
    const map = stored[STORAGE_BOOKMARK_MAP];
    const histIndex = stored[STORAGE_HISTORY_INDEX];
    return {
      ok: true,
      hasToken: !!settings.token,
      historySync: settings.historySync,
      baseUrl: settings.baseUrl,
      deviceId: typeof stored[STORAGE_DEVICE_ID] === 'string' ? stored[STORAGE_DEVICE_ID] : '',
      cursor: Number(stored[STORAGE_HISTORY_CURSOR]) || 0,
      lastSync: stored[STORAGE_LAST_SYNC] || null,
      authError: stored[STORAGE_AUTH_ERROR] || null,
      retry: stored[STORAGE_SYNC_RETRY] || null,
      server: stored[STORAGE_SERVER_STATE] || null,
      importedUrls: histIndex && typeof histIndex === 'object' ? Object.keys(histIndex).length : 0,
      mappedBookmarks: map && typeof map === 'object' ? Object.keys(map).length : 0,
      syncing: syncing,
      importing: importing,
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
    case 'sync-full':
      return respondWith(runFullSync({ manual: true }), sendResponse);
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
