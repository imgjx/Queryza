package store

import (
	"context"
	"testing"
	"time"
)

// QZCache 必须与 MemCache 语义一致：TTL、计数、热词排序、按容量淘汰。
func TestQZCacheTTL(t *testing.T) {
	c := NewQZCache()
	defer c.Close()
	ctx := context.Background()
	if c.Kind() != "qzcache" {
		t.Fatalf("kind=%s", c.Kind())
	}
	if err := c.SetJSON(ctx, "k", []byte("v"), 60*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if b, ok := c.GetJSON(ctx, "k"); !ok || string(b) != "v" {
		t.Fatalf("应命中，实际 %q %v", b, ok)
	}
	time.Sleep(90 * time.Millisecond)
	if _, ok := c.GetJSON(ctx, "k"); ok {
		t.Fatal("过期后不应命中")
	}
}

func TestQZCacheIncr(t *testing.T) {
	c := NewQZCache()
	defer c.Close()
	ctx := context.Background()
	if n := c.IncrHot(ctx, "golang"); n != 1 {
		t.Fatalf("首次应为 1，实际 %d", n)
	}
	if n := c.IncrHot(ctx, "golang"); n != 2 {
		t.Fatalf("第二次应为 2，实际 %d", n)
	}
	items, err := c.ZRevAll(ctx, "qz:hot:"+time.Now().Format("2006-01-02"), 10)
	if err != nil || len(items) != 1 || items[0].Member != "golang" || items[0].Score != 2 {
		t.Fatalf("热词表异常: %+v %v", items, err)
	}
	if n, err := c.IncrWithTTL(ctx, "qps", time.Minute); err != nil || n != 1 {
		t.Fatalf("计数应从 1 开始: %d %v", n, err)
	}
	if n, err := c.IncrWithTTL(ctx, "qps", time.Minute); err != nil || n != 2 {
		t.Fatalf("第二次应为 2: %d %v", n, err)
	}
}

func TestQZCacheHotQueryEvict(t *testing.T) {
	c := NewQZCache()
	defer c.Close()
	ctx := context.Background()
	c.HotQueryPut(ctx, "n1", "a", []byte("A"), 2)
	time.Sleep(3 * time.Millisecond)
	c.HotQueryPut(ctx, "n1", "b", []byte("B"), 2)
	time.Sleep(3 * time.Millisecond)
	c.HotQueryPut(ctx, "n1", "c", []byte("C"), 2) // 超容量，淘汰最旧的 a
	if _, ok := c.HotQueryGet(ctx, "n1", "a"); ok {
		t.Fatal("最旧的条目应被淘汰")
	}
	if v, ok := c.HotQueryGet(ctx, "n1", "c"); !ok || string(v) != "C" {
		t.Fatalf("最新条目应保留: %q %v", v, ok)
	}
	if n := c.HotQueryCount(ctx, "n1"); n != 2 {
		t.Fatalf("应剩 2 条，实际 %d", n)
	}
	// 上面 Get(c) 同时刷新了 c 的 lastUse：b 成为最旧，新增 d 时应淘汰 b
	time.Sleep(3 * time.Millisecond)
	c.HotQueryPut(ctx, "n1", "d", []byte("D"), 2)
	if _, ok := c.HotQueryGet(ctx, "n1", "b"); ok {
		t.Fatal("最旧的 b 应被淘汰")
	}
	if _, ok := c.HotQueryGet(ctx, "n1", "c"); !ok {
		t.Fatal("刚被访问续保的 c 应保留")
	}
}

func TestQZCacheZTrim(t *testing.T) {
	c := NewQZCache()
	defer c.Close()
	ctx := context.Background()
	for i, m := range []string{"a", "b", "c", "d"} {
		c.ZAddScored(ctx, "z", float64(i), m)
	}
	c.ZTrim(ctx, "z", 2)
	items, _ := c.ZRevAll(ctx, "z", 10)
	if len(items) != 2 || items[0].Member != "d" || items[1].Member != "c" {
		t.Fatalf("应保留分数最高的两个，实际 %+v", items)
	}
}

func TestCacheEngineSelection(t *testing.T) {
	for _, in := range []string{"qzcache", " QZCache ", "custom", "cgo", "embedded"} {
		if got := NormalizeCacheEngine(in); got != "qzcache" {
			t.Fatalf("NormalizeCacheEngine(%q)=%q", in, got)
		}
	}
	if NormalizeCacheEngine("") != "qzcache" || NormalizeCacheEngine("redis") != "redis" ||
		NormalizeCacheEngine("memory") != "memory" || NormalizeCacheEngine("xx") != "qzcache" {
		t.Fatal("引擎归一化不符合预期")
	}
	c, err := OpenCache(CacheConfig{Engine: "qzcache"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind() != "qzcache" {
		t.Fatalf("kind=%s", c.Kind())
	}
	if err := c.SetJSON(context.Background(), "a", []byte("1"), 0); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	m, err := OpenCache(CacheConfig{Engine: ""})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.Kind() != "qzcache" {
		t.Fatalf("default kind=%s", m.Kind())
	}
	mem, err := OpenCache(CacheConfig{Engine: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if mem.Kind() != "memory" {
		t.Fatalf("explicit memory kind=%s", mem.Kind())
	}
}
