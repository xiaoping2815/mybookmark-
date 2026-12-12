# 书签系统设计方案（v2.0）

> 状态：**v2.1 定稿，可直接交付编码**。技术栈 Go + SQLite + 百度网盘 OpenAPI；前端方案 A（Go 模板 + 手写 antd 风格 CSS）；剩余细节见文末「决策记录」。
> 本文档面向后续由 AI 工具编写代码，除设计外包含实现约定与验收标准。
> 变更记录：v1.0 单用户本地版草案；v2.0 按用户 7 条需求重构为多用户 + 百度网盘存储版；
> v2.1 增补 R8/R9（工具栏/剪贴板）、上传收窄至 1GB 直传、视觉定稿 antd 语言 + 前端方案 A、剩余开放项转默认值。

## 0. 需求清单（编号对应，实现可追溯）

| # | 需求 | 设计落点 |
|---|---|---|
| R1 | 多用户，百度网盘 OAuth 自助注册/登录，本地不管理账号密码 | §3 认证体系 |
| R2 | 书签导入/导出 Chrome、Firefox 格式；多层目录结构 | §7 导入导出 |
| R3 | Web 端直接访问 | §6 Web UI |
| R4 | 百度开放平台 AppID/Key 由用户提供（配置注入，不入库不入仓库）| §3.4 配置 |
| R5 | 自动同步：有变更自动同步，权威数据存用户网盘 | §5 同步引擎 |
| R6 | 临时文件上传网盘，最大 **1GB**（2026-11-22 由 5GB 收窄定稿），仅前端直传通道，用于非书签二进制上传下载 | §8 文件直传 |
| R7 | **P1**：浏览器插件同步浏览器访问历史 | §9 浏览器扩展 |
| R8 | 工具栏：可自定义添加自己的工具，网盘为内置默认工具 | §15.1 |
| R9 | 我的剪贴板：内容存百度网盘，支持 ≤20MB 文件直接复制粘贴 | §15.2 |

## 1. 定位与总体架构

一个多用户自托管书签服务。**本地服务器是无状态的「壳」：账号体系完全托管给百度 OAuth，权威数据存储在每位用户自己的百度网盘应用目录中**；本地 SQLite 只做登录会话、OAuth 凭据与热数据缓存。

```
┌──────────┐     ┌─────────────────────┐     ┌───────────────────────────────┐
│ 浏览器插件 │────▶│  Go 服务端 (bookmarkd) │◀───▶│ 百度 OAuth (openapi.baidu.com) │
└──────────┘     │  · Web UI / REST API  │     └───────────────────────────────┘
┌──────────┐     │  · 同步引擎 (去抖写穿)   │◀───▶┌───────────────────────────────┐
│  Web UI  │────▶│  · 大文件分片中转       │     │ 网盘 OpenAPI (pan.baidu.com)   │
└──────────┘     │  · SQLite 缓存/会话    │     │ /apps/{应用名}/...（权威数据）  │
                 └─────────────────────┘     └───────────────────────────────┘
```

## 2. 技术选型

| 层 | 选型 | 说明 |
|---|---|---|
| 语言 | **Go 1.22+（用户已定稿）** | 服务端唯一语言；扩展为 JS |
| Web 框架 | 标准库 net/http + chi | — |
| 数据库 | SQLite（modernc.org/sqlite 纯 Go 驱动）| 只存缓存/会话，非权威数据 |
| 搜索 | SQLite FTS5（per-user）| — |
| 视觉语言 | **Ant Design v5 设计语言**（浅色）：主色 #1677ff、圆角 6px、间距 8 的倍数、`rgba(0,0,0,.88/.65/.45)` 三级文字、`#f5f5f5` 布局底色 | 用户指定参考 antd；见 design/ui-mockup-v5.html |
| 前端形态 | **方案 A（已定稿）**：Go html/template + 手写 CSS 复刻 antd token，少量原生 JS 模块（分片上传器、搜索防抖、剪贴板粘贴）| 保持单二进制、无 Node 工具链；**不引入 React/antd 运行时**，antd 仅作视觉参照 |
| 网盘 SDK | 自写 xpan client（internal/panapi）| 已核实（2026-11）：官方文档宣称支持 Golang SDK 但页面为死链，实际仅提供 Python/PHP 源码包（生成代码、复制式集成），无 Go 生态库；接口表面积小，自写更可控 |
| 迁移 | 手写 schema_version 表 | — |
| 交付形态 | **Docker 镜像**（多阶段构建，distroless 运行时）+ docker-compose | 用户已定：Docker 部署；单二进制仍可直接运行 |
| 反向代理 | **OpenResty（用户自管）** | 本项目不负责 TLS/证书；提供 deploy/openresty/bookmark.conf 示例片段，含 /pan/ 直传通道 |

## 3. 认证体系（R1）

### 3.1 OAuth 流程（授权码模式，全部自助）
1. 用户访问 /login → 服务端 302 到：
   https://openapi.baidu.com/oauth/2.0/authorize?response_type=code&client_id={AppKey}&redirect_uri=https://bookmark.example.com/oauth/callback&scope=basic,netdisk&display=page
2. 百度回调 GET /oauth/callback?code=... → 服务端 POST
   https://openapi.baidu.com/oauth/2.0/token（grant_type=authorization_code, client_id, client_secret, code, redirect_uri）
3. 取回：access_token（30 天，expires_in=2592000）、refresh_token（长期有效）、百度用户标识。
4. **注册策略**：**开放注册（用户已定）**——任何百度账号登录即注册；配置项 `auth.allowlist_only`（默认 false，紧急时可切换白名单模式）与 `auth.allowlist_uks` 兜底。开放注册下必须启用 §12 的限流与配额，防止陌生用户滥用服务器带宽（尤其 /pan/ 直传通道）。
5. **登录即注册**：以百度用户唯一标识（uk/openid）upsert users 表 → 签发本地会话 Cookie（HttpOnly + Secure + SameSite=Lax，30 天；本地 http 开发时通过 config `server.insecure_cookie` 显式关闭 Secure）。

### 3.2 数据表
```sql
CREATE TABLE users (
    id             INTEGER PRIMARY KEY,
    baidu_uk       TEXT NOT NULL UNIQUE,   -- 百度用户唯一标识（授权后可调 xpan/nas uinfo 获取）
    display_name   TEXT NOT NULL DEFAULT '',
    access_token   BLOB NOT NULL,          -- AES-GCM 加密存储
    refresh_token  BLOB NOT NULL,
    token_expires  INTEGER NOT NULL,       -- Unix 秒
    created_at     INTEGER NOT NULL,
    last_login_at  INTEGER NOT NULL
);

CREATE TABLE sessions (
    token      TEXT PRIMARY KEY,           -- 随机会话 id（哈希存储）
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at INTEGER NOT NULL
);
```
说明：用户要求「本地只记录 oauth 和用户 id」——但调用网盘 API 必须持 token，故本地额外存储加密后的 access/refresh token；除 token 与会话外不存任何账号资料。

### 3.3 Token 生命周期
- 中间件校验会话；网盘调用统一走 panapi.Client，收到 401/错误码 -6 时自动用 refresh_token 刷新并落库重试；刷新失败则会话作废、跳转重新授权。
- 所有日志禁止输出 token/cookie。

### 3.4 配置（R4）
configs/config.yaml（已 gitignore，真实凭据只存在于此）+ 环境变量覆盖。字段：baidu.app_key / baidu.secret_key、server.listen（默认 127.0.0.1:8080）、server.base_url（https://bookmark.example.com）、server.redirect_uri（https://bookmark.example.com/oauth/callback）、data.dir、data.token_enc_key（32 字节 hex，token 落库加密用）、upload.max_bytes（5GB）。提供 configs/config.example.yaml 作为模板。

### 3.5 授权粒度
scope 请求 basic,netdisk（读写网盘文件必需）。redirect_uri 固定为 https://bookmark.example.com/oauth/callback，须与开放平台登记完全一致（协议、域名、路径任一不同即报错）。

## 4. 网盘数据布局与权威数据模型（R5）

### 4.1 网盘目录结构（应用名 = 我的书签；用户可见为 /我的应用数据/我的书签）

注意：调用网盘 API 时路径中的中文需 URL 编码（/apps/%E6%88%91%E7%9A%84%E4%B9%A6%E7%AD%BE/...），panapi 统一封装，禁止各 handler 自行拼接。
```
/apps/我的书签/
├── {baidu_uk}/
│   ├── bookmarks.json        # 书签权威数据（含 folders/tags）
│   ├── tools.json            # 自定义工具清单（§15.1）
│   ├── clipboard/
│   │   ├── clipboard.json    # 剪贴板文本条目（§15.2）
│   │   └── files/            # ≤20MB 剪贴板文件
│   ├── history/
│   │   └── 2026-11.jsonl     # 按月分文件的浏览历史（append-only）
│   └── files/                # R6 临时文件上传目标（≤1GB）
│       └── ...
```

