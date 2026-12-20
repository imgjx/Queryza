package qzpack

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// ---------- 测试用 CRC32C 与原始文件构造器 ----------

var testCRCTable [256]uint32

func init() {
	for i := 0; i < 256; i++ {
		c := uint32(i)
		for k := 0; k < 8; k++ {
			if c&1 != 0 {
				c = 0x82F63B78 ^ (c >> 1)
			} else {
				c >>= 1
			}
		}
		testCRCTable[i] = c
	}
}

func testCrc32c(b []byte) uint32 {
	c := ^uint32(0)
	for _, x := range b {
		c = testCRCTable[byte(c)^x] ^ (c >> 8)
	}
	return ^c
}

func appendU32(dst []byte, v uint32) []byte {
	var tmp [4]byte
	binary.LittleEndian.PutUint32(tmp[:], v)
	return append(dst, tmp[:]...)
}
func appendU64(dst []byte, v uint64) []byte {
	var tmp [8]byte
	binary.LittleEndian.PutUint64(tmp[:], v)
	return append(dst, tmp[:]...)
}
func appendUvarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

// encodeRecs 生成一个合法块 payload。
func encodeRecs(recs []Entry) []byte {
	var b []byte
	b = appendUvarint(b, uint64(len(recs)))
	var prev []byte
	for _, r := range recs {
		shared := 0
		for shared < len(prev) && shared < len(r.Key) && prev[shared] == r.Key[shared] {
			shared++
		}
		b = appendUvarint(b, uint64(shared))
		b = appendUvarint(b, uint64(len(r.Key)-shared))
		b = appendUvarint(b, uint64(len(r.Value)))
		b = append(b, r.Key[shared:]...)
		b = append(b, r.Value...)
		prev = r.Key
	}
	return b
}

// rawSpec 允许逐项控制原始文件布局；零值字段按自然值填充。
type rawSpec struct {
	payloads     [][]byte // 每个块的 payload
	firstKeys    [][]byte // 索引里的首 key
	blockLens    []uint32 // 索引里的帧长度（覆盖自然值）
	blockOffs    []uint64 // 索引里的绝对偏移（覆盖自然值，要求非递减）
	indexTrail   []byte   // 索引 payload 尾部的多余字节
	bloomBits    []byte   // Bloom 位图（默认由 bloomKeys 生成）
	bloomKeys    [][]byte // 写入 Bloom 的 key（默认仅 firstKeys）
	footerKeyCnt *uint64
	footerMut    func(ft []byte) // 写 footer 前篡改内容（不重算 CRC 时由调用方自行处理）
}

func testMix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

func testBloomBits(keys [][]byte) []byte {
	nbits := uint64(len(keys) * 10)
	if nbits < 64 {
		nbits = 64
	}
	nbits = ((nbits + 7) / 8) * 8
	bits := make([]byte, nbits/8)
	for _, k := range keys {
		h1 := uint64(1469598103934665603)
		for _, b := range k {
			h1 ^= uint64(b)
			h1 *= 1099511628211
		}
		h2 := testMix64(h1^0x9e3779b97f4a7c15) | 1
		for i := uint64(0); i < 7; i++ {
			h := (h1 + i*h2) % nbits
			bits[h>>3] |= 1 << (h & 7)
		}
	}
	return bits
}

