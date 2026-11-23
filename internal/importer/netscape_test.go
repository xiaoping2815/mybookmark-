package importer_test

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"gitee.com/e7e7e7/mybookmark/internal/importer"
)

// emptyDoc 是空目录树导出后的完整字节。
const emptyDoc = `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<!-- This is an automatically generated file.
     It will be read and overwritten.
     DO NOT EDIT! -->
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>Bookmarks</TITLE>
<H1>Bookmarks</H1>
<DL><p>
</DL><p>
`

func TestParseHTMLVariants(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantItems   []importer.Item
		wantSkipped int
	}{
		{
			name:  "小写标签与无引号属性",
			input: `<html><body><dl><dt><h3>小写</h3><dl><dt><a href=https://lower.example/ add_date=1700000000 tags="a, b">L</a></dl></dl></body></html>`,
			wantItems: []importer.Item{
				{URL: "https://lower.example/", Title: "L", AddedAt: 1700000000,
					Tags: []string{"a", "b"}, Path: []string{"小写"}},
			},
		},
		{
			name:  "毫秒级 ADD_DATE 折算成秒",
			input: `<DL><DT><A HREF="https://ms.example/" ADD_DATE="1700000600123">MS</A></DL>`,
			wantItems: []importer.Item{
				{URL: "https://ms.example/", Title: "MS", AddedAt: 1700000600},
			},
		},
		{
			name:  "非 http(s) 链接全部跳过",
			input: `<DL><DT><A HREF="ftp://x/">F</A><DT><A HREF="foo/bar">R</A><DT><A HREF="">E</A><DT><A>N</A><DT><A HREF="https://ok.example/">OK</A></DL>`,
			wantItems: []importer.Item{
				{URL: "https://ok.example/", Title: "OK"},
			},
			wantSkipped: 4,
		},
		{
			name:  "非法 ADD_DATE 归零",
			input: `<DL><DT><A HREF="https://g.example/" ADD_DATE="abc">G</A></DL>`,
			wantItems: []importer.Item{
				{URL: "https://g.example/", Title: "G"},
			},
		},
		{
			name:  "大写协议接受且 URL 原样保留",
			input: `<DL><DT><A HREF="HTTP://Upper.Example/">U</A></DL>`,
			wantItems: []importer.Item{
				{URL: "HTTP://Upper.Example/", Title: "U"},
			},
		},
		{
			name:  "没有 DL 的裸书签",
			input: `<A HREF="https://flat.example/">Flat</A>`,
			wantItems: []importer.Item{
				{URL: "https://flat.example/", Title: "Flat"},
			},
		},
		{
			name:  "标题去空白",
			input: `<DL><DT><A HREF="https://ws.example/">  空白标题  </A></DL>`,
			wantItems: []importer.Item{
				{URL: "https://ws.example/", Title: "空白标题"},
			},
		},
		{
			name:  "自闭合 A 得到空标题",
			input: `<DL><DT><A HREF="https://self.example/" /></DL>`,
			wantItems: []importer.Item{
				{URL: "https://self.example/"},
			},
		},
		{
			name:  "TAGS 实体解码",
			input: `<DL><DT><A HREF="https://tags.example/" TAGS="x&amp;y,z">T</A></DL>`,
			wantItems: []importer.Item{
				{URL: "https://tags.example/", Title: "T", Tags: []string{"x&y", "z"}},
			},
		},
		{
			name:  "目录名实体解码",
			input: `<DL><DT><H3>A&amp;B</H3><DL><DT><A HREF="https://h.example/">H</A></DL></DL>`,
			wantItems: []importer.Item{
				{URL: "https://h.example/", Title: "H", Path: []string{"A&B"}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := importer.ParseHTML(strings.NewReader(tc.input))
			if err != nil {
				t.Fatalf("ParseHTML 出错: %v", err)
			}
			if !reflect.DeepEqual(res.Items, tc.wantItems) {
				t.Errorf("Items = %#v, want %#v", res.Items, tc.wantItems)
			}
			if res.Skipped != tc.wantSkipped {
				t.Errorf("Skipped = %d, want %d", res.Skipped, tc.wantSkipped)
			}
		})
	}
}

