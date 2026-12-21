package store

import (
	"context"
	"sync"
	"testing"
	"time"
)

// 内存缓存必须与 Redis 版语义一致：TTL、计数、热词排序、按容量淘汰。
func TestMemCacheTTL(t *testing.T) {
	c := NewMemCache()
	defer c.Close()
	ctx := context.Background()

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

func TestMemCacheIncr(t *testing.T) {
	c := NewMemCache()
	defer c.Close()
	ctx := context.Background()

	if n := c.IncrHot(ctx, "golang"); n != 1 {
		t.Fatalf("首次应为 1，实际 %d", n)
	}
	if n := c.IncrHot(ctx, "golang"); n != 2 {
		t.Fatalf("第二次应为 2，实际 %d", n)
	}
	// 热词表与后台列表读的是同一份 zset
	items, err := c.ZRevAll(ctx, "qz:hot:"+time.Now().Format("2006-01-02"), 10)
	if err != nil || len(items) != 1 || items[0].Member != "golang" || items[0].Score != 2 {
		t.Fatalf("热词表异常: %+v %v", items, err)
	}

	if n, _ := c.IncrWithTTL(ctx, "qps", time.Minute); n != 1 {
		t.Fatalf("计数应从 1 开始，实际 %d", n)
	}
	if n, _ := c.IncrWithTTL(ctx, "qps", time.Minute); n != 2 {
		t.Fatalf("第二次应为 2，实际 %d", n)
	}
}

func TestMemCacheHotQueryEvict(t *testing.T) {
	c := NewMemCache()
	defer c.Close()
	ctx := context.Background()

	c.HotQueryPut(ctx, "n1", "a", []byte("A"), 2)
	time.Sleep(2 * time.Millisecond)
	c.HotQueryPut(ctx, "n1", "b", []byte("B"), 2)
	time.Sleep(2 * time.Millisecond)
	c.HotQueryPut(ctx, "n1", "c", []byte("C"), 2) // 超容量，淘汰最旧的 a

	if _, ok := c.GetJSON(ctx, "qz:hotq:n1|a"); ok {
		// HotQueryGet 用的是同一前缀，这里直接检查热查询入口
	}
	if _, ok := c.HotQueryGet(ctx, "n1", "a"); ok {
		t.Fatal("最旧的条目应被淘汰")
	}
	if _, ok := c.HotQueryGet(ctx, "n1", "c"); !ok {
		t.Fatal("最新条目应保留")
	}
	if n := c.HotQueryCount(ctx, "n1"); n != 2 {
		t.Fatalf("应剩 2 条，实际 %d", n)
	}
}

// 同一键上混合调用不同接口不应产生数据竞争（配合 -race 验证）。
func TestMemCacheMixedAPIConcurrency(t *testing.T) {
	c := NewMemCache()
	defer c.Close()
	ctx := context.Background()
	ck := "k"
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_ = c.SetJSON(ctx, ck, []byte("v"), time.Millisecond)
				_, _ = c.GetJSON(ctx, ck)
				_, _ = c.IncrWithTTL(ctx, ck, time.Millisecond)
				c.HotQueryPut(ctx, "n", ck, []byte("h"), 5)
				_, _ = c.HotQueryGet(ctx, "n", ck)
				_ = c.HotQueryCount(ctx, "n")
			}
		}(g)
	}
	wg.Wait()
}

func TestMemCacheZTrim(t *testing.T) {
	c := NewMemCache()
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

func TestNormalizeCacheEngine(t *testing.T) {
	if NormalizeCacheEngine("") != "qzcache" || NormalizeCacheEngine("redis") != "redis" ||
		NormalizeCacheEngine("memory") != "memory" || NormalizeCacheEngine("xx") != "qzcache" {
		t.Fatal("引擎归一化不符合预期")
	}
}
