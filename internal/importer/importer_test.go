package importer_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"gitee.com/e7e7e7/mybookmark/internal/importer"
)

// chromeExport 是一段贴近真实 Chrome「导出书签」的文件：顶层两个目录、
// 三层嵌套、中文目录名、HTML 实体（&amp; / &quot;）、TAGS 属性、ICON 的
// base64（含逗号）、<DD> 描述、非法协议链接（javascript: / place:）。
const chromeExport = `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<!-- This is an automatically generated file.
     It will be read and overwritten.
     DO NOT EDIT! -->
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>Bookmarks</TITLE>
<H1>Bookmarks</H1>
<DL><p>
    <DT><H3 ADD_DATE="1700000000" LAST_MODIFIED="1700000100" PERSONAL_TOOLBAR_FOLDER="true">书签栏</H3>
    <DL><p>
        <DT><A HREF="https://go.dev/" ADD_DATE="1700000200" ICON="data:image/png;base64,iVBORw0KGgo=">Go 语言 &amp; 文档</A>
        <DT><H3 ADD_DATE="1700000300" LAST_MODIFIED="1700000400">技术</H3>
        <DL><p>
            <DT><H3 ADD_DATE="1700000500">数据库</H3>
            <DL><p>
                <DT><A HREF="https://sqlite.org/" ADD_DATE="1700000600" TAGS="db,sqlite, 本地">SQLite &quot;Home&quot;</A>
                <DD>SQLite 官网
                <DT><A HREF="javascript:alert(1)" ADD_DATE="1700000700">恶意脚本</A>
                <DT><A HREF="place:sort=8&amp;maxResults=10" ADD_DATE="1700000800">Firefox 查询</A>
            </DL><p>
            <DT><A HREF="https://example.com/a?b=1&amp;c=2" ADD_DATE="1700000900">Example &amp; Test</A>
        </DL><p>
        <DT><A HREF="https://firefox.example/" ADD_DATE="1700001000" TAGS="firefox">Firefox 收藏</A>
    </DL><p>
    <DT><H3 ADD_DATE="1700001100" LAST_MODIFIED="1700001200">其他书签</H3>
    <DL><p>
        <DT><A HREF="https://root.example/" ADD_DATE="1700001300">根级书签</A>
        <DT><A HREF="https://noadd.example/">没有时间戳</A>
    </DL><p>
    <DT><A HREF="https://toplevel.example/" ADD_DATE="1700001400">顶层散落书签</A>
</DL><p>
`

func itemMap(items []importer.Item) map[string]importer.Item {
	m := make(map[string]importer.Item, len(items))
	for _, it := range items {
		m[it.URL] = it
	}
	return m
}

func findFolder(t *testing.T, root *importer.FolderNode, names ...string) *importer.FolderNode {
	t.Helper()
	cur := root
	for _, name := range names {
		var next *importer.FolderNode
		for _, c := range cur.Children {
			if c.Name == name {
				next = c
				break
			}
		}
		if next == nil {
			t.Fatalf("目录 %v 不存在", names)
		}
		cur = next
	}
	return cur
}

// dumpTree 生成目录树的可比较快照（含标签/时间戳，路径由树结构决定）。
func dumpTree(root *importer.FolderNode) string {
	var b strings.Builder
	var walk func(*importer.FolderNode, int)
	walk = func(n *importer.FolderNode, depth int) {
		pad := strings.Repeat("  ", depth)
		fmt.Fprintln(&b, fmt.Sprintf("%s[D] %s", pad, n.Name))
		for _, it := range n.Bookmarks {
			fmt.Fprintln(&b, fmt.Sprintf("%s  [B] %s|%s|%d|%s", pad,
				it.URL, it.Title, it.AddedAt, strings.Join(it.Tags, ",")))
		}
		for _, c := range n.Children {
			walk(c, depth+1)
		}
	}
	walk(root, 0)
	return b.String()
}

