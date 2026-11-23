package importer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// 自家备份 JSON（v1）是一个「扁平书签 + 目录路径」的简化格式：
//
//	{
//	  "version": 1,
//	  "title": "Bookmarks",
//	  "folders": [["书签栏"], ["书签栏", "技术"]],
//	  "bookmarks": [
//	    {"url": "https://go.dev/", "title": "Go", "tags": ["lang"],
//	     "folder_path": ["书签栏", "技术"], "added_at": 1700000000}
//	  ]
//	}
//
// 约定：
//   - title 可选，对应 Root.Name；缺省时 Root.Name 为空。
//   - folders 可选，显式列出目录（含空目录），父目录可以省略——解析时按需补建。
//     folders 的元素与 bookmarks 的 folder_path 既接受字符串数组，也接受用 "/"
//     分隔的路径字符串（便于手写）；folder_path 缺省表示根级书签。
//   - tags 缺省为 nil，added_at 缺省为 0。
//
// ParseJSON 与 WriteJSON 互逆：WriteJSON 输出的一定能被 ParseJSON 还原成同一
// 棵树（目录顺序、书签顺序、标签、时间戳都保留）。与 HTML 解析一致，非 http/https
// 的 URL 会被跳过并计入 Result.Skipped。
const jsonBackupVersion = 1

type jsonExport struct {
	Version   int            `json:"version"`
	Title     string         `json:"title,omitempty"`
	Folders   []jsonPath     `json:"folders"`
	Bookmarks []jsonBookmark `json:"bookmarks"`
}

type jsonBookmark struct {
	URL        string   `json:"url"`
	Title      string   `json:"title"`
	Tags       []string `json:"tags,omitempty"`
	FolderPath jsonPath `json:"folder_path,omitempty"`
	AddedAt    int64    `json:"added_at,omitempty"`
}

// jsonPath 是目录路径。为了兼容手写备份，字符串 "a/b" 与 ["a","b"] 都接受；
// 序列化时始终写成字符串数组，避免目录名里含 "/" 时产生歧义。
type jsonPath []string

func (p *jsonPath) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*p = nil
		return nil
	}
	switch b[0] {
	case '[':
		var segs []string
		if err := json.Unmarshal(b, &segs); err != nil {
			return fmt.Errorf("importer: folder_path 必须是字符串数组: %w", err)
		}
		*p = cleanSegments(segs)
		return nil
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return fmt.Errorf("importer: folder_path 必须是字符串: %w", err)
		}
		*p = cleanSegments(strings.Split(s, "/"))
		return nil
	}
	return fmt.Errorf("importer: folder_path 必须是字符串或字符串数组，实际为 %s", truncateBytes(b))
}

func truncateBytes(b []byte) string {
	const max = 24
	if len(b) > max {
		return string(b[:max]) + "…"
	}
	return string(b)
}

// cleanSegments 去掉空白段与空段；全空时返回 nil。
func cleanSegments(segs []string) []string {
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParseJSON 解析自家备份 JSON，返回与 ParseHTML 相同的目录树 + 扁平条目。
// 空 reader 或 nil 返回空结果（Root 非 nil）；JSON 语法错误或字段类型不符返回错误。
func ParseJSON(r io.Reader) (*Result, error) {
	res := &Result{Root: &FolderNode{}}
	if r == nil {
		return res, nil
	}

	var doc jsonExport
	if err := json.NewDecoder(r).Decode(&doc); err != nil {
		return nil, fmt.Errorf("importer: 解析 JSON 备份: %w", err)
	}
	res.Root.Name = strings.TrimSpace(doc.Title)

	// children 用父节点索引，避免用「特殊字符拼路径」当 key（目录名可能含任意字符）。
	children := make(map[*FolderNode]map[string]*FolderNode)
	folderFor := func(segs []string) *FolderNode {
		cur := res.Root
		for _, seg := range segs {
			byName := children[cur]
			if byName == nil {
				byName = make(map[string]*FolderNode)
				children[cur] = byName
			}
			if n, ok := byName[seg]; ok {
				cur = n
				continue
			}
			n := &FolderNode{Name: seg}
			cur.Children = append(cur.Children, n)
			byName[seg] = n
			cur = n
		}
		return cur
	}

	for _, f := range doc.Folders {
		folderFor(f)
	}

	for _, b := range doc.Bookmarks {
		link, ok := normalizeLink(b.URL)
		if !ok {
			res.Skipped++
			continue
		}
		path := cleanSegments(b.FolderPath)
		it := Item{
			URL:     link,
			Title:   strings.TrimSpace(b.Title),
			AddedAt: normalizeAddedAt(b.AddedAt),
			Tags:    cleanTags(b.Tags),
			Path:    path,
		}
		parent := folderFor(path)
		parent.Bookmarks = append(parent.Bookmarks, it)
		res.Items = append(res.Items, it)
	}
	return res, nil
}

// WriteJSON 把目录树写成自家备份 JSON（带缩进，便于人读与 diff）。
// root 为 nil 时输出空备份；标题中的 HTML 特殊字符不做转义（JSON 不需要）。
// 目录以先序遍历写进 folders，书签按树内顺序写进 bookmarks，因此
// ParseJSON(WriteJSON(root)) 与原树结构一致。
func WriteJSON(w io.Writer, root *FolderNode) error {
	if w == nil {
		return errors.New("importer: WriteJSON 的 writer 为 nil")
	}
	if root == nil {
		root = &FolderNode{}
	}

	doc := jsonExport{
		Version:   jsonBackupVersion,
		Title:     strings.TrimSpace(root.Name),
		Folders:   []jsonPath{},
		Bookmarks: []jsonBookmark{},
	}

	var walk func(n *FolderNode, path []string)
	walk = func(n *FolderNode, path []string) {
		if len(path) > 0 {
			doc.Folders = append(doc.Folders, jsonPath(append([]string(nil), path...)))
		}
		for _, it := range n.Bookmarks {
			doc.Bookmarks = append(doc.Bookmarks, jsonBookmark{
				URL:        it.URL,
				Title:      it.Title,
				Tags:       cleanTags(it.Tags),
				FolderPath: jsonPath(append([]string(nil), path...)),
				AddedAt:    it.AddedAt,
			})
		}
		for _, c := range n.Children {
			walk(c, append(path, c.Name))
		}
	}
	walk(root, nil)

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("importer: 生成 JSON 备份: %w", err)
	}
	return nil
}