func buildRaw(spec rawSpec) []byte {
	var data []byte
	natOffs := make([]uint64, len(spec.payloads))
	natLens := make([]uint32, len(spec.payloads))
	for i, p := range spec.payloads {
		natOffs[i] = uint64(len(data))
		var f []byte
		f = appendU32(f, uint32(len(p)))
		f = appendU32(f, testCrc32c(p))
		f = append(f, p...)
		natLens[i] = uint32(len(f))
		data = append(data, f...)
	}
	offs := spec.blockOffs
	if offs == nil {
		offs = natOffs
	}
	lens := spec.blockLens
	if lens == nil {
		lens = natLens
	}
	firstKeys := spec.firstKeys
	if firstKeys == nil {
		firstKeys = make([][]byte, len(spec.payloads))
		for i := range firstKeys {
			firstKeys[i] = []byte{byte('a' + i)}
		}
	}
	indexOff := uint64(len(data))
	var idx []byte
	idx = appendUvarint(idx, uint64(len(firstKeys)))
	var prev uint64
	for i := range firstKeys {
		idx = appendUvarint(idx, uint64(len(firstKeys[i])))
		idx = append(idx, firstKeys[i]...)
		idx = appendUvarint(idx, offs[i]-prev)
		idx = appendUvarint(idx, uint64(lens[i]))
		prev = offs[i]
	}
	idx = append(idx, spec.indexTrail...)
	var indexFrame []byte
	indexFrame = appendU32(indexFrame, uint32(len(idx)))
	indexFrame = appendU32(indexFrame, testCrc32c(idx))
	indexFrame = append(indexFrame, idx...)
	data = append(data, indexFrame...)

	bloomBits := spec.bloomBits
	if bloomBits == nil {
		keys := spec.bloomKeys
		if keys == nil {
			keys = firstKeys
		}
		bloomBits = testBloomBits(keys)
	}
	bloomOff := uint64(len(data))
	var bloomFrame []byte
	bloomFrame = appendU32(bloomFrame, uint32(len(bloomBits)))
	bloomFrame = appendU32(bloomFrame, testCrc32c(bloomBits))
	bloomFrame = append(bloomFrame, bloomBits...)
	data = append(data, bloomFrame...)

	keyCnt := uint64(len(spec.payloads))
	if spec.footerKeyCnt != nil {
		keyCnt = *spec.footerKeyCnt
	}
	ft := make([]byte, 0, 68)
	ft = append(ft, []byte("QZPACK1\x00")...)
	ft = appendU32(ft, 1) // version
	ft = appendU32(ft, 0) // flags
	ft = appendU64(ft, keyCnt)
	ft = appendU64(ft, uint64(len(firstKeys)))
	ft = appendU64(ft, indexOff)
	ft = appendU32(ft, uint32(len(idx)))
	ft = appendU32(ft, testCrc32c(idx))
	ft = appendU64(ft, bloomOff)
	ft = appendU32(ft, uint32(len(bloomBits)))
	ft = appendU32(ft, testCrc32c(bloomBits))
	if spec.footerMut != nil {
		spec.footerMut(ft)
	}
	ft = appendU32(ft, testCrc32c(ft))
	return append(data, ft...)
}

func writeRaw(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "raw.qzp")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// ---------- 基础边界 ----------

func TestEmptyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "empty.qzp")
	if err := WriteFile(p, nil, 0); err != nil {
		t.Fatal(err)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != 0 {
		t.Fatalf("count=%d", r.Count())
	}
	if v, ok, err := r.Get([]byte("x")); err != nil || ok || v != nil {
		t.Fatalf("get empty: %v %v %v", v, ok, err)
	}
	if all, err := r.Scan(nil, nil, 0); err != nil || len(all) != 0 {
		t.Fatalf("scan empty: %v %v", all, err)
	}
}

func TestScanBoundariesAndBinaryKeys(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "b.qzp")
	keys := [][]byte{
		{'a'}, {'a', 0}, {'a', 0, 0}, {'a', 'a'}, {'a', 'b'},
		{'b'}, {'b', 0xff}, {'c'}, {'c', 'c'},
	}
	var entries []Entry
	for i, k := range keys {
		entries = append(entries, Entry{Key: k, Value: []byte(fmt.Sprintf("v%d", i))})
	}
	sort.Slice(entries, func(i, j int) bool { return bytes.Compare(entries[i].Key, entries[j].Key) < 0 })
	for _, bs := range []int{0, 16, 64} {
		if err := WriteFile(p, entries, bs); err != nil {
			t.Fatal(err)
		}
		r, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if r.Count() != int64(len(entries)) {
			t.Fatalf("count=%d", r.Count())
		}
		// 每个 key 可点查
		for _, e := range entries {
			v, ok, err := r.Get(e.Key)
			if err != nil || !ok || !bytes.Equal(v, e.Value) {
				t.Fatalf("get %v: %q %v %v", e.Key, v, ok, err)
			}
		}
		// 空上界（非 nil 空切片）区间必为空
		if got, err := r.Scan(nil, []byte{}, 0); err != nil || len(got) != 0 {
			t.Fatalf("empty end: %v %v", got, err)
		}
		// start == end -> 空
		if got, err := r.Scan([]byte("b"), []byte("b"), 0); err != nil || len(got) != 0 {
			t.Fatalf("start==end: %v %v", got, err)
		}
		// end < start -> 空
		if got, err := r.Scan([]byte("c"), []byte("a"), 0); err != nil || len(got) != 0 {
			t.Fatalf("end<start: %v %v", got, err)
		}
		// 全量扫描
		all, err := r.Scan(nil, nil, 0)
		if err != nil || len(all) != len(entries) {
			t.Fatalf("scan all: %d %v", len(all), err)
		}
		for i := range entries {
			if !bytes.Equal(all[i].Key, entries[i].Key) || !bytes.Equal(all[i].Value, entries[i].Value) {
				t.Fatalf("scan all[%d]=%v want %v", i, all[i], entries[i])
			}
		}
		// 每个区间 + limit
		for i := 0; i < len(entries); i++ {
			for j := i; j < len(entries); j++ {
				for _, lim := range []int{0, 1, 2} {
					got, err := r.Scan(entries[i].Key, entries[j].Key, lim)
					if err != nil {
						t.Fatal(err)
					}
					want := entries[i:j] // [start, end)
					if lim > 0 && len(want) > lim {
						want = want[:lim]
					}
					if len(got) != len(want) {
						t.Fatalf("scan [%d,%d) lim=%d: got %d want %d", i, j, lim, len(got), len(want))
					}
					for k := range want {
						if !bytes.Equal(got[k].Key, want[k].Key) || !bytes.Equal(got[k].Value, want[k].Value) {
							t.Fatalf("scan mismatch")
						}
					}
				}
			}
		}
		// 超出范围的 start
		if got, err := r.Scan([]byte("zzz"), nil, 0); err != nil || len(got) != 0 {
			t.Fatalf("beyond end: %v %v", got, err)
		}
		r.Close()
	}
}

