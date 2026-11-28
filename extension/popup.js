'use strict';

// popup.js —— 弹窗：连接状态、当前页收藏、书签搜索、手动同步历史。
// 所有动态内容用 DOM 节点 + textContent 渲染，避免 innerHTML 注入。

const el = function (id) {
  return document.getElementById(id);
};

const els = {};
const state = {
  settings: null,
  tab: null,
  searchTimer: 0,
  searchSeq: 0,
  lastQuery: '',
  authError: null,
};

document.addEventListener('DOMContentLoaded', function () {
  els.conn = el('conn');
  els.connText = el('connText');
  els.pageTitle = el('pageTitle');
  els.pageUrl = el('pageUrl');
  els.saveBtn = el('saveBtn');
  els.openSettingsTop = el('openSettingsTop');
  els.pageHint = el('pageHint');
  els.searchInput = el('searchInput');
  els.results = el('results');
  els.searchHint = el('searchHint');
  els.syncText = el('syncText');
  els.syncSub = el('syncSub');
  els.syncBtn = el('syncBtn');
  els.settingsBtn = el('settingsBtn');
  els.toast = el('toast');

  bindEvents();
  init().catch(function (err) {
    toast('初始化失败：' + errText(err), 'err');
  });
});

function bindEvents() {
  els.saveBtn.addEventListener('click', saveCurrentPage);
  els.openSettingsTop.addEventListener('click', openOptions);
  els.settingsBtn.addEventListener('click', openOptions);
  els.searchInput.addEventListener('input', onSearchInput);
  els.results.addEventListener('click', onResultClick);
  els.results.addEventListener('keydown', onResultKeydown);
  els.syncBtn.addEventListener('click', manualSync);
}

async function init() {
  state.settings = await getSettings();
  await loadCurrentTab();
  await renderSyncState();

  if (!state.settings.token) {
    setConn('warn', '未配置 Token');
    els.saveBtn.disabled = true;
    showHint(els.pageHint, '未配置 API Token：请打开设置填写后使用收藏与历史同步。');
  } else {
    checkConnection();
  }
  els.searchInput.focus();
}

// ---------------------------------------------------------------- 状态展示

function setConn(kind, text) {
  els.conn.className = 'pill ' + (kind || '');
  els.connText.textContent = text;
}

function showHint(node, text, isError) {
  if (!node) return;
  node.textContent = text;
  node.className = 'hint' + (isError ? ' err' : '');
}

function hideHint(node) {
  if (!node) return;
  node.textContent = '';
  node.className = 'hint hidden';
}

let toastTimer = 0;

function toast(text, kind) {
  els.toast.textContent = text;
  els.toast.className = 'toast ' + (kind || '');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(function () {
    els.toast.className = 'toast hidden';
  }, 2600);
}

function openOptions() {
  chrome.runtime.openOptionsPage();
  window.close();
}

// ---------------------------------------------------------------- 当前页

async function loadCurrentTab() {
  let tab = null;
  try {
    const tabs = await chrome.tabs.query({ active: true, currentWindow: true });
    tab = tabs && tabs[0] ? tabs[0] : null;
  } catch (err) {
    tab = null;
  }
  state.tab = tab;
  if (!tab) {
    els.pageTitle.textContent = '无法获取当前标签页';
    els.pageUrl.textContent = '';
    els.saveBtn.disabled = true;
    return;
  }
  const url = tab.url || tab.pendingUrl || '';
  els.pageTitle.textContent = tab.title || '(无标题)';
  els.pageUrl.textContent = url || '（无法读取地址，请重新点击工具栏图标）';
  els.pageUrl.title = url || '';
  const bookmarked = /^https?:\/\//i.test(url);
  const hasToken = !!(state.settings && state.settings.token);
  els.saveBtn.disabled = !bookmarked || !hasToken;
  if (!bookmarked && hasToken) {
    showHint(els.pageHint, '当前页面不是 http/https 页面，无法收藏。');
  }
}

