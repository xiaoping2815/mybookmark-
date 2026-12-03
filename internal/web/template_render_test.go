package web

import (
	"html/template"
	"strings"
	"testing"
)

// 验证剪贴板页模板在「未开启密码 / 加锁 / 已解锁」三态都能解析渲染。
func TestTemplateClipboardSecurityRender(t *testing.T) {
	tmpl := template.Must(template.New("clipboard").Funcs(template.FuncMap{
		"clipPreview": func(v string) string { return v },
	}).ParseGlob("../../web/templates/clipboard.html"))
	type data struct {
		TextLimit       int
		MaxFileHuman    string
		Entries         []any
		PasswordEnabled bool
		Locked          bool
		LockedUntil     string
		Questions       []string
	}
	cases := []struct {
		name string
		d    data
		want string // 期望出现的关键内容；空串表示不应出现门禁
	}{
		{"未开启密码", data{TextLimit: 100, MaxFileHuman: "20MB"}, ""},
		{"加锁", data{TextLimit: 100, MaxFileHuman: "20MB", PasswordEnabled: true, Locked: true, LockedUntil: "12:00", Questions: []string{"问题1", "问题2", "问题3"}}, "剪贴板已加锁"},
		{"已解锁", data{TextLimit: 100, MaxFileHuman: "20MB", PasswordEnabled: true, Locked: false}, ""},
	}
	for _, c := range cases {
		var b strings.Builder
		if err := tmpl.ExecuteTemplate(&b, "content", c.d); err != nil {
			t.Fatalf("%s 渲染失败: %v", c.name, err)
		}
		if c.want == "" && strings.Contains(b.String(), `<section class="card panel pwd-gate">`) {
			t.Fatalf("%s 不应渲染门禁", c.name)
		}
		if c.want != "" && !strings.Contains(b.String(), c.want) {
			t.Fatalf("%s 应包含 %q", c.name, c.want)
		}
		if c.d.PasswordEnabled && c.d.Locked && !strings.Contains(b.String(), "忘记密码？") {
			t.Fatalf("加锁态应渲染忘记密码入口")
		}
	}
}
