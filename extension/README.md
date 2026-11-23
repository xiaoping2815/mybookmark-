# Bookmark 浏览器扩展（Chrome MV3）

把浏览历史增量同步到自建书签服务，并在任意页面一键收藏当前页。纯原生 JS/HTML/CSS，无构建步骤、无框架、无 CDN，所有逻辑随扩展打包（无远程代码、无 eval）。

- 默认服务地址：`https://bookmark.example.com`
- 运行环境：Chrome / Edge 109+（MV3 service worker）
- 权限清单：`history` `storage` `alarms` `contextMenus` `notifications` `activeTab`

## 文件清单

| 文件 | 说明 |
|---|---|
| `manifest.json` | MV3 清单：权限、service worker、popup、options、快捷键 |
| `background.js` | service worker：5 分钟历史同步、右键菜单、快捷键、徽标/通知 |
| `common.js` | 三端共享：设置读写、`Bearer` 请求封装、响应容错、展示辅助 |
| `popup.html` / `popup.js` | 弹窗：连接状态、当前页收藏、书签搜索、手动同步 |
| `options.html` / `options.js` | 设置页：服务地址、API Token、历史同步开关、测试连接、域名授权 |
| `icons/icon128.png` | 128×128 PNG 图标（蓝色圆角底 + 白色书签，程序化生成并校验） |

## 安装（开发者模式）

1. 打开 `chrome://extensions/`，右上角开启「开发者模式」。
2. 点击「加载已解压的扩展程序」，选择本仓库的 `extension/` 目录。
3. 扩展出现在工具栏后，点击图标打开弹窗。
4. 首次使用必须先在设置里填 **API Token**（见下节），否则收藏与同步会返回 401。

> 修改代码后回到 `chrome://extensions/` 点该扩展的「刷新」按钮即可生效；service worker 在扩展页可点「检查视图 → service worker」看日志。

## 配置

### 1. 服务地址与 API Token

在弹窗底部「打开设置」，或 `chrome://extensions/` → 扩展详情 →「扩展程序选项」：

- **服务地址**：默认 `https://bookmark.example.com`；若部署在子路径，可填 `https://example.com/bookmark`（会拼成 `<base>/api/v1/...`）。仅支持 http/https。
- **API Token**：粘贴服务端签发的 Token。扩展把它放进 `Authorization: Bearer <token>` 请求头。Token 只保存在 `chrome.storage.local`，只发往上面填写的服务地址。
- 点「保存」后，后台会重建同步 alarm；点「测试连接」会请求 `GET /api/v1/health`。

### 2. 改用其它域名时的授权

`manifest.json` 的 `host_permissions` 只声明了默认服务域 `https://bookmark.example.com/*`。这是有意的：扩展只应在用户明确配置后才去访问其它站点。

若把服务地址改成别的域名：

1. 在设置页点「授权访问该域名」；
2. Chrome 弹出权限确认，点「允许」；
3. 状态变为「已授权」后再点「测试连接」。

实现上使用 `optional_host_permissions`（`http://*/*`、`https://*/*`，安装时不提示、不生效），仅在用户点击按钮时对**当前填写的域名**调用 `chrome.permissions.request`。这比直接写 `"<all_urls>"` 更小：权限按域名逐个授予，未授权的域名请求会被浏览器拦截。

### 3. 快捷键

- 收藏当前页：**Ctrl+Shift+E**（macOS：**Command+Shift+E**）。
- 若与浏览器自带快捷键冲突（Chrome 的 Ctrl+Shift+D 是「为所有标签页添加书签」），到 `chrome://extensions/shortcuts` 给本扩展换一个组合键即可。设置页「快捷键与权限」里有入口。

## 功能行为

### 历史同步（核心）

- `chrome.alarms` 每 **5 分钟**触发一次（首次安装 1 分钟后先跑一次）；设置页关闭开关后清除 alarm。
- 从 `chrome.storage.local` 的 `historyCursor`（毫秒时间戳）开始，调用 `chrome.history.search({startTime: cursor, endTime, maxResults: 1000})`。
- 单次 `search` 最多返回 1000 条且按时间倒序，所以按时间窗口向前推进；某个窗口命中 1000 条上限时把窗口对半缩小，避免直接取最新 1000 条而漏掉旧记录。
- 结果按 `lastVisitTime` 升序排序，过滤非 http/https 页面，按 `url + lastVisitTime` 在本地去重。
- 按 **≤500 条/批** POST 到 `<base>/api/v1/history/batch`：

```json
{
  "items": [
    { "url": "https://example.com/a", "title": "示例", "visitTime": 1763800000000, "source": "extension" }
  ]
}
```

- **游标只在服务端返回 2xx 之后推进**：每批成功即写入该批最后一条的 `visitTime`，然后才发下一批。中途失败时游标停在最后一个成功批次，浏览器侧不会丢失未上报记录。
- **幂等**：下一轮从游标处以包含（inclusive）方式重新检索，边界上同 `url + visitTime` 的记录可能被再次提交，由服务端按 `url + visit_time` 去重。扩展单轮上限 5000 条，剩余部分下一轮继续。
- **失败退避**：普通错误按 1、2、4… 分钟指数退避（上限 30 分钟，带 ±15% 抖动）；401 固定 5 分钟后再试，并在弹窗/设置页提示重新填 Token。退避期间自动同步直接跳过，手动「同步历史」不受退避限制（用户显式点击即执行）。
- **首次同步**默认只回溯最近 **7 天**，避免把多年历史一次性灌进服务端；设置页「重置同步游标」会清空游标与状态，下次从 7 天前重新开始（服务端去重兜底）。