func folderURLs(n *importer.FolderNode) []string {
	out := make([]string, 0, len(n.Bookmarks))
	for _, it := range n.Bookmarks {
		out = append(out, it.URL)
	}
	return out
}

func TestParseHTMLChromeExport(t *testing.T) {
	res, err := importer.ParseHTML(strings.NewReader(chromeExport))
	if err != nil {
		t.Fatalf("ParseHTML 出错: %v", err)
	}
	if res.Root == nil {
		t.Fatal("Root 为 nil")
	}
	if got, want := len(res.Items), 7; got != want {
		t.Fatalf("Items 数 = %d, want %d", got, want)
	}
	if got, want := res.Skipped, 2; got != want {
		t.Errorf("Skipped = %d, want %d", got, want)
	}

	byURL := itemMap(res.Items)
	check := func(url, title string, added int64, tags, path []string) {
		t.Helper()
		it, ok := byURL[url]
		if !ok {
			t.Fatalf("缺少书签 %s", url)
		}
		if it.Title != title {
			t.Errorf("%s 标题 = %q, want %q", url, it.Title, title)
		}
		if it.AddedAt != added {
			t.Errorf("%s AddedAt = %d, want %d", url, it.AddedAt, added)
		}
		if !reflect.DeepEqual(it.Tags, tags) {
			t.Errorf("%s Tags = %#v, want %#v", url, it.Tags, tags)
		}
		if !reflect.DeepEqual(it.Path, path) {
			t.Errorf("%s Path = %#v, want %#v", url, it.Path, path)
		}
	}
	check("https://go.dev/", `Go 语言 & 文档`, 1700000200, nil, []string{"书签栏"})
	check("https://sqlite.org/", `SQLite "Home"`, 1700000600,
		[]string{"db", "sqlite", "本地"}, []string{"书签栏", "技术", "数据库"})
	check("https://example.com/a?b=1&c=2", "Example & Test", 1700000900,
		nil, []string{"书签栏", "技术"})
	check("https://firefox.example/", "Firefox 收藏", 1700001000,
		[]string{"firefox"}, []string{"书签栏"})
	check("https://root.example/", "根级书签", 1700001300, nil, []string{"其他书签"})
	check("https://noadd.example/", "没有时间戳", 0, nil, []string{"其他书签"})
	check("https://toplevel.example/", "顶层散落书签", 1700001400, nil, nil)

	// 目录结构：书签栏 -> 技术 -> 数据库；与其他书签平级；根级有一个散落书签。
	bar := findFolder(t, res.Root, "书签栏")
	tech := findFolder(t, res.Root, "书签栏", "技术")
	db := findFolder(t, res.Root, "书签栏", "技术", "数据库")
	other := findFolder(t, res.Root, "其他书签")

	if got, want := folderURLs(bar), []string{"https://go.dev/", "https://firefox.example/"}; !reflect.DeepEqual(got, want) {
		t.Errorf("书签栏书签 = %v, want %v", got, want)
	}
	if got, want := folderURLs(tech), []string{"https://example.com/a?b=1&c=2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("技术书签 = %v, want %v", got, want)
	}
	if got, want := folderURLs(db), []string{"https://sqlite.org/"}; !reflect.DeepEqual(got, want) {
		t.Errorf("数据库书签 = %v, want %v", got, want)
	}
	if got, want := folderURLs(other), []string{"https://root.example/", "https://noadd.example/"}; !reflect.DeepEqual(got, want) {
		t.Errorf("其他书签 = %v, want %v", got, want)
	}
	if got, want := folderURLs(res.Root), []string{"https://toplevel.example/"}; !reflect.DeepEqual(got, want) {
		t.Errorf("根级书签 = %v, want %v", got, want)
	}
	if got, want := len(res.Root.Children), 2; got != want {
		t.Errorf("顶层目录数 = %d, want %d", got, want)
	}
}

