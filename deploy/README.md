# 部署说明（Docker + 自管 OpenResty）

> 完整的分步部署手册见 **[DEPLOY.md](DEPLOY.md)**（含百度控制台配置、权限、验收清单、排错表）。本文件只保留速查。

## 1. 目录约定
```
deploy/
├── Dockerfile            # 多阶段构建 → distroless 运行时
├── docker-compose.yml    # 端口仅发布到 127.0.0.1:8080
├── data/                 # 挂载卷：SQLite 与会话缓存（勿提交）
└── openresty/bookmark.conf   # 反代片段，由用户合入自己的配置
```

## 2. 启动
```bash
cp configs/config.example.yaml configs/config.yaml   # 填入 AppKey/SecretKey/token_enc_key
docker compose -f deploy/docker-compose.yml up -d --build
curl -s http://127.0.0.1:8080/api/v1/health
```

## 3. OpenResty
把 `openresty/bookmark.conf` 的内容合入你自己的 `http` 上下文（注意 `limit_req_zone` 必须在 `http` 层），
填好证书路径后 `openresty -t && openresty -s reload`。

必须保留的三处：
1. `proxy_set_header X-Forwarded-Proto $scheme;` —— OAuth 回调与 Secure Cookie 依赖；
2. `/pan/` 通道 —— 浏览器分片直传绕开 CORS，且只放行 `method=upload`；
3. `client_max_body_size 32m`（主站，剪贴板 ≤20MB）与 `8m`（分片通道）。

## 4. 回滚与备份
- 数据：`deploy/data/` 整个目录即状态（SQLite + 会话）；网盘里的 `bookmarks.json` 才是权威数据。
- 备份：`tar czf backup-$(date +%F).tgz deploy/data` 即可，或直接依赖网盘数据重建缓存。