func TestWriterErrorsAndAtomicity(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.qzp")
	if err := WriteFile(p, []Entry{{Key: []byte("k"), Value: []byte("old")}}, 0); err != nil {
		t.Fatal(err)
	}
	orig, _ := os.ReadFile(p)

	// 放弃写入：Close 清理临时文件，原文件不变
	w, err := OpenWriter(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Add([]byte("a"), []byte("new")); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if b, _ := os.ReadFile(p); !bytes.Equal(b, orig) {
		t.Fatal("放弃写入后原文件被改动")
	}
	assertNoTemp(t, dir)

	// 顺序错误 -> Add 失败，Finish 仍可成功，只包含已接受记录
	w, _ = OpenWriter(p, 0)
	_ = w.Add([]byte("b"), []byte("1"))
	if err := w.Add([]byte("a"), []byte("2")); err == nil {
		t.Fatal("应拒绝逆序")
	}
	if err := w.Add([]byte("b"), []byte("3")); err == nil {
		t.Fatal("应拒绝重复")
	}
	if err := w.Add(nil, []byte("x")); err == nil {
		t.Fatal("应拒绝空 key")
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := w.Finish(); err == nil {
		t.Fatal("重复 Finish 应报错")
	}
	w.Close()
	assertNoTemp(t, dir)
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if r.Count() != 1 {
		t.Fatalf("count=%d", r.Count())
	}
	r.Close()

	// NUL 路径被拒绝
	if _, err := OpenWriter("bad\x00path", 0); err == nil {
		t.Fatal("NUL 路径应报错")
	}
	if _, err := Open("bad\x00path"); err == nil {
		t.Fatal("NUL 路径应报错")
	}
	if _, err := Open(filepath.Join(dir, "missing.qzp")); err == nil {
		t.Fatal("不存在文件应报错")
	}
}

func assertNoTemp(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp.") {
			t.Fatalf("残留临时文件: %s", e.Name())
		}
	}
}

// ---------- 损坏矩阵：任意单字节翻转不得崩溃、不得给出错误数据 ----------

func TestSingleByteCorruptionMatrix(t *testing.T) {
	dir := t.TempDir()
	origPath := filepath.Join(dir, "orig.qzp")
	var entries []Entry
	for i := 0; i < 12; i++ {
		entries = append(entries, Entry{
			Key:   []byte(fmt.Sprintf("key:%03d", i)),
			Value: []byte(fmt.Sprintf("value-%d-常见中文", i)),
		})
	}
	if err := WriteFile(origPath, entries, 64); err != nil {
		t.Fatal(err)
	}
	orig, _ := os.ReadFile(origPath)
	badPath := filepath.Join(dir, "bad.qzp")
	masks := []byte{0x01, 0x80, 0xFF}
	for off := 0; off < len(orig); off++ {
		for _, m := range masks {
			b := append([]byte(nil), orig...)
			b[off] ^= m
			if err := os.WriteFile(badPath, b, 0o644); err != nil {
				t.Fatal(err)
			}
			checkCorruptedFile(t, badPath, entries, off, m)
		}
	}
}

