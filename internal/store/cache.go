package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Scored 有序集合的一个成员，用于后台「热门文档 / 热门查询」列表展示。
type Scored struct {
	Member string
	Score  float64
}

// Cache 是查询缓存与计数器的统一接口。
//
// 默认实现是进程内内存（MemCache）：单机部署不该为了一个 60 秒的查询缓存
// 去额外运维一个 Redis。Redis 仍然保留，配 `cache.engine: redis` 即可切回，
// 多节点共享热缓存、跨重启保留热词时才有必要。
//
// 注意：缓存里只放「查询结果」与「计数」，不是数据库的替代品。
// 任何数据丢了都能从存储层重算，所以内存实现不需要持久化。
type Cache interface {
	SetJSON(ctx context.Context, key string, val []byte, ttl time.Duration) error
	GetJSON(ctx context.Context, key string) ([]byte, bool)

	// IncrHot 热词计数（按天分桶），返回当天累计次数。
	IncrHot(ctx context.Context, query string) int64

	// HotQuery* 热门查询结果缓存：被动写入（只有真被搜过才进缓存），
	// 命中刷新访问时间，超过容量按「最久没人查」淘汰。
	HotQueryGet(ctx context.Context, node, key string) ([]byte, bool)
	HotQueryPut(ctx context.Context, node, key string, val []byte, max int64)
	HotQueryCount(ctx context.Context, node string) int64

	// IncrWithTTL 固定窗口计数（QPS 限流、日配额）。
	IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error)

	// 有序集合的最小面：热门文档榜用。
	ZAddScored(ctx context.Context, key string, score float64, member string)
	ZTrim(ctx context.Context, key string, max int64)
	ZRevAll(ctx context.Context, key string, n int) ([]Scored, error)

	// Kind 返回实现名（memory / redis），后台展示与排障用。
	Kind() string
	Close() error
}

// CacheConfig 缓存后端选择。放在 store 包而不是 config 包，
// 是为了让 OpenCache 一个函数就能拿到全部参数，调用方不必关心分支。
type CacheConfig struct {
	Engine   string // memory | redis
	Addr     string
	Password string
	DB       int
	PoolSize int
}

// OpenCache 按配置打开缓存。默认（engine 为空或 memory）用进程内 map 实现，
// 永远成功；qzcache 用自研 cgo 分片缓存（同样进程内，多分片低竞争）；
// redis 连不上时返回错误，由调用方决定是降级还是退出。
func OpenCache(c CacheConfig) (Cache, error) {
	switch NormalizeCacheEngine(c.Engine) {
	case "redis":
		rc, err := OpenRedis(c.Addr, c.Password, c.DB, c.PoolSize)
		if err != nil {
			return nil, err
		}
		return rc, nil
	case "qzcache":
		qc := NewQZCache()
		if qc.c == nil {
			return nil, errors.New("cache: 初始化 qzcache 失败")
		}
		return qc, nil
	default:
		return NewMemCache(), nil
	}
}

// NormalizeCacheEngine 归一化缓存引擎名，未知值一律回落到 memory。
// 支持 memory / redis / qzcache（别名 custom、cgo、embedded）。
func NormalizeCacheEngine(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "redis":
		return "redis"
	case "qzcache", "custom", "cgo", "embedded":
		return "qzcache"
	default:
		return "memory"
	}
}
