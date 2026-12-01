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