func TestWriteNetscape(t *testing.T) {
	root := &importer.FolderNode{
		Children: []*importer.FolderNode{{
			Name: `A&B "C"`,
			Bookmarks: []importer.Item{{
				URL:     "https://x.example/?a=1&b=2",
				Title:   `T <b> & "q"`,
				AddedAt: 1700000000,
				Tags:    []string{"x", "y"},
			}},
		}},
	}
	var buf bytes.Buffer
	if err := importer.WriteNetscape(&buf, root); err != nil {
		t.Fatalf("WriteNetscape 出错: %v", err)
	}
	want := `<!DOCTYPE NETSCAPE-Bookmark-file-1>
<!-- This is an automatically generated file.
     It will be read and overwritten.
     DO NOT EDIT! -->
<META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=UTF-8">
<TITLE>Bookmarks</TITLE>
<H1>Bookmarks</H1>
<DL><p>
    <DT><H3 ADD_DATE="1700000000" LAST_MODIFIED="1700000000">A&amp;B &#34;C&#34;</H3>
    <DL><p>
        <DT><A HREF="https://x.example/?a=1&amp;b=2" ADD_DATE="1700000000" TAGS="x,y">T &lt;b&gt; &amp; &#34;q&#34;</A>
    </DL><p>
</DL><p>
`
	if got := buf.String(); got != want {
		t.Errorf("输出不一致\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestWriteNetscapeEmptyAndTitle(t *testing.T) {
	var buf bytes.Buffer
	if err := importer.WriteNetscape(&buf, nil); err != nil {
		t.Fatalf("WriteNetscape(nil) 出错: %v", err)
	}
	if got := buf.String(); got != emptyDoc {
		t.Errorf("空树输出不一致\n--- got ---\n%s\n--- want ---\n%s", got, emptyDoc)
	}

	buf.Reset()
	root := &importer.FolderNode{Name: "自定义 & 标题"}
	if err := importer.WriteNetscape(&buf, root); err != nil {
		t.Fatalf("WriteNetscape 出错: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "<TITLE>自定义 &amp; 标题</TITLE>") {
		t.Errorf("TITLE 未转义或缺失: %s", out)
	}
	if !strings.Contains(out, "<H1>自定义 &amp; 标题</H1>") {
		t.Errorf("H1 未转义或缺失: %s", out)
	}
	if strings.Contains(out, "<H3") {
		t.Errorf("根节点 Name 不应写成目录: %s", out)
	}
}

func TestRoundTripHTML(t *testing.T) {
	p1, err := importer.ParseHTML(strings.NewReader(chromeExport))
	if err != nil {
		t.Fatalf("首次解析出错: %v", err)
	}

	var w1 bytes.Buffer
	if err := importer.WriteNetscape(&w1, p1.Root); err != nil {
		t.Fatalf("导出出错: %v", err)
	}
	p2, err := importer.ParseHTML(bytes.NewReader(w1.Bytes()))
	if err != nil {
		t.Fatalf("二次解析出错: %v", err)
	}

	if p2.Skipped != 0 {
		t.Errorf("二次解析 Skipped = %d, want 0（非法链接已在导出前丢弃）", p2.Skipped)
	}
	if len(p2.Items) != len(p1.Items) {
		t.Fatalf("条目数 = %d, want %d", len(p2.Items), len(p1.Items))
	}
	if got, want := dumpTree(p2.Root), dumpTree(p1.Root); got != want {
		t.Errorf("目录树/条目不一致\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if !reflect.DeepEqual(itemMap(p2.Items), itemMap(p1.Items)) {
		t.Errorf("扁平条目不一致")
	}

	var w2 bytes.Buffer
	if err := importer.WriteNetscape(&w2, p2.Root); err != nil {
		t.Fatalf("二次导出出错: %v", err)
	}
	if w1.String() != w2.String() {
		t.Errorf("导出不幂等：两次导出字节不同")
	}
}
