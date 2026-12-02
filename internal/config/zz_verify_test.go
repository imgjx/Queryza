package config

import "testing"

// 后台只提交单个权重时，其余搜索参数不能被清零（曾因整体覆盖导致 BM25 参数归零）。
func TestRuntimeMergeKeepsOthers(t *testing.T) {
	c := &Config{}
	c.Search = SearchConfig{BM25K1: 1.2, BM25B: 0.75, SnippetLen: 160, TitleWeight: 0.8}
	if err := c.ApplyRuntimeJSON(`{"search":{"title_weight":0.3}}`); err != nil {
		t.Fatal(err)
	}
	if c.Search.TitleWeight != 0.3 {
		t.Fatalf("title_weight 应更新，实际=%.2f", c.Search.TitleWeight)
	}
	if c.Search.BM25K1 != 1.2 || c.Search.BM25B != 0.75 || c.Search.SnippetLen != 160 {
		t.Fatalf("未提交的字段应保留，实际 k1=%.2f b=%.2f len=%d",
			c.Search.BM25K1, c.Search.BM25B, c.Search.SnippetLen)
	}
	// 显式提交 0 仍应生效（用于关闭某项加权）
	if err := c.ApplyRuntimeJSON(`{"search":{"position_weight":0}}`); err != nil {
		t.Fatal(err)
	}
	if c.Search.PositionWeight != 0 {
		t.Fatalf("显式传 0 应生效，实际=%.2f", c.Search.PositionWeight)
	}
	if c.Search.TitleWeight != 0.3 {
		t.Fatalf("其他字段不应被改动，实际=%.2f", c.Search.TitleWeight)
	}
}

// 正文入库策略的归一化：默认 auto；full 未确认则降级；旧 snippet_only 仍兼容。
func TestStoreModeResolved(t *testing.T) {
	cases := []struct {
		in   CrawlerConfig
		want string
	}{
		{CrawlerConfig{}, "auto"},
		{CrawlerConfig{SnippetOnly: true}, "snippet"},
		{CrawlerConfig{StoreMode: "auto"}, "auto"},
		{CrawlerConfig{StoreMode: "SNIPPET"}, "snippet"},
		{CrawlerConfig{StoreMode: "full"}, "auto"},                    // 没确认 → 降级
		{CrawlerConfig{StoreMode: "full", FullTextAck: true}, "full"}, // 确认后才生效
		{CrawlerConfig{StoreMode: "full", FullTextAck: false, SnippetOnly: true}, "auto"},
		{CrawlerConfig{StoreMode: "乱写"}, "auto"},
	}
	for _, c := range cases {
		if got := c.in.StoreModeResolved(); got != c.want {
			t.Fatalf("%+v → %q，期望 %q", c.in, got, c.want)
		}
	}
}

// 瞬时待抓上限：0 或负数取默认 200000，正数原样。
func TestQueueCapDefault(t *testing.T) {
	if got := (CrawlerConfig{}).QueueCap(); got != 200000 {
		t.Fatalf("默认应为 200000，实际 %d", got)
	}
	if got := (CrawlerConfig{QueueMaxPending: -5}).QueueCap(); got != 200000 {
		t.Fatalf("负数应回落到默认，实际 %d", got)
	}
	if got := (CrawlerConfig{QueueMaxPending: 5000}).QueueCap(); got != 5000 {
		t.Fatalf("应保留 5000，实际 %d", got)
	}
}

// 瞬时并发上限：0/负数取默认 64，超出 4096 夹到 4096，正数原样。
func TestMaxInflightResolved(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{0, 64}, {-3, 64}, {1, 1}, {48, 48}, {4096, 4096}, {99999, 4096},
	}
	for _, c := range cases {
		if got := (CrawlerConfig{MaxInflight: c.in}).MaxInflightResolved(); got != c.want {
			t.Fatalf("max_inflight=%d → %d，期望 %d", c.in, got, c.want)
		}
	}
}