async function saveCurrentPage() {
  if (!state.tab) return;
  const url = state.tab.url || state.tab.pendingUrl || '';
  if (!/^https?:\/\//i.test(url)) {
    toast('当前页面不支持收藏', 'err');
    return;
  }
  if (!state.settings.token) {
    toast('请先在设置中填写 API Token', 'err');
    return;
  }
  const original = els.saveBtn.textContent;
  els.saveBtn.disabled = true;
  els.saveBtn.textContent = '收藏中…';
  try {
    // 浏览器本地抓取：直接读当前标签页已打开页面的描述，不发网络请求
    let description = '';
    try {
      if (chrome.scripting && state.tab && state.tab.id) {
        const results = await chrome.scripting.executeScript({
          target: { tabId: state.tab.id },
          func: function () {
            const m = document.querySelector('meta[property="og:description"]') ||
                      document.querySelector('meta[name="description"]');
            return m && m.content ? m.content.trim() : '';
          },
        });
        if (results && results[0] && results[0].result) { description = results[0].result; }
      }
    } catch (err) {
      /* 无 scripting 权限或受限页面：描述留空即可 */
    }
    const res = await apiCreateBookmark(url, state.tab.title || url, state.settings, description);
    if (res.ok) {
      toast('已收藏 ✓', 'ok');
      els.saveBtn.textContent = '已收藏 ✓';
      setTimeout(function () {
        els.saveBtn.textContent = original;
        els.saveBtn.disabled = false;
      }, 1400);
      return;
    }
    if (res.unauthorized) {
      setConn('err', 'Token 无效');
      showHint(els.pageHint, '401 未授权：请到设置重新填写 API Token。', true);
      toast('Token 无效，请重新填写', 'err');
    } else {
      toast('收藏失败：' + (res.error || '未知错误'), 'err');
    }
  } catch (err) {
    toast('收藏失败：' + errText(err), 'err');
  }
  els.saveBtn.textContent = original;
  els.saveBtn.disabled = false;
}

async function checkConnection() {
  setConn('', '检测中…');
  try {
    const res = await apiHealth(state.settings);
    if (res.ok) {
      if (state.authError) {
        // /health 通常无需鉴权，会返回 200；已有 401 记录时仍以 Token 无效为准。
        setConn('err', 'Token 无效');
        showHint(els.pageHint, '401 未授权：请到设置重新填写 API Token。', true);
        return;
      }
      const detail = describeHealth(res.data);
      setConn('ok', detail ? '已连接 · ' + detail : '已连接');
      hideHint(els.pageHint);
    } else if (res.unauthorized) {
      setConn('err', 'Token 无效');
      showHint(els.pageHint, '401 未授权：请到设置重新填写 API Token。', true);
    } else {
      setConn('err', res.status ? '服务异常 ' + res.status : '连接失败');
    }
  } catch (err) {
    setConn('err', '连接失败');
  }
}

// ---------------------------------------------------------------- 搜索

function onSearchInput() {
  clearTimeout(state.searchTimer);
  const query = els.searchInput.value.trim();
  if (!query) {
    state.lastQuery = '';
    state.searchSeq += 1;
    els.results.textContent = '';
    hideHint(els.searchHint);
    return;
  }
  state.searchTimer = setTimeout(function () {
    runSearch(query);
  }, 280);
}

async function runSearch(query) {
  if (!state.settings.token) {
    showHint(els.searchHint, '未配置 API Token，无法搜索。', true);
    return;
  }
  const seq = state.searchSeq + 1;
  state.searchSeq = seq;
  state.lastQuery = query;
  els.results.innerHTML = '<li class="empty">搜索中…</li>';
  hideHint(els.searchHint);

  let res;
  try {
    res = await apiSearchBookmarks(query, 10, state.settings);
  } catch (err) {
    res = { ok: false, error: errText(err) };
  }
  if (seq !== state.searchSeq) return; // 过期结果直接丢弃

  if (!res.ok) {
    els.results.textContent = '';
    if (res.unauthorized) {
      setConn('err', 'Token 无效');
      showHint(els.searchHint, '401 未授权：请到设置重新填写 API Token。', true);
    } else {
      showHint(els.searchHint, '搜索失败：' + (res.error || '未知错误'), true);
    }
    return;
  }

  const list = extractBookmarkList(res.data).slice(0, 10);
  renderResults(list, query, res.data);
}

function renderResults(list, query, data) {
  els.results.textContent = '';
  if (!list.length) {
    showHint(els.searchHint, '没有找到匹配「' + query + '」的书签');
    return;
  }
  const total = extractTotal(data);
  if (total > list.length) {
    showHint(els.searchHint, '共 ' + total + ' 条结果，展示前 ' + list.length + ' 条');
  } else {
    hideHint(els.searchHint);
  }
  list.forEach(function (raw) {
    const bookmark = normalizeBookmark(raw);
    if (!bookmark.url) return;
    const li = document.createElement('li');
    li.className = 'item';
    li.dataset.url = bookmark.url;
    li.tabIndex = 0;
    li.title = bookmark.url;

    const titleNode = document.createElement('div');
    titleNode.className = 'item-title';
    titleNode.textContent = bookmark.title || bookmark.url;

    const urlNode = document.createElement('div');
    urlNode.className = 'item-url';
    urlNode.textContent = prettyUrl(bookmark.url);

    li.appendChild(titleNode);
    li.appendChild(urlNode);
    if (bookmark.favorite) {
      const star = document.createElement('span');
      star.className = 'star';
      star.textContent = '★';
      li.appendChild(star);
    }
    els.results.appendChild(li);
  });
}

