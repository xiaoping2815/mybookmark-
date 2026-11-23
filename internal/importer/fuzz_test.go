package importer_test

import (
	"strings"
	"testing"

	"gitee.com/e7e7e7/mybookmark/internal/importer"
)

// FuzzParseHTML 用随机字节确认解析器不会 panic（结构损坏但可读时返回部分结果）。
// 种子包含真实 Chrome 导出、空串与残缺标签；运行 go test 时种子也会作为普通用例执行。
func FuzzParseHTML(f *testing.F) {
	seeds := []string{
		chromeExport,
		"",
		"<<<>>>",
		`<DL><DT><H3>x</H3><DL><DT><A HREF="https://a.example/">t</A></DL></DL>`,
		`<DL><DT><A HREF="javascript:0">j</A>`,
		"<DL><DT><H3>未闭合<DL><DT><A HREF='https://b.example/'>",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		res, _ := importer.ParseHTML(strings.NewReader(s))
		if res == nil || res.Root == nil {
			t.Fatalf("ParseHTML(%q) 返回 nil 结果", s)
		}
		for _, it := range res.Items {
			if !strings.HasPrefix(it.URL, "http://") && !strings.HasPrefix(it.URL, "https://") {
				t.Fatalf("保留了非 http(s) 链接 %q", it.URL)
			}
		}
	})
}

// FuzzParseJSON 保证任意字节输入都不会让备份解析器 panic（非法输入只返回错误）。
func FuzzParseJSON(f *testing.F) {
	seeds := []string{
		"{}",
		`{"bookmarks":[{"url":"https://a.example/","folder_path":"a/b"}]}`,
		"{",
		"null",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		res, err := importer.ParseJSON(strings.NewReader(s))
		if err != nil {
			if res != nil {
				t.Fatalf("出错时应返回 nil 结果")
			}
			return
		}
		if res == nil || res.Root == nil {
			t.Fatalf("ParseJSON(%q) 返回 nil 结果", s)
		}
	})
}