### 4.2 bookmarks.json 结构
```json
{
  "schema_version": 1,
  "revision": 42,
  "updated_at": 1764000000,
  "folders": [{"id":"f1","parent_id":null,"name":"开发","position":0}],
  "bookmarks": [{
      "id":"b1","url":"https://example.com","title":"Example",
      "description":"","folder_id":"f1","tags":["golang"],
      "favorite":false,"status":"ok","created_at":1764000000,"updated_at":1764000000
  }]
}
```
- 网盘内 id 用服务端生成的字符串 id（ulid），不依赖本地自增。
- 本地 SQLite 缓存表结构同构（多一列 user_id），含 FTS5 索引；缓存仅是性能优化，**可随时全量重建（从网盘拉回）**。

### 4.3 URL 归一化去重
url_norm：小写 host、去默认端口、去 utm_*/fbclid 等 tracking 参数、路径尾斜杠归一。纯函数 + 表驱动单测 100% 分支。

## 5. 同步引擎（R5）

### 5.1 写穿 + 去抖
1. 任何写操作（CRUD/导入）→ 本地缓存事务提交 + 标记 dirty。
2. 去抖定时器（默认 5s，无新变更则触发）→ 序列化 bookmarks.json（revision+1）→ 调网盘覆盖上传（precreate → superfile → create）。
3. 上传成功清 dirty；失败（网络/限流）→ 指数退避重试（1m/5m/15m…上限 2h），服务照常可用；重启后恢复 dirty 队列。

### 5.2 拉取与冲突
- 登录后、以及每小时后台轮询：下载网盘 bookmarks.json，比较 revision。
- 冲突（远端 revision 变化且本地有未同步变更）：按书签条目合并——同 id 比 updated_at 后写者胜；新增条目双方保留；结构冲突（文件夹已删仍有子项）→ 移入 #conflict 文件夹并在 UI 提示。本期只做「提示 + 手动选择保留哪份」，条目级自动合并列入 M8 backlog，不阻塞交付。

### 5.3 网盘 API 要点（依据官方 SDK 文档核实，供编码 AI 直接使用）
- 授权换 token：GET https://openapi.baidu.com/oauth/2.0/token（grant_type=authorization_code / refresh_token / device_token）。
- 获取用户标识：GET /rest/2.0/xpan/nas?method=uinfo（返回 baidu_uk，登录后用于建目录与建用户）；容量：GET /api/quota。
- 文件列表/搜索：GET /rest/2.0/xpan/file?method=list | doclist | imagelist | search；递归列表：GET /rest/2.0/xpan/multimedia?method=listall。
- 文件管理：POST /rest/2.0/xpan/file?method=filemanager&opera=copy|delete|move|rename。
- 上传三步：POST /rest/2.0/xpan/file?method=precreate（path/size/block_list=md5 数组 → uploadid）→ 分片 POST /rest/2.0/pcs/superfile2?method=upload（单片 ≤ 4MB）→ POST /rest/2.0/xpan/file?method=create 合并；precreate 返回 return_type=2 表示秒传成功，跳过分片。
- 下载：GET /rest/2.0/xpan/file?method=download（302 到 d.pcs.baidu.com，UA 受限，见 §8）。
- 所有请求带 access_token 参数；SDK 模式可加 openapi=xpansdk 参数。注意平台限流（约 600 次/分钟量级；429 或错误码 31064 时退避）。
- 官方接口能力总表（Python SDK 文档，端点与上述一致）：https://pan.baidu.com/union/doc/sdk/python/python-sdk%E4%BD%BF%E7%94%A8%E5%85%A5%E9%97%A8/

## 6. Web UI（R3）

页面：登录页、书签列表（搜索框 + 左侧文件夹树 + 标签筛选）、编辑弹窗、导入/导出、网盘文件页（上传/列表/下载）、同步状态指示（最近同步时间 / 失败重试中）。

**分页与效率（效率优先定位，已定稿）**：
- 列表默认 **每页 50 条**（`page_size` 默认 50，可选 50/100/200，上限 200）；底部显示「共 N 条 · 第 x/y 页」+ 页码翻页。
- 视图默认**紧凑列表**（卡片视图为可选切换），行高紧凑、信息密度优先。
- 键盘：`/` 聚焦搜索、`j/k`（或 ↑↓）移动选中行、`Enter` 新标签打开、`x` 勾选、`e` 编辑、`Delete` 删除；批量操作条在勾选后出现。
视觉规范：**Ant Design v5 语言、浅色主题**。token：主色 #1677ff（hover #4096ff、选中底 #e6f4ff）、成功 #52c41a、警告 #faad14、错误 #ff4d4f；文字三级 rgba(0,0,0,.88/.65/.45)；边框 #f0f0f0 / #d9d9d9；布局底色 #f5f5f5；圆角 6px（卡片 8px）；字号 14px 基准、12px 辅助。
组件形态参照 design/ui-mockup-v5.html：Sider 菜单（选中项浅蓝底 + 蓝字）、Header（面包屑 + 搜索框 + 按钮组）、List 行式卡片（40px 圆角 8 图标 + 标题/URL/描述/标签）、彩色 Tag（蓝/紫/绿/金）、Modal（遮罩 45% 黑、8px 圆角、底部右对齐按钮）、虚线上传/快捷收藏区。
所有静态资源经 go:embed 打包进二进制，不依赖 CDN。
多用户铁律：所有页面与 API 以会话确定 user，SQL 一律带 user_id 条件——**越权访问是最高级 bug**。

## 7. 导入导出（R2）

- 格式：Netscape HTML 书签文件（Chrome/Firefox/Edge 通用），解析用 golang.org/x/net/html。
- 导入：保留完整多层目录层级 → 逐条归一化去重（重复提示合并/保留）→ 结果报告 added/merged/failed。
- 导出：Netscape HTML + 「导出 JSON」（完整结构备份）两种。
- 容错：Firefox 与 Chrome 导出的属性差异（ADD_DATE 精度、ICON 字段）需容错解析。

## 8. 文件上传（R6：断点续传，上限 1GB，用户已定稿）

### 8.1 落地架构（v1 实现：服务端分片暂存，浏览器只与本服务同源）

实测结论（2026-11-22）：pan.baidu.com 响应不带任何 Access-Control-Allow-Origin 头（GET 与 OPTIONS 预检均无），**浏览器 JS 无法跨域直连百度 API**，原「浏览器直传」不可行。v1 改为：

- 浏览器按 **4MB** 切片，逐片 POST 到本服务 `/api/v1/uploads/{id}/block?seq=N`，落盘 `{data}/tmp/{uploadID}/{seq}.bin`；
- 全部片到齐后再 POST `/api/v1/uploads/{id}/complete`，服务端以 `io.MultiReader` 顺序拼接并调用网盘分片上传（precreate → superfile2 × N → create），完成后删除临时目录；
- 断点续传：`uploads` 表记录 size 与已完成分片（幂等），`GET /api/v1/uploads` 返回 `done[]`，前端跳过已传分片；24h 未完成由清理任务回收。

代价与结论：字节流经过 Go 进程且 **临时落盘一份**（原始设计是零落盘）。为避免磁盘放大，并发限制为每用户 1 个、全局 8 个，单文件 1GB；服务端对 `complete` 校验分片数完整，缺片直接拒绝。

### 8.2 端点

- `POST /api/v1/uploads`（path/size → 返回 id、block_size、total_blocks）
- `POST /api/v1/uploads/{id}/block?seq=N`（raw body，单片 ≤4MB）
- `POST /api/v1/uploads/{id}/complete`（拼接后上传网盘）
- `GET /api/v1/uploads`（未完成列表，含 done[]）
- **配额（开放注册必备）**：每用户 20 个文件/日、并发上传 1、全局并发 8、单文件 ≤1GB；超限返回 429/400。计数存本地 SQLite（非权威数据，可重置）。
- **普通账号实测预期**：普通账号带宽有限，1GB 实际耗时可能数十分钟 —— 断点续传是必需能力。

### 8.3 下载

`method=download` 返回的 dlink 需要 `User-Agent: pan.baidu.com` 才能取到内容，因此下载统一走 **Go 流式回源转发** `GET /files/download?path=...`，不做 302 直跳；转发前校验路径必须位于该用户自己的网盘根目录下（防越界）。

## 9. 浏览器扩展（R7，P1）

