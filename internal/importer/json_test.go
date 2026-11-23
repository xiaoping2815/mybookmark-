package importer_test

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"gitee.com/e7e7e7/mybookmark/internal/importer"
)

func TestJSONRoundTrip(t *testing.T) {
	p1, err := importer.ParseHTML(strings.NewReader(chromeExport))
	if err != nil {
		t.Fatalf("解析 HTML 出错: %v", err)
	}

	var j1 bytes.Buffer
	if err := importer.WriteJSON(&j1, p1.Root); err != nil {
		t.Fatalf("WriteJSON 出错: %v", err)
	}
	if !strings.Contains(j1.String(), `"folder_path"`) {
		t.Errorf("JSON 缺少 folder_path 字段: %s", j1.String())
	}
	if !strings.Contains(j1.String(), `"folders"`) {
		t.Errorf("JSON 缺少 folders 字段: %s", j1.String())
	}

	p2, err := importer.ParseJSON(bytes.NewReader(j1.Bytes()))
	if err != nil {
		t.Fatalf("ParseJSON 出错: %v", err)
	}
	if p2.Skipped != 0 {
		t.Errorf("JSON 解析 Skipped = %d, want 0", p2.Skipped)
	}
	if got, want := dumpTree(p2.Root), dumpTree(p1.Root); got != want {
		t.Errorf("JSON 往返树不一致\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if !reflect.DeepEqual(itemMap(p2.Items), itemMap(p1.Items)) {
		t.Errorf("JSON 往返条目不一致")
	}

	var j2 bytes.Buffer
	if err := importer.WriteJSON(&j2, p2.Root); err != nil {
		t.Fatalf("二次 WriteJSON 出错: %v", err)
	}
	if j1.String() != j2.String() {
		t.Errorf("JSON 导出不幂等\n--- j1 ---\n%s\n--- j2 ---\n%s", j1.String(), j2.String())
	}
}

func TestParseJSONTolerant(t *testing.T) {
	data := `{
  "title": "我的备份",
  "folders": ["工作/日报", ["工作", "周报"], "空目录"],
  "bookmarks": [
    {"url": "https://a.example/", "title": "A", "tags": ["x", "y"], "folder_path": "工作/日报", "added_at": 1700000000},
    {"url": "https://b.example/", "title": "B", "folder_path": ["工作", "周报"]},
    {"url": "https://c.example/", "title": "C"},
    {"url": "mailto:x@example.com", "title": "坏链接"},
    {"title": "没有 URL"}
  ]
}`

	res, err := importer.ParseJSON(strings.NewReader(data))
	if err != nil {
		t.Fatalf("ParseJSON 出错: %v", err)
	}
	if res.Root.Name != "我的备份" {
		t.Errorf("Root.Name = %q, want 我的备份", res.Root.Name)
	}
	if got, want := len(res.Items), 3; got != want {
		t.Fatalf("Items 数 = %d, want %d", got, want)
	}
	if got, want := res.Skipped, 2; got != want {
		t.Errorf("Skipped = %d, want %d", got, want)
	}
	if got, want := len(res.Root.Children), 2; got != want {
		t.Fatalf("顶层目录数 = %d, want %d", got, want)
	}
	if res.Root.Children[0].Name != "工作" || res.Root.Children[1].Name != "空目录" {
		t.Errorf("顶层目录顺序错误: %s / %s", res.Root.Children[0].Name, res.Root.Children[1].Name)
	}
	work := findFolder(t, res.Root, "工作")
	if got, want := len(work.Children), 2; got != want {
		t.Errorf("工作子目录数 = %d, want %d", got, want)
	}

	byURL := itemMap(res.Items)
	a, ok := byURL["https://a.example/"]
	if !ok {
		t.Fatal("缺少 A")
	}
	if !reflect.DeepEqual(a.Tags, []string{"x", "y"}) {
		t.Errorf("A Tags = %v", a.Tags)
	}
	if !reflect.DeepEqual(a.Path, []string{"工作", "日报"}) {
		t.Errorf("A Path = %v", a.Path)
	}
	if a.AddedAt != 1700000000 {
		t.Errorf("A AddedAt = %d", a.AddedAt)
	}
	b := byURL["https://b.example/"]
	if !reflect.DeepEqual(b.Path, []string{"工作", "周报"}) {
		t.Errorf("B Path = %v", b.Path)
	}
	c := byURL["https://c.example/"]
	if c.Path != nil {
		t.Errorf("C Path = %v, want nil", c.Path)
	}
}

func TestParseJSONInvalid(t *testing.T) {
	inputs := []string{
		`{`,
		`[1,2]`,
		`"str"`,
		`{"bookmarks":[{"url":123}]}`,
		`{"folders":[{"x":1}]}`,
	}
	for _, in := range inputs {
		res, err := importer.ParseJSON(strings.NewReader(in))
		if err == nil {
			t.Errorf("输入 %q 应返回错误，got res=%#v", in, res)
		}
	}
}

func TestJSONEmpty(t *testing.T) {
	res, err := importer.ParseJSON(strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("空 JSON 出错: %v", err)
	}
	if res.Root == nil || len(res.Items) != 0 || res.Skipped != 0 {
		t.Errorf("空 JSON 结果异常: %#v", res)
	}

	var buf bytes.Buffer
	if err := importer.WriteJSON(&buf, nil); err != nil {
		t.Fatalf("WriteJSON(nil) 出错: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, `"folders": []`) {
		t.Errorf("空备份缺少空 folders 数组: %s", out)
	}
	if !strings.Contains(out, `"bookmarks": []`) {
		t.Errorf("空备份缺少空 bookmarks 数组: %s", out)
	}
	if _, err := importer.ParseJSON(strings.NewReader(out)); err != nil {
		t.Errorf("空备份无法回读: %v", err)
	}
}

type failingWriter struct {
	err error
}

func (w failingWriter) Write(p []byte) (int, error) {
	return 0, w.err
}

func TestWriteErrors(t *testing.T) {
	boom := errors.New("boom")
	root := &importer.FolderNode{
		Children: []*importer.FolderNode{{Name: "x"}},
	}
	if err := importer.WriteNetscape(failingWriter{err: boom}, root); err == nil {
		t.Error("WriteNetscape 应返回写入错误")
	}
	if err := importer.WriteJSON(failingWriter{err: boom}, root); err == nil {
		t.Error("WriteJSON 应返回写入错误")
	}
	if err := importer.WriteNetscape(nil, root); err == nil {
		t.Error("WriteNetscape(nil writer) 应返回错误")
	}
	if err := importer.WriteJSON(nil, root); err == nil {
		t.Error("WriteJSON(nil writer) 应返回错误")
	}
}