func checkCorruptedFile(t *testing.T, path string, want []Entry, off int, mask byte) {
	t.Helper()
	r, err := Open(path)
	if err != nil {
		return // 结构层拒绝
	}
	defer r.Close()
	gotSet := map[string]string{}
	sawErr := false
	all, err := r.Scan(nil, nil, 0)
	if err != nil {
		sawErr = true
	} else {
		for _, e := range all {
			gotSet[string(e.Key)] = string(e.Value)
		}
	}
	for _, e := range want {
		v, ok, err := r.Get(e.Key)
		if err != nil {
			sawErr = true
			continue
		}
		if ok {
			if string(v) != string(e.Value) {
				t.Fatalf("off=%d mask=%x: key %q 返回了错误值 %q", off, mask, e.Key, v)
			}
		} else if !sawErr {
			// Bloom 位 0->1 不影响结果；结果集里该 key 仍应存在
			if _, ok := gotSet[string(e.Key)]; !ok {
				t.Fatalf("off=%d mask=%x: 未报错但丢失 key %q", off, mask, e.Key)
			}
		}
	}
	if !sawErr && len(gotSet) != len(want) {
		t.Fatalf("off=%d mask=%x: 未报错但扫描条数 %d != %d", off, mask, len(gotSet), len(want))
	}
}

// ---------- 伪造文件：所有校验和都正确，只有结构/字段恶意 ----------

func TestForgedFooterAndStructure(t *testing.T) {
	entries := []Entry{{Key: []byte("a"), Value: []byte("1")}, {Key: []byte("b"), Value: []byte("2")}}
	goodPath := filepath.Join(t.TempDir(), "good.qzp")
	if err := WriteFile(goodPath, entries, 0); err != nil {
		t.Fatal(err)
	}
	good, _ := os.ReadFile(goodPath)

	patchFooter := func(mut func(ft []byte)) []byte {
		b := append([]byte(nil), good...)
		ft := b[len(b)-68:]
		mut(ft)
		binary.LittleEndian.PutUint32(ft[64:], testCrc32c(ft[:64]))
		return b
	}
	cases := map[string][]byte{
		"indexOff max":      patchFooter(func(ft []byte) { binary.LittleEndian.PutUint64(ft[32:], ^uint64(0)) }),
		"indexOff past end": patchFooter(func(ft []byte) { binary.LittleEndian.PutUint64(ft[32:], uint64(len(good))) }),
		"indexLen huge":     patchFooter(func(ft []byte) { binary.LittleEndian.PutUint32(ft[40:], 0xFFFFFFFF) }),
		"bloomOff max":      patchFooter(func(ft []byte) { binary.LittleEndian.PutUint64(ft[48:], ^uint64(0)) }),
		"bloomLen huge":     patchFooter(func(ft []byte) { binary.LittleEndian.PutUint32(ft[56:], 0xFFFFFFFF) }),
		"blockCount huge":   patchFooter(func(ft []byte) { binary.LittleEndian.PutUint64(ft[24:], 1<<40) }),
		"keyCount huge":     patchFooter(func(ft []byte) { binary.LittleEndian.PutUint64(ft[16:], 1<<62) }),
		"flags nonzero":     patchFooter(func(ft []byte) { binary.LittleEndian.PutUint32(ft[12:], 1) }),
		"version 2":         patchFooter(func(ft []byte) { binary.LittleEndian.PutUint32(ft[8:], 2) }),
		"magic broken":      patchFooter(func(ft []byte) { ft[0] = 'X' }),
	}
	// footer crc 本身被改坏（不重算）
	brokenCrc := append([]byte(nil), good...)
	brokenCrc[len(brokenCrc)-1] ^= 0xFF
	cases["footer crc broken"] = brokenCrc
	// keyCount huge 只影响 Count() 展示，Open 结构合法；其余应打开失败或读取报错。
	for name, data := range cases {
		p := writeRaw(t, data)
		r, err := Open(p)
		if err != nil {
			continue
		}
		// 能打开的话，后续操作不得崩溃；若扫描成功需与真实数据一致
		all, err := r.Scan(nil, nil, 0)
		if err == nil && name != "keyCount huge" {
			if len(all) != len(entries) {
				t.Fatalf("%s: open 成功且 scan=%d", name, len(all))
			}
		}
		r.Close()
	}
	// 截断 / 追加
	for cut := 0; cut < len(good); cut++ {
		if _, err := Open(writeRaw(t, append([]byte(nil), good[:cut]...))); err == nil {
			t.Fatalf("截断到 %d 字节仍能打开", cut)
		}
	}
	if _, err := Open(writeRaw(t, append(append([]byte(nil), good...), 0))); err == nil {
		t.Fatal("追加垃圾字节仍能打开")
	}
}