- 形态：Chrome MV3 扩展（Firefox 兼容后续验证）。
- 功能：
  1. 历史同步：扩展用 chrome.history 定期（弹窗打开时 + 每 30min alarm）拉取上次同步时间戳之后的记录 → POST /api/v1/history/batch（按 url+visit_time 去重）→ 服务端 append 到网盘 history/{yyyy-MM}.jsonl（复用同步引擎）。
  2. 快捷收藏：当前标签页一键收藏（POST /bookmarks，带 dedup-check）。
- 首次使用（既定：**先做 A**；仅当 MV3 限制导致 A 不可行时切 B，切换需在 §16 记录）：
  - A：扩展内嵌登录页复用 Web 的 authorize 授权码流程（回调后会话存 extension storage）；
  - B：设备码模式（官方支持：GET /oauth/2.0/device/code → 用户在 Web 端输入用户码 → 轮询换 token），无需在扩展里处理 redirect_uri，对 MV3 更友好。
- 注意：官方应用使用前需完成实名认证与应用审核（官方前置流程要求）。
- history API：POST /api/v1/history/batch（≤5000 条/批）、GET /api/v1/history?q=&from=&to=。

## 10. API 汇总（/api/v1，除 auth 外均需会话）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | /login · /oauth/callback | OAuth |
| GET/POST/PUT/DELETE | /bookmarks[/{id}] | 书签 CRUD，?q=&folder=&tag=&favorite=&page= |
| POST | /bookmarks/dedup-check | 查重 |
| CRUD | /folders[/{id}] | 文件夹（含排序/移动）|
| GET/POST | /tags | 标签 |
| POST | /import · /export | Netscape HTML / JSON |
| POST | /files/upload · GET /files · GET /files/{name}/download | R6 |
| POST | /history/batch · GET /history | R7 |
| GET/POST/DELETE | /tools[/{id}] | 自定义工具 CRUD（≤20 个，§15.1）|
| GET/POST | /clipboard · /clipboard/file | 剪贴板文本/文件（≤20MB，§15.2）|
| DELETE | /clipboard/{id} | 删除剪贴板条目 |
| GET | /sync/status · POST /sync/pull | 同步状态/手动拉取 |
| GET | /health | 健康检查（无会话）|

错误统一 {"error":{"code":"...","message":"..."}}；哨兵错误 → HTTP 状态码映射表写在 httpapi 包内。
分页约定：page（默认 1）、page_size（**默认 50**，允许 50/100/200，上限 200），响应必须带 total 与 page。

## 11. 目录结构

```
bookmark/
├── cmd/bookmarkd/main.go        # 入口：配置、装配、清理任务、优雅退出、-healthcheck
├── internal/
│   ├── auth/          # OAuth 流程、会话 Cookie、API Token、token 刷新
│   ├── config/        # YAML + 环境变量 + 默认值 + AES-GCM Cipher
│   ├── idgen/         # 16 位有序 ID（base36 毫秒 + 随机）
│   ├── importer/      # Netscape HTML / JSON 导入导出（含 fuzz 测试）
│   ├── model/         # 共享实体
│   ├── normalizer/    # URL 归一化（纯函数，去重键）
│   ├── pan/           # 百度网盘 OpenAPI client（分片上传、下载、列表）
│   ├── store/         # SQLite 仓储：唯一允许出现 SQL 的层（schema.sql 内嵌）
│   ├── syncer/        # 同步引擎：去抖上传、定期拉取、冲突检测
│   └── web/           # 路由、页面渲染、表单动作、JSON API
├── web/
│   ├── assets.go      # go:embed templates + static
│   ├── templates/     # layout.html + 每页 content 模板
│   └── static/        # antd 语言手写 CSS + 少量原生 JS
├── extension/         # Chrome MV3 扩展（历史同步 + 快速收藏）
├── configs/           # config.example.yaml（真实 config.yaml 不入库）
├── deploy/            # Dockerfile / compose / OpenResty 片段
├── scripts/           # dev-env.sh、smoke.sh
├── design/            # UI 原型（archive/ 为历史版本）
└── DESIGN.md
```

## 12. 非功能需求

- 安全：会话 Cookie HttpOnly；token AES-GCM 落库加密；日志禁打 token；上传文件名白名单清洗防路径穿越；所有资源按 user_id 隔离。
- 可靠：网盘不可用不影响本地浏览/搜索（缓存模式）；dirty 数据重启恢复；SQLite WAL。
- 限流退避：对百度 API 统一封装重试（429/5xx 指数退避 + jitter）。
- 性能：万级书签搜索 < 100ms；导入 1 万条 < 30s。
- 可观测：slog 结构化日志 + 请求耗时 + 同步事件留痕（上传/失败/冲突）。
- 部署：**Docker 容器**（用户已定），公网域名 https://bookmark.example.com；反向代理由用户用**自有 OpenResty** 配置（本项目提供 deploy/openresty/bookmark.conf 片段）：主站代理 + `/pan/` 直传通道 + `client_max_body_size` 与流式关闭。容器端口只发布到 127.0.0.1（`127.0.0.1:8080:8080`），不直接暴露公网。HTTPS 为 OAuth 回调与 Secure Cookie 硬前提，反代需透传 X-Forwarded-Proto。
- **限流与防滥用（开放注册场景，必做）**：nginx/OpenResty 层 `limit_req` + `limit_conn`；应用层按用户配额（默认 20 文件/日、单用户并发上传 1、全局并发 8）；所有写接口按会话限速（默认 30 次/分钟/用户）；超限返回 429 + Retry-After。

## 13. 实现约定（给编码 AI 的硬性要求）

1. 标准工程布局如 §11，包名小写无下划线；所有 SQL 只在 internal/storage。
2. 迁移文件只增不改；启动按序执行并记录版本。
3. normalizer 表驱动单测 100% 分支；panapi/sync 用接口抽象，单测用 fake（不真实调百度）。
4. handler 层零业务逻辑；错误经哨兵错误映射。
5. 依赖白名单：chi、modernc.org/sqlite、golang.org/x/net、gopkg.in/yaml.v3、ulid；新增依赖需说明理由。
6. 单二进制交付：go build ./cmd/bookmarkd 无外部运行时依赖；扩展独立在 extension/。
7. 机密（config.yaml、.env）永不入库不入仓库；.gitignore 首提交即包含。
8. 集成测试用 sqlite 内存库 + httptest + fake panapi；真实网盘调用只出现在标注 // TODO: manual-e2e 的脚本中。

## 14. 里程碑