function onResultClick(event) {
  const item = event.target.closest ? event.target.closest('.item') : null;
  if (!item || !item.dataset.url) return;
  openUrl(item.dataset.url);
}

function onResultKeydown(event) {
  if (event.key !== 'Enter' && event.key !== ' ') return;
  const item = event.target.closest ? event.target.closest('.item') : null;
  if (!item || !item.dataset.url) return;
  event.preventDefault();
  openUrl(item.dataset.url);
}

function openUrl(url) {
  chrome.tabs.create({ url: url });
  window.close();
}

// ---------------------------------------------------------------- 同步

async function renderSyncState() {
  let stored = {};
  try {
    stored = await chrome.storage.local.get([
      STORAGE_LAST_SYNC,
      STORAGE_HISTORY_CURSOR,
      STORAGE_AUTH_ERROR,
      STORAGE_SERVER_STATE,
    ]);
  } catch (err) {
    stored = {};
  }
  const last = stored[STORAGE_LAST_SYNC] || null;
  const cursor = Number(stored[STORAGE_HISTORY_CURSOR]) || 0;
  const authError = stored[STORAGE_AUTH_ERROR] || null;
  state.authError = authError;

  if (!state.settings) state.settings = await getSettings();

  const server = stored[STORAGE_SERVER_STATE] || null;
  if (server && server.historyEnabled === false) {
    // 服务端（网页设置页）没开历史同步：不上报也不导入，只同步书签
    els.syncText.textContent = '历史同步：云端未开启（去网页设置页开启）';
  } else if (!state.settings.historySync) {
    els.syncText.textContent = '历史同步：已关闭（仍可手动同步）';
  } else {
    els.syncText.textContent = '历史同步：每 5 分钟自动';
  }

  if (authError && authError.at) {
    setConn('err', 'Token 无效');
  }

  const parts = [];
  if (last && last.at) {
    if (last.ok) {
      parts.push('上次同步 ' + formatTime(last.at) + ' · 上报 ' + (last.sent || 0) + ' 条');
    } else {
      parts.push('上次同步失败 ' + formatTime(last.at) + '：' + (last.error || '未知错误'));
    }
    if (last.pullAt) {
      parts.push('导入 历史 ' + (last.importedHistory || 0) + ' / 书签 ' + (last.importedBookmarks || 0));
    }
  } else {
    parts.push('尚未同步，首次将回溯最近 7 天');
  }
  if (cursor) parts.push('游标 ' + formatTime(cursor));
  els.syncSub.textContent = parts.join(' · ');
}

async function manualSync() {
  if (!state.settings.token) {
    toast('请先在设置中填写 API Token', 'err');
    return;
  }
  const original = els.syncBtn.textContent;
  els.syncBtn.disabled = true;
  els.syncBtn.textContent = '同步中…';
  try {
    const res = await chrome.runtime.sendMessage({ type: 'sync-history' });
    if (!res) {
      toast('后台未响应，请重试', 'err');
    } else if (res.busy) {
      toast(res.message || '已有同步任务在运行', 'err');
    } else if (res.ok) {
      if (res.skipped === 'disabled') {
        toast('自动同步已关闭，已执行本次手动同步', 'ok');
      } else {
        toast(
          '上报 ' + (res.sent || 0) + ' 条 · 导入历史 ' + (res.importedHistory || 0) +
            ' / 书签 ' + (res.importedBookmarks || 0),
          'ok'
        );
      }
      setConn('ok', '已连接');
      hideHint(els.pageHint);
    } else if (res.unauthorized) {
      setConn('err', 'Token 无效');
      showHint(els.pageHint, '401 未授权：请到设置重新填写 API Token。', true);
      toast('Token 无效，请重新填写', 'err');
    } else {
      toast('同步失败：' + (res.error || '未知错误'), 'err');
    }
  } catch (err) {
    toast('同步失败：' + errText(err), 'err');
  } finally {
    els.syncBtn.disabled = false;
    els.syncBtn.textContent = original;
    await renderSyncState();
  }
}