func TestForgedIndexAndBlockPayloads(t *testing.T) {
	// 合法基准：buildRaw 构造的文件应能正常读取
	validPayload := encodeRecs([]Entry{{Key: []byte("k1"), Value: []byte("v1")}, {Key: []byte("k2"), Value: []byte("v2")}})
	valid := buildRaw(rawSpec{
		payloads:  [][]byte{validPayload},
		firstKeys: [][]byte{[]byte("k1")},
		bloomKeys: [][]byte{[]byte("k1"), []byte("k2")},
	})
	p := writeRaw(t, valid)
	r, err := Open(p)
	if err != nil {
		t.Fatalf("合法 raw 文件打开失败: %v", err)
	}
	if v, ok, err := r.Get([]byte("k2")); err != nil || !ok || string(v) != "v2" {
		t.Fatalf("raw get: %q %v %v", v, ok, err)
	}
	r.Close()

	openFail := map[string][]byte{
		"index key descending": buildRaw(rawSpec{
			payloads:  [][]byte{encodeRecs([]Entry{{Key: []byte("b"), Value: []byte("1")}}), encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("2")}})},
			firstKeys: [][]byte{[]byte("b"), []byte("a")},
		}),
		"block offset overlap": buildRaw(rawSpec{
			payloads:  [][]byte{encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}}), encodeRecs([]Entry{{Key: []byte("b"), Value: []byte("2")}})},
			firstKeys: [][]byte{[]byte("a"), []byte("b")},
			blockOffs: []uint64{0, 0},
		}),
		"block len too small": buildRaw(rawSpec{
			payloads:  [][]byte{encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}})},
			firstKeys: [][]byte{[]byte("a")},
			blockLens: []uint32{7},
		}),
		"block past index": buildRaw(rawSpec{
			payloads:  [][]byte{encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}})},
			firstKeys: [][]byte{[]byte("a")},
			blockLens: []uint32{1 << 20},
		}),
		"index trailing bytes": buildRaw(rawSpec{
			payloads:   [][]byte{encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}})},
			firstKeys:  [][]byte{[]byte("a")},
			indexTrail: []byte{0},
		}),
		"index klen zero": buildRaw(rawSpec{
			payloads:  [][]byte{encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}})},
			firstKeys: [][]byte{[]byte("")},
		}),
		"first block nonzero": buildRaw(rawSpec{
			payloads:  [][]byte{encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}})},
			firstKeys: [][]byte{[]byte("a")},
			blockOffs: []uint64{1},
		}),
	}
	for name, data := range openFail {
		if _, err := Open(writeRaw(t, data)); err == nil {
			t.Fatalf("%s: Open 应失败", name)
		}
	}

	// 结构合法（Open 成功）但块内数据恶意 -> 读取时必须报错，不能崩溃/给出错误值
	badPayloads := map[string][]byte{}
	{
		// shared > prev（prev 为空）
		var b []byte
		b = appendUvarint(b, 1)
		b = appendUvarint(b, 1) // shared=1 但 prev 为空
		b = appendUvarint(b, 1)
		b = appendUvarint(b, 0)
		b = append(b, 'x')
		badPayloads["shared beyond prev"] = b
	}
	{
		// slen = ^uint64(0)（溢出攻击）
		var b []byte
		b = appendUvarint(b, 1)
		b = appendUvarint(b, 0)
		b = appendUvarint(b, ^uint64(0))
		b = appendUvarint(b, 0)
		badPayloads["slen overflow"] = b
	}
	{
		// vlen = ^uint64(0)
		var b []byte
		b = appendUvarint(b, 1)
		b = appendUvarint(b, 0)
		b = appendUvarint(b, 1)
		b = appendUvarint(b, ^uint64(0))
		b = append(b, 'k')
		badPayloads["vlen overflow"] = b
	}
	{
		// 块内 key 逆序
		badPayloads["unordered keys"] = encodeRecs([]Entry{{Key: []byte("z"), Value: []byte("1")}, {Key: []byte("a"), Value: []byte("2")}})
	}
	{
		// 尾部多余字节
		b := encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}})
		badPayloads["trailing byte"] = append(b, 0)
	}
	{
		// count 声称巨量
		var b []byte
		b = appendUvarint(b, ^uint64(0))
		badPayloads["huge count"] = b
	}
	{
		// 空块（0 条记录）
		badPayloads["empty block"] = appendUvarint(nil, 0)
	}
	for name, payload := range badPayloads {
		first := []byte("a")
		if name == "unordered keys" {
			first = []byte("z")
		}
		data := buildRaw(rawSpec{payloads: [][]byte{payload}, firstKeys: [][]byte{first}})
		path := writeRaw(t, data)
		r, err := Open(path)
		if err != nil {
			continue // Open 阶段拒绝也正确
		}
		failed := false
		if _, _, err := r.Get(first); err != nil {
			failed = true
		}
		if _, err := r.Scan(nil, nil, 0); err != nil {
			failed = true
		}
		if !failed {
			t.Fatalf("%s: 恶意块未报错", name)
		}
		r.Close()
	}

	// 块 firstKey 与索引不一致
	data := buildRaw(rawSpec{
		payloads:  [][]byte{encodeRecs([]Entry{{Key: []byte("x"), Value: []byte("1")}})},
		firstKeys: [][]byte{[]byte("a")},
	})
	r, err = Open(writeRaw(t, data))
	if err == nil {
		if _, _, err := r.Get([]byte("a")); err == nil {
			t.Fatal("首 key 与索引不一致应报错")
		}
		r.Close()
	}
}

