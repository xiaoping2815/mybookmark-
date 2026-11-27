# 部署手册（Docker + 自管 OpenResty）

> 目标架构：`浏览器 → OpenResty(443/TLS) → 127.0.0.1:8080 bookmarkd → 百度网盘 API`
> 容器只监听宿主机回环，公网入口只有 OpenResty；权威数据在用户各自网盘。
> 下面的命令以 `/opt/bookmark` 为部署目录、`bookmark.example.com` 为域名，按需替换。

---

## 0. 动手前先确认这 5 样

| 项 | 要求 |
|---|---|
| 百度开放平台应用 | 已创建、已实名认证、状态可用；拿到 AppKey / SecretKey |
| 授权回调页 | 在百度控制台填 `https://bookmark.example.com/oauth/callback`（**必须与配置逐字符一致**） |
| 域名解析 | `bookmark.example.com` → 你的服务器公网 IP |
| TLS 证书 | 该域名的 fullchain.pem + privkey.pem |
| 服务器 | 已装 Docker + compose 插件；磁盘 ≥ 3GB 可用（含 1GB 上传临时空间） |

---

## 1. 百度开放平台配置

1. 应用管理 → 安全设置 → **授权回调页** 填：
   `https://bookmark.example.com/oauth/callback`
2. 确认应用已勾选网盘权限（`basic,netdisk`）。
3. 若应用处于「开发中/未上线」，只有开发者账号能登录；要开放注册需走完审核上线。

> 回调地址不一致会得到 `redirect_uri mismatch` / `error=redirect_uri`，这是最常见的登录失败原因。

---

## 2. 放代码与配置

```bash
sudo mkdir -p /opt/bookmark && cd /opt/bookmark
# 用你习惯的方式把仓库放进来：git clone / rsync / scp
# 下面假设已经在 /opt/bookmark 下看到 go.mod、deploy/、configs/

cp configs/config.example.yaml configs/config.yaml
vi configs/config.yaml
```

`configs/config.yaml` 最少要填这几项：

```yaml
baidu:
  app_id: "你的 AppID"
  app_key: "你的 AppKey"
  secret_key: "你的 SecretKey"

server:
  listen: "127.0.0.1:8080"          # 容器内会被 LISTEN_ADDR 覆盖成 0.0.0.0:8080
  base_url: "https://bookmark.example.com"
  redirect_uri: "https://bookmark.example.com/oauth/callback"

data:
  dir: "./data"                     # 容器内会被 DATA_DIR 覆盖成 /data
  token_enc_key: "<64 位 hex>"      # 生成方式见下

upload:
  max_bytes: 1073741824             # 1GB
```

生成令牌加密密钥（**一旦更换，所有已登录用户的百度令牌作废，需要重新登录**）：

```bash
openssl rand -hex 32
```

---

## 3. 目录与权限（最容易踩的坑）

容器以 distroless 的 **非 root 用户 uid/gid 65532** 运行，宿主目录权限不对就会：
- 读不到配置 → 启动即退出；
- 写不了 /data → SQLite 打不开。

```bash
cd /opt/bookmark
mkdir -p deploy/data
sudo chown -R 65532:65532 deploy/data
sudo chmod 750 deploy/data

# 配置只给容器用户读：root:65532 + 640（比 644 + 所有人可读更稳）
sudo chown root:65532 configs/config.yaml
sudo chmod 640 configs/config.yaml
```

---

## 4. 构建并启动

```bash
cd /opt/bookmark
docker compose -f deploy/docker-compose.yml up -d --build
```

中国网络下 Dockerfile 已默认 `GOPROXY=https://goproxy.cn,direct`、`GOSUMDB=off`；
如果拉不到基础镜像，给 Docker 配镜像加速，或改用第 9 节的无 Docker 方案。

自检：

```bash
docker compose -f deploy/docker-compose.yml ps          # 期望 healthy
curl -fsS http://127.0.0.1:8080/api/v1/health          # {"status":"ok",...}
docker logs --tail 50 bookmarkd                        # 看到 "bookmarkd listening"
```

失败时优先看日志：配置校验失败（缺 app_key、token_enc_key 不是 64 位 hex）会直接退出。

---

## 5. 接入 OpenResty

1. 证书放到例如 `/etc/nginx/ssl/bookmark.example.com.fullchain.pem` / `.key`。
2. 把 [openresty/bookmark.conf](openresty/bookmark.conf) 拷成 `conf.d/bookmark.conf`，确认：
   - 文件顶层是 http 级指令（`limit_req_zone`、`upstream`、`resolver`），**不要**塞进 `server{}`；
   - `ssl_certificate` 两行指向你的证书；
   - `proxy_set_header X-Forwarded-Proto $scheme;` 保留（OAuth 回调与 Secure Cookie 依赖它）；
   - `proxy_read_timeout 1800s` 保留（1GB 上传在普通网盘账号上可能很久）；
   - `/pan/` 块可整块删除：v1 的上传已经走 Go 分片暂存，不再用浏览器直传通道。
3. 校验并重载：

```bash
sudo openresty -t && sudo openresty -s reload
```

4. 外网自检：

```bash
curl -I  https://bookmark.example.com/login          # 200
curl -I  https://bookmark.example.com/static/app.css # 200
curl -s  https://bookmark.example.com/api/v1/health  # {"status":"ok"...}
```

---

## 6. 验收清单（按顺序点一遍）

