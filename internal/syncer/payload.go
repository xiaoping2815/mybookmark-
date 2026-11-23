package syncer

import "gitee.com/e7e7e7/mybookmark/internal/normalizer"

type folderDTO struct {
	ID       string `json:"id"`
	ParentID string `json:"parent_id,omitempty"`
	Name     string `json:"name"`
	Position int    `json:"position"`
}

type bookmarkDTO struct {
	ID          string   `json:"id"`
	URL         string   `json:"url"`
	URLNorm     string   `json:"url_norm,omitempty"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	FolderID    string   `json:"folder_id,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Favorite    bool     `json:"favorite,omitempty"`
	CreatedAt   int64    `json:"created_at"`
	UpdatedAt   int64    `json:"updated_at"`
}

type bookmarksPayload struct {
	Version   int           `json:"version"`
	Revision  int64         `json:"revision"`
	UpdatedAt int64         `json:"updated_at"`
	Folders   []folderDTO   `json:"folders"`
	Bookmarks []bookmarkDTO `json:"bookmarks"`
}

type toolDTO struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Icon     string `json:"icon,omitempty"`
	Position int    `json:"position"`
}

type toolsPayload struct {
	Version   int       `json:"version"`
	UpdatedAt int64     `json:"updated_at"`
	Tools     []toolDTO `json:"tools"`
}

type clipboardDTO struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Content   string `json:"content,omitempty"`
	FileName  string `json:"file_name,omitempty"`
	FileSize  int64  `json:"file_size,omitempty"`
	Sha256    string `json:"sha256,omitempty"`
	Device    string `json:"device,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

type clipboardPayload struct {
	Version   int            `json:"version"`
	UpdatedAt int64          `json:"updated_at"`
	Entries   []clipboardDTO `json:"entries"`
}

func normalizeURL(raw string) (string, error) { return normalizer.Normalize(raw) }
