package crawler

import (
	"strings"
	"testing"
	"time"

	"queryza/internal/config"
)

// 站点声明 Crawl-delay 时，实际间隔必须取 max(配置, 站点)，不能被全局配置盖掉。
func TestEffectiveGapRespectsCrawlDelay(t *testing.T) {
	f := NewFetcher(nil, nil, 10, 200, false, nil) // 全局 200ms
	f.robots.Store("slow.example", &robotsEntry{
		delay: 5 * time.Second, expires: time.Now().Add(time.Hour),
	})
	if got := f.effectiveGap("slow.example"); got != 5*time.Second {
		t.Fatalf("应按站点 Crawl-delay 5s，实际 %v", got)
	}
	// 站点没声明时仍用全局配置
	f.robots.Store("fast.example", &robotsEntry{expires: time.Now().Add(time.Hour)})
	if got := f.effectiveGap("fast.example"); got != 200*time.Millisecond {
		t.Fatalf("无声明时应为配置值 200ms，实际 %v", got)
	}
	// 站点要求比配置更宽松时，取配置值
	f.robots.Store("mid.example", &robotsEntry{delay: 50 * time.Millisecond, expires: time.Now().Add(time.Hour)})
	if got := f.effectiveGap("mid.example"); got != 200*time.Millisecond {
		t.Fatalf("站点要求更宽松时应取配置值，实际 %v", got)
	}
}

// robots 解析要能同时吃 * 段与点名 QueryzaBot 的段，并取最大 Crawl-delay。
func TestParseRobotsDelayAndScope(t *testing.T) {
	body := `
User-agent: *
Disallow: /private
Crawl-delay: 1

User-agent: QueryzaBot
Disallow: /no-bot
Crawl-delay: 3
`
	rules, delay := parseRobots(body)
	if delay != 3*time.Second {
		t.Fatalf("应取最大 Crawl-delay 3s，实际 %v", delay)
	}
	if matchRobots(rules, "/private/x") {
		t.Fatalf("/private 应被禁止")
	}
	if matchRobots(rules, "/no-bot/x") {
		t.Fatalf("点名 QueryzaBot 的 /no-bot 应被禁止")
	}
	if !matchRobots(rules, "/article/1") {
		t.Fatalf("普通路径应放行")
	}
}

// UA 默认必须是可识别标识；只有显式打开 ua_override 才轮询自定义池。
func TestUADefaultIsIdentifiable(t *testing.T) {
	f := NewFetcher(map[string]string{"User-Agent": "Mozilla/5.0 fake"}, nil, 10, 0, false, nil)
	if ua := f.pickUA(); ua != defaultUA {
		t.Fatalf("未开启 ua_override 时应固定用 %q，实际 %q", defaultUA, ua)
	}
	if !strings.Contains(defaultUA, "QueryzaBot") {
		t.Fatalf("默认 UA 必须包含可识别标识")
	}
	f.SetUA(true, []string{"UA-A", "UA-B"})
	seen := map[string]bool{}
	for i := 0; i < 6; i++ {
		seen[f.pickUA()] = true
	}
	if !seen["UA-A"] || !seen["UA-B"] {
		t.Fatalf("开启后应轮询自定义池，实际 %v", seen)
	}
	if seen[defaultUA] {
		t.Fatalf("开启后不应再出现默认标识")
	}
}

// 入库策略：auto 先问站点（meta 摘要），没有再裁前缀；snippet 直接用前缀；
// full 必须带 full_text_ack 才生效，否则被降级。
func TestStorableTextModes(t *testing.T) {
	long := strings.Repeat("长", 50)
	page := &Page{Text: long, Summary: "站点给的摘要", SummaryFrom: "description"}

	mk := func(mut func(*config.CrawlerConfig)) *Crawler {
		cfg := &config.Config{}
		cfg.Crawler.SnippetOnlyLen = 10
		mut(&cfg.Crawler)
		return &Crawler{cfg: cfg}
	}

	// auto（默认）：有 meta 用 meta，原样，不截断
	if got, kind := mk(func(*config.CrawlerConfig) {}).storableText(page); got != "站点给的摘要" || kind != "meta:description" {
		t.Fatalf("auto+meta 应用站点摘要，实际 %q / %q", got, kind)
	}
	// auto：没有 meta 就降级裁前缀
	bare := &Page{Text: long}
	if got, kind := mk(func(*config.CrawlerConfig) {}).storableText(bare); len([]rune(got)) != 10 || kind != "snippet" {
		t.Fatalf("auto 无 meta 应裁到 10 字，实际 %d / %q", len([]rune(got)), kind)
	}
	// snippet：即使有 meta 也只存前缀（使用者明确要求）
	if got, kind := mk(func(c *config.CrawlerConfig) { c.StoreMode = "snippet" }).storableText(page); len([]rune(got)) != 10 || kind != "snippet" {
		t.Fatalf("snippet 模式应忽略 meta，实际 %d / %q", len([]rune(got)), kind)
	}
	// full 但没确认：降级为 auto，不能静默存全文
	if got, kind := mk(func(c *config.CrawlerConfig) { c.StoreMode = "full" }).storableText(page); kind == "full" {
		t.Fatalf("未确认条款时不应存全文，实际 kind=%q text=%.10q", kind, got)
	}
	// full + 确认：存全文
	if got, kind := mk(func(c *config.CrawlerConfig) { c.StoreMode = "full"; c.FullTextAck = true }).storableText(page); got != long || kind != "full" {
		t.Fatalf("确认后应存全文，实际 kind=%q len=%d", kind, len([]rune(got)))
	}
	// 0.2.0 的旧开关仍兼容：snippet_only=true 就是 snippet 模式
	if _, kind := mk(func(c *config.CrawlerConfig) { c.SnippetOnly = true }).storableText(page); kind != "snippet" {
		t.Fatalf("旧 snippet_only 应映射到 snippet，实际 %q", kind)
	}
}
