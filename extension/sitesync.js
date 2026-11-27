'use strict';
// sitesync.js —— 只注入在书签服务自己的域名上，做网页与插件后台的桥梁。
// 「一键连接」流程：服务端连接页 postMessage(带一次性 Token) → 本脚本转发给后台 → 回传结果。
window.addEventListener('message', function (e) {
  if (e.origin !== location.origin) { return; }
  const d = e.data;
  if (!d || !d.__bmConnect || !d.__bmConnect.baseUrl || !d.__bmConnect.token) { return; }
  chrome.runtime.sendMessage(
    { type: 'connect', baseUrl: d.__bmConnect.baseUrl, token: d.__bmConnect.token },
    function (res) {
      window.postMessage({ __bmConnectResult: res || { ok: false, error: '插件无响应' } }, location.origin);
    }
  );
});
