package crawler

import (
	"strings"
	"testing"
)

func TestMetaRobotsNoIndex(t *testing.T) {
	html := `<html><head><meta name="robots" content="noindex, nofollow"><title>t</title></head>
<body><p>` + strings.Repeat("正文内容足够长。", 30) + `</p></body></html>`
	p := Parse("https://example.com/a", []byte(html))
	if !p.NoIndex || !p.NoFollow {
		t.Fatalf("应识别 noindex/nofollow，实际 NoIndex=%v NoFollow=%v", p.NoIndex, p.NoFollow)
	}

	html2 := `<html><head><title>t</title></head><body><p>` + strings.Repeat("正文内容。", 40) + `</p></body></html>`
	p2 := Parse("https://example.com/b", []byte(html2))
	if p2.NoIndex || p2.NoFollow {
		t.Fatalf("普通页面不应被判为禁止，实际 NoIndex=%v NoFollow=%v", p2.NoIndex, p2.NoFollow)
	}
}

func TestThepaperStripRelated(t *testing.T) {
	// 正文容器 .news_txt 内嵌一个推荐列表，推荐列表应被整块剔除，不混入正文
	body := strings.Repeat("这是澎湃新闻的正式正文段落，内容有价值。", 12)
	html := `<html><head><title>DeepSeek 报道</title></head><body>
<div class="news_txt">
  <p>` + body + `</p>
  <div class="recommend_list">
    <a href="/x">无关推荐：某某其他新闻标题一</a>
    <a href="/y">无关推荐：某某其他新闻标题二</a>
  </div>
</div></body></html>`
	p := Parse("https://www.thepaper.cn/newsDetail_forward_1", []byte(html))
	if p.Rule != "thepaper" {
		t.Fatalf("应命中澎湃规则，实际=%s", p.Rule)
	}
	if strings.Contains(p.Text, "无关推荐") {
		t.Fatalf("推荐列表不应混入正文，实际正文=%q", p.Text)
	}
	if !strings.Contains(p.Text, "正式正文") {
		t.Fatalf("正文应保留，实际=%q", p.Text)
	}
}
