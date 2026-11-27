// Package model 定义领域实体。存储层与 HTTP 层共享这些结构，不依赖任何框架。
package model

// User 是本地记录的百度账号身份与 OAuth 凭据（凭据已加密）。
type User struct {
	ID           int64
	BaiduUK      string
	DisplayName  string
	AccessToken  []byte // AES-GCM 密文
	RefreshToken []byte // AES-GCM 密文
	TokenExpires int64  // Unix 秒
	CreatedAt    int64
	LastLoginAt  int64
}

// Folder 是层级目录节点，ParentID 为空表示根级。
type Folder struct {
	ID       string
	ParentID string
	Name     string
	Position int
}

// Bookmark 是书签条目。
type Bookmark struct {
	ID          string
	URL         string
	URLNorm     string
	Title       string
	Description string
	FolderID    string
	Tags        []string
	Favorite    bool
	Status      string
	CreatedAt   int64
	UpdatedAt   int64
}

// Tag 是标签及其引用计数。
type Tag struct {
	ID    string
	Name  string
	Count int
}

// ClipboardEntry 是剪贴板条目：文本或文件引用。
type ClipboardEntry struct {
	ID        string
	Type      string // "text" | "file"
	Content   string
	FileName  string
	FileSize  int64
	Sha256    string // 上传时计算的内容摘要，用于下载后校验未被篡改
	Device    string
	CreatedAt int64
}

// Tool 是用户自定义的工具入口。
type Tool struct {
	ID       string
	Name     string
	URL      string
	Icon     string
	Position int
}

// SyncState 记录某用户的同步状态（本地缓存，权威在网盘）。
type SyncState struct {
	Revision    int64
	Dirty       bool
	DirtyAt     int64 // 每次本地变更自增，用于判断推送期间是否有新改动
	LastSyncAt  int64
	LastError   string
	RemoteSize  int64 // 远端 bookmarks.json 最近一次成功同步时的 size，用于对账跳过下载
	RemoteMtime int64 // 远端 bookmarks.json 最近一次成功同步时的 server_mtime
}

// Upload 是大文件分片上传会话。
type Upload struct {
	ID        string
	Path      string
	Size      int64
	UploadID  string
	BlockList []string
	Done      []int
	State     string
	CreatedAt int64
	UpdatedAt int64
}