// ---------- 随机数据集 vs map oracle ----------

func TestRandomizedAgainstOracle(t *testing.T) {
	rng := rand.New(rand.NewSource(20261220))
	dir := t.TempDir()
	path := filepath.Join(dir, "rand.qzp")
	for iter := 0; iter < 25; iter++ {
		n := rng.Intn(400)
		set := map[string]string{}
		for len(set) < n {
			klen := 1 + rng.Intn(24)
			kb := make([]byte, klen)
			prefix := []byte("文档-")
			if rng.Intn(2) == 0 {
				copy(kb, prefix)
			}
			for i := range kb {
				if kb[i] == 0 {
					kb[i] = byte(rng.Intn(256))
				}
			}
			vlen := rng.Intn(300)
			vb := make([]byte, vlen)
			for i := range vb {
				vb[i] = byte(rng.Intn(256))
			}
			set[string(kb)] = string(vb)
		}
		keys := make([]string, 0, len(set))
		for k := range set {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		entries := make([]Entry, len(keys))
		for i, k := range keys {
			entries[i] = Entry{Key: []byte(k), Value: []byte(set[k])}
		}
		bs := []int{0, 32, 128, 4096}[rng.Intn(4)]
		if err := WriteFile(path, entries, bs); err != nil {
			t.Fatalf("iter %d: %v", iter, err)
		}
		r, err := Open(path)
		if err != nil {
			t.Fatalf("iter %d: %v", iter, err)
		}
		if r.Count() != int64(len(entries)) {
			t.Fatalf("iter %d count=%d want %d", iter, r.Count(), len(entries))
		}
		for _, e := range entries {
			v, ok, err := r.Get(e.Key)
			if err != nil || !ok || string(v) != string(e.Value) {
				t.Fatalf("iter %d get %q: ok=%v err=%v", iter, e.Key, ok, err)
			}
		}
		// 随机 miss
		for j := 0; j < 50; j++ {
			k := fmt.Sprintf("missing-%d-%d", iter, j)
			if _, ok := set[k]; ok {
				continue
			}
			if _, ok, err := r.Get([]byte(k)); err != nil || ok {
				t.Fatalf("iter %d missing key hit/err: ok=%v err=%v", iter, ok, err)
			}
		}
		// 随机范围扫描（含边界 key 与 limit）
		for j := 0; j < 80; j++ {
			i1 := rng.Intn(len(entries) + 1)
			i2 := i1 + rng.Intn(len(entries)-i1+1)
			var start, end []byte
			if i1 < len(entries) && rng.Intn(4) != 0 {
				start = entries[i1].Key
			}
			if i2 < len(entries) && rng.Intn(4) != 0 {
				end = entries[i2].Key
			}
			lim := []int{0, 1, 3, 17}[rng.Intn(4)]
			got, err := r.Scan(start, end, lim)
			if err != nil {
				t.Fatalf("iter %d scan: %v", iter, err)
			}
			var want []Entry
			for _, e := range entries {
				if start != nil && bytes.Compare(e.Key, start) < 0 {
					continue
				}
				if end != nil && bytes.Compare(e.Key, end) >= 0 {
					break
				}
				want = append(want, e)
				if lim > 0 && len(want) >= lim {
					break
				}
			}
			if len(got) != len(want) {
				t.Fatalf("iter %d scan len=%d want %d (lim=%d)", iter, len(got), len(want), lim)
			}
			for k := range want {
				if !bytes.Equal(got[k].Key, want[k].Key) || !bytes.Equal(got[k].Value, want[k].Value) {
					t.Fatalf("iter %d scan content mismatch", iter)
				}
			}
		}
		r.Close()
	}
}

// ---------- 并发安全（配合 -race） ----------

func TestConcurrentAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conc.qzp")
	var entries []Entry
	for i := 0; i < 300; i++ {
		entries = append(entries, Entry{
			Key:   []byte(fmt.Sprintf("k%04d", i)),
			Value: []byte(fmt.Sprintf("v%04d-payload", i)),
		})
	}
	if err := WriteFile(path, entries, 128); err != nil {
		t.Fatal(err)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(id)))
			for j := 0; j < 200; j++ {
				idx := rng.Intn(len(entries))
				v, ok, err := r.Get(entries[idx].Key)
				if err != nil || !ok || !bytes.Equal(v, entries[idx].Value) {
					t.Errorf("concurrent get: ok=%v err=%v", ok, err)
					return
				}
				lo := rng.Intn(len(entries) / 2)
				hi := lo + 1 + rng.Intn(50)
				if hi > len(entries) {
					hi = len(entries)
				}
				sc, err := r.Scan(entries[lo].Key, entries[hi-1].Key, 0)
				if err != nil {
					t.Errorf("concurrent scan: %v", err)
					return
				}
				if len(sc) != hi-lo-1 {
					t.Errorf("concurrent scan len=%d want %d", len(sc), hi-lo-1)
					return
				}
				_ = r.BloomMaybe(entries[idx].Key)
			}
		}(g)
	}
	wg.Wait()
}

func TestConcurrentClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "close.qzp")
	var entries []Entry
	for i := 0; i < 100; i++ {
		entries = append(entries, Entry{Key: []byte(fmt.Sprintf("k%03d", i)), Value: []byte("v")})
	}
	if err := WriteFile(path, entries, 0); err != nil {
		t.Fatal(err)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				if _, _, err := r.Get(entries[j%len(entries)].Key); err != nil {
					return // 已关闭
				}
				if _, err := r.Scan(nil, nil, 5); err != nil {
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.Close()
	}()
	wg.Wait()
	// 关闭后所有操作明确报错
	if _, _, err := r.Get([]byte("k001")); err == nil {
		t.Fatal("关闭后 Get 应报错")
	}
	if _, err := r.Scan(nil, nil, 0); err == nil {
		t.Fatal("关闭后 Scan 应报错")
	}
	if r.BloomMaybe([]byte("k001")) {
		t.Fatal("关闭后 BloomMaybe 应为 false")
	}
	r.Close() // 幂等
}

// ---------- API 误用 / 零值安全 ----------

func TestZeroValueAndDirectory(t *testing.T) {
	var r Reader
	if _, _, err := r.Get([]byte("k")); err == nil {
		t.Fatal("零值 Reader.Get 应报错")
	}
	if _, err := r.Scan(nil, nil, 0); err == nil {
		t.Fatal("零值 Reader.Scan 应报错")
	}
	if r.BloomMaybe([]byte("k")) {
		t.Fatal("零值 Reader.BloomMaybe 应为 false")
	}
	if r.Count() != 0 || r.Size() != 0 {
		t.Fatal("零值 Reader 计数应为 0")
	}
	r.Close()

	var w Writer
	if err := w.Add([]byte("k"), []byte("v")); err == nil {
		t.Fatal("零值 Writer.Add 应报错")
	}
	if err := w.Finish(); err == nil {
		t.Fatal("零值 Writer.Finish 应报错")
	}
	w.Close()

	if _, err := Open(t.TempDir()); err == nil {
		t.Fatal("目录作为文件打开应报错")
	}
}

func BenchmarkWriteFile50k(b *testing.B) {
	entries := make([]Entry, 50000)
	for i := range entries {
		entries[i] = Entry{
			Key:   []byte(fmt.Sprintf("doc:%08d", i)),
			Value: []byte(fmt.Sprintf(`{"id":%d,"title":"标题 %d","body":"content body %d"}`, i, i, i)),
		}
	}
	p := filepath.Join(b.TempDir(), "bench.qzp")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := WriteFile(p, entries, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGetRandom(b *testing.B) {
	entries := make([]Entry, 50000)
	for i := range entries {
		entries[i] = Entry{
			Key:   []byte(fmt.Sprintf("doc:%08d", i)),
			Value: []byte(fmt.Sprintf(`{"id":%d,"title":"标题 %d","body":"content body %d"}`, i, i, i)),
		}
	}
	p := filepath.Join(b.TempDir(), "bench.qzp")
	if err := WriteFile(p, entries, 0); err != nil {
		b.Fatal(err)
	}
	r, err := Open(p)
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := (i * 7919) % len(entries)
		if _, ok, err := r.Get(entries[idx].Key); err != nil || !ok {
			b.Fatalf("get: ok=%v err=%v", ok, err)
		}
	}
}

// ---------- 第一轮加固：Bloom 长度 / 块间边界 / 计数一致性 ----------

func TestForgedBloomLengthRejected(t *testing.T) {
	// keyCount=1 时写端 Bloom 恒为 8 字节；伪造 16 字节位图（CRC 正确）必须拒绝
	payload := encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}})
	data := buildRaw(rawSpec{
		payloads:  [][]byte{payload},
		firstKeys: [][]byte{[]byte("a")},
		bloomBits: make([]byte, 16),
	})
	if _, err := Open(writeRaw(t, data)); err == nil {
		t.Fatal("Bloom 长度与 keyCount 不符应拒绝")
	}
	// 零长度 Bloom（CRC 正确）也应拒绝
	data = buildRaw(rawSpec{
		payloads:  [][]byte{payload},
		firstKeys: [][]byte{[]byte("a")},
		bloomBits: []byte{},
	})
	if _, err := Open(writeRaw(t, data)); err == nil {
		t.Fatal("空 Bloom 应拒绝")
	}
}

