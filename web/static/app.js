/* ============================================================
   我的书签 · 前端脚本（无框架 / 无 CDN / 无构建）
   模块：搜索防抖 · 分片上传器（断点续传）· 剪贴板粘贴 · 复制 ·
        删除确认 · 书签弹窗 · 下拉菜单 · 侧栏高亮 · Tag 配色
   安全：所有动态文本只经 textContent / setAttribute 写入，不使用 innerHTML
   ============================================================ */
(function () {
  'use strict';

  var BLOCK = 4 * 1024 * 1024;          // 4MB 分片（与后端一致）
  var MAX_BYTES = 1024 * 1024 * 1024;   // 默认单文件 1GB

  // ── 基础工具 ────────────────────────────────────────────
  function $(sel, root) { return (root || document).querySelector(sel); }
  function $$(sel, root) {
    return Array.prototype.slice.call((root || document).querySelectorAll(sel));
  }

  function el(tag, attrs, children) {
    var node = document.createElement(tag);
    if (attrs) {
      Object.keys(attrs).forEach(function (key) {
        var val = attrs[key];
        if (key === 'class') { node.className = val; }
        else if (key === 'text') { node.textContent = val; }
        else if (key === 'dataset') {
          Object.keys(val).forEach(function (dk) { node.dataset[dk] = val[dk]; });
        }
        else if (key.indexOf('on') === 0 && typeof val === 'function') {
          node.addEventListener(key.slice(2), val);
        }
        else { node.setAttribute(key, val); }
      });
    }
    (children || []).forEach(function (child) {
      if (child === null || child === undefined) { return; }
      node.appendChild(typeof child === 'string' ? document.createTextNode(child) : child);
    });
    return node;
  }

  var toastTimer = null;
  function toast(message, isError) {
    var t = $('#toast');
    if (!t) {
      t = el('div', { class: 'toast', id: 'toast', role: 'status' });
      document.body.appendChild(t);
    }
    t.textContent = message;
    t.classList.remove('is-hide');
    if (toastTimer) { clearTimeout(toastTimer); }
    toastTimer = setTimeout(function () { t.classList.add('is-hide'); }, isError ? 4200 : 2600);
  }

  function jsonFetch(url, options) {
    var opts = options || {};
    opts.credentials = 'same-origin';
    opts.headers = opts.headers || {};
    return fetch(url, opts).then(function (res) {
      var ct = res.headers.get('Content-Type') || '';
      var parsed = ct.indexOf('application/json') >= 0
        ? res.json().catch(function () { return null; })
        : Promise.resolve(null);
      return parsed.then(function (body) {
        if (!res.ok) {
          var msg = (body && body.error && (body.error.message || body.error.code)) || ('HTTP ' + res.status);
          var err = new Error(msg);
          err.status = res.status;
          err.body = body;
          throw err;
        }
        return body;
      });
    });
  }

  function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      return navigator.clipboard.writeText(text);
    }
    return new Promise(function (resolve, reject) {
      var ta = el('textarea', { class: 'visually-hidden' });
      ta.value = text;
      document.body.appendChild(ta);
      ta.focus();
      ta.select();
      try {
        if (document.execCommand('copy')) { resolve(); } else { reject(new Error('execCommand copy failed')); }
      } catch (e) { reject(e); }
      document.body.removeChild(ta);
    });
  }

  function humanSize(n) {
    if (!n) { return '0 B'; }
    var units = ['B', 'KB', 'MB', 'GB', 'TB'];
    var i = 0;
    var v = Number(n);
    while (v >= 1024 && i < units.length - 1) { v = v / 1024; i++; }
    return (i === 0 ? String(Math.round(v)) : v.toFixed(1)) + ' ' + units[i];
  }

  function parseSize(text) {
    if (!text) { return MAX_BYTES; }
    var m = String(text).trim().match(/^([0-9.]+)\s*(B|KB|MB|GB|TB)?/i);
    if (!m) { return MAX_BYTES; }
    var n = parseFloat(m[1]);
    if (!isFinite(n) || n <= 0) { return MAX_BYTES; }
    var unit = (m[2] || 'B').toUpperCase();
    var mult = { B: 1, KB: 1024, MB: 1048576, GB: 1073741824, TB: 1099511627776 }[unit] || 1;
    return Math.floor(n * mult);
  }

  function joinPath(dir, name) {
    var d = String(dir || '');
    while (d.length > 1 && d.charAt(d.length - 1) === '/') { d = d.slice(0, -1); }
    if (!d || d === '/') { return '/' + name; }
    return d + '/' + name;
  }

  // ── 侧栏当前页高亮（按 pathname 判断，不依赖后端 ActiveNav 取值）──
  function markNav() {
    var path = location.pathname;
    while (path.length > 1 && path.charAt(path.length - 1) === '/') { path = path.slice(0, -1); }
    var params = new URLSearchParams(location.search);
    var fav = params.get('fav') === '1';
    var active = {
      bookmarks: path === '/' && !fav,
      favorite: path === '/' && fav,
      history: path.indexOf('/history') === 0,
      files: path.indexOf('/files') === 0,
      clipboard: path.indexOf('/clipboard') === 0,
      tools: path.indexOf('/tools') === 0,
      settings: path.indexOf('/settings') === 0
    };
    $$('a.mi[data-nav]').forEach(function (a) {
      if (active[a.dataset.nav]) { a.classList.add('on'); } else { a.classList.remove('on'); }
    });
  }

  // ── 搜索防抖：停止输入 250ms 后提交 GET，保留其他 query 参数 ──
  function initSearch() {
    $$('input[data-search-debounce]').forEach(function (input) {
      var timer = null;
      function submitNow() {
        var params = new URLSearchParams(location.search);
        var value = input.value.trim();
        if (value) { params.set('q', value); } else { params.delete('q'); }
        params.delete('page');
        var qs = params.toString();
        location.assign(location.pathname + (qs ? '?' + qs : ''));
      }
      var composing = false;
      input.addEventListener('compositionstart', function () { composing = true; });
      input.addEventListener('compositionend', function () {
        composing = false;
        if (timer) { clearTimeout(timer); }
        timer = setTimeout(submitNow, 400);
      });
      input.addEventListener('input', function () {
        if (composing) { return; } // 中文输入法组合期间不要整页跳转
        if (timer) { clearTimeout(timer); }
        timer = setTimeout(submitNow, 400);
      });
      input.addEventListener('keydown', function (e) {
        if (e.key === 'Enter') {
          e.preventDefault();
          if (timer) { clearTimeout(timer); }
          submitNow();
        }
      });
    });
  }

  // ── 下拉菜单 ────────────────────────────────────────────
  function initDropdowns() {
    document.addEventListener('click', function (e) {
      var toggle = e.target.closest('[data-dropdown-toggle]');
      if (toggle) {
        var box = toggle.closest('[data-dropdown]');
        if (box) { box.classList.toggle('open'); }
        e.preventDefault();
        return;
      }
      $$('[data-dropdown].open').forEach(function (d) {
        if (!d.contains(e.target)) { d.classList.remove('open'); }
      });
    });
    document.addEventListener('keydown', function (e) {
      if (e.key === 'Escape') {
        $$('[data-dropdown].open').forEach(function (d) { d.classList.remove('open'); });
      }
    });
  }

  // ── 轻量确认弹层（antd Modal 风格）──────────────────────
  function confirmAction(message) {
    return new Promise(function (resolve) {
      var dlg = $('#dsh-confirm');
      if (!dlg) {
        dlg = el('dialog', { class: 'modal', id: 'dsh-confirm' });
        dlg.appendChild(el('div', { class: 'dlg' }, [
          el('h3', { text: '请确认操作' }),
          el('p', { class: 'confirm-msg' }),
          el('div', { class: 'foot' }, [
            el('button', { type: 'button', class: 'btn', 'data-act': 'no' }, ['取消']),
            el('button', { type: 'button', class: 'btn btn-p', 'data-act': 'yes' }, ['确定'])
          ])
        ]));
        document.body.appendChild(dlg);
        dlg.addEventListener('click', function (e) {
          var b = e.target.closest('button[data-act]');
          if (b) {
            dlg.close();
            if (dlg._resolve) { dlg._resolve(b.dataset.act === 'yes'); }
            return;
          }
          if (e.target === dlg) {
            dlg.close();
            if (dlg._resolve) { dlg._resolve(false); }
          }
        });
        dlg.addEventListener('cancel', function (e) {
          e.preventDefault();
          dlg.close();
          if (dlg._resolve) { dlg._resolve(false); }
        });
      }
      dlg._resolve = resolve;
      $('.confirm-msg', dlg).textContent = message;
      if (typeof dlg.showModal === 'function') { dlg.showModal(); }
      else if (window.confirm(message)) { resolve(true); } else { resolve(false); }
    });
  }

  // 所有带 data-confirm 的表单：先弹确认，再真正提交
  function initConfirmForms() {
    document.addEventListener('submit', function (e) {
      var form = e.target;
      if (!form || form.tagName !== 'FORM') { return; }
      var msg = form.getAttribute('data-confirm');
      if (!msg) { return; }
      if (form.dataset.confirmed === '1') { return; }
      e.preventDefault();
      if (form.dataset.busy === '1') { return; }
      confirmAction(msg).then(function (ok) {
        if (!ok) { return; }
        form.dataset.confirmed = '1';
        form.dataset.busy = '1';
        form.submit();
      });
    });
  }

  // ── 书签新增/编辑弹窗 ──────────────────────────────────
  // BookmarkView 带 FolderID，编辑时按 id 精确回填（含根目录 ""）
  function selectFolderById(id) {
    var sel = $('#bm-folder');
    if (!sel) { return; }
    var want = id ? String(id) : '';
    sel.value = want;
    if (sel.value !== want) { sel.value = ''; }
  }

  function initBookmarkDialog() {
    var dlg = $('#bookmark-dialog');
    if (!dlg) { return; }
    var form = $('#bookmark-form');
    var titleEl = $('#bookmark-dialog-title');

    function openCreate() {
      if (form) { form.reset(); }
      var idInput = $('#bm-id');
      if (idInput) { idInput.value = ''; }
      if (titleEl) { titleEl.textContent = '添加书签'; }
      var folder = $('#bm-folder');
      if (folder) { folder.value = ''; }
      dlg.showModal();
      var urlInput = $('#bm-url');
      if (urlInput) { setTimeout(function () { urlInput.focus(); }, 40); }
    }

    function openEdit(btn) {
      if (form) { form.reset(); }
      var idInput = $('#bm-id');
      if (idInput) { idInput.value = btn.dataset.bmId || ''; }
      $('#bm-url').value = btn.dataset.bmUrl || '';
      $('#bm-title').value = btn.dataset.bmTitle || '';
      $('#bm-desc').value = btn.dataset.bmDesc || '';
      $('#bm-tags').value = btn.dataset.bmTags || '';
      var fav = $('#bm-fav');
      if (fav) { fav.checked = btn.dataset.bmFav === '1'; }
      selectFolderById(btn.dataset.bmFolderid || '');
      if (titleEl) { titleEl.textContent = '编辑书签'; }
      dlg.showModal();
      var urlInput = $('#bm-url');
      if (urlInput) { setTimeout(function () { urlInput.focus(); }, 40); }
    }

    document.addEventListener('click', function (e) {
      var opener = e.target.closest('[data-open-dialog="bookmark-dialog"]');
      if (opener) { e.preventDefault(); openCreate(); return; }
      var editBtn = e.target.closest('[data-edit-bookmark]');
      if (editBtn) { e.preventDefault(); openEdit(editBtn); return; }
      var closer = e.target.closest('[data-close-dialog]');
      if (closer) {
        var d = closer.closest('dialog');
        if (d) { d.close(); }
      }
    });

    dlg.addEventListener('click', function (e) {
      if (e.target === dlg) { dlg.close(); }
    });
  }

  // ── 导入：选择文件即自动提交（无显式提交按钮时）──
  function initImport() {
    $$('input[data-import-file]').forEach(function (input) {
      var form = input.form;
      input.addEventListener('change', function () {
        if (!input.files || !input.files.length) { return; }
        var file = input.files[0];
        var label = input.parentElement;
        if (label && label.classList && label.classList.contains('btn')) {
          label.textContent = file.name + ' · ' + humanSize(file.size);
          label.appendChild(input);
        }
        var submitBtn = form && form.querySelector('button:not([type=button]):not([type=reset])');
        if (form && !submitBtn) {
          toast('正在导入 ' + file.name + '…');
          form.submit();
        }
      });
    });
  }

  // ── 复制按钮（API Token / 剪贴板文本）──
  function initCopyButtons() {
    document.addEventListener('click', function (e) {
      var btn = e.target.closest('[data-copy-target]');
      if (!btn) { return; }
      var target = document.getElementById(btn.dataset.copyTarget);
      if (!target) { return; }
      copyText(target.textContent || '').then(function () {
        toast(btn.dataset.copyLabel ? btn.dataset.copyLabel + '成功' : '已复制到剪贴板');
      }).catch(function () {
        toast('复制失败，请手动选择文本复制', true);
      });
    });
  }

  // ── API Token 生成（只显示一次）──
  function initToken() {
    var btn = $('#token-generate');
    if (!btn) { return; }
    btn.addEventListener('click', function () {
      var old = btn.textContent;
      btn.disabled = true;
      btn.textContent = '生成中…';
      jsonFetch(btn.dataset.tokenEndpoint || '/settings/token', { method: 'POST' })
        .then(function (body) {
          var token = body && (body.token || (body.data && body.data.token));
          if (!token) { throw new Error('响应中没有 token 字段'); }
          var box = $('#token-box');
          var val = $('#token-value');
          val.textContent = token;
          box.hidden = false;
          toast('Token 已生成，只显示这一次，请立即保存');
          return copyText(token).then(function () { toast('Token 已复制到剪贴板'); });
        })
        .catch(function (err) {
          toast('生成失败：' + (err.message || err), true);
        })
        .then(function () {
          btn.disabled = false;
          btn.textContent = old;
        });
    });
  }

  // ── Tag 颜色按顺序轮换（蓝 / 紫 / 绿 / 金）──
  function initTagColors() {
    var cycle = ['t-blue', 't-purple', 't-green', 't-gold'];
    $$('.tag2[data-tag-color]').forEach(function (tag, i) {
      tag.classList.add(cycle[i % cycle.length]);
    });
  }

  // ── 系统消息自动消失 ──
  function initFlash() {
    var flash = $('.flash');
    if (!flash) { return; }
    setTimeout(function () {
      flash.style.opacity = '0';
      setTimeout(function () {
        if (flash.parentNode) { flash.parentNode.removeChild(flash); }
      }, 320);
    }, 4200);
  }

  // ── 键盘：/ 聚焦搜索 ──
  function initKeys() {
    document.addEventListener('keydown', function (e) {
      if (e.key !== '/' || e.ctrlKey || e.metaKey || e.altKey) { return; }
      var t = e.target;
      var tag = t && t.tagName ? t.tagName.toLowerCase() : '';
      if (tag === 'input' || tag === 'textarea' || tag === 'select' || (t && t.isContentEditable)) { return; }
      var search = $('input[data-search-debounce]');
      if (search) {
        e.preventDefault();
        search.focus();
        search.select();
      }
    });
  }

  // ════════════════════════════════════════════════════════
  //  分片上传器（断点续传核心）
  //  1. POST /api/v1/uploads {path,size} → {id, done:[seq...]}
  //  2. POST /api/v1/uploads/{id}/block?seq=N  body=4MB 分片
  //  3. POST /api/v1/uploads/{id}/complete {filename}
  //  4. GET  /api/v1/uploads → 刷新后恢复续传列表
  // ════════════════════════════════════════════════════════

  function createUploadRow(name) {
    var queue = $('#upload-queue');
    if (!queue) { return null; }
    queue.hidden = false;
    var bar = el('span', { class: 'progress-bar' });
    var state = el('span', { class: 'up-state', text: '准备中…' });
    var msg = el('span', { class: 'up-msg' });
    var row = el('div', { class: 'up-item' }, [
      el('div', { class: 'up-top' }, [
        el('span', { class: 'up-name', title: name, text: name }),
        state
      ]),
      el('div', { class: 'progress' }, [bar]),
      el('div', { class: 'up-foot' }, [msg])
    ]);
    queue.appendChild(row);
    return { row: row, bar: bar, state: state, msg: msg };
  }

  function setProgress(ui, done, total) {
    var pct = total ? Math.min(100, Math.floor(done * 100 / total)) : 0;
    if (ui.bar) { ui.bar.style.width = pct + '%'; }
    if (ui.state) { ui.state.textContent = done + ' / ' + total + ' 片 · ' + pct + '%'; }
  }

  function uploadBlock(id, seq, blob) {
    // 分片请求必须有超时，否则网络挂住时整个上传队列会永远卡死
    var ctrl = typeof AbortController !== 'undefined' ? new AbortController() : null;
    var timer = setTimeout(function () { if (ctrl) { ctrl.abort(); } }, 120000);
    return fetch('/api/v1/uploads/' + encodeURIComponent(id) + '/block?seq=' + seq, {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/octet-stream' },
      body: blob,
      signal: ctrl ? ctrl.signal : undefined
    }).then(function (res) {
      clearTimeout(timer);
      if (!res.ok) { throw new Error('分片 ' + (seq + 1) + ' 上传失败（HTTP ' + res.status + '）'); }
      return res;
    });
  }

  function withRetry(fn, attempts) {
    var max = attempts || 3;
    return new Promise(function (resolve, reject) {
      var tries = 0;
      function attempt() {
        fn().then(resolve).catch(function (err) {
          tries++;
          if (tries >= max) { reject(err); return; }
          setTimeout(attempt, 500 * Math.pow(2, tries - 1));
        });
      }
      attempt();
    });
  }

  function createSession(path, size) {
    return jsonFetch('/api/v1/uploads', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ path: path, size: size })
    }).then(function (body) {
      var id = body && (body.id || (body.upload && body.upload.id));
      var done = body && (body.done || (body.upload && body.upload.done)) || [];
      if (!id) { throw new Error('服务端未返回上传 id'); }
      return { id: id, done: done };
    });
  }

  function runBlocks(file, id, doneList, ui, totalOverride) {
    var total = Number(totalOverride) > 0 ? Number(totalOverride) : Math.max(1, Math.ceil(file.size / BLOCK));
    var done = {};
    (doneList || []).forEach(function (n) { done[n] = true; });
    var doneCount = Object.keys(done).length;
    setProgress(ui, doneCount, total);

    var seq = 0;
    function next() {
      while (seq < total && done[seq]) { seq++; }
      if (seq >= total) { return Promise.resolve(); }
      var cur = seq++;
      var start = cur * BLOCK;
      var end = Math.min((cur + 1) * BLOCK, file.size);
      var blob = file.slice(start, end);
      if (ui.msg) { ui.msg.textContent = '正在上传第 ' + (cur + 1) + ' / ' + total + ' 片'; }
      return withRetry(function () { return uploadBlock(id, cur, blob); }).then(function () {
        done[cur] = true;
        doneCount++;
        setProgress(ui, doneCount, total);
        return next();
      });
    }
    return next();
  }

  function completeUpload(id, filename) {
    return jsonFetch('/api/v1/uploads/' + encodeURIComponent(id) + '/complete', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ filename: filename })
    });
  }

  function markFailed(ui, message, onRetry) {
    if (ui.state) {
      ui.state.textContent = '失败';
      ui.state.classList.add('is-err');
    }
    if (ui.msg) { ui.msg.textContent = message || '上传失败'; }
    if (onRetry && ui.row) {
      var foot = ui.row.querySelector('.up-foot');
      if (foot && foot.querySelector('.up-retry')) { return; }
      var btn = el('button', { type: 'button', class: 'btn btn-sm up-retry', text: '重试' });
      btn.addEventListener('click', function () {
        btn.disabled = true;
        if (ui.state) { ui.state.classList.remove('is-err'); }
        onRetry(function (err) {
          btn.disabled = false;
          if (err) { toast(err.message || '上传失败', true); }
        });
      });
      if (foot) { foot.appendChild(btn); }
    }
  }

  function uploadOne(file, dir) {
    var dz = $('#dropzone');
    var max = parseSize(dz && dz.dataset.maxSize);

    // 同名文件会被网盘覆盖，先让用户确认
    var existing = {};
    $$('tr[data-file-name]').forEach(function (tr) { existing[tr.dataset.fileName] = true; });
    if (existing[file.name] &&
        !window.confirm('当前目录已有同名文件「' + file.name + '」，继续上传会覆盖它。是否继续？')) {
      return Promise.resolve(false);
    }

    var ui = createUploadRow(file.name);
    if (!ui) { return Promise.resolve(false); }

    if (file.size > max) {
      markFailed(ui, '超过单文件上限 ' + ((dz && dz.dataset.maxSize) || '1GB') + '，未上传');
      return Promise.resolve(false);
    }

    var path = joinPath(dir, file.name);
    var start = function () {
      return createSession(path, file.size).then(function (session) {
        if (ui.msg) { ui.msg.textContent = '正在上传 ' + humanSize(file.size); }
        return runBlocks(file, session.id, session.done, ui).then(function () {
          if (ui.msg) { ui.msg.textContent = '合并文件中…'; }
          return completeUpload(session.id, file.name);
        }).then(function () {
          if (ui.bar) { ui.bar.style.width = '100%'; }
          if (ui.state) { ui.state.textContent = '完成'; ui.state.classList.remove('is-err'); }
          if (ui.msg) { ui.msg.textContent = '上传完成'; }
          toast('已上传 ' + file.name);
          return true;
        });
      });
    };

    return start().catch(function (err) {
      markFailed(ui, err.message || '上传失败', function (done) {
        start().catch(function (e) { markFailed(ui, e.message || '上传失败'); done(e); });
      });
      return false;
    });
  }

  function uploadFiles(fileList, dir) {
    var files = Array.prototype.slice.call(fileList || []);
    if (!files.length) { return; }
    var anyDone = false;
    // 单用户并发 1：串行上传；全部结束后再刷新一次，避免中途 reload 打断后续文件
    files.reduce(function (chain, file) {
      return chain.then(function () {
        return uploadOne(file, dir).then(function (ok) { anyDone = anyDone || !!ok; });
      });
    }, Promise.resolve()).then(function () {
      if (anyDone) {
        setTimeout(function () { location.reload(); }, 600);
      }
    });
  }

  // ── 刷新后恢复未完成上传（GET /api/v1/uploads + 选择同名文件续传）──
  // GET /api/v1/uploads → 查找仍在服务端的上传会话（续传以服务端 done[] 为准）
  function findSession(id) {
    return jsonFetch('/api/v1/uploads').then(function (body) {
      var items = Array.isArray(body)
        ? body
        : (body && (body.uploads || body.items || (body.data && body.data.uploads))) || [];
      for (var i = 0; i < items.length; i++) {
        if (items[i] && String(items[i].id) === String(id)) { return items[i]; }
      }
      return null;
    });
  }

  function resumePickHandler(item, file) {
    var path = item.dataset.uploadPath;
    var expectId = item.dataset.uploadId;
    var ui = {
      bar: item.querySelector('.progress-bar'),
      state: item.querySelector('.ri-pct'),
      msg: item.querySelector('.ri-msg') || el('span', { class: 'muted ri-msg' })
    };
    var main = item.querySelector('.ri-main');
    if (main && !item.querySelector('.ri-msg')) { main.appendChild(ui.msg); }

    findSession(expectId).then(function (session) {
      if (!session) {
        // 会话已过期（24h 清理）：新建会话并整文件重新上传
        if (ui.msg) { ui.msg.textContent = '原会话已过期，重新上传…'; }
        return createSession(path, file.size).then(function (fresh) {
          return runBlocks(file, fresh.id, [], ui).then(function () {
            return completeUpload(fresh.id, file.name);
          });
        });
      }
      var size = Number(session.size || 0);
      if (size && size !== file.size) {
        throw new Error('所选文件大小与未完成上传不一致，请选择同一个文件');
      }
      return runBlocks(file, session.id, session.done || [], ui, session.total_blocks).then(function () {
        return completeUpload(session.id, file.name);
      });
    }).then(function () {
      if (ui.state) { ui.state.textContent = '100%'; }
      if (ui.msg) { ui.msg.textContent = '上传完成，正在刷新…'; }
      toast('续传完成');
      setTimeout(function () { location.reload(); }, 900);
    }).catch(function (err) {
      toast(err.message || '续传失败', true);
    });
  }

  function uploadProgress(upload) {
    var size = Number(upload.size || 0);
    var total = Number(upload.total_blocks || 0) || Math.max(1, Math.ceil(size / BLOCK));
    var done = (upload.done || []).length;
    var pct = total ? Math.min(100, Math.floor(done * 100 / total)) : 0;
    return { size: size, total: total, done: done, pct: pct };
  }

  function updateResumeItem(item, upload) {
    var s = uploadProgress(upload);
    var bar = item.querySelector('.progress-bar');
    if (bar) { bar.style.width = s.pct + '%'; }
    var pctEl = item.querySelector('.ri-pct');
    if (pctEl) { pctEl.textContent = s.pct + '%'; }
    var meta = item.querySelector('.ri-meta');
    if (meta) {
      meta.textContent = humanSize(s.size) + ' · 已完成 ' + s.done + ' / ' + s.total + ' 分片';
    }
    var prog = item.querySelector('.progress');
    if (prog) { prog.setAttribute('aria-valuenow', String(s.pct)); }
  }

  function appendResumeItem(list, upload) {
    var id = String(upload.id);
    var path = String(upload.path || '');
    var s = uploadProgress(upload);

    var bar = el('span', { class: 'progress-bar' });
    bar.style.width = s.pct + '%';
    var input = el('input', { type: 'file', dataset: { resumeInput: '1' } });
    input.hidden = true;
    var btn = el('button', { type: 'button', class: 'btn btn-sm', text: '继续上传' });
    var item = el('div', { class: 'resume-item', dataset: { uploadId: id, uploadPath: path } }, [
      el('div', { class: 'ri-main' }, [
        el('div', { class: 'ri-name', title: path, text: path }),
        el('div', { class: 'muted', text: humanSize(s.size) + ' · 已完成 ' + s.done + ' / ' + s.total + ' 分片' })
      ]),
      el('div', { class: 'progress' }, [bar]),
      el('span', { class: 'ri-pct', text: s.pct + '%' }),
      btn,
      input
    ]);
    list.appendChild(item);
    btn.addEventListener('click', function () { input.click(); });
    input.addEventListener('change', function () {
      if (input.files && input.files[0]) { resumePickHandler(item, input.files[0]); }
    });
  }

  function restoreUploads() {
    if (location.pathname.indexOf('/files') !== 0) { return; }
    jsonFetch('/api/v1/uploads').then(function (body) {
      var items = Array.isArray(body)
        ? body
        : (body && (body.uploads || body.items || (body.data && body.data.uploads))) || [];
      if (!items.length) { return; }
      var list = $('#resume-list');
      if (!list) {
        var anchor = $('.content .card.panel');
        var section = el('section', { class: 'card panel' }, []);
        section.appendChild(el('div', { class: 'panel-hd' }, [
          el('h3', { text: '未完成的上传' }),
          el('span', { class: 'muted', text: '从服务端恢复，可继续续传' })
        ]));
        list = el('div', { class: 'resume-list', id: 'resume-list' });
        section.appendChild(list);
        var content = $('.content');
        if (anchor && anchor.parentNode) { anchor.parentNode.insertBefore(section, anchor); }
        else if (content) { content.appendChild(section); }
        else { return; }
      }
      var have = {};
      $$('[data-upload-id]', list).forEach(function (node) { have[node.dataset.uploadId] = true; });
      items.forEach(function (u) {
        if (u && u.id && !have[String(u.id)]) { appendResumeItem(list, u); }
      });
    }).catch(function () {
      // 列表接口暂不可用时静默降级，服务端渲染的续传项仍可用
    });
  }

  function initUploader() {
    var dz = $('#dropzone');
    if (!dz) { return; }
    var input = $('#upload-input');

    function pick() { if (input) { input.click(); } }

    dz.addEventListener('click', pick);
    dz.addEventListener('keydown', function (e) {
      if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); pick(); }
    });
    $$('[data-pick-file]').forEach(function (btn) {
      btn.addEventListener('click', function (e) {
        e.preventDefault();
        var target = btn.dataset.target ? document.getElementById(btn.dataset.target) : input;
        if (target) { target.click(); }
      });
    });
    if (input) {
      input.addEventListener('change', function () {
        uploadFiles(input.files, dz.dataset.dir);
        input.value = '';
      });
    }

    ['dragenter', 'dragover'].forEach(function (ev) {
      dz.addEventListener(ev, function (e) {
        e.preventDefault();
        e.stopPropagation();
        dz.classList.add('dragover');
      });
    });
    ['dragleave', 'dragend'].forEach(function (ev) {
      dz.addEventListener(ev, function (e) {
        e.preventDefault();
        dz.classList.remove('dragover');
      });
    });
    dz.addEventListener('drop', function (e) {
      e.preventDefault();
      e.stopPropagation();
      dz.classList.remove('dragover');
      if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length) {
        uploadFiles(e.dataTransfer.files, dz.dataset.dir);
      }
    });
    // 避免在页面其他区域误拖拽时浏览器直接打开文件
    ['dragover', 'drop'].forEach(function (ev) {
      window.addEventListener(ev, function (e) {
        if (dz.contains(e.target) || e.target === dz) { return; }
        e.preventDefault();
      });
    });

    // 服务端已渲染的续传项
    $$('[data-resume-pick]').forEach(function (btn) {
      var item = btn.closest('[data-upload-id]');
      if (!item) { return; }
      var fileInput = item.querySelector('[data-resume-input]');
      if (!fileInput) { return; }
      btn.addEventListener('click', function () { fileInput.click(); });
      fileInput.addEventListener('change', function () {
        if (fileInput.files && fileInput.files[0]) { resumePickHandler(item, fileInput.files[0]); }
      });
    });

    restoreUploads();
  }

  // ── 剪贴板：粘贴自动填入 + 文件拖拽上传 ────────────────
  function initClipboard() {
    var ta = $('#clip-content');
    var form = $('#clip-text-form');
    if (ta && form) {
      document.addEventListener('paste', function (e) {
        var t = e.target;
        var tag = t && t.tagName ? t.tagName.toLowerCase() : '';
        if (tag === 'input' || tag === 'textarea' || (t && t.isContentEditable)) { return; }
        if (!e.clipboardData) { return; }
        var text = e.clipboardData.getData('text/plain');
        if (!text) { return; }
        e.preventDefault();
        if (ta.value.trim() && ta.value.trim() !== text.trim() &&
            !window.confirm('输入框里已有内容，粘贴会覆盖它，是否继续？')) {
          return;
        }
        ta.value = text;
        ta.focus();
        toast('已粘贴到输入框，Ctrl+Enter 发送');
      });
      ta.addEventListener('keydown', function (e) {
        if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
          e.preventDefault();
          form.submit();
        }
      });
    }

    var drop = $('#clip-dropzone');
    var input = $('#clip-file-input');
    var fileForm = $('#clip-file-form');
    if (!drop || !input || !fileForm) { return; }

    var nameEl = $('#clip-file-name');
    function showName() {
      if (input.files && input.files.length) {
        if (nameEl) { nameEl.textContent = input.files[0].name + ' · ' + humanSize(input.files[0].size); }
      } else if (nameEl) {
        nameEl.textContent = '拖拽文件到此处，或点击选择';
      }
    }

    drop.addEventListener('click', function () { input.click(); });
    drop.addEventListener('keydown', function (e) {
      if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); input.click(); }
    });
    input.addEventListener('change', showName);
    ['dragenter', 'dragover'].forEach(function (ev) {
      drop.addEventListener(ev, function (e) { e.preventDefault(); drop.classList.add('dragover'); });
    });
    ['dragleave', 'dragend'].forEach(function (ev) {
      drop.addEventListener(ev, function (e) { e.preventDefault(); drop.classList.remove('dragover'); });
    });
    drop.addEventListener('drop', function (e) {
      e.preventDefault();
      e.stopPropagation();
      drop.classList.remove('dragover');
      if (!e.dataTransfer || !e.dataTransfer.files || !e.dataTransfer.files.length) { return; }
      try { input.files = e.dataTransfer.files; } catch (err) { /* 浏览器不支持时忽略 */ }
      showName();
      if (input.files && input.files.length) {
        toast('正在上传文件…');
        fileForm.submit();
      }
    });
  }

  // ── 每页条数（50/100/200）──────────────────────────────
  function initPageSize() {
    $$('select[data-page-size]').forEach(function (sel) {
      sel.addEventListener('change', function () {
        var params = new URLSearchParams(location.search);
        params.set('page_size', sel.value);
        params.delete('page');
        var qs = params.toString();
        location.assign(location.pathname + (qs ? '?' + qs : ''));
      });
    });
  }


  // ── 保存后自动补全标题/描述 ─────────────────────────────
  // 保存成功跳转带 autofill=<id>（用户留空标题时）：
  //   1) 先在用户浏览器本地 fetch 目标页（模拟用户访问；能过 CORS 才能读到）
  //   2) 读不到（多数站点有 CORS 限制）→ 服务端 /api/v1/metadata 兜底抓取
  //   3) 拿到后 PATCH /api/v1/bookmarks/<id>，只补用户留空的字段，然后刷新展示
  function initAutofill() {
    var params = new URLSearchParams(location.search);
    var id = params.get('autofill');
    if (!id || !params.get('msg') || !/^[a-z0-9]{6,40}$/.test(id)) { return; }
    // 立即清掉参数，避免刷新/回退时重复触发
    var clean = new URL(location.href);
    clean.searchParams.delete('autofill');
    history.replaceState(null, '', clean.pathname + clean.search);

    jsonFetch('/api/v1/bookmarks/' + encodeURIComponent(id)).then(function (bm) {
      if (!bm) { return null; }
      var url = bm.url || bm.URL || '';
      if (!/^https?:\/\//i.test(url)) { return null; }
      return browserMeta(url)
        .catch(function () { return null; })
        .then(function (m) {
          if (m && (m.title || m.description)) { return m; }
          return jsonFetch('/api/v1/metadata', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ url: url })
          });
        })
        .then(function (m) {
          if (!m || (!m.title && !m.description)) { return null; }
          var patch = {};
          if (m.title) { patch.title = m.title; }
          if (m.description) { patch.description = m.description; }
          return jsonFetch('/api/v1/bookmarks/' + encodeURIComponent(id), {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(patch)
          });
        })
        .then(function (r) {
          if (r && r.updated !== false) {
            toast('已自动补全标题与描述');
            setTimeout(function () { location.reload(); }, 700);
          }
        });
    }).catch(function () { /* 抓不到就保持现状，不打扰用户 */ });
  }

  // 浏览器本地抓取：跨域大多被 CORS 拦截，能读到的站点直接用（零服务器流量）
  function browserMeta(url) {
    var ctrl = typeof AbortController !== 'undefined' ? new AbortController() : null;
    var timer = setTimeout(function () { if (ctrl) { ctrl.abort(); } }, 4000);
    return fetch(url, { credentials: 'omit', redirect: 'follow', signal: ctrl ? ctrl.signal : undefined })
      .then(function (res) {
        clearTimeout(timer);
        if (!res.ok) { throw new Error('http ' + res.status); }
        return res.text();
      })
      .then(function (text) {
        if (text.length > 300000) { text = text.slice(0, 300000); }
        var doc = new DOMParser().parseFromString(text, 'text/html');
        var pick = function (sel) {
          var n = doc.querySelector(sel);
          return n && n.getAttribute ? (n.getAttribute('content') || '') : '';
        };
        return {
          title: (pick('meta[property="og:title"]') || doc.title || '').trim(),
          description: (pick('meta[property="og:description"]') || pick('meta[name="description"]') || '').trim()
        };
      });
  }

  // ── 分享书签：快捷按钮 + 右键菜单 ──────────────────────
  function shareBookmark(id, name) {
    var fd = new FormData();
    fd.append('kind', 'bookmark');
    fd.append('bookmark_id', id);
    fd.append('ajax', '1');
    jsonFetch('/shares/create', { method: 'POST', body: fd }).then(function (res) {
      openShareDialog(res.url, res.password, name);
    }).catch(function (err) {
      toast('分享失败：' + (err.message || '未知错误'), true);
    });
  }

  function openShareDialog(url, pw, name) {
    var dlg = $('#bm-share-dialog');
    if (!dlg) {
      dlg = el('dialog', { class: 'modal', id: 'bm-share-dialog' });
      dlg.appendChild(el('div', { class: 'dlg' }, [
        el('h3', { text: '分享链接已创建' }),
        el('p', { class: 'muted', id: 'bm-share-name' }),
        el('div', { class: 'share-field' }, [
          el('span', { class: 'share-k', text: '链接' }),
          el('input', { class: 'ipt', id: 'bm-share-url', readonly: 'readonly' }),
          el('button', { type: 'button', class: 'btn btn-sm', id: 'bm-share-copy-url', text: '复制' })
        ]),
        el('div', { class: 'share-field' }, [
          el('span', { class: 'share-k', text: '密码' }),
          el('input', { class: 'ipt', id: 'bm-share-pw', readonly: 'readonly' }),
          el('button', { type: 'button', class: 'btn btn-sm', id: 'bm-share-copy-pw', text: '复制' })
        ]),
        el('p', { class: 'muted share-tip', text: '接收方需先用百度网盘登录本站；默认密码可随时在「我的分享」里重置或停用。' }),
        el('div', { class: 'foot' }, [
          el('a', { class: 'btn', href: '/shares', text: '管理我的分享' }),
          el('button', { type: 'button', class: 'btn btn-p', id: 'bm-share-done', text: '完成' })
        ])
      ]));
      document.body.appendChild(dlg);
      dlg.addEventListener('click', function (e) {
        if (e.target === dlg || e.target.id === 'bm-share-done') { dlg.close(); return; }
        if (e.target.id === 'bm-share-copy-url') {
          copyText($('#bm-share-url').value).then(function () { toast('链接已复制'); })
            .catch(function () { toast('复制失败，请手动选择', true); });
          return;
        }
        if (e.target.id === 'bm-share-copy-pw') {
          copyText($('#bm-share-pw').value).then(function () { toast('密码已复制'); })
            .catch(function () { toast('复制失败，请手动选择', true); });
        }
      });
    }
    $('#bm-share-name').textContent = name || '';
    $('#bm-share-url').value = url;
    $('#bm-share-pw').value = pw;
    if (typeof dlg.showModal === 'function') { dlg.showModal(); }
  }

  function initShareBookmark() {
    document.addEventListener('click', function (e) {
      var btn = e.target.closest('[data-share-bm]');
      if (!btn) { return; }
      e.preventDefault();
      e.stopPropagation();
      shareBookmark(btn.getAttribute('data-share-bm'), btn.getAttribute('data-share-name') || '');
    });
  }

  // 书签右键菜单：打开 / 分享 / 编辑 / 复制链接 / 收藏 / 删除
  function initRowContextMenu() {
    var menu = null;
    function closeMenu() {
      if (menu) { menu.remove(); menu = null; }
    }
    document.addEventListener('contextmenu', function (e) {
      var row = e.target.closest('.row, .bcard');
      if (!row) { return; }
      var shareBtn = row.querySelector('[data-share-bm]');
      if (!shareBtn) { return; }
      e.preventDefault();
      closeMenu();
      var ed = row.querySelector('[data-edit-bookmark]');
      var del = row.querySelector('form[action$="/delete"]');
      var fav = row.querySelector('form[action$="/favorite"]');
      var openA = row.querySelector('a.tt');
      menu = el('div', { class: 'ctx-menu', role: 'menu' });
      function item(label, act, danger) {
        var b = el('button', { type: 'button', class: 'ctx-item' + (danger ? ' danger' : ''), role: 'menuitem' }, [label]);
        b.addEventListener('click', function (ev) { ev.stopPropagation(); closeMenu(); act(); });
        menu.appendChild(b);
      }
      item('打开链接', function () { if (openA) { window.open(openA.href, '_blank', 'noopener'); } });
      item('分享', function () { shareBtn.click(); });
      item('编辑', function () { if (ed) { ed.click(); } });
      item('复制链接', function () {
        if (!openA) { return; }
        copyText(openA.href).then(function () { toast('链接已复制'); })
          .catch(function () { toast('复制失败', true); });
      });
      if (fav) { item('收藏 / 取消收藏', function () { fav.submit(); }); }
      item('删除', function () {
        if (!del) { return; }
        if (del.requestSubmit) { del.requestSubmit(); } else { del.submit(); }
      }, true);
      document.body.appendChild(menu);
      var maxX = window.innerWidth - 190;
      var maxY = window.innerHeight - (menu.offsetHeight || 220) - 8;
      menu.style.left = Math.max(8, Math.min(e.clientX, maxX)) + 'px';
      menu.style.top = Math.max(8, Math.min(e.clientY, maxY)) + 'px';
    }, true);
    document.addEventListener('click', closeMenu);
    document.addEventListener('scroll', closeMenu, true);
    document.addEventListener('keydown', function (e) { if (e.key === 'Escape') { closeMenu(); } });
  }

  // 表格内「管理」下拉：表格容器 overflow 会裁剪绝对定位菜单，改为视口 fixed 定位
  function initRowMoreMenus() {
    document.addEventListener('toggle', function (e) {
      var d = e.target;
      if (!d || !d.classList || !d.classList.contains('row-more') || !d.open) { return; }
      var body = d.querySelector('.row-more-body');
      var summary = d.querySelector('summary');
      if (!body || !summary) { return; }
      body.style.position = 'fixed';
      var r = summary.getBoundingClientRect();
      var w = body.offsetWidth || 210;
      var h = body.offsetHeight || 180;
      var left = Math.max(8, Math.min(r.right - w, window.innerWidth - w - 8));
      var top = r.bottom + 6;
      if (top + h > window.innerHeight - 8) {
        top = Math.max(8, r.top - h - 6);
      }
      body.style.left = left + 'px';
      body.style.right = 'auto';
      body.style.top = top + 'px';
    }, true);
    document.addEventListener('click', function (e) {
      var opened = Array.prototype.slice.call(document.querySelectorAll('details.row-more[open]'));
      if (!opened.length) { return; }
      var inside = e.target.closest('.row-more');
      if (inside) {
        if (e.target.closest('.row-more-body') && e.target.closest('button')) {
          setTimeout(function () { inside.open = false; }, 0);
        }
        return;
      }
      opened.forEach(function (d) { d.open = false; });
    });
    document.addEventListener('scroll', function () {
      Array.prototype.slice.call(document.querySelectorAll('details.row-more[open]'))
        .forEach(function (d) { d.open = false; });
    }, true);
  }

  // ── 启动 ────────────────────────────────────────────────
  function init() {
    markNav();
    initSearch();
    initDropdowns();
    initBookmarkDialog();
    initConfirmForms();
    initImport();
    initCopyButtons();
    initToken();
    initTagColors();
    initFlash();
    initKeys();
    initUploader();
    initClipboard();
    initPageSize();
    initAutofill();
    initShareBookmark();
    initRowContextMenu();
    initRowMoreMenus();
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
})();


