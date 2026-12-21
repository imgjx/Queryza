package qzcache

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestSetGetDelTTL(t *testing.T) {
	c := New(0, 0)
	if c == nil {
		t.Fatal("New 返回 nil")
	}
	defer c.Close()

	if err := c.Set([]byte("k"), []byte("v"), time.Minute); err != nil {
		t.Fatal(err)
	}
	v, ok, err := c.Get([]byte("k"))
	if err != nil || !ok || string(v) != "v" {
		t.Fatalf("get: %q %v %v", v, ok, err)
	}
	// 覆盖 + 空值
	if err := c.Set([]byte("k"), []byte{}, time.Minute); err != nil {
		t.Fatal(err)
	}
	v, ok, err = c.Get([]byte("k"))
	if err != nil || !ok || len(v) != 0 {
		t.Fatalf("empty value: %q %v %v", v, ok, err)
	}
	// 删除
	if err := c.Del([]byte("k")); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := c.Get([]byte("k")); ok {
		t.Fatal("删除后仍命中")
	}
	// TTL 过期
	if err := c.Set([]byte("e"), []byte("x"), 60*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := c.Get([]byte("e")); !ok {
		t.Fatal("未过期应命中")
	}
	time.Sleep(90 * time.Millisecond)
	if _, ok, _ := c.Get([]byte("e")); ok {
		t.Fatal("过期后仍命中")
	}
	// 亚毫秒 TTL 不能退化为永不过期
	if err := c.Set([]byte("sub"), []byte("x"), 500*time.Microsecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, ok, _ := c.Get([]byte("sub")); ok {
		t.Fatal("亚毫秒 TTL 应约 1ms 后过期")
	}
	// 非法参数
	if err := c.Set(nil, []byte("v"), 0); err == nil {
		t.Fatal("空 key 应报错")
	}
	if _, ok, err := c.Get(nil); ok || err != nil {
		t.Fatalf("空 key get 应 miss: %v %v", ok, err)
	}
}

func TestTouchRefresh(t *testing.T) {
	c := New(0, 0)
	if c == nil {
		t.Fatal("New 返回 nil")
	}
	defer c.Close()
	if c.Touch([]byte("missing"), time.Second) {
		t.Fatal("不存在的键 Touch 应返回 false")
	}
	if err := c.Set([]byte("k"), []byte("v"), 70*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if !c.Touch([]byte("k"), 500*time.Millisecond) {
		t.Fatal("未过期键 Touch 应命中")
	}
	v, ok, err := c.Get([]byte("k"))
	if err != nil || !ok || string(v) != "v" {
		t.Fatalf("Touch 不应覆盖值: %q %v %v", v, ok, err)
	}
	time.Sleep(60 * time.Millisecond)
	if _, ok, _ := c.Get([]byte("k")); !ok {
		t.Fatal("Touch 后应已延长 TTL")
	}
	// Touch(ttl<=0) 改为永不过期
	if !c.Touch([]byte("k"), 0) {
		t.Fatal("Touch(0) 应命中")
	}
	time.Sleep(20 * time.Millisecond)
	if _, ok, _ := c.Get([]byte("k")); !ok {
		t.Fatal("TTL 应已清除")
	}
	// 已过期键 Touch 返回 false 并被清理
	if err := c.Set([]byte("e"), []byte("x"), 2*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if c.Touch([]byte("e"), time.Minute) {
		t.Fatal("过期键 Touch 应返回 false")
	}
	if _, ok, _ := c.Get([]byte("e")); ok {
		t.Fatal("过期键应已被清理")
	}
}

func TestIncrSemantics(t *testing.T) {
	c := New(0, 0)
	defer c.Close()
	if n := c.Incr([]byte("cnt"), 80*time.Millisecond); n != 1 {
		t.Fatalf("首次应为 1，实际 %d", n)
	}
	if n := c.Incr([]byte("cnt"), 0); n != 2 {
		t.Fatalf("第二次应为 2，实际 %d", n)
	}
	// 值以 8 字节小端整数存储，与 store 层 encodeCount 一致
	v, ok, err := c.Get([]byte("cnt"))
	if err != nil || !ok || len(v) != 8 || int64(binary.LittleEndian.Uint64(v)) != 2 {
		t.Fatalf("计数存储格式异常: %v %v %v", v, ok, err)
	}
	time.Sleep(110 * time.Millisecond)
	if n := c.Incr([]byte("cnt"), 0); n != 1 {
		t.Fatalf("过期后应重置为 1，实际 %d", n)
	}
}

func TestZSet(t *testing.T) {
	c := New(0, 0)
	defer c.Close()
	if err := c.ZAdd([]byte("z"), []byte("a"), 1); err != nil {
		t.Fatal(err)
	}
	_ = c.ZAdd([]byte("z"), []byte("b"), 2)
	_ = c.ZAdd([]byte("z"), []byte("c"), 3)
	_ = c.ZAdd([]byte("z"), []byte("b"), 5) // 覆盖
	if s := c.ZIncr([]byte("z"), []byte("a"), 2.5); s != 3.5 {
		t.Fatalf("zincr=%.2f", s)
	}
	if s := c.ZIncr([]byte("z"), []byte("d"), 1); s != 1 {
		t.Fatalf("zincr new=%.2f", s)
	}
	items, err := c.ZRevAll([]byte("z"), 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []Scored{{"b", 5}, {"a", 3.5}, {"c", 3}, {"d", 1}}
	if len(items) != len(want) {
		t.Fatalf("items=%+v", items)
	}
	for i := range want {
		if items[i] != want[i] {
			t.Fatalf("idx %d got %+v want %+v", i, items[i], want[i])
		}
	}
	// n 截断
	top2, err := c.ZRevAll([]byte("z"), 2)
	if err != nil || len(top2) != 2 || top2[0].Member != "b" || top2[1].Member != "a" {
		t.Fatalf("top2=%+v err=%v", top2, err)
	}
	// 同分按 member 升序
	_ = c.ZAdd([]byte("tie"), []byte("y"), 1)
	_ = c.ZAdd([]byte("tie"), []byte("x"), 1)
	tie, _ := c.ZRevAll([]byte("tie"), 0)
	if len(tie) != 2 || tie[0].Member != "x" || tie[1].Member != "y" {
		t.Fatalf("tie order=%+v", tie)
	}
	// trim 保留最高分
	if err := c.ZTrim([]byte("z"), 2); err != nil {
		t.Fatal(err)
	}
	items, _ = c.ZRevAll([]byte("z"), 0)
	if len(items) != 2 || items[0].Member != "b" || items[1].Member != "a" {
		t.Fatalf("after trim=%+v", items)
	}
	// max<=0 不裁剪（与 MemCache / Redis 后端一致）
	if err := c.ZTrim([]byte("z"), 0); err != nil {
		t.Fatal(err)
	}
	if items, _ = c.ZRevAll([]byte("z"), 0); len(items) != 2 {
		t.Fatalf("trim(0) 应不裁剪: %+v", items)
	}
	if items, err := c.ZRevAll([]byte("nope"), 0); err != nil || len(items) != 0 {
		t.Fatalf("missing zset=%+v %v", items, err)
	}
}

func TestEntriesExcludesExpiredAndDelZSet(t *testing.T) {
	c := New(4, 0)
	defer c.Close()
	if err := c.Set([]byte("keep"), []byte("v"), 0); err != nil {
		t.Fatal(err)
	}
	if err := c.Set([]byte("gone"), []byte("v"), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := c.ZAdd([]byte("z"), []byte("m"), 1); err != nil {
		t.Fatal(err)
	}
	time.Sleep(8 * time.Millisecond)
	// keep + zset 成员；已过期但尚未惰性清理的 gone 不计入
	if e := c.Entries(); e != 2 {
		t.Fatalf("entries 应排除过期条目: %d", e)
	}
	if err := c.DelZSet([]byte("z")); err != nil {
		t.Fatal(err)
	}
	if err := c.DelZSet([]byte("nosuch")); err != nil {
		t.Fatalf("删除不存在的 zset 应成功: %v", err)
	}
	if err := c.DelZSet(nil); err != nil {
		t.Fatalf("空 zset key 应无操作: %v", err)
	}
	if items, err := c.ZRevAll([]byte("z"), 0); err != nil || len(items) != 0 {
		t.Fatalf("DelZSet 后仍读到成员: %+v %v", items, err)
	}
	if e := c.Entries(); e != 1 {
		t.Fatalf("DelZSet 后 entries=%d", e)
	}
}

func TestPrefixCountEvict(t *testing.T) {
	c := New(0, 0)
	defer c.Close()
	_ = c.Set([]byte("hotq:n1|a"), []byte("A"), time.Hour)
	time.Sleep(3 * time.Millisecond)
	_ = c.Set([]byte("hotq:n1|b"), []byte("B"), time.Hour)
	time.Sleep(3 * time.Millisecond)
	_ = c.Set([]byte("hotq:n1|c"), []byte("C"), time.Hour)
	_ = c.Set([]byte("hotq:n2|x"), []byte("X"), time.Hour)
	if n := c.CountPrefix([]byte("hotq:n1|")); n != 3 {
		t.Fatalf("count=%d", n)
	}
	// 访问 a 使其成为最近使用，b 变最旧
	if _, ok, _ := c.Get([]byte("hotq:n1|a")); !ok {
		t.Fatal("a should hit")
	}
	if left := c.EvictPrefix([]byte("hotq:n1|"), 2); left != 2 {
		t.Fatalf("evict left=%d", left)
	}
	if _, ok, _ := c.Get([]byte("hotq:n1|b")); ok {
		t.Fatal("最久未访问的 b 应被淘汰")
	}
	if _, ok, _ := c.Get([]byte("hotq:n1|a")); !ok {
		t.Fatal("a 应保留")
	}
	if _, ok, _ := c.Get([]byte("hotq:n1|c")); !ok {
		t.Fatal("c 应保留")
	}
	if _, ok, _ := c.Get([]byte("hotq:n2|x")); !ok {
		t.Fatal("其他前缀不应受影响")
	}
}

func TestStatsEntriesClear(t *testing.T) {
	c := New(16, 3)
	defer c.Close()
	if _, ok, _ := c.Get([]byte("miss")); ok {
		t.Fatal("miss 应不命中")
	}
	_ = c.Set([]byte("k"), []byte("v"), 0)
	_, _, _ = c.Get([]byte("k"))
	h, m := c.Stats()
	if h != 1 || m != 1 {
		t.Fatalf("stats hits=%d misses=%d", h, m)
	}
	_ = c.ZAdd([]byte("z"), []byte("m"), 1)
	if e := c.Entries(); e != 2 {
		t.Fatalf("entries=%d", e)
	}
	c.Clear()
	if c.Entries() != 0 {
		t.Fatalf("clear 后 entries=%d", c.Entries())
	}
	if n := c.Incr([]byte("c"), 0); n != 1 {
		t.Fatalf("clear 后计数应从 1 开始: %d", n)
	}
}

func TestNewClampsExtremeArgs(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("仅在 64 位 int 下可构造超出 int32 的参数")
	}
	c := New(-int(uint32(0xFFFFFFFF))+16, -1)
	if c == nil {
		t.Fatal("New 应回落到默认分片数而不是失败")
	}
	defer c.Close()
	if err := c.Set([]byte("k"), []byte("v"), 0); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := c.Get([]byte("k")); err != nil || !ok || string(v) != "v" {
		t.Fatalf("读写失败: %q %v %v", v, ok, err)
	}
}

func TestConcurrentAndClosed(t *testing.T) {
	c := New(0, 0)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				k := []byte(fmt.Sprintf("k%d-%d", id, i%17))
				_ = c.Set(k, []byte("v"), time.Minute)
				_, _, _ = c.Get(k)
				c.Incr([]byte("counter"), 0)
				c.ZIncr([]byte("zb"), []byte("hot"), 1)
				_, _ = c.ZRevAll([]byte("zb"), 5)
			}
		}(g)
	}
	wg.Wait()
	if n := c.Incr([]byte("counter"), 0); n != 8*300+1 {
		t.Fatalf("并发计数丢失: %d", n)
	}
	items, _ := c.ZRevAll([]byte("zb"), 1)
	if len(items) != 1 || items[0].Score != 8*300 {
		t.Fatalf("并发 zset 丢失: %+v", items)
	}
	c.Close()
	c.Close() // 幂等
	if err := c.Set([]byte("k"), []byte("v"), 0); err == nil {
		t.Fatal("关闭后 Set 应报错")
	}
	if _, _, err := c.Get([]byte("k")); err == nil {
		t.Fatal("关闭后 Get 应报错")
	}
	if c.Incr([]byte("c"), 0) != 0 {
		t.Fatal("关闭后 Incr 应返回 0")
	}
	if _, err := c.ZRevAll([]byte("z"), 1); err == nil {
		t.Fatal("关闭后 ZRevAll 应报错")
	}
	// nil 安全
	var nilc *Cache
	nilc.Close()
	if err := nilc.Set([]byte("a"), nil, 0); err == nil {
		t.Fatal("nil cache 应报错")
	}
	if _, ok, err := nilc.Get([]byte("a")); ok || err == nil {
		t.Fatal("nil cache Get 应报错")
	}
}

// Close 与并发读写同时发生时不能有数据竞争或释放后使用。
func TestConcurrentClose(t *testing.T) {
	for round := 0; round < 10; round++ {
		c := New(8, 64)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for i := 0; i < 200; i++ {
					k := []byte(fmt.Sprintf("k%d-%d", id, i%23))
					_ = c.Set(k, []byte("v"), time.Minute)
					_, _, _ = c.Get(k)
					c.Incr([]byte("cnt"), 0)
					c.ZIncr([]byte("z"), []byte("m"), 1)
					_, _ = c.ZRevAll([]byte("z"), 5)
					_ = c.Entries()
					_, _ = c.Stats()
					_ = c.CountPrefix([]byte("k"))
					_ = c.String()
				}
			}(g)
		}
		close(start)
		c.Close()
		wg.Wait()
	}
}