func TestBlockCrossBoundaryOrderRejected(t *testing.T) {
	// 索引 b < c 合法，但第一块内部包含 z（越过下一块首 key c）：读取必须报错
	data := buildRaw(rawSpec{
		payloads: [][]byte{
			encodeRecs([]Entry{{Key: []byte("b"), Value: []byte("1")}, {Key: []byte("z"), Value: []byte("2")}}),
			encodeRecs([]Entry{{Key: []byte("c"), Value: []byte("3")}}),
		},
		firstKeys: [][]byte{[]byte("b"), []byte("c")},
		bloomKeys: [][]byte{[]byte("b"), []byte("z"), []byte("c")},
	})
	r, err := Open(writeRaw(t, data))
	if err != nil {
		return // Open 阶段拒绝也可以
	}
	defer r.Close()
	// 定位到第一块的点查会触发边界校验并报错（惰性解码，未加载的块无法提前发现）
	if _, _, err := r.Get([]byte("b")); err == nil {
		t.Fatal("跨块逆序数据 Get 应报错")
	}
	if _, err := r.Scan(nil, nil, 0); err == nil {
		t.Fatal("跨块逆序数据 Scan 应报错")
	}
}

func TestForgedKeyCountRejected(t *testing.T) {
	payload := encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}})
	// 1 块但 keyCount=0：每块至少 1 条，应拒绝
	if _, err := Open(writeRaw(t, buildRaw(rawSpec{
		payloads:     [][]byte{payload},
		firstKeys:    [][]byte{[]byte("a")},
		footerKeyCnt: ptrU64(0),
	}))); err == nil {
		t.Fatal("keyCount < blockCount 应拒绝")
	}
	// 超过写端 2^30 上限
	if _, err := Open(writeRaw(t, buildRaw(rawSpec{
		payloads:     [][]byte{payload},
		firstKeys:    [][]byte{[]byte("a")},
		footerKeyCnt: ptrU64(1<<30 + 1),
	}))); err == nil {
		t.Fatal("keyCount 超过写端上限应拒绝")
	}
}

func ptrU64(v uint64) *uint64 { return &v }

func TestWriterNilSafe(t *testing.T) {
	var w *Writer
	if err := w.Add([]byte("a"), []byte("b")); err == nil {
		t.Fatal("nil Writer.Add 应报错")
	}
	if err := w.Finish(); err == nil {
		t.Fatal("nil Writer.Finish 应报错")
	}
	w.Close()
}

// ---------- 第二轮加固：cgo 边界 / 特殊文件 / 关闭后语义 ----------

func TestClosedReaderScanAndNilCount(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.qzp")
	if err := WriteFile(p, []Entry{{Key: []byte("a"), Value: []byte("1")}}, 0); err != nil {
		t.Fatal(err)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := r.Scan(nil, []byte{}, 0); err == nil {
		t.Fatal("已关闭 reader 的空上界 Scan 应报错")
	}
	if _, _, err := r.Get([]byte("a")); err == nil {
		t.Fatal("已关闭 reader Get 应报错")
	}
	var nilR *Reader
	if nilR.Count() != 0 || nilR.Size() != 0 {
		t.Fatal("nil Reader Count/Size 应为 0")
	}
}

func TestScanLimitOverflowSafe(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lim.qzp")
	var es []Entry
	for i := 0; i < 5; i++ {
		es = append(es, Entry{Key: []byte(fmt.Sprintf("k%d", i)), Value: []byte("v")})
	}
	if err := WriteFile(p, es, 0); err != nil {
		t.Fatal(err)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := r.Scan(nil, nil, math.MaxInt32+7) // 不得截断成负数变成“不限”
	if err != nil || len(got) != 5 {
		t.Fatalf("huge limit: n=%d err=%v", len(got), err)
	}
}

func TestNonRegularFileRejectedFast(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo.qzp")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := Open(fifo)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO 应被拒绝")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Open FIFO 阻塞（应 O_NONBLOCK + 普通文件校验）")
	}
}