// ── 网盘文件：多选与批量操作 ─────────────────────────
(function () {
  function $(sel, root) { return (root || document).querySelector(sel); }
  function $$(sel, root) {
    return Array.prototype.slice.call((root || document).querySelectorAll(sel));
  }
  var bar = $('[data-files-toolbar]');
  if (!bar) return;
  var dir = bar.getAttribute('data-dir') || '';
  var all = $('[data-select-all]', bar);
  var countEl = $('[data-selected-count]', bar);
  var pasteBar = $('[data-paste-bar]');
  var clip = null;

  function boxes() { return $$('input[data-file-select]'); }
  function picked() {
    return boxes().filter(function (b) { return b.checked; }).map(function (b) { return b.value; });
  }
  function refresh() {
    var n = picked().length;
    if (countEl) countEl.textContent = '已选 ' + n + ' 项';
    if (all) all.checked = n > 0 && n === boxes().length;
  }

  function post(action, fields) {
    var form = document.createElement('form');
    form.method = 'post';
    form.action = action;
    Object.keys(fields).forEach(function (k) {
      var vals = Array.isArray(fields[k]) ? fields[k] : [fields[k]];
      vals.forEach(function (v) {
        var i = document.createElement('input');
        i.type = 'hidden';
        i.name = k;
        i.value = v;
        form.appendChild(i);
      });
    });
    document.body.appendChild(form);
    form.submit();
  }

  function setClip(mode, paths) {
    clip = { mode: mode, paths: paths };
    try { sessionStorage.setItem('bmFileClip', JSON.stringify(clip)); } catch (e) {}
    if (pasteBar) {
      pasteBar.hidden = false;
      $('[data-paste-count]', pasteBar).textContent = String(paths.length);
    }
  }
  function clearClip() {
    clip = null;
    try { sessionStorage.removeItem('bmFileClip'); } catch (e) {}
    if (pasteBar) pasteBar.hidden = true;
  }
  try {
    var saved = sessionStorage.getItem('bmFileClip');
    if (saved) {
      var c = JSON.parse(saved);
      if (c && c.paths && c.paths.length) setClip(c.mode, c.paths);
    }
  } catch (e) {}

  document.addEventListener('change', function (e) {
    if (e.target.matches('input[data-file-select]')) refresh();
    if (e.target === all) {
      boxes().forEach(function (b) { b.checked = all.checked; });
      refresh();
    }
  });

  document.addEventListener('click', function (e) {
    var btn = e.target.closest('[data-batch]');
    if (btn) {
      var paths = picked();
      if (!paths.length) { alert('请先勾选文件或文件夹'); return; }
      var act = btn.getAttribute('data-batch');
      if (act === 'copy' || act === 'cut') { setClip(act === 'cut' ? 'move' : 'copy', paths); return; }
      if (act === 'delete') {
        if (!confirm('删除选中的 ' + paths.length + ' 项？网盘内不可恢复。')) return;
        post('/files/delete', { paths: paths, back: dir });
        return;
      }
      if (act === 'move') {
        var dest = window.prompt('移动到哪个目录？请填完整路径', dir);
        if (!dest) return;
        post('/files/move', { paths: paths, dest: dest });
      }
      return;
    }
    if (e.target.closest('[data-paste]') && clip) {
      post('/files/paste', { paths: clip.paths, mode: clip.mode, dest: dir });
      clearClip();
      return;
    }
    if (e.target.closest('[data-paste-cancel]')) clearClip();
  });

  refresh();
})();