// 超大的 n 不能被 C.int 截断成小数（例如 2^32+1 截断成 1 只返回 1 条）。
func TestZRevAllHugeNClamped(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("仅在 64 位 int 下可构造超过 int32 的 n")
	}
	c := New(0, 0)
	defer c.Close()
	for _, m := range []string{"a", "b", "c"} {
		_ = c.ZAdd([]byte("z"), []byte(m), 1)
	}
	items, err := c.ZRevAll([]byte("z"), int(1<<32)+1)
	if err != nil || len(items) != 3 {
		t.Fatalf("超大 n 应等价于全部返回: len=%d err=%v", len(items), err)
	}
}

func TestZSetRejectsNonFiniteScores(t *testing.T) {
	c := New(0, 0)
	defer c.Close()
	nan := math.NaN()
	inf := math.Inf(1)
	if err := c.ZAdd([]byte("z"), []byte("a"), nan); err == nil {
		t.Fatal("NaN 分数应被拒绝")
	}
	if err := c.ZAdd([]byte("z"), []byte("a"), inf); err == nil {
		t.Fatal("Inf 分数应被拒绝")
	}
	if items, err := c.ZRevAll([]byte("z"), 0); err != nil || len(items) != 0 {
		t.Fatalf("拒绝后不应写入成员: %+v %v", items, err)
	}
	if err := c.ZAdd([]byte("z"), []byte("a"), 1); err != nil {
		t.Fatal(err)
	}
	if s := c.ZIncr([]byte("z"), []byte("a"), nan); s != 0 {
		t.Fatalf("NaN delta 应失败: %v", s)
	}
	if s := c.ZIncr([]byte("z"), []byte("a"), inf); s != 0 {
		t.Fatalf("Inf delta 应失败: %v", s)
	}
	// 溢出到 Inf 后应保持原分数
	if err := c.ZAdd([]byte("z"), []byte("b"), math.MaxFloat64); err != nil {
		t.Fatal(err)
	}
	if s := c.ZIncr([]byte("z"), []byte("b"), math.MaxFloat64); s != 0 {
		t.Fatalf("溢出应被拒绝: %v", s)
	}
	items, err := c.ZRevAll([]byte("z"), 0)
	if err != nil || len(items) != 2 {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	for _, it := range items {
		if math.IsNaN(it.Score) || math.IsInf(it.Score, 0) {
			t.Fatalf("集合中出现非有限分数: %+v", it)
		}
		if it.Member == "b" && it.Score != math.MaxFloat64 {
			t.Fatalf("溢出后原分数应保持不变: %+v", it)
		}
	}
}

// 计数高位为 1（负数位模式）时解码不能触发有符号移位 UB，应正常 +1。
func TestIncrNegativeBitPatternSafe(t *testing.T) {
	c := New(0, 0)
	defer c.Close()
	buf := []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	if err := c.Set([]byte("neg"), buf, 0); err != nil {
		t.Fatal(err)
	}
	if n := c.Incr([]byte("neg"), 0); n != 0 {
		t.Fatalf("-1 自增后应为 0，实际 %d", n)
	}
	v, ok, err := c.Get([]byte("neg"))
	if err != nil || !ok || len(v) != 8 || binary.LittleEndian.Uint64(v) != 0 {
		t.Fatalf("存储结果异常: %v %v %v", v, ok, err)
	}
}

// 计数达到 LLONG_MAX 后应饱和，不能触发有符号溢出 UB 或回绕成负数。
func TestIncrSaturatesAtMaxInt64(t *testing.T) {
	c := New(0, 0)
	defer c.Close()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(math.MaxInt64))
	if err := c.Set([]byte("cnt"), buf[:], 0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if n := c.Incr([]byte("cnt"), 0); n != math.MaxInt64 {
			t.Fatalf("应在 MaxInt64 饱和，实际 %d", n)
		}
	}
}
