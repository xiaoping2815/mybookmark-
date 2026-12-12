-- 本地缓存库：权威数据在用户网盘，本库用于列表、搜索、会话与同步状态。
CREATE TABLE IF NOT EXISTS users (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    baidu_uk      TEXT    NOT NULL UNIQUE,
    display_name  TEXT    NOT NULL DEFAULT '',
    access_token  BLOB    NOT NULL,
    refresh_token BLOB    NOT NULL,
    token_expires INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    last_login_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
    token_hash TEXT    PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);

CREATE TABLE IF NOT EXISTS folders (
    id        TEXT    PRIMARY KEY,
    user_id   INTEGER NOT NULL,
    parent_id TEXT,
    name      TEXT    NOT NULL,
    position  INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_folders_unique ON folders(user_id, IFNULL(parent_id,''), name);

CREATE TABLE IF NOT EXISTS bookmarks (
    id          TEXT    PRIMARY KEY,
    user_id     INTEGER NOT NULL,
    url         TEXT    NOT NULL,
    url_norm    TEXT    NOT NULL,
    title       TEXT    NOT NULL DEFAULT '',
    description TEXT    NOT NULL DEFAULT '',
    folder_id   TEXT,
    favorite    INTEGER NOT NULL DEFAULT 0,
    status      TEXT    NOT NULL DEFAULT 'ok',
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_bookmarks_dedupe ON bookmarks(user_id, url_norm);
CREATE INDEX IF NOT EXISTS idx_bookmarks_user_time ON bookmarks(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_bookmarks_folder ON bookmarks(user_id, folder_id);

CREATE TABLE IF NOT EXISTS tags (
    id      TEXT    PRIMARY KEY,
    user_id INTEGER NOT NULL,
    name    TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_tags_unique ON tags(user_id, name);

CREATE TABLE IF NOT EXISTS bookmark_tags (
    bookmark_id TEXT NOT NULL REFERENCES bookmarks(id) ON DELETE CASCADE,
    tag_id      TEXT NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
    PRIMARY KEY (bookmark_id, tag_id)
);

CREATE VIRTUAL TABLE IF NOT EXISTS bookmarks_fts USING fts5(
    bookmark_id UNINDEXED,
    user_id     UNINDEXED,
    title,
    description,
    url,
    tags,
    tokenize='trigram'
);

CREATE TABLE IF NOT EXISTS clipboard_entries (
    id         TEXT    PRIMARY KEY,
    user_id    INTEGER NOT NULL,
    type       TEXT    NOT NULL,
    -- 文本条目 content 存 AES-256-GCM 密文（enc:<base64 nonce||ct>）；文件条目 content 是网盘路径（明文）
    content    TEXT    NOT NULL DEFAULT '',
    -- 文件条目 file_name（显示名）存密文；旧明文行读出后由 ListClipboard 惰性迁移重加密
    file_name  TEXT    NOT NULL DEFAULT '',
    file_size  INTEGER NOT NULL DEFAULT 0,
    sha256     TEXT    NOT NULL DEFAULT '',
    device     TEXT    NOT NULL DEFAULT 'web',
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_clipboard_user_time ON clipboard_entries(user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS tools (
    id       TEXT    PRIMARY KEY,
    user_id  INTEGER NOT NULL,
    name     TEXT    NOT NULL,
    url      TEXT    NOT NULL,
    icon     TEXT    NOT NULL DEFAULT '',
    position INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_tools_user ON tools(user_id, position);

CREATE TABLE IF NOT EXISTS uploads (
    id         TEXT    PRIMARY KEY,
    user_id    INTEGER NOT NULL,
    path       TEXT    NOT NULL,
    size       INTEGER NOT NULL,
    upload_id  TEXT    NOT NULL DEFAULT '',
    block_list TEXT    NOT NULL DEFAULT '',
    done       TEXT    NOT NULL DEFAULT '[]',
    state      TEXT    NOT NULL DEFAULT 'uploading',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_uploads_user ON uploads(user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS sync_state (
    user_id      INTEGER PRIMARY KEY,
    revision     INTEGER NOT NULL DEFAULT 0,
    dirty        INTEGER NOT NULL DEFAULT 0,
    dirty_at     INTEGER NOT NULL DEFAULT 0,
    last_sync_at INTEGER NOT NULL DEFAULT 0,
    last_error   TEXT    NOT NULL DEFAULT '',
    remote_size  INTEGER NOT NULL DEFAULT 0,
    remote_mtime INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS api_tokens (
    token_hash   TEXT    PRIMARY KEY,
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    label        TEXT    NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_api_tokens_user ON api_tokens(user_id);

CREATE TABLE IF NOT EXISTS history_events (
    user_id    INTEGER NOT NULL,
    dedupe_key TEXT    NOT NULL,
    url        TEXT    NOT NULL,
    title      TEXT    NOT NULL DEFAULT '',
    visit_time INTEGER NOT NULL,
    source     TEXT    NOT NULL DEFAULT 'extension',
    PRIMARY KEY (user_id, dedupe_key)
);
CREATE INDEX IF NOT EXISTS idx_history_user_time ON history_events(user_id, visit_time DESC);

-- 登录前的隐私政策/服务条款同意记录（token 用于关联本次 OAuth 流程）
CREATE TABLE IF NOT EXISTS consent_logs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    token       TEXT    NOT NULL,
    user_id     INTEGER,
    baidu_uk    TEXT,
    ip          TEXT    NOT NULL DEFAULT '',
    user_agent  TEXT    NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_consent_user ON consent_logs(user_id);

-- 标签 / 网盘资源分享（剪贴板不允许分享，不入此表）
CREATE TABLE IF NOT EXISTS shares (
    id         TEXT    PRIMARY KEY,
    user_id    INTEGER NOT NULL,
    kind       TEXT    NOT NULL,              -- 'tag' | 'file'
    ref        TEXT    NOT NULL,              -- 标签名 或 本人 filesDir 内绝对路径
    slug       TEXT    NOT NULL UNIQUE,
    password   TEXT    NOT NULL,              -- 分享密码（属主可见可复制，可重置）
    enabled    INTEGER NOT NULL DEFAULT 1,
    open_count INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_shares_user ON shares(user_id);

-- 接收记录：登录用户凭密码首次打开后进入其「分享给我」
CREATE TABLE IF NOT EXISTS share_opens (
    share_id  TEXT    NOT NULL REFERENCES shares(id) ON DELETE CASCADE,
    user_id   INTEGER NOT NULL,
    opened_at INTEGER NOT NULL,
    PRIMARY KEY (share_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_share_opens_user ON share_opens(user_id);

-- ── 跨端同步：设备 / 用户偏好 / 书签删除墓碑 ─────────────
CREATE TABLE IF NOT EXISTS sync_devices (
    user_id     INTEGER NOT NULL,
    device_id   TEXT    NOT NULL,
    name        TEXT    NOT NULL DEFAULT '',
    platform    TEXT    NOT NULL DEFAULT '',
    hist_cursor INTEGER NOT NULL DEFAULT 0,
    bm_cursor   INTEGER NOT NULL DEFAULT 0,
    last_seen   INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (user_id, device_id)
);
CREATE INDEX IF NOT EXISTS idx_sync_devices_user ON sync_devices(user_id);

CREATE TABLE IF NOT EXISTS user_prefs (
    user_id INTEGER NOT NULL,
    key     TEXT    NOT NULL,
    value   TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (user_id, key)
);

-- 剪贴板二次密码的暴力破解锁定状态（重启不丢；密码/问题答案哈希本身在网盘 prefs.json）
CREATE TABLE IF NOT EXISTS clipboard_password_lock (
    user_id         INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    failed_attempts INTEGER NOT NULL DEFAULT 0,
    locked_until    INTEGER NOT NULL DEFAULT 0
);

-- 扫码登录（会话迁移）：双令牌设计。
-- qr_id 进二维码（公开、可偷拍）；poll_secret 只存哈希，仅发起端持有，
-- 偷拍二维码者没有 poll_secret 无法窃取会话。
CREATE TABLE IF NOT EXISTS login_qr (
    qr_id         TEXT PRIMARY KEY,
    poll_hash     TEXT    NOT NULL,
    uid           INTEGER NOT NULL DEFAULT 0,
    status        TEXT    NOT NULL DEFAULT 'pending',
    csrf_token    TEXT    NOT NULL DEFAULT '',
    expires_at    INTEGER NOT NULL,
    created_at    INTEGER NOT NULL
);
