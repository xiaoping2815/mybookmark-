// Package importer 解析与生成 Netscape 书签 HTML（Chrome / Firefox / Edge 通用），
// 并提供自家简化 JSON 备份格式与重复条目合并策略。
//
// 编码约定：输入一律按 UTF-8 解析，不做 GBK 自动探测。GBK 编码的旧书签文件需由
// 调用方先转码为 UTF-8，否则中文会变成替换字符（这是有意为之：探测编码既不可靠，
// 也会让解析结果依赖启发式）。
//
// 解析基于 golang.org/x/net/html 的 Tokenizer 状态机，对缺失闭合标签、标签大小写
// 混用、多余的 <p>/<DD>、自闭合 <A/> 等脏数据保持容错；任何输入都不会 panic。
package importer

import (
	"bufio"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"strconv"
	"strings"

	xhtml "golang.org/x/net/html"
)

// FolderNode 是书签目录树节点。
//
// ParseHTML 返回的根节点是虚拟根：Root.Name 为空（ParseJSON 会取备份里的 title），
// Root.Children 是顶层目录，Root.Bookmarks 是散落在根级的书签。导出时根节点的
// Name 只用作 HTML 文档标题，不写成目录，因此反复导入导出不会多出套娃层级。
type FolderNode struct {
	Name      string
	Children  []*FolderNode
	Bookmarks []Item
}

// Item 是单条书签。
type Item struct {
	URL     string
	Title   string
	AddedAt int64    // ADD_DATE，Unix 秒；缺失或非法为 0
	Tags    []string // 来自 TAGS 属性，逗号分隔，保留顺序并去重；无标签为 nil
	Path    []string // 从根（不含虚拟根）到所属目录的目录名；根级书签为 nil
}

// Result 是一次解析的结果。
type Result struct {
	Root  *FolderNode
	Items []Item // 按文档顺序扁平化，便于逐条写库

	// Skipped 记录被跳过的 <A> 数量：HREF 缺失、URL 无法解析，或协议不是
	// http/https（javascript:、place:、chrome:、file:、mailto:、相对路径等）。
	// 该字段是对固定 API 的附加信息，不改变 Root/Items 的语义。
	Skipped int
}

// maxTokenBuf 限制 tokenizer 单标签的缓冲上限，避免畸形/超大属性（如内嵌
// base64 ICON）把内存吃满。10MB 对正常的 Chrome/Firefox 导出绰绰有余。
const maxTokenBuf = 10 << 20

// ParseHTML 解析 Netscape 书签 HTML。
//
// 支持的形态（Chrome / Firefox / Edge 导出）：
//
//	<DL><p>
//	    <DT><H3>目录名</H3>
//	    <DL><p>
//	        <DT><A HREF="https://..." ADD_DATE="1700000000" TAGS="a,b">标题</A>
//	        <DD>描述（忽略）
//	    </DL><p>
//	</DL><p>
//
// 空目录、没有 <DL> 的裸 <A>、跨多层的 <DL> 都能解析；目录名与标题里的 HTML
// 实体（&amp;、&quot;、&#39; 等）由 tokenizer 解码。返回的 Root 永不为 nil。
//
// 只有 http/https 链接会被保留：其它协议（包括 Firefox 的 place:、Chrome 的
// chrome://）视为非法链接跳过，计数见 Result.Skipped。读取失败时返回已解析的
// 部分结果和错误；结构损坏但可读的 HTML 不视为错误。
func ParseHTML(r io.Reader) (*Result, error) {
	p := &parser{res: &Result{Root: &FolderNode{}}}
	p.folders = []*FolderNode{p.res.Root}
	if r == nil {
		return p.res, nil
	}

	z := xhtml.NewTokenizer(r)
	z.SetMaxBuf(maxTokenBuf)
	for {
		switch tt := z.Next(); tt {
		case xhtml.ErrorToken:
			p.finishItem()
			p.finishH3()
			p.flushPending()
			if err := z.Err(); err != nil && !errors.Is(err, io.EOF) {
				return p.res, fmt.Errorf("importer: 读取 HTML: %w", err)
			}
			return p.res, nil

		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			var attrs map[string]string
			if hasAttr {
				attrs = make(map[string]string, 4)
				for {
					k, v, more := z.TagAttr()
					if k == nil {
						break
					}
					attrs[string(k)] = string(v)
					if !more {
						break
					}
				}
			}
			p.start(string(name), attrs)
			if tt == xhtml.SelfClosingTagToken {
				p.end(string(name))
				if string(name) == "h3" {
					p.flushPending()
				}
			}

		case xhtml.EndTagToken:
			name, _ := z.TagName()
			p.end(string(name))

		case xhtml.TextToken:
			p.text(string(z.Text()))
		}
	}
}

