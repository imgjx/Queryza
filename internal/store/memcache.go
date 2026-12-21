package store

import (
	"context"
	"math"
	"sort"
	"sync"
	"time"
)

// MemCache 进程内缓存：简单 map 实现（默认后端是 QZCACHE，memory 为轻量可选项）。
//
// 设计上刻意简单——map + 过期时间 + 一个每 30 秒扫一遍的回收协程。
// 不作为数据库使用：进程重启即清空，所有数据都能从存储层重算。
type MemCache struct {
	mu sync.RWMutex
	kv map[string]*memEntry
	z  map[string]map[string]float64
	// 热门查询的「最近访问时间」，与 kv 分开存，淘汰时只看这个
	hotAt map[string]time.Time

	stop chan struct{}
	once sync.Once
}

type memEntry struct {
	val []byte
	exp time.Time // 零值表示永不过期
	at  time.Time // 最近访问（LRU 兜底用）
}

// NewMemCache 创建内存缓存并启动后台回收。
func NewMemCache() *MemCache {
	m := &MemCache{
		kv:    make(map[string]*memEntry),
		z:     make(map[string]map[string]float64),
		hotAt: make(map[string]time.Time),
		stop:  make(chan struct{}),
	}
	go m.janitor()
	return m
}

// janitor 每 30 秒清一次过期键。缓存条目数量级在万以内，扫描成本可忽略。
func (m *MemCache) janitor() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case now := <-t.C:
			m.mu.Lock()
			for k, e := range m.kv {
				if !e.exp.IsZero() && now.After(e.exp) {
					delete(m.kv, k)
					delete(m.hotAt, k)
				}
			}
			// 热词桶只保留两天，跨天自然淘汰
			day := "qz:hot:" + now.Format("2006-01-02")
			prev := "qz:hot:" + now.AddDate(0, 0, -1).Format("2006-01-02")
			for k := range m.z {
				if len(k) > 7 && k[:7] == "qz:hot:" && k != day && k != prev {
					delete(m.z, k)
				}
			}
			m.mu.Unlock()
		}
	}
}

func (m *MemCache) Kind() string { return "memory" }

func (m *MemCache) Close() error {
	m.once.Do(func() { close(m.stop) })
	return nil
}

func (m *MemCache) SetJSON(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if ttl < 0 {
		ttl = 0
	}
	copied := append([]byte(nil), val...)
	now := time.Now()
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}
	m.mu.Lock()
	m.kv[key] = &memEntry{val: copied, exp: exp, at: now}
	m.mu.Unlock()
	return nil
}

func (m *MemCache) GetJSON(ctx context.Context, key string) ([]byte, bool) {
	now := time.Now()
	m.mu.RLock()
	e, ok := m.kv[key]
	if !ok {
		m.mu.RUnlock()
		return nil, false
	}
	if !e.exp.IsZero() && now.After(e.exp) {
		m.mu.RUnlock()
		m.mu.Lock()
		if cur, still := m.kv[key]; still && cur == e {
			delete(m.kv, key)
			delete(m.hotAt, key)
		}
		m.mu.Unlock()
		return nil, false
	}
	// 在锁内完成拷贝，避免与并发 HotQueryGet 续保/替换竞争
	val := append([]byte(nil), e.val...)
	m.mu.RUnlock()
	return val, true
}

// IncrHot 用与 Redis 版一致的 zset 结构（qz:hot:<day> → query 的累计次数），
// 这样后台「热门查询」列表在两种后端下读的是同一份数据形状。
func (m *MemCache) IncrHot(ctx context.Context, query string) int64 {
	key := "qz:hot:" + time.Now().Format("2006-01-02")
	m.mu.Lock()
	z, ok := m.z[key]
	if !ok {
		z = make(map[string]float64)
		m.z[key] = z
	}
	z[query]++
	n := int64(z[query])
	m.mu.Unlock()
	return n
}

func (m *MemCache) HotQueryGet(ctx context.Context, node, key string) ([]byte, bool) {
	ck := "qz:hotq:" + node + "|" + key
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.kv[ck]
	if !ok {
		return nil, false
	}
	if !e.exp.IsZero() && now.After(e.exp) {
		delete(m.kv, ck)
		delete(m.hotAt, ck)
		return nil, false
	}
	// 命中即续保活；在同一把锁内完成拷贝，避免与并发写入/过期删除竞争
	e.at = now
	e.exp = now.Add(hotQTTL)
	m.hotAt[ck] = now
	return append([]byte(nil), e.val...), true
}

