package store

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

type Cache struct{ *redis.Client }

func OpenRedis(addr, pass string, db, pool int) (*Cache, error) {
	c := redis.NewClient(&redis.Options{Addr: addr, Password: pass, DB: db, PoolSize: pool})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		return nil, err
	}
	return &Cache{c}, nil
}

func (c *Cache) SetJSON(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return c.Set(ctx, key, val, ttl).Err()
}

func (c *Cache) GetJSON(ctx context.Context, key string) ([]byte, bool) {
	b, err := c.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	return b, true
}

// IncrHot 热词计数（按天），返回累计次数。
func (c *Cache) IncrHot(ctx context.Context, query string) int64 {
	key := "qz:hot:" + time.Now().Format("2006-01-02")
	n, err := c.ZIncrBy(ctx, key, 1, query).Result()
	if err != nil {
		return 0
	}
	c.Expire(ctx, key, 48*time.Hour)
	return int64(n)
}

// 热门查询保活缓存：被动写入（只有真有人搜过才进缓存），命中刷新访问时间，
// 超过容量按「最久没人查」淘汰。只存查询结果，不存文档数据，Redis 不做数据库的替代。
const (
	hotQHash = "qz:hotq:" // + nodeID，Hash：查询 key -> 结果 JSON
	hotQIdx  = ":idx"     // ZSet：查询 key -> 最近访问时间戳，用于保活与淘汰
	hotQTTL  = 7 * 24 * time.Hour
)

// HotQueryGet 读取热门查询缓存；命中即续保活（刷新访问时间与兜底 TTL）。
func (c *Cache) HotQueryGet(ctx context.Context, node, key string) ([]byte, bool) {
	h := hotQHash + node
	b, err := c.HGet(ctx, h, key).Bytes()
	if err != nil {
		return nil, false
	}
	now := float64(time.Now().Unix())
	pipe := c.Pipeline()
	pipe.ZAdd(ctx, h+hotQIdx, redis.Z{Score: now, Member: key})
	pipe.Expire(ctx, h, hotQTTL)
	pipe.Expire(ctx, h+hotQIdx, hotQTTL)
	pipe.Exec(ctx)
	return b, true
}

// HotQueryPut 被动写入热门查询结果（由调用方保证只写热门查询）。
// 超过 max 条时淘汰最久未被访问的条目。
func (c *Cache) HotQueryPut(ctx context.Context, node, key string, val []byte, max int64) {
	if max <= 0 {
		return
	}
	h := hotQHash + node
	idx := h + hotQIdx
	now := float64(time.Now().Unix())
	pipe := c.Pipeline()
	pipe.HSet(ctx, h, key, val)
	pipe.ZAdd(ctx, idx, redis.Z{Score: now, Member: key})
	pipe.Expire(ctx, h, hotQTTL)
	pipe.Expire(ctx, idx, hotQTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return
	}
	n, err := c.ZCard(ctx, idx).Result()
	if err != nil || n <= max {
		return
	}
	old, err := c.ZRangeWithScores(ctx, idx, 0, n-max-1).Result()
	if err != nil || len(old) == 0 {
		return
	}
	fields := make([]string, 0, len(old))
	zmembers := make([]interface{}, 0, len(old))
	for _, z := range old {
		fields = append(fields, z.Member.(string))
		zmembers = append(zmembers, z.Member)
	}
	pipe = c.Pipeline()
	pipe.ZRem(ctx, idx, zmembers...)
	pipe.HDel(ctx, h, fields...)
	pipe.Exec(ctx)
}

// HotQueryStats 返回本节点热门查询缓存条数，供后台展示。
func (c *Cache) HotQueryCount(ctx context.Context, node string) int64 {
	n, err := c.ZCard(ctx, hotQHash+node+hotQIdx).Result()
	if err != nil {
		return 0
	}
	return n
}

func (c *Cache) IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	n, err := c.Client.Incr(ctx, key).Result()
	if err == nil && n == 1 && ttl > 0 {
		c.Client.Expire(ctx, key, ttl)
	}
	return n, err
}
