package web

// DocPage 是隐私政策 / 服务条款等公开文档页。
// User 为 nil 表示未登录访问（侧栏不显示账号信息）。
type DocPage struct {
	User    *UserView
	Flash   string
	Updated string
}

// UserView 是侧栏底部与页头使用的用户信息。
type UserView struct {
	DisplayName string
	UK          string
	AvatarText  string
	QuotaUsed   string
	QuotaTotal  string
	SyncAgo     string
	SyncError   string
}

// FolderView 是侧栏目录树节点。
type FolderView struct {
	ID       string
	Name     string
	Count    int
	Children []FolderView
	Active   bool
}

// TagView 是侧栏标签。
type TagView struct {
	Name   string
	Count  int
	Active bool
}

// BookmarkView 是列表行。
type BookmarkView struct {
	ID          string
	Title       string
	URL         string
	Host        string
	Description string
	Tags        []string
	TagsCSV     string
	FolderID    string
	FolderPath  string
	CreatedAt   string
	Favorite    bool
	Letter      string
	ColorClass  string
}

// ListPage 是书签列表页数据（模板：list.html）。
type ListPage struct {
	User         UserView
	Folders      []FolderView
	Tags         []TagView
	Bookmarks    []BookmarkView
	Query        string
	FolderID     string
	FolderName   string
	Tag          string
	FavoriteOnly bool
	Total        int
	Page         int
	PageSize     int
	TotalPages   int
	HasPrev      bool
	HasNext      bool
	PrevPage     int
	NextPage     int
	Pages        []int
	View         string
	Empty        bool
	Flash        string
	ActiveNav    string
}

// LoginPage 是登录页数据（模板：login.html）。
type LoginPage struct {
	BaseURL string
	Error   string
}

// QRConfirmPage 是扫码确认页（已登录设备扫二维码后看到）。
type QRConfirmPage struct {
	QRID      string
	CSRFToken string
	Expires   string
	Error     string
	Done      bool
}

// FileView 是网盘文件行。
type FileView struct {
	Path      string
	Name      string
	SizeHuman string
	Modified  string
	IsDir     bool
}

// UploadView 是未完成上传。
type UploadView struct {
	ID          string
	Path        string
	SizeHuman   string
	Percent     int
	DoneCount   int
	TotalBlocks int
}

// FilesPage 是网盘页数据（模板：files.html）。
type FilesPage struct {
	User          UserView
	Files         []FileView
	Uploads       []UploadView
	Dir           string
	Root          string // 本人网盘根目录，前端批量操作时展示/校验用
	Breadcrumb    []FileView
	MaxBytesHuman string
	UsedToday     int
	DailyQuota    int
	ActiveNav     string
	Flash         string
}

// ClipboardView 是剪贴板条目。
type ClipboardView struct {
	ID            string
	Type          string
	Content       string
	FileName      string
	FileSizeHuman string
	CreatedAt     string
	Device        string
	IsText        bool
	IsImage       bool
}

// ClipboardPage 是剪贴板页数据（模板：clipboard.html）。
type ClipboardPage struct {
	User         UserView
	Entries      []ClipboardView
	TextLimit    int
	MaxFileHuman string
	ActiveNav    string
	Flash        string

	// 二次密码门禁（prefs.clipboard_password_enabled）
	PasswordEnabled bool     // 开关是否开启
	Locked          bool     // 开启且未解锁 → 模板渲染门禁页
	LockedUntil     string   // 暴力锁定的人类可读截止时间（未锁定为空）
	Questions       []string // 门禁页展示的固定三个安全问题
}

// ToolView 是自定义工具。
type ToolView struct {
	ID   string
	Name string
	URL  string
	Icon string
}

// ToolsPage 是工具栏页数据（模板：tools.html）。
type ToolsPage struct {
	User      UserView
	Tools     []ToolView
	ActiveNav string
	Flash     string
}

// SyncView 是同步状态展示。
type SyncView struct {
	Revision  int64
	Dirty     bool
	LastSync  string
	LastError string
}

// SettingsPage 是设置页数据（模板：settings.html）。
type SettingsPage struct {
	User            UserView
	Sync            SyncView
	RetentionMonths int
	AllowlistOnly   bool
	MaxBytesHuman   string
	ActiveNav       string
	Flash           string

	// 跨端同步（浏览器历史）区块：由 s.historySettingsView 填充。
	HistorySyncEnabled   bool
	HistoryRetentionDays int
	HistoryCount         int          // 云端历史条数（索引内）
	HistoryNewest        string       // 最近记录时间，已格式化为「x 分钟前」等
	Devices              []DeviceView // 已注册扩展/设备列表

	// 剪贴板二次密码开关（设置页展示，由 clipboardAuthState 填充）
	ClipboardPasswordEnabled bool
}