| 阶段 | 内容 | 验收 |
|---|---|---|
| M1 | 配置 + OAuth 登录/注册 + 会话 | 网盘账号登录后 users 表可见记录 |
| M2 | 书签 CRUD + 缓存表 + 归一化去重 + 搜索 | curl 全流程，重复 URL 拦截 |
| M3 | panapi client + 同步引擎写穿 + 拉取 | 改书签后网盘出现 bookmarks.json 且 revision 递增 |
| M4 | 导入/导出 + Web UI 基础页 | Chrome 导出文件往返无损 |
| M5（R6） | 断点续传 + 浏览器直传（反代通道）+ 列表/下载（≤1GB） | 1GB 文件上传成功；>1GB 被拒（413）；中途断网重开后跳过已传分片续传成功 |
| M6（R7，**P1**） | 浏览器扩展：历史同步 + 快捷收藏 | 历史增量出现在网盘 history/*.jsonl |
| M7（R8/R9） | 工具栏 + 我的剪贴板 | 文本粘贴后出现在网盘 clipboard.json；20MB 文件上传/复制下载成功 |

注：扩展为 P1，可与 M3 并行启动（先用 Web 会话手动造数据）。

## 15. 工具栏与剪贴板（R8/R9，2026-11-22 新增）

### 15.1 工具栏（R8）
- 概念：侧边栏「工具」区是可自定义的工具启动器；**网盘是内置默认工具**，用户可添加自定义工具（name + url + 可选 icon，≤20 个），点击即新标签页打开。
- 存储：网盘 {uk}/tools.json（仅存自定义工具；内置工具代码内建），复用同步引擎写穿。
- API：GET/POST/DELETE /api/v1/tools。
- UI：见 ui-mockup.html 侧栏「工具」区（网盘 · 默认 / 我的剪贴板 / ＋ 添加自定义工具）。

### 15.2 我的剪贴板（R9）
跨设备剪贴板：文本与 ≤20MB 文件存入百度网盘，网页内直接复制粘贴。
- 存储布局：{uk}/clipboard/clipboard.json（文本条目，保留最近 100 条，单条 ≤1MB）+ {uk}/clipboard/files/{id}-{安全文件名}（单文件 ≤20MB）。
- 条目结构：{id, type: "text"|"file", content | file:{name,size}, device, created_at}；device 记录来源（web/ext），用于 UI 展示。
- 粘贴：页内 Ctrl+V → JS 读剪贴板 → 文本 POST /api/v1/clipboard；文件 multipart POST /api/v1/clipboard/file（20MB 由服务端流式转发 superfile2，4MB×5 片，不落盘；**不走 §8 直传通道——小文件没必要**）。
- 复制：文本条目点「复制」→ navigator.clipboard.writeText；文件条目「下载」→ 统一下载转发端点。
- 同步：clipboard.json 复用同步引擎，去抖更短（2s）；文件粘贴即传。
- 安全：条目内容渲染时做 HTML 转义，禁止富文本注入。

## 16. 决策记录（v2.1 定稿）

### 16.1 已定稿
- ✅ **语言**：Go 1.22+，单二进制交付（go:embed 打包模板与静态资源）。
- ✅ **前端**：方案 A —— html/template + 手写 CSS 复刻 antd token；原生 JS 仅 3 个模块（分片上传器、搜索防抖、剪贴板粘贴）；不引入 React/antd 运行时。
- ✅ **视觉**：Ant Design v5 语言、浅色主题（token 见 §6，原型 design/ui-mockup-v5.html）。
- ✅ **认证**：百度网盘 OAuth 授权码模式；redirect_uri = https://bookmark.example.com/oauth/callback（已登记）；应用名 = 我的书签。
- ✅ **数据权威存储**：用户网盘 /apps/我的书签/{uk}/（§4.1）。
- ✅ **自动同步**：写穿 + 去抖（书签 5s、剪贴板 2s）+ revision 比对（§5）。
- ✅ **文件上传**：浏览器分片直传（同源 /pan/ 反代通道）+ 断点续传，上限 1GB（§8）。
- ✅ **剪贴板**：文本最近 100 条（单条 ≤1MB）、文件 ≤20MB 经服务端流式转发（§15.2）。
- ✅ **工具栏**：自定义工具 ≤20 个存 tools.json，网盘为内置默认工具（§15.1）。

### 16.2 按推荐默认值暂定（编码可改，改动须记录到本节）
1. **浏览历史保留**：按月 jsonl，滚动保留 **24 个月**；配置项 `history.retention_months`（0 = 不限）。
2. **历史搜索 UI**：M6 只做 API + 简单列表页（日期倒序、关键词过滤），不做全文检索索引。
3. **剪贴板文件清理**：网盘中的剪贴板文件保留 **30 天**，后台每日清理；文本按条数截断。
4. **实名认证**：当前未确认；若 M1 联调报无权限（未实名/未审核），再补实名认证。
5. **反代兜底**：生产用 Caddy 反代 `/pan/`（配置样例写入 deploy/README.md）；该通道不可用时回退 Go 流式分片代理（同样 1GB 上限）。
6. **部署形态**：Docker 容器（distroless）+ 用户自管 OpenResty 反代；单实例 + SQLite + 本地会话，不做多副本横向扩展。
8. **账号与注册**：用户网盘为**普通账号**（上传带宽有限，断点续传必要时序）；注册**开放**，靠限流 + 配额防滥用（§12）。
7. **列表分页**：默认每页 **50** 条（可选 50/100/200），默认紧凑列表视图 + 键盘快捷键（定位为效率优先工具）。

### 16.3 交付给编码 AI 的入口
1. 先读 §13「实现约定」与 §14「里程碑」，按 M1→M7 顺序实施，每阶段完成即跑验收。
2. 视觉严格对齐 design/ui-mockup-v5.html（design/archive/ 下为废弃方案，禁止参考）。
3. 任何与本文档冲突的实现选择，先在文档中记录理由再落地。

## 17. 确认结果与遗留事项（2026-11-22 更新）

### 17.1 已获用户确认
| # | 项目 | 结论 |
|---|---|---|
| P0-1 | 百度开放平台实名/审核 | **已完成实名认证**（回调域名已登记）|
| P0-2 | 网盘账号类型 | **普通账号**（上传带宽有限 → 断点续传为必需能力）|
| P0-3 | 部署方式 | **Docker 部署**（已生成 deploy/Dockerfile、docker-compose.yml）|
| P0-4 | 反向代理 | **用户自有 OpenResty，自行配置**；已提供 deploy/openresty/bookmark.conf 片段 |
| P3-14 | 注册开放性 | **开放注册**（任何人百度登录即注册）→ 必须落实 §12 的限流与配额 |

### 17.2 按推荐默认执行（如需调整请在编码前提出）
5. 文件夹删除：子书签移到「未分类」，不级联删除。
6. 不做回收站，靠网盘 revision 兜底。
7. 导入重复：跳过 + 报告计数。
8. 同步拉取：登录时 + 每小时一次。
9. 剪贴板文件：30 天自动清理。
10. 图标：字母色块（不抓 favicon）。
11. Go 1.23 + 另附 Dockerfile（已生成）。
12. 监听 0.0.0.0:8080（容器内），仅发布到宿主机 127.0.0.1。
13. 不做额外 SQLite 备份（网盘 JSON 为权威）。
15. 扩展先做 Chrome，开发者模式加载。
16. 桌面优先，移动端可用不深度优化。
17. 固定浅色主题。

### 17.3 需要在编码阶段实测确认（无法纸面确定）
- 普通账号下 1GB 文件分片直传的**实际速率**与百度 API 分片数上限；
- `superfile2` 直传域名最终归属（pan.baidu.com 或 d.pcs.baidu.com）——以实测为准，panapi 中做成可配置；
- OpenResty 对 `/pan/` 的 `if ($args !~* method=upload)` 白名单是否足够（必要时改为 `map` 或 `access` 阶段校验）；
- 普通账号每日 API 调用配额是否触顶（同步与历史写入频率需据此调参）。

## 18. 实现记录与设计偏差（v1，2026-11-22 编码完成）

本节记录「按本文档写代码」时实际发生偏差的地方，供后续接手的 AI 直接对齐现状，避免照着旧方案改坏代码。

### 18.1 与设计不同的实现

1. **上传通道改为服务端分片暂存**（原 §8 的「浏览器直传 + 反代 /pan/」因 CORS 不可行）。
   浏览器只与本服务同源，4MB/片 POST 到 `/api/v1/uploads/{id}/block`，服务端落盘 `{data}/tmp/{id}/{seq}.bin`，
   `complete` 时用 `io.MultiReader` 拼接并调用网盘 precreate → superfile2 → create，随后删除临时目录。
   因此字节流会进 Go 进程且有**一份临时落盘**；用「每用户并发 1、全局并发 8、单文件 1GB」控制磁盘放大。
   `deploy/openresty/bookmark.conf` 里的 `/pan/` 通道保留未启用，将来若恢复直传可直接启用。
2. **包名与设计稿不同**：`panapi → internal/pan`、`storage → internal/store`、`httpapi → internal/web`、
   `sync → internal/syncer`、`bookmark/clipboard/history 领域 → 合并进 store + model`（避免为 CRUD 造四层）。
   唯一硬约束保持不变：**SQL 只允许出现在 internal/store**。
3. **搜索**：FTS5 使用 `tokenize='trigram'`（CJK 子串可搜）；查询串 <3 个字符时 trigram 无法命中，
   自动回退 `LIKE`。列表默认 50 条/页，`page_size` 上限 200。
4. **目录是完整 CRUD**（原 §10 要求，已实现）：`POST/PATCH/DELETE /api/v1/folders[/{id}]` 与页面表单
   `POST /folders`、`/folders/{id}/rename`、`/folders/{id}/delete`；侧栏用 `<details>` 做重命名/删除，
   不依赖 JS 也不误触。父目录必须属于当前用户且层级 ≤8（越权 or 过深直接 400）。
   编辑书签时表单会带 `folder_id`（`BookmarkView.FolderID`），**不会再把书签悄悄挪到根目录**（已有回归测试）。
5. **标签只读**：标签由书签自动派生（`GET /api/v1/tags`），不提供手工建标签接口。
6. **拉取保护**：远端 `bookmarks.json` 解析出 `revision<=0` 且书签与目录都为空时**不覆盖本地**
   （防止上传被截断/文件损坏导致静默清空）。合法空账户的 revision 恒 ≥1。
7. **目录删除不级联**：删除文件夹把子目录上提、书签 `folder_id` 置空，书签永不因目录删除而丢失。
8. **剪贴板文件**：网盘路径 `{root}/files/{id}_{安全文件名}`，DB 的 `content` 存该远端路径；
   下载复用 `GET /files/download?path=...`，并在服务端校验路径必须位于该用户根目录下（否则 403）。
9. **扩展鉴权**：不用设备码/扩展内 OAuth，改为用户在 `/settings` 点「生成扩展令牌」拿 `bmt_...`，
   扩展以 `Authorization: Bearer` 调同一套 `/api/v1`。令牌只存 SHA-256，明文仅显示一次。
10. **Cookie Secure**：默认 `Secure=true`；本地 http 调试用 `server.insecure_cookie: true`（或用 `LISTEN_ADDR` 直连）。
11. **浏览历史页未做**（M6）：当前只有 `POST /api/v1/history/batch` 与网盘 `history/{yyyy-MM}.jsonl` 写入，
   侧栏不再放置会 404 的历史入口。
12. **健康检查**：`/api/v1/health` 兼作容器 healthcheck，`bookmarkd -healthcheck` 探测本机。

### 18.2 已实现的验证

- `go build ./...`、`go vet ./...` 全绿；`gofmt -l` 无输出。
- 单元测试：normalizer（14 例）、store（8 例：CRUD/去重/搜索/分页/目录删除/剪贴板/续传状态/会话与 Token）、
  pan（路径编码/分片数量/秒传/errno 映射/下载 UA）、importer（HTML+JSON 往返 + fuzz）。
- 集成测试 `internal/web/integration_test.go`：假百度服务 + 真 SQLite，覆盖
  OAuth 登录与会话、列表页渲染、书签 CRUD 与去重、导出再导入幂等、剪贴板、工具栏、令牌发放与 Bearer 访问、
  5MB 分片上传完整流程、**跨用户隔离（越权读/删均失败）**。
- 冒烟脚本 `scripts/smoke.sh`：起真实进程检查 health/static/login/302/401/405。

### 18.3 已知限制

- 未做回收站与版本历史（网盘 JSON 即权威，删除不可恢复）。
- 上传临时分片占用磁盘，24h 清理；不建议把 `data` 放在小容量分区。
- 网盘普通账号限速，1GB 文件实际耗时可能数十分钟。
- Docker 构建未在本机验证（环境无 docker），Dockerfile 按 distroless 静态二进制编写。

### 18.4 真实环境联调修复（2026-11-22，部署到生产后）

第一次用真实百度账号打通全链路时暴露的问题，均为「假百度服务测不出来」的细节，已修复并补回归测试：

1. **表单 POST 必须带 Content-Length**：postForm 原先用自定义 Reader（长度未知），Go 自动改用 Transfer-Encoding: chunked；百度 OAuth token 端点不解析 chunked 请求体，回 unsupported_grant_type，登录必然失败。改用 strings.NewReader 并显式设置 ContentLength（测试 TestPostFormSendsContentLength）。
2. **分片上传主机是 d.pcs.baidu.com**：superfile2 走 pan.baidu.com 会 403。新增 pcsBase，测试注入时与 panBase 同源。
3. **precreate 响应的 block_list 是数字数组**（如 [0]），原先 []string 导致解析失败；改为忽略具体类型。
4. **download 接口有两种响应**：302 跳转到临时 dlink，或 200 直接返回文件内容。之前用会跟随重定向的客户端再按 dlink 解析，拿到的是文件内容，误报 missing dlink。改为不跟随重定向手动处理；200 时预读 64KB 判断是信封还是内容；errno=-9 映射 ErrNotFound（首次登录网盘无 bookmarks.json 属正常）。
5. **EnsureDir 不能盲目 create**：/apps 是系统目录，对它 create 返回 errno=102（不是 -8），而旧代码只把 -8 当「已存在」，导致首次同步报「创建网盘目录失败」。改为逐级 Stat 先探测，并对 /apps 兜底（回归测试 TestEnsureDirSkipsExistingSystemDir）。
6. **首次同步的可观测性**：首次 Push 先写一个 0 字节探针文件 .init-ok 再删除，确认「目录存在且可写」；UI 只有在成功同步过（last_sync_at>0）之后才展示同步错误，首次登录的初始化失败只进日志并自动重试。

### 18.5 新账号登录 504：404 响应被当成成功 + 后台 panic 带崩进程（2026-11-23）

**现象**：新账号首次登录后页面 502/504，服务进程消失。

**根因链**：
1. 新账号网盘里还没有 `bookmarks.json`，百度 download 返回 **HTTP 404**，响应体是
   `{"error_code":31066,"error_msg":"file does not exist"}`（不是 `errno` 字段）。
2. `decode` 只认 `errno`，解析出 0 便认为成功 → `Download` 返回 `(nil, 0, nil)`。
3. `ReadAll` 里 `defer rc.Close()` 对 nil 接口调用 → **panic**；该调用在登录回调的
   后台 goroutine 里，`net/http` 的 recover 覆盖不到 → **整个进程退出**，反向代理随后 502/504。

**修复**：
- `decode` 识别 `error_code/error_msg`，31066/-9 → `ErrNotFound`；HTTP 404 → `ErrNotFound`；
  status >= 400 且解析不出错误时也返回错误（杜绝“无错误也没内容”）。
- `Download` 非 200 分支兜底：decode 返回 nil 时补一个明确错误；`ReadAll` 对 nil 流再兜一层。
- 后台任务加 panic 隔离：登录首次拉取 goroutine、同步去抖定时器、每小时对账与重试循环
  都用 `safe()` 包住，单条数据异常只记 ERROR 日志，不再影响进程。
- `start.sh` 改为**守护循环**（进程退出 1 秒后自动拉起），`stop.sh` 同时结束守护与子进程。

**回归**：`TestDownload404IsNotFound`、`TestDownloadErrorNeverNilWithoutError`；
真实网盘缺文件读取返回 `ErrNotFound`；新账号（uk 1000000002）首次 Pull→Push 正常，
首次写入验证通过，状态 rev=1 / dirty=0。


### 18.6 全量复审：同步一致性、网盘覆盖语义与前端交互（2026-11-23）

复审方式：三个只读子代理分别审 `internal/pan`、`internal/syncer+store`、`extension+web 前端`，
主线同时复审 `internal/web`；对推断性结论一律用真实网盘/真实进程复核后再改。

#### A. 网盘 API（P0）

1. **`create` 的 `rtype=1` 是「冲突时重命名」，不是覆盖**。真实网盘实测：同一路径第二次上传会生成
   `bookmarks_2026xxxx_xxxxxx.json` 副本并返回 errno=0，原文件永远不更新 —— 表现为「同步成功」但
   revision 不前进、远端一直是旧数据。改为 **`rtype=3`（覆盖）** 后实测原地更新；顺带清理了历史副本
   （用户 1000000001 的 4 个 bookmarks/tools 副本）。写入流程回归：`scripts` 外的一次性探针验证
   「写 v1 → 写 v2 → 读回 v2」。
2. **200 直出内容时前 64KB 被输出两遍**：`bufio.Peek` 不消费数据，旧代码又拼了一个 `bytes.Reader`，
   小文件（非 dlink 信封、非 JSON 开头的内容）下载会变成 `data+data`。改为直接返回 `bufio.Reader`；
   新增 `TestDownloadDirectContentNoDuplication`（200KB 逐字节比对）。
3. `filemanager delete` 的失败在 `info[].errno`，顶层 errno=0；旧代码丢弃响应导致「删除成功但文件还在」。
   现在逐条检查，`-9`（本就不存在）视为成功；`TestDeleteChecksPerItemErrno`。
4. HTTP 401/403 不再包成 `APIError{Errno:401}`（`errors.Is(ErrUnauthorized)` 恒 false），直接返回
   `ErrUnauthorized`；`APIError.Is` 补 31045/401/403（token 校验失败）。
5. 流式读写没有总超时：`Download` 响应体与 `superfile2` 分片改用 `stream` client（仅
   `ResponseHeaderTimeout`），1GB 文件不会在传到一半时被 120s `Timeout` 截断。
6. `mkdir` 改 `rtype=0`（已存在返回 -8，交给 `isExists`）；实测重复 EnsureDir 不再产生 `名字(1)` 目录。
7. `ReadAll` 长度未知时不再静默截断：超 64MB 或读到字节数与 ContentLength 不符都报错。
8. `EncodePath` 改用 `url.PathEscape`（空格 → %20），修正被固化的错误测试；`Quota` 的 0/0 降级保持不变。

#### B. 同步引擎（P0/P1）

1. **Push 前核对远端 revision**：`ReadAll` 远端 bookmarks.json，`remote.revision > local.revision` 时返回
   `ErrConflict`，绝不整份覆盖；用户明确选择时走 `PushForce`（`POST /settings/sync action=push`、
   `POST /api/v1/sync/push?force=1`）。
2. **dirty 代际 `sync_state.dirty_at`**：`MarkDirty` 自增；Push 结束时用
   `SetSyncedIfUnchanged` 仅在代际未变时清 dirty —— 上传期间的新改动不会被误标为已同步，
   由重试/对账继续推送。
3. **Pull/Push/ForcePull 统一按用户互斥**，避免「Pull 下载期间 Push 完成」把旧 payload 应用回来。
4. **删掉「冲突就按本地覆盖」**：真实冲突（本地脏 + 远端更新）时 Reconcile 只记错误并暂停，
   设置页新增「冲突处理」面板（以本地覆盖网盘 / 以网盘覆盖本地，均带确认弹窗）；
   `Pull` 在本地脏但远端不比本地新时返回 `ErrPendingPush`，交由推送流程，不再误报冲突。
5. **ForcePull 防空**：空 payload / 远端缺失都报错且不动本地（`TestForcePullEmptyRemoteKeepsLocal`）。
6. **revision 单调**：远端比本地旧时忽略（`TestPullIgnoresOlderRemote`）；相同且已同步过只补
   `restoreExtras`，不再整库 DELETE+INSERT。
7. **远端 bookmarks.json 丢失自动补推**：本地有数据且已同步过时 `MarkDirty` + 告警
   （`TestPullMissingRemoteMarksDirty`）。
8. 剪贴板/工具栏推送前与远端**按 id 合并**再上传，不再用一台设备的 100 条覆盖掉另一台的条目；
   本地为空时才从远端恢复（不复活本地已删条目）。
9. 登录后的首次 Pull 从 goroutine 改为**同步执行**（20s 超时）：避免用户抢在拉取前保存第一条书签，
   用空库覆盖网盘上的历史数据。

#### C. 存储层（P1）

1. `ReplaceAllBookmarks` 的 `INSERT OR REPLACE` 不带 user_id：远端 JSON（用户可自行编辑）里若出现
   别人的 id 会 REPLACE 掉对方数据。改为 `INSERT OR IGNORE`（id 冲突直接跳过），并跳过被忽略行的
   标签/FTS 写入；`DeleteBookmark` 的 FTS 删除补 user_id。
2. FTS 子查询加 `user_id = ?`（每次搜索不再扫全库）；短词 LIKE 用 `ESCAPE '\\'` 转义 `%`/`_`；
   查询词截断 200 字符；`NormalizePaging` 限制 page ≤ 2000（防负 offset）。
3. DSN 加 `_txlock=immediate`：先读后写的事务直接拿写锁，避免 WAL 下 busy_timeout 不生效。
4. 迁移改用 `PRAGMA table_info` 判断列是否存在（不再匹配错误文本），新增 `sync_state.dirty_at`。

#### D. Web / 前端（P1/P2）

1. 网盘目录边界：`/files?dir=` 必须严格在本人根目录内（`underRoot`），修复同前缀目录越界读取。
2. 上传保留子目录（此前所有拖拽上传都被压平到 `files/` 根）；同名文件上传前 confirm。
3. 多文件上传只在整队结束后刷新一次（此前第一个文件完成 900ms 就 reload，后续请求被打断）。
4. 剪贴板文件与导入的请求体加上限（`MaxBytesReader` + `ParseMultipartForm` + `RemoveAll`），
   剪贴板文件也计入每日上传配额。
5. 下载文件名改用 `mime.FormatMediaType`（RFC 5987），中文名不再乱码/不可注入；文件名清洗去掉控制字符。
6. 新用户（无文件夹）也能看到「新建文件夹」入口（此前整块被 `{{if .Folders}}` 包住）。
7. 失败可见：目录读取失败 / token 不可用时在文件页给出提示，而不是显示空目录。
8. 样式与交互：全局 `[hidden]{display:none!important}`（此前 .paste-bar/.token-box/.upload-queue 常驻）、
   续传项渲染取 `uploadProgress` 的 `s.*` 字段、搜索跳过输入法组合、粘贴覆盖草稿前确认、
   分片请求 120s 超时（AbortController）。

#### E. 浏览器扩展（P1/P2）

1. 历史上报游标误用 `chunk[last].lastVisitTime`（payload 字段是 `visitTime`）→ 游标恒 undefined、
   同一批数据每 5 分钟重复上报；已修正。
2. 非 localhost 强制 https（Bearer token 不能走明文）；默认快捷键 `Ctrl+Shift+D` 与 Chrome 内置
   「为所有标签页添加书签」冲突，改为 `Ctrl+Shift+E`（文档同步更新）。

#### F. 本轮新增回归测试

- pan：200 直出内容不重复、Delete 逐条 errno、404→ErrNotFound、错误不返回 nil 流。
- syncer：Push 拒绝覆盖更新远端、PushForce 覆盖、远端旧 revision 不回滚、ForcePull 空数据保护、
  远端文件丢失补推、推送期间新改动保持 dirty、脏本地同版本不覆盖、剪贴板/工具栏恢复与不复活。
- web：目录边界、上传保留子目录、新用户文件夹入口、中文文件名 header、20MB 上限、超时/配额。

> 仍未做（明确记录）：`Quota` 失败仍返回 0/0；分片上传无服务端重试（依赖浏览器 3 次重试）；
> `block_list` 用本地 md5 而非服务端返回；多设备**删除**没有墓碑，冲突合并只能整份取舍。


#### G. 部署脚本（本轮部署暴露）

`start.sh` 用 `setsid nohup ... & echo $! > pid` 记录的可能是中间进程，`stop.sh` 停不掉真正的守护循环：
子进程被杀后 1 秒内被重新拉起，`cp` 覆盖二进制报 **Text file busy**，部署看起来"成功"其实还在跑旧版本。
现在守护循环自己 `echo $$` 写 pid 文件；`stop.sh` 先停守护、再按命令行兜底、等进程真正退出后才返回；
`start.sh` 增加「已有进程则不重复启动」的兜底（避免双守护互相抢端口）。已实测
`kill -9` 子进程 3 秒内自动拉起、`stop.sh`→`start.sh` 循环后仅一对守护/工作进程、health=200。


### 18.7 性能优化（2026-11-24 夜间窗口，均已部署验证）

本节记录 2026-11-24 00:00–06:00 夜间窗口的 5 项性能优化（全部实现或确认，含一次前置实验）。

#### A. 对账跳过下载（syncer）

- 现状：Reconcile 每小时对每用户完整下载 bookmarks.json（tools.json/clipboard.json 本就只在本地为空时才拉）。
- 改动：`pullLocked` 先用一次 `ListDir(根目录)` 拿远端 bookmarks.json 的 size+server_mtime，
  与 `sync_state` 新增列 `remote_size`/`remote_mtime` 比对：一致且本地已同步过 → 跳过下载只做
  `restoreExtras`；本地 dirty 时等价返回 `ErrPendingPush`（远端未变化 ⇒ 远端 revision 与本地一致）。
- 记录时机：推送成功（bookmarks.json 重写后重新 ListDir）与拉取成功（应用/确认无需应用）后各记录一次。
- 附带：推送前的远端版本核对（原实现整份下载 bookmarks.json 只为读 revision）改为
  `remoteRevisionForPush`：ListDir 元信息与记录一致时直接认定无冲突，否则退回完整读取。
- 迁移：`internal/store/db.go` migrate 列表加两列（PRAGMA table_info 先例），`schema.sql` 同步加列。
- 回归：假网盘补 `method=list` 支持；新增 3 个用例（推送记录元信息、未变化跳过下载、脏本地不下载直接推）。

#### B. 下载直连（/files/download 302）

- **前置实验**：一次性探针 `cmd/rprobe`（用服务器 /data/bookmark/data/bookmark.db 解密 token，
  服务器 192.0.2.1 上跑，跑完已删除），流程与结论：
  1. `method=download`（UA=pan.baidu.com）→ 302，Location 即签名 dlink（有效期 8h）；
  2. **浏览器 UA（Mozilla/5.0 ... Chrome/124）直接 GET dlink → 200**，内容正确（revision 正确的 JSON）；
  3. 对照组 UA=pan.baidu.com → 同样 200。
  结论 `DIRECT-OK`：dlink 不校验浏览器 UA，302 直连可行。（探针曾因对 path 双重 URL 编码拿到
  31066，与服务端 Download 保持「原始 path 单次编码」后解决。）
- 实现：`pan.GetDownloadURL`——不跟随重定向请求 download 接口：302 返回 Location；200 JSON 信封
  返回 dlink；200 直出内容（小文件）返回 `ErrDirectNotSupported`。web 层 `handleFileDownload`
  拿到 dlink 就 `http.Redirect 302`；拿不到则回退原有流式转发（行为不变）。
- 已知权衡：302 直连后 Content-Disposition（RFC 5987 中文文件名）由网盘 CDN 决定，浏览器可能拿不到
  指定文件名；流式回退路径仍保留该响应头（回归用例改走 forceStream 假网盘形态）。

#### C. 清理任务（确认已存在，未改动）

三类清理已在 `cmd/bookmarkd` 的 `janitor`（每小时，与既有对账循环同款 ticker）中全部存在：
history_events 按 `HistoryCfg.RetentionMonths`（默认 24 个月）`PruneHistory`；uploads 记录
`CleanupUploads`（>24h）+ 本地分片临时目录 >24h `RemoveAll`；过期会话 `PurgeExpiredSessions`。

#### D. 静态缓存头与版本参数

- `/static/` 的 Cache-Control 从 `public, max-age=3600` 提到 `public, max-age=86400`。
- 防「改了样式不生效」：`web.New` 解析模板前对 embed 的 app.css+app.js 内容算 sha1 短哈希
  （`staticVersion`），经 FuncMap 注入 `{{staticV}}`；layout.html 引用改为
  `/static/app.css?v={{staticV}}`、`/static/app.js?v={{staticV}}`。未给 PageData 加字段。

#### E. 响应 gzip

- `withCommon` 内加 gzip 协商：仅当请求 Accept-Encoding 含 gzip 且响应 Content-Type 为
  text/html 或 application/json（status < 300）才压缩；/files/download 二进制流、/static/ css/js、
  302 重定向、text/plain 错误页一律不压缩。压缩时删 Content-Length、置 Content-Encoding，并统一
  `Vary: Accept-Encoding`。实现为惰性包装 ResponseWriter（首次 WriteHeader 决策），透传 Flusher。

#### F. 验证（2026-11-24 02:40–02:50 部署后实测，Asia/Shanghai）

见本轮部署记录；健康检查、外网 200/302、gzip 响应头、静态缓存头、日志无 ERROR 均通过，
/files/download 实测 302 直连生效。

### 18.8 保存后自动补全标题/描述 + 标签全文搜索（2026-11-24）

#### A. 保存后自动补全（web + 扩展）

问题：添加书签弹窗承诺「留空自动抓取网页标题」，但从未实现，服务端只把 title 兜底成 URL。

- **Web**：新建书签且标题留空时，保存重定向带 `autofill=<id>`；页面 JS 触发两级抓取——
  1) **浏览器本地 fetch** 目标页（模拟用户访问，零服务器流量；多数站点被 CORS 拦截，失败静默）；
  2) 失败则 `POST /api/v1/metadata` **服务端兜底**（6s 总超时、4 次重定向、1MB 上限、浏览器 UA，
     golang.org/x/net/html + charset 自动转码；og:title > <title>，og:description > meta description）。
  拿到后 `PATCH /api/v1/bookmarks/{id}`（仅更新传入且非空的字段，绝不覆盖用户已填内容），刷新展示。
- **扩展**：popup 收藏当前页时用 `chrome.scripting.executeScript` 直接读**已打开标签页**的
  og:description/meta description（`manifest` 新增 `scripting` 权限；activeTab 下无需额外授权），
  随 `apiCreateBookmark`（新增可选第 4 参）一并发送——真正的浏览器本地抓取，零网络。
- 约束记录：metadata 接口允许用户让服务器抓任意 URL（个人服务、已登录用户），以超时+重定向数+体积
  上限控制；未拦私网地址（用户可能有内网书签）。
- 回归：TestSaveRedirectAutofill / TestMetadataEndpoint / TestPatchBookmarkMeta。

#### B. 标签全文搜索

- 现状：FTS5 trigram 索引 `tags` 列自 v1 起已存在，≥3 字标签搜索本可命中；
  **但短词 LIKE 兜底只查标题/描述/URL**——中文标签常只有 2 个字（如「前端」），走不到 FTS 分支，搜不到。
- 修复：LIKE 兜底分支增加 `bookmark_tags JOIN tags` 的 EXISTS 匹配（带 user_id 过滤与 LIKE 转义）。
- 回归：TestSearchMatchesTagsFTS（≥3 字 FTS 命中）/ TestSearchMatchesTagsShort（2 字中文 LIKE 命中）。


### 18.9 浏览器插件下载入口 + 免 Token 直连 + 双浏览器打包（2026-11-25）

#### A. 右上角插件面板（登录后）
- 列表页顶栏新增「🧩 浏览器插件」下拉：下载 Chrome / Firefox 插件 zip、一键连接、三步安装说明。

#### B. 扩展打包（服务端动态 zip）
- extension/embed.go（go:embed manifest.json *.html *.js icons/*）把扩展源文件嵌入二进制；
  GET /extension/download/{chrome|firefox}（免登录）动态打 zip 返回。
- Firefox MV3 差异在打包时改写 manifest：service_worker → background.scripts、
  补 browser_specific_settings.gecko.id（strict_min_version 115）。一份源码两种浏览器。
- 本站部署的包里 host_permissions/content_scripts 指向真实域名，装完即连；
  开源镜像经同步脚本改写为 example.com 占位。

#### C. 免 Token「直接登录」（站点桥）
- 网页页签与扩展之间的跨上下文传递在 Chrome 可用 externally_connectable（但 Firefox 不支持该键，
  且自托管解压安装的扩展 ID 不固定），故采用站点桥方案，两浏览器通用：
  1. GET /extension/connect（已登录）：签发 label=「浏览器插件」的 API Token，渲染连接页；
  2. 页面 postMessage 把 {baseUrl, token} 发给 sitesync.js（content script，只注入本站域名）；
  3. 站点桥 chrome.runtime.sendMessage(type=connect) 转发后台；
  4. 后台校验 sender.url 的 origin 必须等于 baseUrl 的 origin、token 形如 bmt_，通过后保存设置。
- 连接失败提示需安装/更新插件（旧解压目录需手动重新加载才有 sitesync.js）。

#### D. 快捷收藏增强
- 右键菜单「收藏到我的书签」与 Ctrl+Shift+E 在保存时经 chrome.scripting 读取当前已打开
  标签页的 og:description / meta description（浏览器本地，零网络），随书签一并提交。
- 快捷入口三件套：插件弹窗、右键菜单、快捷键。

#### E. 回归
- TestExtensionDownload（zip 结构 + 双 manifest 断言）/ TestExtensionConnectPage（免登录 302、
  登录后含 __bmConnect 与 bmt_）。


### 18.10 分享功能：标签 / 网盘资源（2026-11-27 设计与实现）

#### A. 范围与语义
- 可分享：**标签**（动态——含该标签的全部书签，实时生效）与**网盘资源**（本人「全部文件」目录内的文件/文件夹，路径固定快照）。
- 不可分享：**剪贴板**（明确排除，handler 只接受 tag/file 两种 kind）。
- 接收方：**必须已用百度网盘登录本站**（用户明确要求）。未登录打开 /s/{slug} → 302 跳登录页。

#### B. 数据模型
- `shares`：id/user_id/kind('tag'|'file')/ref/slug/password/enabled/open_count/created_at。
- `share_opens`：share_id+user_id 主键 —— 接收方凭密码首次打开后写入，构成其「分享给我」列表；
  open_count 只对**首次接收**自增（INSERT OR IGNORE 影响行数判定），重复打开不虚增。

#### C. 链接与密码
- 链接 `{base}/s/{slug}`，slug 为 10 位随机（约 60bit 熵）；默认密码 6 位易读（数字+大写去易混字符）。
- 密码**明文存储**（属主在「我的分享」可见可复制、可一键重置）——低强度分享凭据、属主可见是产品语义；
  泄露风险以「仅限登录用户可读、属主可随时停用/重置」兜底。
- 访问凭据：密码验证通过后种 `bm_share_<slug>` cookie（HttpOnly，12h，Path 限 /s/{slug}）。

#### D. 防护
- 密码错误**每 slug 连续 5 次 → 锁 10 分钟**（进程内限流）。
- 文件分享的浏览与下载严格圈定在分享路径内：`underRoot(分享路径, 目标路径)` + 拒绝 `..`；
  下载优先 302 dlink（属主令牌、限时签名），回退流式。
- 标签分享校验标签归属；文件分享校验路径在本人 filesDir 内。

#### E. 页面与入口
- 侧栏新增「我的分享」/「分享给我」；我的分享含新建表单（标签下拉 / 网盘路径）与列表（链接+密码可复制、
  打开数、接收人数、停用/启用、重置密码、删除）；网盘页每个资源的「管理」菜单加「分享」快捷入口。
- 接收方「分享给我」列出：分享者昵称、类型、内容、接收时间、打开入口（停用的置灰）。
- 分享访问页独立模板（无侧栏）：密码门 → 标签书签列表 / 网盘目录浏览（支持子目录导航与下载）。

#### F. 回归
- TestShareTagFlow（创建→密码错拒→正确密码进入→计入分享给我；剪贴板类型被拒）
- TestShareFileBoundary（越界下载 403）
- TestShare* 均验证 requireUser 登录门槛。


## 16. 跨端同步（浏览历史 + 书签，2026-11-28 新增）

### 16.1 目标与边界
浏览器 A 的浏览历史 → 用户网盘 → 浏览器 B 的**本地历史**，使浏览器原生地址栏联想可用；
书签同样双向流动（网盘为权威）。这是"独立于浏览器本身的外挂同步层"，不依赖浏览器自带同步服务。

不做的部分：**Cookie 同步**。理由：cookie 即登录凭据，落服务器等于扩大泄露面；跨设备/跨 IP 复用
session 多数会被站点风控直接踢下线；浏览器自带同步（Chrome/Edge/Firefox 账号同步）已覆盖该需求。
分享通道同样排除浏览历史与 cookie（与剪贴板同级）。

### 16.2 数据归属（严格遵守"用户数据存网盘"）
| 数据 | 位置 | 说明 |
| --- | --- | --- |
| 浏览历史本体 | 网盘 `history/{yyyy-MM}.jsonl` | append-only，权威副本 |
| 同步开关 / 保留策略 / 设备清单 | 网盘 `prefs.json` | 权威副本，服务端仅缓存 |
| 书签 | 网盘 `bookmarks.json` | 沿用既有 rev 机制 |
| 检索索引、设备游标 | SQLite（`history_events`/`sync_devices`/`user_prefs`） | 技术状态，可重建 |

服务端不新增任何"用户内容表"：`history_events` 是网盘 JSONL 的检索索引，删除/重建不影响权威数据。

### 16.3 接口
| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | /api/v1/sync/state | 注册设备并返回历史开关、保留天数、双游标 |
| POST | /api/v1/sync/delta | 返回其他设备上报的历史增量 + 全量书签（含 folderPath） |
| POST | /api/v1/sync/ack | 导入成功后推进该设备游标 |
| GET | /api/v1/history | 云端历史列表（管理/调试） |
| DELETE | /api/v1/history?window=1h\|3h\|1d\|7d\|30d\|all | 保留最近 N，删除更早；all 为清空 |

网页侧：`POST /settings/history-sync`（enabled=1|0）、`POST /settings/history-clear`（window=…）。

### 16.4 开关与清理语义
- 历史同步**默认关闭**；扩展每轮先读 state，关闭时不上报也不导入历史，仅同步书签。
- 清理按钮语义统一为「**只保留最近 N**」：1 小时 / 3 小时 / 1 天 / 7 天 / 30 天 / 全部清理。
  清理同时作用于 SQLite 索引与网盘月文件（空月文件直接删除）。

### 16.5 浏览器能力差异（硬限制）
| 能力 | Chrome / Edge | Firefox |
| --- | --- | --- |
| 写历史 | `history.addUrl({url})`，**无法指定 title/visitTime**，导入项显示为导入时刻 | `addUrl({url,title,visitTime})` 完整还原 |
| 写书签 | `bookmarks.create` 支持多级文件夹 | 同左 |

因此 Chrome 侧"时间显示为导入时刻"属于预期行为；为避免污染排名，扩展对同一 URL 只导入一次，
并过滤"导入后 10 分钟内的同 URL 访问"，防止 导入→上报→他端导入 的回声。

### 16.6 扩展实现要点
- deviceId：首次 `crypto.randomUUID()` 落 storage，随 state/delta/ack 上报；服务端据此排除"自己上报的历史"，避免自我回灌。
- 书签导入：在「其他书签」下建「我的书签（云同步）」，按 `folderPath` 逐级建目录，`serverId ↔ chromeBookmarkId` 映射；
  服务端已删除的条目删本地节点，`importing` 标志防回环。
- 未登录 / Token 失效：记录 authError 并指数退避，不清除游标。


## 17. 剪贴板安全（加密 · 默认不可见 · 二次密码，2026-12-02 新增）

### 17.1 加密存储
- 文本条目 content 与文件条目 fileName 用 AES-256-GCM 加密，密钥 data.clipboard_enc_key
  （32 字节 hex，与 token_enc_key 独立；缺失时启动 fail-fast 报错，不静默降级）。
- 密文进两处：网盘 clipboard.json（权威）与 SQLite content 列（索引），本地与远端都不出现明文；
  明文只存在于读出后的内存。旧明文条目惰性迁移：读出明文、写回自动重加密。
- 4xx 诊断日志排除 /clipboard/text 等写端点的请求体（防止明文进日志）。

### 17.2 默认不可见
- 模板永不渲染明文：条目显示圆点掩码（N 字），「👁 显示」按钮按条取明文
  （GET /api/v1/clipboard/item?id=…，受解锁门禁），显示前复制按钮禁用。

### 17.3 二次密码（可开关，默认关闭）
- 专用剪贴板密码（PBKDF2 哈希 + 随机 salt）存网盘 prefs.json（权威）+ SQLite 缓存；
  安全问题（固定三问）答案哈希同存，用于忘记密码重设。
- 开启后：查看/写入/API 均需先验证；解锁窗口 15 分钟（服务端内存表 + TTL）。
- 暴力锁定：错 5 次 → lockedUntil = now+15min（存 SQLite，重启不丢），期间 verify 403。
- API/扩展通道同受保护：未解锁返回 {locked:true} 而非内容。
- 端点：POST /clipboard/password/verify、POST /clipboard/password/reset（安全问题+新密码）、
  GET /clipboard/password/status、POST /settings/clipboard-password（设置/开关）。
## 18. 元数据抓取优先级与 LLM 摘要（2026-12-03 新增）

### 18.1 抓取优先级
客户端本地优先（扩展读标签页标题 + DOM meta 描述，零网络请求），
失败/缺失的字段才由服务端补刀（只补缺失字段，不覆盖已有值）。
网页表单粘贴 URL 无本地抓取能力，服务端是唯一来源。

### 18.2 LLM 摘要（配置驱动，默认关闭）
- 配置：`llm.enabled / base_url / api_key / model / timeout_seconds`（OpenAI 兼容
  chat/completions；本地 vLLM/Ollama 可空 key；env: LLM_BASE_URL/LLM_API_KEY/LLM_MODEL）。
- 开启后 enrichMeta 流程：抓页面 og:title/og:description → 缺失时 LLM 读正文
  （≤8000 字，跳过 script/style/nav）生成 title（≤30 字）与 description（≤120 字概述）。
- 有 og meta 时不调用 LLM；抓取失败时 LLM 无米下锅，保持现状（URL 兜底）。
- 关闭时行为与旧版完全一致（零影响）。

## 19. 扫码登录（会话迁移，2026-12-12 新增）

### 19.1 定位
百度不提供二维码授权接口（官方 FAQ：只能在百度页面登录授权），故本站扫码不是百度 OAuth，
而是「会话迁移」：已登录设备确认后，服务端为发起端**签发全新会话**，不搬运任何 Cookie/凭据。
首次登录仍需百度授权；之后新设备扫码即可。

### 19.2 双令牌安全模型（关键）
- qrId（144bit 随机）进二维码，公开可偷拍；pollSecret（256bit 随机）只存哈希、只在发起端 JS 内存，
  **不进二维码**——偷拍二维码者没有 pollSecret 无法轮询、无法窃取会话。
- csrf token 只存库、由确认页从库读出后放表单，不进二维码——跨站无法伪造确认。
- 确认端点 requireUser（未登录扫了也确认不了）；状态端点必须同时提供 qrId+pollSecret，
  错 secret 一律回 expired（不泄漏码是否存在）。
- 确认用条件 UPDATE（仅 pending 可确认，防重复/竞态）；消费用事务校验哈希+状态+过期后**原子删除**
  （一次性，防重复轮询拿会话）。
- 生成端点按 IP 限流（1 分钟 10 次）；5 分钟过期；每次生成顺带清理过期码。

### 19.3 端点
| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | /api/v1/login/qr/create | 免登录，返回 qrId/pollSecret/qrData(PNG data URI) |
| GET | /api/v1/login/qr/status?code=&secret= | 免登录轮询，pending/ok/expired，ok 时签发会话 Cookie |
| GET | /login/qr/confirm?code= | 需登录，确认页（含 csrf 隐藏字段） |
| POST | /login/qr/confirm | 需登录，带 qrId+csrf 确认 |