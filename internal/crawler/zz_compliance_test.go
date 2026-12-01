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

// snippet_only 开启时只存前缀，关闭时原样存全文。
func TestStorableContentSnippetOnly(t *testing.T) {
	cfg := &config.Config{}
	cfg.Crawler.SnippetOnly = true
	cfg.Crawler.SnippetOnlyLen = 10
	c := &Crawler{cfg: cfg}
	long := strings.Repeat("长", 50)
	if got := c.storableContent(long); len([]rune(got)) != 10 {
		t.Fatalf("应截到 10 字，实际 %d", len([]rune(got)))
	}
	cfg.Crawler.SnippetOnly = false
	if got := c.storableContent(long); got != long {
		t.Fatalf("关闭时应保留全文")
	}
	// 不足阈值时原样返回，不做截断
	cfg.Crawler.SnippetOnly = true
	short := "短文本"
	if got := c.storableContent(short); got != short {
		t.Fatalf("短文本不应被截断")
	}
}