// parser 是 Netscape HTML 的逐标签状态机。
type parser struct {
	res *Result

	// folders 是真实目录链，[0] 恒为虚拟根；没有 H3 的包裹 <DL> 不进这个栈。
	folders []*FolderNode
	// dlOpened 记录每个已打开 <DL> 是否引入了新目录，用于按层级正确回退。
	dlOpened []bool
	// pending 是已经读到 <H3>、尚未遇到其 <DL> 的目录节点。
	pending *FolderNode

	h3Open bool
	h3Text strings.Builder

	itemOpen bool
	item     *Item
	itemText strings.Builder
}

// current 返回当前目录（最后一个已打开的 DL 对应的节点）。
func (p *parser) current() *FolderNode {
	return p.folders[len(p.folders)-1]
}

func (p *parser) text(s string) {
	if p.h3Open {
		p.h3Text.WriteString(s)
	}
	if p.itemOpen {
		p.itemText.WriteString(s)
	}
}

func (p *parser) start(tag string, attrs map[string]string) {
	switch tag {
	case "h3":
		// 连续的 H3（前一个没有 DL）只把前一个挂到当前目录，避免丢目录。
		p.finishItem()
		p.flushPending()
		p.pending = &FolderNode{}
		p.h3Open = true
		p.h3Text.Reset()

	case "dl":
		p.finishItem()
		p.finishH3()
		if p.pending != nil {
			// 有 H3 的 DL：先把目录挂到当前节点，再进入该目录。
			cur := p.current()
			cur.Children = append(cur.Children, p.pending)
			p.folders = append(p.folders, p.pending)
			p.pending = nil
			p.dlOpened = append(p.dlOpened, true)
			return
		}
		// 没有 H3 的 DL（顶层包裹或畸形嵌套）：沿用当前目录，只记一层深度。
		p.dlOpened = append(p.dlOpened, false)

	case "a":
		p.finishItem()
		p.item = &Item{
			URL:     attrs["href"],
			AddedAt: parseAddedAt(attrs["add_date"]),
			Tags:    parseTags(attrs["tags"]),
		}
		p.itemOpen = true
		p.itemText.Reset()
	}
}

func (p *parser) end(tag string) {
	switch tag {
	case "a":
		p.finishItem()
	case "h3":
		p.finishH3()
	case "dl":
		p.finishItem()
		p.finishH3()
		p.flushPending()
		if n := len(p.dlOpened); n > 0 {
			opened := p.dlOpened[n-1]
			p.dlOpened = p.dlOpened[:n-1]
			if opened && len(p.folders) > 1 {
				p.folders = p.folders[:len(p.folders)-1]
			}
		}
	}
}

// finishH3 把已累积的标题文本落到 pending 目录上（<H3> 可能没闭合）。
func (p *parser) finishH3() {
	if !p.h3Open {
		return
	}
	p.h3Open = false
	if p.pending != nil {
		p.pending.Name = strings.TrimSpace(p.h3Text.String())
	}
	p.h3Text.Reset()
}

// flushPending 把没有对应 <DL> 的孤立 <H3> 挂到当前目录，避免目录丢失。
func (p *parser) flushPending() {
	if p.pending == nil {
		return
	}
	cur := p.current()
	cur.Children = append(cur.Children, p.pending)
	p.pending = nil
}

// finishItem 结束当前 <A>，做 URL 校验后挂到当前目录并写入扁平列表。
func (p *parser) finishItem() {
	if !p.itemOpen {
		return
	}
	p.itemOpen = false
	it := *p.item
	p.item = nil
	it.Title = strings.TrimSpace(p.itemText.String())
	p.itemText.Reset()

	link, ok := normalizeLink(it.URL)
	if !ok {
		p.res.Skipped++
		return
	}
	it.URL = link
	it.Path = p.currentPath()
	it.Tags = cleanTags(it.Tags)

	cur := p.current()
	cur.Bookmarks = append(cur.Bookmarks, it)
	p.res.Items = append(p.res.Items, it)
}

func (p *parser) currentPath() []string {
	if len(p.folders) <= 1 {
		return nil
	}
	path := make([]string, len(p.folders)-1)
	for i, f := range p.folders[1:] {
		path[i] = f.Name
	}
	return path
}

// normalizeLink 只接受 http/https 且有主机名的绝对 URL；返回去空白后的原文，
// 不做额外改写，保证 URL 原样往返。
func normalizeLink(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", false
	}
	if u.Host == "" {
		return "", false
	}
	return s, true
}

// parseAddedAt 解析 ADD_DATE。Firefox/部分扩展会写毫秒级时间戳，这里统一折算成秒。
func parseAddedAt(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return normalizeAddedAt(n)
}

// normalizeAddedAt 把毫秒时间戳折算成秒，并丢弃负数/零。
func normalizeAddedAt(n int64) int64 {
	if n <= 0 {
		return 0
	}
	// 1e11 秒约等于公元 5138 年，超过它的必然是毫秒。
	if n > 100_000_000_000 {
		n /= 1000
	}
	return n
}

// parseTags 解析 TAGS="a,b,c"。
func parseTags(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return cleanTags(strings.Split(s, ","))
}