1. 打开 `https://bookmark.example.com/` → 自动跳 `/login`，页面有「百度账号登录」。
2. 点登录 → 百度授权页 → 同意 → 回到首页，左下角显示昵称与「已同步」。
3. 去百度网盘检查是否生成 `/我的应用数据/我的书签/{uk}/bookmarks.json`（uk 是百度用户 ID）。
4. 添加一条书签 → 等 5~10 秒 → 刷新网盘里的 `bookmarks.json`，`revision` 应 +1。
5. 侧栏「＋ 新建文件夹」建两级目录 → 添加书签选子目录 → 编辑该书签 → **目录不能变**（这是修过的回归点）。
6. 导入 Chrome 导出的书签 HTML → 层级目录保留、重复项跳过。
7. 新建一个 >4MB 的文件上传 → 完成后在「网盘」页可见，状态显示 x/y 分片。
8. 剪贴板粘一段文字 → 换手机/另一浏览器登录同一百度账号 → 能看到。
9. 设置页「生成扩展令牌」→ 拿到 `bmt_...`（只显示一次）。

---

## 7. 浏览器扩展

1. `chrome://extensions` → 开发者模式 → 「加载已解压的扩展程序」→ 选仓库里的 `extension/`。
2. 点扩展图标 → 打开设置 → 服务地址填 `https://bookmark.example.com`，Token 填上一步的 `bmt_...`。
3. 「测试连接」应成功；之后每 5 分钟自动同步浏览历史，右键可快速收藏。

详见 [../extension/README.md](../extension/README.md)。

---

## 8. 日常运维

```bash
# 日志（json-file，已限制 20MB × 5）
docker logs -f --tail 100 bookmarkd

# 重启 / 停止
docker compose -f deploy/docker-compose.yml restart
docker compose -f deploy/docker-compose.yml down

# 升级（代码更新后）
git pull
docker tag bookmarkd:latest bookmarkd:prev      # 留一份可回滚镜像
docker compose -f deploy/docker-compose.yml up -d --build

# 回滚
docker tag bookmarkd:prev bookmarkd:latest
docker compose -f deploy/docker-compose.yml up -d
```

**备份**：权威数据在网盘，本地 `deploy/data` 只是缓存与会话。
```bash
tar czf /var/backups/bookmark-$(date +%F).tgz -C /opt/bookmark deploy/data configs/config.yaml
```

**清理**：上传临时分片 24 小时自动清理；SD 卡/小盘机器注意 `deploy/data/tmp` 需要 1GB 余量。

---

## 9. 不用 Docker 的等价做法（可选）

```bash
cd /opt/bookmark
go build -trimpath -ldflags "-s -w" -o /usr/local/bin/bookmarkd ./cmd/bookmarkd
```

`/etc/systemd/system/bookmarkd.service`：

```ini
[Unit]
Description=bookmarkd
After=network-online.target

[Service]
User=bookmark
WorkingDirectory=/opt/bookmark
Environment=LISTEN_ADDR=127.0.0.1:8080
Environment=DATA_DIR=/opt/bookmark/data
ExecStart=/usr/local/bin/bookmarkd -config /opt/bookmark/configs/config.yaml
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

`systemctl daemon-reload && systemctl enable --now bookmarkd`。

---

## 10. 故障排查

| 现象 | 原因 / 处理 |
|---|---|
| 容器起不来，日志说 token_enc_key 不合法 | 必须 64 位 hex：`openssl rand -hex 32` |
| 日志 permission denied / database is locked 打开失败 | `deploy/data` 属主不是 65532：`chown -R 65532:65532 deploy/data` |
| 容器 healthy 但 `curl 127.0.0.1:8080` 拒绝 | 容器内监听成了 127.0.0.1；确认 compose 里 `LISTEN_ADDR=0.0.0.0:8080` |
| OpenResty 502 | `upstream` 指向 127.0.0.1:8080，确认容器在跑、端口已发布 |
| 登录后回跳 400 / redirect_uri mismatch | 百度控制台回调页与 `server.redirect_uri` 不一致，或用了 http |
| 登录成功但立刻要求重新登录 | Cookie 带 Secure 而你在 http 调试；生产用 https 即可，本地调试设 `server.insecure_cookie: true` |
| 上传返回 413 | `client_max_body_size` 太小（主站 32m，分片 4MB/次） |
| 上传/下载中途断 | `proxy_read_timeout`、Go `WriteTimeout`（已设 30 分钟）；检查反代是否开启 buffering |
| 网盘操作 errno -6 | 授权过期或应用权限不足，重新登录；`errno -9` 是文件不存在（首次同步正常） |
| 搜索中文搜不到 | 查询需 ≥3 字符走 FTS，短词走 LIKE；确认数据已同步 |

---

## 11. 安全收尾

- [ ] 百度 AppKey/SecretKey 若曾出现在聊天/文档中，**部署前轮换**，只写进 `configs/config.yaml`。
- [ ] 确认 `configs/config.yaml` 权限是 `root:65532 640`，且不在 git 里（`.gitignore` 已含）。
- [ ] 防火墙只放行 80/443；8080 仅本机回环（compose 已 `127.0.0.1:8080:8080`）。
- [ ] `data/` 与备份文件不要放在 Web 可访问目录。
- [ ] 定期看日志里是否有异常登录/4xx 激增；反代已对单 IP 限速 20r/s、并发 20。

## 部署时间纪律（重要）

**部署只在夜间窗口 00:00-06:00（Asia/Shanghai）进行**，白天发现的问题一律：
代码提交后等夜间窗口，或用定时任务在夜间自动部署。部署前必须备份
（cp -a bin/bookmarkd bin/bookmarkd.bak-<时间戳>），部署后验证失败立即回滚。