### 快捷收藏

- 右键菜单「收藏到我的书签」：页面、链接、选中文本上均可右键；链接优先用 `linkUrl`。
- 快捷键 Ctrl+Shift+E / Command+Shift+E 收藏当前标签页。
- 请求 `POST <base>/api/v1/bookmarks`，body `{"url": "...", "title": "..."}`。
- 成功：右上角徽标短暂显示 `✓`（绿色）+ 系统通知；失败显示 `!`（红色）并通知原因；401 额外记录 `authError`，弹窗提示重新填 Token。

### 弹窗（popup）

- 顶部连接状态：未配置 Token / 已连接（附 `/health` 返回的 status 与 version）/ Token 无效 / 服务异常 / 连接失败。
- 当前页标题与 URL，「收藏」按钮（非 http/https 页禁用）。
- 搜索框（300ms 防抖）→ `GET /api/v1/bookmarks?q=&page=1&page_size=10`，展示前 10 条，点击在新标签页打开、`Enter` 也可打开，带页面时长的条目显示 ★。
- 底部「同步历史」手动触发一次后台同步，返回本次上报条数；旁边显示上次同步结果与游标时间。

### 设置页（options）

- 服务地址、API Token（可显示/隐藏）、历史同步开关、保存、测试连接。
- 同步状态（上次成功/失败、条数、错误、游标、退避时间）与「重置同步游标」。
- 域名授权状态与授权按钮，快捷键说明，权限用途说明。

## 服务端接口约定

所有业务请求都带 `Authorization: Bearer <token>`（`/health` 也带，服务端可忽略）。错误统一按 `{"error":{"code":"...","message":"..."}}` 解析，取 `message` 展示。

| 方法 | 路径 | 用途 | 扩展期望 |
|---|---|---|---|
| GET | `/api/v1/health` | 连接测试 | 2xx 即视为可用，可选返回 `{"status":"ok","version":"..."}` |
| POST | `/api/v1/history/batch` | 历史上报 | body 见上；2xx 才推进游标；建议按 `url + visitTime` 去重 |
| POST | `/api/v1/bookmarks` | 收藏当前页 | body `{url,title}`；2xx 视为成功 |
| GET | `/api/v1/bookmarks?q=&page=&page_size=` | 搜索书签 | 支持返回 `{"items":[...]}` / `{"bookmarks":[...]}` / 数组，字段 `url,title`（兼容首字母大写） |

`401` 视为 Token 无效：扩展会记住 `authError` 并提示重新填写，不会反复重试到触发风控。

## 权限与隐私

| 权限 | 用途 |
|---|---|
| `history` | 读取浏览历史（仅扩展代码可访问，不从 DOM 抓取） |
| `storage` | `chrome.storage.local` 保存设置、Token、游标、同步状态 |
| `alarms` | 每 5 分钟触发同步（MV3 不允许常驻定时器） |
| `contextMenus` | 页面右键「收藏到我的书签」 |
| `notifications` | 收藏成功/失败、Token 失效提示 |
| `activeTab` | 用户点击扩展图标后读取当前标签页的标题与 URL（不申请 `tabs`，减少常驻权限） |

- 不注入 content script、不读取页面 DOM、不监听浏览内容。
- 不收集统计、不加载远程脚本/样式；CSP 保持 MV3 默认。
- Token 只存在本机扩展存储，不出现在 URL、日志或通知里。
- `host_permissions` 只写默认服务域；其它域名需用户手动授权（见上）。

## 排错

| 现象 | 处理 |
|---|---|
| 弹窗显示「Token 无效」 | 到设置页重新粘贴 Token → 保存 → 测试连接；后台会在 5 分钟内重试，也可点「同步历史」立刻重试 |
| 「网络错误」但服务正常 | 多半是域名未授权：设置页点「授权访问该域名」；或服务地址协议/端口写错 |
| 历史一直没增加 | 确认设置页开关打开；首次同步只回溯 7 天；看 service worker 控制台日志；手动点「同步历史」看向上报条数 |
| 右键菜单没出现 | 重新加载扩展（`chrome://extensions` → 刷新），菜单在 onInstalled 时创建 |
| 快捷键无反应 | 到 `chrome://extensions/shortcuts` 检查是否被浏览器占用，重新绑定 |
| 收藏成功但无通知 | 系统通知被操作系统/Chrome 静音，徽标与弹窗仍会反馈 |

## 自检命令

```bash
cd extension
for f in *.js; do node --check "$f"; done
node -e 'JSON.parse(require("fs").readFileSync("manifest.json","utf8")); console.log("manifest.json OK")'
```

图标为程序化生成的标准 PNG（RGBA、128×128），生成时已解压 IDAT 校验像素长度；如替换图标，保持 `icons/icon128.png` 路径即可。

## 已知限制

- 首次同步以 7 天为界：更久的历史需在服务端另行导入书签 HTML，或在设置页重置游标后调大 `INITIAL_LOOKBACK_MS`（需改代码）。
- `chrome.history.search` 按 URL 聚合、只给最近一次访问时间：同一 URL 的多次访问只能上报最近一次；这是 Chrome History API 的固有限制。
- 极端密集（同一毫秒 1000+ 次访问，现实中不会出现）时单窗口最多取 1000 条，扩展会在 `lastSync.warning` 中记录；窗口会自动细分到 1ms 再重试，尽量避免截断。
- 未实现 Firefox 兼容（使用 `importScripts` 与 service worker，需按 Firefox WebExtension 再做适配）。
- 未内置书签导入/导出与文件夹选择，按需求只做「历史同步 + 快速收藏」。