// cleanTags 去空白、去空项、去重并保持顺序；空结果为 nil，便于 JSON 省略。
func cleanTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

const netscapeHeader = "<!DOCTYPE NETSCAPE-Bookmark-file-1>\n" +
	"<!-- This is an automatically generated file.\n" +
	"     It will be read and overwritten.\n" +
	"     DO NOT EDIT! -->\n" +
	"<META HTTP-EQUIV=\"Content-Type\" CONTENT=\"text/html; charset=UTF-8\">\n" +
	"<TITLE>%s</TITLE>\n" +
	"<H1>%s</H1>\n"

// WriteNetscape 把目录树写成 Netscape 书签 HTML。
//
// 输出与 Chrome 导出风格一致：固定的 DOCTYPE/注释/META 头，顶层 <DL><p> 顶格，
// 每层缩进 4 个空格；标题与 URL 做 HTML 转义，ADD_DATE 为秒级 Unix 时间戳
// （0 表示未知，省略该属性）。目录的 ADD_DATE/LAST_MODIFIED 取子树内最新的
// 书签时间，保证同样输入产生同样字节（便于做往返 / 幂等测试）。
//
// 结构是权威来源：Item.Path 不参与输出（由树的位置决定）；同一目录下先输出
// 子目录、再输出书签，这是本包定义的规范顺序。root 为 nil 时输出空书签文件。
func WriteNetscape(w io.Writer, root *FolderNode) error {
	if w == nil {
		return errors.New("importer: WriteNetscape 的 writer 为 nil")
	}
	if root == nil {
		root = &FolderNode{}
	}

	title := strings.TrimSpace(root.Name)
	if title == "" {
		title = "Bookmarks"
	}
	escTitle := html.EscapeString(title)

	bw := bufio.NewWriter(w)
	if _, err := fmt.Fprintf(bw, netscapeHeader, escTitle, escTitle); err != nil {
		return fmt.Errorf("importer: 写 HTML 头: %w", err)
	}
	if _, err := bw.WriteString("<DL><p>\n"); err != nil {
		return fmt.Errorf("importer: 写 HTML: %w", err)
	}
	if err := writeFolder(bw, root, 1); err != nil {
		return err
	}
	if _, err := bw.WriteString("</DL><p>\n"); err != nil {
		return fmt.Errorf("importer: 写 HTML: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("importer: 刷新 HTML 输出: %w", err)
	}
	return nil
}

// writeFolder 写出 node 的子目录与书签。level 为当前内容所在层级（顶层为 1，
// 对应 4 空格缩进），打开/关闭的 <DL> 与本层内容同缩进。
func writeFolder(bw *bufio.Writer, node *FolderNode, level int) error {
	indent := strings.Repeat("    ", level)
	for _, child := range node.Children {
		ts := newestAdded(child)
		if _, err := fmt.Fprintf(bw,
			"%s<DT><H3 ADD_DATE=\"%d\" LAST_MODIFIED=\"%d\">%s</H3>\n",
			indent, ts, ts, html.EscapeString(child.Name)); err != nil {
			return fmt.Errorf("importer: 写 HTML 目录: %w", err)
		}
		if _, err := fmt.Fprintf(bw, "%s<DL><p>\n", indent); err != nil {
			return fmt.Errorf("importer: 写 HTML: %w", err)
		}
		if err := writeFolder(bw, child, level+1); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(bw, "%s</DL><p>\n", indent); err != nil {
			return fmt.Errorf("importer: 写 HTML: %w", err)
		}
	}

	for _, it := range node.Bookmarks {
		var sb strings.Builder
		sb.WriteString(indent)
		sb.WriteString("<DT><A HREF=\"")
		sb.WriteString(html.EscapeString(it.URL))
		sb.WriteString("\"")
		if it.AddedAt > 0 {
			sb.WriteString(" ADD_DATE=\"")
			sb.WriteString(strconv.FormatInt(it.AddedAt, 10))
			sb.WriteString("\"")
		}
		if tags := cleanTags(it.Tags); len(tags) > 0 {
			sb.WriteString(" TAGS=\"")
			sb.WriteString(html.EscapeString(strings.Join(tags, ",")))
			sb.WriteString("\"")
		}
		sb.WriteString(">")
		sb.WriteString(html.EscapeString(it.Title))
		sb.WriteString("</A>\n")
		if _, err := bw.WriteString(sb.String()); err != nil {
			return fmt.Errorf("importer: 写 HTML 书签: %w", err)
		}
	}
	return nil
}

// newestAdded 返回子树中最新的 ADD_DATE（没有则为 0），用于目录的时间戳，
// 保证导出结果与出入参无关、可重复。
func newestAdded(n *FolderNode) int64 {
	var ts int64
	for _, it := range n.Bookmarks {
		if it.AddedAt > ts {
			ts = it.AddedAt
		}
	}
	for _, c := range n.Children {
		if v := newestAdded(c); v > ts {
			ts = v
		}
	}
	return ts
}
