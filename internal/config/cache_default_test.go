package config

import "testing"

// 默认缓存后端必须是 QZCACHE（自研嵌入式分片缓存），而不是 memory 或 redis。
func TestCacheDefaultsQZCache(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Cache.Engine != "qzcache" {
		t.Fatalf("默认 cache.engine=%q，期望 qzcache", c.Cache.Engine)
	}
	eng, _, _, _, pool := c.CacheEndpoint()
	if eng != "qzcache" {
		t.Fatalf("CacheEndpoint engine=%q，期望 qzcache", eng)
	}
	if pool != 64 {
		t.Fatalf("默认 pool=%d，期望 64", pool)
	}
}
