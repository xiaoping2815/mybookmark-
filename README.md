# 我的书签 (mybookmark)

多用户书签服务：用你**自己的百度网盘**做存储。百度网盘 OAuth 登录，书签、剪贴板、
文件的权威数据保存在每个用户自己的网盘应用目录（`/apps/我的书签/{uk}/`）里，
服务器只维护一份轻量 SQLite 索引 —— **不碰你网盘里的其他文件，也没有中心化的大数据库**。

> 服务端 Go 实现（零 CGO，单二进制）；前端 Go template + 原生 CSS/JS（无 React/Vite 构建）；
> 浏览器扩展 Manifest V3（纯原生 JS）。隐私政策 / 服务条款页面开箱即用，登录前强制同意。

🌐 **项目官网（功能介绍与界面预览）：https://xiaoping2815.github.io/mybookmark-/**

## 功能

- **书签**：多级文件夹（增删改）、标签、收藏、全文搜索（SQLite FTS5 trigram + LIKE 兜底）、Chrome/Firefox 书签 HTML 导入导出
- **同步**：改动约 5 秒去抖后写回网盘（write-through），每小时对账一次；本地与网盘同时有改动时暂停并提示，由用户选择「以本地覆盖网盘 / 以网盘覆盖本地」
- **网盘文件**：浏览 / 下载 / 上传（4MB 分片断点续传，单文件 ≤1GB、每日配额）
- **剪贴板**：文本（最近 100 条）与 ≤20MB 文件直传，多端共享
- **自定义工具**：常用链接工具栏（上限 20 个）
- **浏览历史**（可选）：浏览器扩展批量上报，按月 JSONL 归档到网盘，服务端保留 24 个月
- **API**：完整 JSON API（`/api/v1/*`，Bearer Token），扩展与脚本均可调用
- **安全**：会话 HttpOnly Cookie（30 天）；网盘令牌 AES-256-GCM 加密落库；API Token 只存 SHA-256；登录前同意隐私政策/服务条款并留痕（consent_logs）

## 模型支持

本项目由 **中国电信天翼 AI 的 Xing4.1-Preview** 模型大力支持，**限时免费中**。

## 目录结构

    cmd/bookmarkd/       服务入口
    internal/
      web/               页面 + JSON API（Go 1.22 mux）
      syncer/            同步引擎（push/pull/对账/冲突处理）
      store/             SQLite 访问层（WAL、FTS5）
      auth/              OAuth、会话、API Token
      pan/               百度网盘 API 客户端（接口清单见 docs/baidu-pan-api.md）
      importer/          Netscape/JSON 书签导入导出
      model/ config/ idgen/ normalizer/
    web/                 模板与静态资源（embed 进二进制）
    extension/           Chrome/Firefox 扩展（MV3，纯原生 JS）
    deploy/              部署脚本、openresty 配置示例
    docs/                百度网盘 API 清单与开通申请说明
    DESIGN.md            设计文档与踩坑记录（含同步冲突模型、网盘 API 实测注意）

## 快速开始

### 1. 申请百度网盘开放平台

在 [百度网盘开放平台](https://pan.baidu.com/union) 创建应用，得到 `AppKey`/`SecretKey`，
OAuth 回调地址填 `https://你的域名/oauth/callback`。
需要开通哪些接口、每个接口的必要性说明怎么写，见 [docs/baidu-pan-api.md](docs/baidu-pan-api.md)。

### 2. 配置并运行

```bash
cp configs/config.example.yaml configs/config.yaml   # 按注释填入真实值（此文件已被 .gitignore 排除）
openssl rand -hex 32                                  # 生成 token_enc_key
```

```yaml
baidu:
  app_key: "你的AppKey"
  secret_key: "你的SecretKey"
server:
  listen: "127.0.0.1:8080"
  base_url: "https://你的域名"
  redirect_uri: "https://你的域名/oauth/callback"
data:
  dir: "./data"
  token_enc_key: "64位hex"
```

```bash
go build -o bookmarkd ./cmd/bookmarkd
./bookmarkd -config configs/config.yaml
```

支持环境变量覆盖：`BAIDU_APP_KEY` / `BAIDU_SECRET_KEY` / `TOKEN_ENC_KEY` /
`APP_BASE_URL` / `APP_REDIRECT_URI` / `DATA_DIR` / `LISTEN_ADDR`。
反向代理（nginx/openresty）示例见 `deploy/openresty/bookmark.conf`。

### 3. 浏览器扩展

`extension/` 目录用「加载已解压的扩展程序」安装（Chrome/Edge 直接加载；Firefox 在
about:debugging 临时加载或自行打包）。安装后打开扩展选项页，填入你的服务地址并登录获取 Token。

> 扩展默认地址是占位符 `https://bookmark.example.com`，不改成你自己的站点会被拒绝保存。

## 数据与隐私

- 所有内容正本在你的网盘，服务器只有索引（书签元数据、同步状态、会话）
- 彻底删除：清空网盘应用目录 + 联系站点管理员删除索引记录
- 内置隐私政策与服务条款（`/privacy`、`/terms`）；部署后请把占位的
  `bookmark.example.com` / `admin@example.com` 改成你自己的域名与邮箱

## 开发

```bash
go build ./...
go vet ./...
go test -count=1 ./...   # 含真实 HTTP 流程的集成测试
```

## License

[MIT](LICENSE)

