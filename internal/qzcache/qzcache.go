// Package qzcache 是 Queryza 自研进程内缓存模块（QZCACHE）的 Go 封装。
//
// 底层为 C++（algo/qzcache.cpp，走 cgo）：分片哈希表 + 每分片 LRU + 每键 TTL，
// 另带固定窗口计数与 zset（热词榜）。相比普通 map：
//   - 64 分片降低锁竞争，热点 key 互不阻塞；
//   - 条目级 TTL 惰性过期 + 前缀淘汰（热门查询缓存按容量裁剪）；
//   - 计数/zset 语义与 Redis、MemCache 后端一致，可无痛切换。
//
// 缓存不持久化：数据均可从存储层重算。
package qzcache

/*
#cgo CFLAGS: -I${SRCDIR}/../../algo
#cgo LDFLAGS: -L${SRCDIR}/../../algo -lqzalgo -lstdc++ -lm
#include <stdlib.h>
#include "qzcache.h"
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
	"unsafe"
)

// Scored zset 成员及分数。
type Scored struct {
	Member string
	Score  float64
}

// Cache 一个 QZCACHE 实例；可并发使用（底层分片加锁）。
//
// 封装层 RWMutex 只保护生命周期：普通操作持读锁并发进入 C++，
// Close 持写锁等待所有在途操作结束后再释放底层指针，避免与 Close
// 并发时出现数据竞争或释放后使用。
type Cache struct {
	mu     sync.RWMutex
	c      *C.qzcache
	closed bool
}

// New 创建缓存。shards <=0 取 64；capPerShard <=0 不限制每分片条数。
func New(shards, capPerShard int) *Cache {
	if shards <= 0 {
		shards = 0 // 交给 C 侧取默认 64；避免负值经 C.int 截断成意外正分片数
	} else if shards > 1024 { // C 侧上限 1024，提前钳制避免 int -> C.int 截断
		shards = 1024
	}
	if capPerShard < 0 {
		capPerShard = 0
	} else if capPerShard > math.MaxInt32 {
		capPerShard = math.MaxInt32
	}
	c := C.qzcache_new(C.int(shards), C.int(capPerShard))
	if c == nil {
		return nil
	}
	return &Cache{c: c}
}

// Close 释放缓存；重复调用安全。
func (c *Cache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.c == nil {
		return
	}
	C.qzcache_free(c.c)
	c.c = nil
	c.closed = true
}

const maxTTLMs = 100 * 365 * 24 * 3600 * 1000

// ttlToMs 把 time.Duration 转成毫秒 TTL：<=0 表示永不过期；
// 0<ttl<1ms 向上取 1ms（避免意外变成永不过期）；上限 100 年防溢出。
func ttlToMs(ttl time.Duration) int64 {
	if ttl <= 0 {
		return 0
	}
	ms := ttl.Milliseconds()
	if ms <= 0 {
		ms = 1
	}
	if ms > maxTTLMs {
		ms = maxTTLMs
	}
	return ms
}

func cptr(b []byte) unsafe.Pointer {
	if len(b) == 0 {
		return nil
	}
	return unsafe.Pointer(&b[0])
}

// Set 写入/覆盖键值；ttl<=0 不过期。
func (c *Cache) Set(key, val []byte, ttl time.Duration) error {
	if c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	if len(key) == 0 {
		return errors.New("qzcache: key 不能为空")
	}
	if len(key) > math.MaxInt32 || len(val) > math.MaxInt32 {
		return errors.New("qzcache: key/value 超过 2GiB 上限")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	rc := C.qzcache_set(c.c, cptr(key), C.int(len(key)), cptr(val), C.int(len(val)), C.longlong(ttlToMs(ttl)))
	if rc != 0 {
		return errors.New("qzcache: 写入失败")
	}
	return nil
}

// Get 读取键值；返回独立拷贝。命中 (val, true, nil)，未命中 (nil, false, nil)。
func (c *Cache) Get(key []byte) ([]byte, bool, error) {
	if c == nil {
		return nil, false, errors.New("qzcache: 缓存已关闭")
	}
	if len(key) == 0 {
		return nil, false, nil
	}
	if len(key) > math.MaxInt32 {
		return nil, false, errors.New("qzcache: key 超过 2GiB 上限")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return nil, false, errors.New("qzcache: 缓存已关闭")
	}
	var out unsafe.Pointer
	var outlen C.int
	rc := C.qzcache_get(c.c, cptr(key), C.int(len(key)), &out, &outlen)
	if rc < 0 {
		if out != nil {
			C.qzcache_freebuf(out)
		}
		return nil, false, errors.New("qzcache: 读取失败")
	}
	if rc == 0 {
		return nil, false, nil
	}
	defer C.qzcache_freebuf(out)
	if out == nil || outlen <= 0 {
		return []byte{}, true, nil
	}
	return C.GoBytes(out, outlen), true, nil
}

// Touch 刷新已存在键的过期时间与最近访问时间，不覆盖值；ttl<=0 表示改为永不过期。
// 命中返回 true；不存在/已过期/已关闭返回 false。
func (c *Cache) Touch(key []byte, ttl time.Duration) bool {
	if c == nil || len(key) == 0 || len(key) > math.MaxInt32 {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return false
	}
	return C.qzcache_touch(c.c, cptr(key), C.int(len(key)), C.longlong(ttlToMs(ttl))) == 1
}

// Del 删除键。
func (c *Cache) Del(key []byte) error {
	if c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	if len(key) == 0 {
		return nil
	}
	if len(key) > math.MaxInt32 {
		return errors.New("qzcache: key 超过 2GiB 上限")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	if rc := C.qzcache_del(c.c, cptr(key), C.int(len(key))); rc != 0 {
		return errors.New("qzcache: 删除失败")
	}
	return nil
}

// Incr 固定窗口计数自增并返回新值；键不存在或已过期时从 1 开始并按 ttl 设定过期。
// 计数以 8 字节小端整数存储，与 store 层的 encodeCount/decodeCount 互通。
func (c *Cache) Incr(key []byte, ttl time.Duration) int64 {
	if c == nil || len(key) == 0 || len(key) > math.MaxInt32 {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return 0
	}
	return int64(C.qzcache_incr(c.c, cptr(key), C.int(len(key)), C.longlong(ttlToMs(ttl))))
}

// ZAdd 设置成员分数（覆盖）。
func (c *Cache) ZAdd(zkey, member []byte, score float64) error {
	if c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	if len(zkey) == 0 || len(member) == 0 {
		return errors.New("qzcache: zset key/member 不能为空")
	}
	if len(zkey) > math.MaxInt32 || len(member) > math.MaxInt32 {
		return errors.New("qzcache: zset key/member 超过 2GiB 上限")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	if rc := C.qzcache_zadd(c.c, cptr(zkey), C.int(len(zkey)), cptr(member), C.int(len(member)), C.double(score)); rc != 0 {
		return errors.New("qzcache: ZAdd 失败")
	}
	return nil
}

// ZIncr 原子累加成员分数并返回新分数。
func (c *Cache) ZIncr(zkey, member []byte, delta float64) float64 {
	if c == nil || len(zkey) == 0 || len(member) == 0 ||
		len(zkey) > math.MaxInt32 || len(member) > math.MaxInt32 {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return 0
	}
	return float64(C.qzcache_zincr(c.c, cptr(zkey), C.int(len(zkey)), cptr(member), C.int(len(member)), C.double(delta)))
}

// DelZSet 删除整个 zset；不存在也返回 nil。
func (c *Cache) DelZSet(zkey []byte) error {
	if c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	if len(zkey) == 0 {
		return nil
	}
	if len(zkey) > math.MaxInt32 {
		return errors.New("qzcache: zset key 超过 2GiB 上限")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	if rc := C.qzcache_del_zset(c.c, cptr(zkey), C.int(len(zkey))); rc != 0 {
		return errors.New("qzcache: 删除 zset 失败")
	}
	return nil
}

// ZTrim 只保留分数最高的 max 个成员；max<=0 不裁剪（与其他缓存后端一致）。
func (c *Cache) ZTrim(zkey []byte, max int64) error {
	if c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	if len(zkey) == 0 {
		return nil
	}
	if len(zkey) > math.MaxInt32 {
		return errors.New("qzcache: zset key 超过 2GiB 上限")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return errors.New("qzcache: 缓存已关闭")
	}
	if rc := C.qzcache_ztrim(c.c, cptr(zkey), C.int(len(zkey)), C.longlong(max)); rc != 0 {
		return errors.New("qzcache: ZTrim 失败")
	}
	return nil
}

// ZRevAll 按分数降序返回前 n 个成员（n<=0 全部）。
func (c *Cache) ZRevAll(zkey []byte, n int) ([]Scored, error) {
	if c == nil {
		return nil, errors.New("qzcache: 缓存已关闭")
	}
	if len(zkey) == 0 {
		return nil, nil
	}
	if len(zkey) > math.MaxInt32 {
		return nil, errors.New("qzcache: zset key 超过 2GiB 上限")
	}
	if n > math.MaxInt32 {
		n = math.MaxInt32
	} else if n < 0 {
		n = 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return nil, errors.New("qzcache: 缓存已关闭")
	}
	var out unsafe.Pointer
	var outlen C.int
	rc := C.qzcache_zrevall(c.c, cptr(zkey), C.int(len(zkey)), C.int(n), &out, &outlen)
	if rc < 0 {
		if out != nil {
			C.qzcache_freebuf(out)
		}
		return nil, errors.New("qzcache: ZRevAll 失败")
	}
	if rc == 0 || out == nil || outlen <= 0 {
		if out != nil {
			C.qzcache_freebuf(out)
		}
		return nil, nil
	}
	defer C.qzcache_freebuf(out)
	buf := C.GoBytes(out, outlen)
	// 每条结果最少 12 字节（score + mlen），先校验再分配，防伪造 rc 造成巨量切片分配；
	// 预分配容量设上限，避免大结果一次性预留过大切片。
	if int(rc) > len(buf)/12 {
		return nil, errors.New("qzcache: zset 结果编码损坏")
	}
	capHint := int(rc)
	if capHint > 1<<16 {
		capHint = 1 << 16
	}
	items := make([]Scored, 0, capHint)
	pos := 0
	for len(items) < int(rc) {
		if len(buf)-pos < 12 {
			return nil, errors.New("qzcache: zset 结果编码损坏")
		}
		score := math.Float64frombits(binary.LittleEndian.Uint64(buf[pos:]))
		pos += 8
		ml := int(binary.LittleEndian.Uint32(buf[pos:]))
		pos += 4
		if ml < 0 || ml > len(buf)-pos {
			return nil, errors.New("qzcache: zset 结果编码损坏")
		}
		items = append(items, Scored{Member: string(buf[pos : pos+ml]), Score: score})
		pos += ml
	}
	if pos != len(buf) {
		return nil, errors.New("qzcache: zset 结果编码损坏")
	}
	return items, nil
}

// Clear 清空所有数据。
func (c *Cache) Clear() {
	if c == nil {
		return
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return
	}
	C.qzcache_clear(c.c)
}

// Entries 当前有效条目数（kv 与 zset 成员各计 1）。
func (c *Cache) Entries() int64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return 0
	}
	return int64(C.qzcache_entries(c.c))
}

// EvictPrefix 把以 prefix 开头的 kv 条目按最久未访问淘汰到最多 max 条，返回剩余条数。
func (c *Cache) EvictPrefix(prefix []byte, max int64) int64 {
	if c == nil || len(prefix) == 0 || len(prefix) > math.MaxInt32 {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return 0
	}
	return int64(C.qzcache_evict_prefix(c.c, cptr(prefix), C.int(len(prefix)), C.longlong(max)))
}

// CountPrefix 统计以 prefix 开头的有效 kv 条目数。
func (c *Cache) CountPrefix(prefix []byte) int64 {
	if c == nil || len(prefix) == 0 || len(prefix) > math.MaxInt32 {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return 0
	}
	return int64(C.qzcache_count_prefix(c.c, cptr(prefix), C.int(len(prefix))))
}

// Stats 返回命中与未命中累计次数。
func (c *Cache) Stats() (hits, misses int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return 0, 0
	}
	var h, m C.longlong
	C.qzcache_stats(c.c, &h, &m)
	return int64(h), int64(m)
}

// String 便于调试展示。
func (c *Cache) String() string {
	if c == nil {
		return "qzcache(closed)"
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.c == nil {
		return "qzcache(closed)"
	}
	var h, m C.longlong
	C.qzcache_stats(c.c, &h, &m)
	n := int64(C.qzcache_entries(c.c))
	return fmt.Sprintf("qzcache(entries=%d hits=%d misses=%d)", n, int64(h), int64(m))
}