func (m *MemCache) HotQueryPut(ctx context.Context, node, key string, val []byte, max int64) {
	if max <= 0 {
		return
	}
	ck := "qz:hotq:" + node + "|" + key
	now := time.Now()
	m.mu.Lock()
	m.kv[ck] = &memEntry{val: append([]byte(nil), val...), exp: now.Add(hotQTTL), at: now}
	m.hotAt[ck] = now
	// 超出容量：按最近访问时间淘汰最旧的（只看本节点前缀）
	if int64(m.countPrefixLocked("qz:hotq:"+node+"|", now)) > max {
		type kv struct {
			k  string
			at time.Time
		}
		list := make([]kv, 0, len(m.hotAt))
		p := "qz:hotq:" + node + "|"
		for k, at := range m.hotAt {
			if len(k) >= len(p) && k[:len(p)] == p {
				e, ok := m.kv[k]
				if !ok || (!e.exp.IsZero() && now.After(e.exp)) {
					delete(m.hotAt, k)
					delete(m.kv, k)
					continue
				}
				list = append(list, kv{k, at})
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].at.Before(list[j].at) })
		over := int(int64(len(list)) - max)
		for i := 0; i < over && i < len(list); i++ {
			delete(m.kv, list[i].k)
			delete(m.hotAt, list[i].k)
		}
	}
	m.mu.Unlock()
}

// countPrefixLocked 统计以 p 开头的有效（未过期）缓存条数（调用方持锁）。
func (m *MemCache) countPrefixLocked(p string, now time.Time) int {
	n := 0
	for k, e := range m.kv {
		if len(k) >= len(p) && k[:len(p)] == p {
			if !e.exp.IsZero() && now.After(e.exp) {
				continue
			}
			n++
		}
	}
	return n
}

func (m *MemCache) HotQueryCount(ctx context.Context, node string) int64 {
	now := time.Now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	return int64(m.countPrefixLocked("qz:hotq:"+node+"|", now))
}

func (m *MemCache) IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.kv[key]
	if ok && !e.exp.IsZero() && now.After(e.exp) {
		ok = false
	}
	if !ok {
		var exp time.Time
		if ttl > 0 {
			exp = now.Add(ttl)
		}
		m.kv[key] = &memEntry{val: encodeCount(1), exp: exp, at: now}
		return 1, nil
	}
	n := decodeCount(e.val)
	if n < int64(^uint64(0)>>1) {
		n++
	}
	e.val = encodeCount(n)
	e.at = now
	return n, nil
}

func (m *MemCache) ZAddScored(ctx context.Context, key string, score float64, member string) {
	if math.IsNaN(score) || math.IsInf(score, 0) {
		return // 与 QZCACHE 一致：拒绝非有限分数，避免破坏排序
	}
	m.mu.Lock()
	z, ok := m.z[key]
	if !ok {
		z = make(map[string]float64)
		m.z[key] = z
	}
	z[member] = score
	m.mu.Unlock()
}

// ZTrim 只保留分数最高的 max 个成员。
func (m *MemCache) ZTrim(ctx context.Context, key string, max int64) {
	if max <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	z, ok := m.z[key]
	if !ok || int64(len(z)) <= max {
		return
	}
	type kv struct {
		k string
		s float64
	}
	list := make([]kv, 0, len(z))
	for k, s := range z {
		list = append(list, kv{k, s})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].s > list[j].s })
	for i := int(max); i < len(list); i++ {
		delete(z, list[i].k)
	}
}

func (m *MemCache) ZRevAll(ctx context.Context, key string, n int) ([]Scored, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	z, ok := m.z[key]
	if !ok {
		return nil, nil
	}
	list := make([]Scored, 0, len(z))
	for k, s := range z {
		list = append(list, Scored{Member: k, Score: s})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Score > list[j].Score })
	if n > 0 && len(list) > n {
		list = list[:n]
	}
	return list, nil
}

// 计数器在内存里用 8 字节小端整数，语义与 Redis INCR 一致。
func encodeCount(n int64) []byte {
	b := make([]byte, 8)
	for i := 0; i < 8; i++ {
		b[i] = byte(n >> (8 * i))
	}
	return b
}

func decodeCount(b []byte) int64 {
	if len(b) < 8 {
		return 0
	}
	var n int64
	for i := 0; i < 8; i++ {
		n |= int64(b[i]) << (8 * i)
	}
	return n
}
