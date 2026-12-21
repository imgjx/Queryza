package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"queryza/internal/qzcache"
)

// QZCache 是基于自研 QZCACHE（cgo）的 Cache 实现，语义与 MemCache / Redis 后端一致。
//
// 与 MemCache 的差异：底层 C++ 64 分片 + 每分片锁、条目级惰性 TTL、按前缀
// LRU 淘汰（热门查询缓存按容量裁剪），热点 key 互不阻塞。适合缓存条目多、
// 并发读写频繁的节点；不持久化，重启即清空。
type QZCache struct {
	c *qzcache.Cache

	// 热词按天分桶的 zset 没有条目级 TTL；记录已写入的日期，跨天时清掉前天及更早的桶，
	// 与 MemCache 的 janitor 语义一致，避免进程长期运行时按天累积。
	hotMu   sync.Mutex
	hotDays map[string]struct{}
	hotDay  atomic.Pointer[string] // 快速路径：当前日期，跨天才加锁清理
}

// NewQZCache 创建自研缓存后端（64 分片，分片容量交由业务 max 控制）。
func NewQZCache() *QZCache {
	return &QZCache{c: qzcache.New(64, 0)}
}

func (q *QZCache) Kind() string { return "qzcache" }

func (q *QZCache) Close() error {
	if q.c != nil {
		q.c.Close()
	}
	return nil
}

func (q *QZCache) SetJSON(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if q.c == nil {
		return errors.New("qzcache: 未初始化")
	}
	return q.c.Set([]byte(key), val, ttl)
}

func (q *QZCache) GetJSON(ctx context.Context, key string) ([]byte, bool) {
	if q.c == nil {
		return nil, false
	}
	v, ok, err := q.c.Get([]byte(key))
	if err != nil {
		return nil, false
	}
	return v, ok
}

// IncrHot 用 qz:hot:<day> zset 累加，与 Redis / MemCache 的热词榜同构。
func (q *QZCache) IncrHot(ctx context.Context, query string) int64 {
	if q.c == nil {
		return 0
	}
	now := time.Now()
	day := now.Format("2006-01-02")
	if p := q.hotDay.Load(); p == nil || *p != day {
		q.hotMu.Lock()
		if p = q.hotDay.Load(); p == nil || *p != day {
			if q.hotDays == nil {
				q.hotDays = make(map[string]struct{})
			}
			q.hotDays[day] = struct{}{}
			prev := now.AddDate(0, 0, -1).Format("2006-01-02")
			for d := range q.hotDays {
				if d != day && d != prev {
					_ = q.c.DelZSet([]byte("qz:hot:" + d))
					delete(q.hotDays, d)
				}
			}
			d := day
			q.hotDay.Store(&d)
		}
		q.hotMu.Unlock()
	}
	return int64(q.c.ZIncr([]byte("qz:hot:"+day), []byte(query), 1))
}

func (q *QZCache) HotQueryGet(ctx context.Context, node, key string) ([]byte, bool) {
	if q.c == nil {
		return nil, false
	}
	ck := "qz:hotq:" + node + "|" + key
	val, ok, err := q.c.Get([]byte(ck))
	if err != nil || !ok {
		return nil, false
	}
	// 命中续保：只刷新 TTL 与最近访问时间，不能用 Set 回写旧值（会覆盖并发写入的新值）
	_ = q.c.Touch([]byte(ck), hotQTTL)
	return val, true
}

func (q *QZCache) HotQueryPut(ctx context.Context, node, key string, val []byte, max int64) {
	if q.c == nil || max <= 0 {
		return
	}
	ck := "qz:hotq:" + node + "|" + key
	if err := q.c.Set([]byte(ck), val, hotQTTL); err != nil {
		return
	}
	// 一次扫描完成统计与淘汰，避免 CountPrefix + EvictPrefix 双重全表扫描
	_ = q.c.EvictPrefix([]byte("qz:hotq:"+node+"|"), max)
}

func (q *QZCache) HotQueryCount(ctx context.Context, node string) int64 {
	if q.c == nil {
		return 0
	}
	return q.c.CountPrefix([]byte("qz:hotq:" + node + "|"))
}

func (q *QZCache) IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if q.c == nil {
		return 0, errors.New("qzcache: 未初始化")
	}
	n := q.c.Incr([]byte(key), ttl)
	if n <= 0 {
		return 0, errors.New("qzcache: 计数失败")
	}
	return n, nil
}

func (q *QZCache) ZAddScored(ctx context.Context, key string, score float64, member string) {
	if q.c == nil {
		return
	}
	_ = q.c.ZAdd([]byte(key), []byte(member), score)
}

func (q *QZCache) ZTrim(ctx context.Context, key string, max int64) {
	if q.c == nil {
		return
	}
	_ = q.c.ZTrim([]byte(key), max)
}

func (q *QZCache) ZRevAll(ctx context.Context, key string, n int) ([]Scored, error) {
	if q.c == nil {
		return nil, nil
	}
	items, err := q.c.ZRevAll([]byte(key), n)
	if err != nil {
		return nil, err
	}
	out := make([]Scored, len(items))
	for i, it := range items {
		out[i] = Scored{Member: it.Member, Score: it.Score}
	}
	return out, nil
}
