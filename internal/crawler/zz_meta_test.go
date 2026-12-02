package crawler

import "testing"

// 站点自己声明了 description，就必须原样用它——这是「站点愿意公开的内容」，
// 比我们截取正文更合规，也通常更像人写的摘要。
func TestMetaSummaryDescription(t *testing.T) {
	html := `<html><head>
		<title>标题</title>
		<meta name="description" content="站点自己写的摘要，  带  多余空白">
		</head><body><p>` + "正文正文正文。" + `</p></body></html>`
	p := Parse("https://example.com/a", []byte(html))
	if p.Summary != "站点自己写的摘要， 带 多余空白" {
		t.Fatalf("摘要应去掉多余空白，实际 %q", p.Summary)
	}
	if p.SummaryFrom != "description" {
		t.Fatalf("来源应为 description，实际 %q", p.SummaryFrom)
	}
}

// description 缺失时依次退到 og:description、twitter:description。
func TestMetaSummaryFallback(t *testing.T) {
	html := `<html><head>
		<meta property="og:description" content="OG 摘要">
		<meta name="twitter:description" content="推特摘要">
		</head><body><p>正文</p></body></html>`
	p := Parse("https://example.com/b", []byte(html))
	if p.Summary != "OG 摘要" || p.SummaryFrom != "og:description" {
		t.Fatalf("应优先 og:description，实际 %q / %q", p.Summary, p.SummaryFrom)
	}

	html2 := `<html><head><meta name="twitter:description" content="只有推特">` +
		`</head><body><p>正文</p></body></html>`
	p2 := Parse("https://example.com/c", []byte(html2))
	if p2.Summary != "只有推特" {
		t.Fatalf("应退到 twitter:description，实际 %q", p2.Summary)
	}
}

// 没有 meta 摘要时留空，由抓取器降级去裁正文前缀，不能凭空编一个。
func TestMetaSummaryAbsent(t *testing.T) {
	html := `<html><head><title>无摘要</title></head><body><p>正文内容。</p></body></html>`
	p := Parse("https://example.com/d", []byte(html))
	if p.Summary != "" || p.SummaryFrom != "" {
		t.Fatalf("无 meta 时应为空，实际 %q / %q", p.Summary, p.SummaryFrom)
	}
}

// noindex 与摘要解析互不影响（同一轮遍历，容易互相踩）。
func TestMetaSummaryWithNoIndex(t *testing.T) {
	html := `<html><head>
		<meta name="robots" content="noindex">
		<meta name="description" content="仍有摘要">
		</head><body><p>正文</p></body></html>`
	p := Parse("https://example.com/e", []byte(html))
	if !p.NoIndex {
		t.Fatal("应识别 noindex")
	}
	if p.Summary != "仍有摘要" {
		t.Fatalf("摘要不应受 noindex 影响，实际 %q", p.Summary)
	}
}

// UA 里没有任何机器人标识时必须警告：站点认不出你，也联系不上你。
func TestUAWarningNeedsBotToken(t *testing.T) {
	if w := UAWarning(true, []string{"AWAONE-SearchBot/1.0.0"}); w != "" {
		t.Fatalf("含 Bot 字样不该警告，实际 %q", w)
	}
	if w := UAWarning(true, []string{"Mozilla/5.0 (Macintosh) Chrome/122"}); w == "" {
		t.Fatal("浏览器 UA 应给出警告")
	}
	if w := UAWarning(false, []string{"Mozilla/5.0"}); w != "" {
		t.Fatalf("未开启 UA 覆盖时不该警告（实际用 QueryzaBot），得到 %q", w)
	}
	if w := UAWarning(true, nil); w != "" {
		t.Fatalf("池为空时回落默认 UA，不该警告，得到 %q", w)
	}
	if !LooksLikeBot("my-crawler/2.0") || !LooksLikeBot("SomeSPIDER") {
		t.Fatal("bot/crawler/spider 都应被识别")
	}
	if LooksLikeBot("Mozilla/5.0 (X11; Linux) Gecko/20100101") {
		t.Fatal("普通浏览器 UA 不该被识别为机器人")
	}
}
