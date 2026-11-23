# 百度网盘开放平台接口使用说明

> 本文列出本服务实际调用的全部百度网盘 API，逐个给出用途与**申请开通时的必要性说明**。
> 代码位置均在 `internal/pan/`，本文与代码同步于 2026-11-23。

## 一、开通流程

1. 在[百度网盘开放平台](https://pan.baidu.com/union)注册开发者并创建应用，得到 `AppKey` / `SecretKey`。
2. 在应用设置中登记 OAuth 回调地址（本服务为 `<base_url>/oauth/callback`）。
3. 按下表逐项**申请接口权限**；申请时可直接复制"必要性说明"一栏的文字。
4. 审核通过后，把 `AppKey`、`SecretKey` 填入 `configs/config.yaml` 即可使用。

## 二、接口清单

### 1. OAuth 2.0 授权（登录必需）

| 接口 | 地址 | 用途 | 代码 |
| --- | --- | --- | --- |
| 授权跳转 | `GET openapi.baidu.com/oauth/2.0/authorize` | 用户跳转百度登录并授权 | `pan/auth.go` |
| 换取令牌 | `POST openapi.baidu.com/oauth/2.0/token`（`grant_type=authorization_code`） | 回调后用 code 换 access/refresh token | `pan/auth.go` |
| 刷新令牌 | 同上（`grant_type=refresh_token`） | 剩余有效期不足 24h 时自动续期，避免用户频繁重新登录 | `pan/auth.go` |

**必要性说明**：本服务的账号体系完全依赖百度账号登录，不设独立密码注册。授权用于确定用户身份并获取读写其应用目录（`/apps/我的书签/`）的令牌；刷新令牌用于长期会话，减少反复跳转登录。不申请即无法登录。

### 2. 用户信息 `xpan/nas?method=uinfo`

- **用途**：登录后取网盘用户 `uk`、昵称、头像。`uk` 是该用户在应用目录下独立子目录（`/apps/我的书签/<uk>/`）的命名依据，保证多用户数据严格隔离。
- **必要性说明**：用于识别用户并在应用目录内为其建立专属子目录，实现多用户数据隔离；昵称与头像仅用于页面展示。

### 3. 文件管理 `xpan/file`

| method | 用途 | 代码 |
| --- | --- | --- |
| `list` | 列目录（分页，每页 1000）：同步前探测 `bookmarks.json` 是否存在、网盘文件页列表 | `pan/files.go` |
| `create`（`isdir=1`，`rtype=0`） | 创建目录（已存在视为成功）：初始化用户目录结构 | `pan/files.go` |
| `create`（`isdir=0`，`rtype=3`） | 分片上传的最后一步：把已传分片合成为文件；`rtype=3` 表示同名覆盖，保证 `bookmarks.json` 原地更新不产生副本 | `pan/upload.go` |
| `download` | 下载文件：同步拉取 `bookmarks.json`/`tools.json`、网盘页的文件下载 | `pan/files.go` |
| `filemanager&opera=delete` | 删除文件/目录（逐项检查 `info[].errno`）：文件页删除、清理测试残留 | `pan/files.go` |
| `filemanager&opera=rename` | 同目录改名：文件页"重命名" | `pan/files.go` |
| `filemanager&opera=move` | 移动到指定目录：文件页"移动到…" | `pan/files.go` |
| `filemanager&opera=copy` | 复制到指定目录：文件页批量"复制/粘贴" | `pan/files.go` |

**必要性说明（文件管理类）**：本服务把书签、剪贴板与工具配置以 JSON/文件形式保存在用户自己的网盘应用目录内，必须在授权目录内执行列目录、建目录、创建/覆盖文件、删除、重命名、移动、复制操作。所有路径都限制在 `/apps/我的书签/` 下，不触碰用户网盘其他区域。不申请即无法完成"数据存在用户自己网盘"的核心功能。

**必要性说明（下载）**：同步拉取需要读取应用目录内的 `bookmarks.json` 等文件；网盘页提供已上传文件的取回下载。仅访问应用目录内由本服务创建的文件。

### 4. 上传

| 接口 | 地址 | 用途 | 代码 |
| --- | --- | --- | --- |
| 预建 | `POST xpan/file?method=precreate` | 大文件分片规划，返回 `uploadid` 与未传分片列表（支持断点续传） | `pan/upload.go` |
| 分片上传 | `POST d.pcs.baidu.com/pcs/superfile2?method=upload` | 逐 4MB 分片上传数据 | `pan/upload.go` |
| 建档 | `POST xpan/file?method=create`（`rtype=3`） | 合并分片生成最终文件 | `pan/upload.go` |

**必要性说明（上传类）**：用户通过剪贴板与网盘页向自己的应用目录保存文件（单文件 ≤1GB，走 4MB 分片并支持断点续传）。同步引擎也用它把书签数据写回网盘。上传范围仅限应用目录。

### 5. 配额 `GET pan.baidu.com/api/quota`

- **用途**：侧栏展示"网盘 已用/总量"，上传前提醒空间不足。
- **必要性说明**：仅读空间数字，用于容量提示；不涉及文件内容。

## 三、调用注意事项（实测）

1. **三个主机**：OAuth 在 `openapi.baidu.com`；文件管理在 `pan.baidu.com/rest/2.0/xpan/...`；分片上传必须用 `d.pcs.baidu.com`（走 `pan.baidu.com` 会 403）。
2. **`rtype` 语义**（`method=create`）：`0`=冲突返回 errno `-8`；`1`=冲突时**自动重命名**（悄悄生成"名字_时间戳"副本，同步场景是灾难）；`3`=原地覆盖。建目录用 `0` + 把 `-8` 当成功；写数据文件用 `3`。
3. **`download` 有两种响应**：常规是 302 → 临时 `dlink`；小文件可能 200 直接回内容。不要跟随重定向后再按 dlink 解析，会拿到内容当信封解析失败。
4. **错误结构不统一**：`xpan/file` 用 `errno`；部分 HTTP 错误用 `error_code/error_msg`（如 404 + `31066` 表示文件不存在，新账号首次登录即此情况，必须当作"远端无数据"而非失败）；`filemanager` 顶层 `errno=0`，成败看 `info[].errno`（`-9` 视为已删除）。
5. **令牌失效错误码**：`-6`、`110`、`111`、`31045`，以及 HTTP 401/403，统一按"需要重新登录/刷新"处理。
6. **限流**：连续高频请求可能触发限流（`31064`/`-62`/HTTP 429），同步引擎对推送做了去抖（5 秒）+ 失败退避 + 每小时对账，正常使用不会触及。
7. **表单必须有 Content-Length**：`oauth/2.0/token` 不解析 chunked 请求体，`postForm` 用定长 `strings.NewReader`。
8. **`precreate` 的 `block_list` 回显是数字数组**（如 `[0]`），不能按字符串数组解析。

## 四、权限最小化声明

本服务**只申请并只使用**上表所列接口；全部读写范围限定在授权的应用目录 `/apps/我的书签/` 内，不会访问用户网盘其他目录，不做分享、转存、相册等任何其他操作。