func TestParseHTMLOrphanFolder(t *testing.T) {
	// H3 后面没有 DL：目录仍要保留（挂到当前目录下），书签归当前目录。
	res, err := importer.ParseHTML(strings.NewReader(
		`<DL><DT><H3>孤立目录</H3><DT><A HREF="https://orphan.example/">O</A></DL>`))
	if err != nil {
		t.Fatalf("ParseHTML 出错: %v", err)
	}
	folder := findFolder(t, res.Root, "孤立目录")
	if len(folder.Bookmarks) != 0 {
		t.Errorf("孤立目录下不应有书签，got %d", len(folder.Bookmarks))
	}
	if len(res.Items) != 1 || res.Items[0].Path != nil {
		t.Errorf("书签应归根级，Items = %#v", res.Items)
	}
}

func TestParseHTMLMalformed(t *testing.T) {
	inputs := []string{
		"",
		"<html><body>hello",
		"<<<>>>",
		"<DL><DT><H3>未闭合",
		`<DL><DT><A HREF="https://open.example/`,
		"%%%%(((({{{",
		"<DT><H3></H3><DL></DL>",
		"<DL><p></DL><p><DL><p></DL><p>",
	}
	for _, in := range inputs {
		res, err := importer.ParseHTML(strings.NewReader(in))
		if err != nil {
			t.Errorf("输入 %q 返回错误: %v", in, err)
		}
		if res == nil || res.Root == nil {
			t.Fatalf("输入 %q 返回 nil Root", in)
		}
	}
}

func TestMerge(t *testing.T) {
	existing := map[string]struct{}{
		"https://a.example/": {},
		"https://b.example/": {},
	}
	items := []importer.Item{
		{URL: "https://a.example/", Title: "a1"},
		{URL: "https://c.example/", Title: "c"},
		{URL: "https://a.example/", Title: "a2"},
		{URL: "https://d.example/", Title: "d"},
	}

	tests := []struct {
		name        string
		existing    map[string]struct{}
		items       []importer.Item
		strategy    importer.DuplicateStrategy
		wantURLs    []string
		wantSkipped int
		wantOver    int
	}{
		{
			name: "Skip 跳过重复且同批重复也算", existing: existing, items: items,
			strategy: importer.Skip, wantURLs: []string{"https://c.example/", "https://d.example/"},
			wantSkipped: 2,
		},
		{
			name: "Overwrite 保留重复并计数", existing: existing, items: items,
			strategy: importer.Overwrite,
			wantURLs: []string{"https://a.example/", "https://c.example/", "https://a.example/", "https://d.example/"},
			wantOver: 2,
		},
		{
			name: "KeepBoth 全量保留", existing: existing, items: items,
			strategy: importer.KeepBoth,
			wantURLs: []string{"https://a.example/", "https://c.example/", "https://a.example/", "https://d.example/"},
		},
		{
			name: "空 items", existing: existing, items: nil, strategy: importer.Skip,
			wantURLs: nil,
		},
		{
			name: "空 existing 全部保留", existing: nil,
			items:    []importer.Item{{URL: "https://x.example/"}, {URL: "https://y.example/"}},
			strategy: importer.Skip, wantURLs: []string{"https://x.example/", "https://y.example/"},
		},
		{
			name: "未知策略按 KeepBoth 处理", existing: existing, items: items,
			strategy: importer.DuplicateStrategy(42),
			wantURLs: []string{"https://a.example/", "https://c.example/", "https://a.example/", "https://d.example/"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			keep, skipped, overwritten := importer.Merge(tc.existing, tc.items, tc.strategy)
			var gotURLs []string
			for _, it := range keep {
				gotURLs = append(gotURLs, it.URL)
			}
			if !reflect.DeepEqual(gotURLs, tc.wantURLs) {
				t.Errorf("keep URLs = %v, want %v", gotURLs, tc.wantURLs)
			}
			if skipped != tc.wantSkipped {
				t.Errorf("skipped = %d, want %d", skipped, tc.wantSkipped)
			}
			if overwritten != tc.wantOver {
				t.Errorf("overwritten = %d, want %d", overwritten, tc.wantOver)
			}
		})
	}
}
