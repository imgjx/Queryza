package qzpack

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 负的 limit 表示不限；超大负 int 不能因 C.int 截断变正而错误限制结果数。
func TestScanNegativeLimitIsUnlimited(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("仅 64 位 int 能构造超出 C.int 范围的负值")
	}
	p := filepath.Join(t.TempDir(), "neg.qzp")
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
	for _, lim := range []int{-int(uint32(0xFFFFFFFF)), -math.MaxInt64, -1} {
		got, err := r.Scan(nil, nil, lim)
		if err != nil || len(got) != len(es) {
			t.Fatalf("limit=%d 应不限条数: n=%d err=%v", lim, len(got), err)
		}
	}
}

// 达到 limit 或上界已越过下一块首 key 时，不应加载/校验后续数据块。
func TestScanStopsBeforeCorruptNextBlock(t *testing.T) {
	p0 := encodeRecs([]Entry{{Key: []byte("a"), Value: []byte("1")}})
	p1 := encodeRecs([]Entry{{Key: []byte("b"), Value: []byte("2")}})
	raw := buildRaw(rawSpec{
		payloads:  [][]byte{p0, p1},
		firstKeys: [][]byte{[]byte("a"), []byte("b")},
	})
	// 破坏第二块帧的 CRC 字节（首块帧长 8+len(p0)，第二块 crc 位于 +4）
	off := 8 + len(p0) + 4
	if off >= len(raw) {
		t.Fatal("测试文件布局计算错误")
	}
	raw[off] ^= 0xFF
	p := writeRaw(t, raw)
	r, err := Open(p)
	if err != nil {
		t.Fatalf("块校验是惰性的，Open 应成功: %v", err)
	}
	defer r.Close()
	got, err := r.Scan(nil, nil, 1)
	if err != nil || len(got) != 1 || string(got[0].Key) != "a" {
		t.Fatalf("limit=1 不应触发加载损坏的第二块: n=%d err=%v", len(got), err)
	}
	got, err = r.Scan(nil, []byte("b"), 0)
	if err != nil || len(got) != 1 || string(got[0].Key) != "a" {
		t.Fatalf("上界 b 不应触发加载第二块: n=%d err=%v", len(got), err)
	}
	// 真正需要读取第二块时必须 fail-closed
	if _, err := r.Scan(nil, nil, 0); err == nil {
		t.Fatal("读取损坏的第二块应返回错误")
	}
}

func TestBlockRecordLimit(t *testing.T) {
	mk := func(n int) []byte {
		recs := make([]Entry, n)
		for i := range recs {
			recs[i] = Entry{Key: []byte(fmt.Sprintf("k:%06d", i)), Value: []byte("v")}
		}
		return encodeRecs(recs)
	}
	// 至少 4096 条（合法写端上限 512，留有余量）仍可读取
	payloadOK := mk(4096)
	p := writeRaw(t, buildRaw(rawSpec{
		payloads:  [][]byte{payloadOK},
		firstKeys: [][]byte{[]byte("k:000000")},
	}))
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.Get([]byte("k:000000")); err != nil || !ok {
		t.Fatalf("4096 条块应可读: ok=%v err=%v", ok, err)
	}
	r.Close()

	// 超过上限的恶意块：Open 惰性通过，读取时必须拒绝而不是放大内存
	payloadBad := mk(4097)
	p2 := writeRaw(t, buildRaw(rawSpec{
		payloads:  [][]byte{payloadBad},
		firstKeys: [][]byte{[]byte("k:000000")},
	}))
	r2, err := Open(p2)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if _, _, err := r2.Get([]byte("k:000000")); err == nil {
		t.Fatal("超过单块记录上限的块应被拒绝")
	}
}

func TestOpenWriterBlockSizeClampNoTruncation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bigblock.qzp")
	w, err := OpenWriter(p, (1<<32)+16) // 旧实现转 C.int 会被截成 16
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if err := w.Add([]byte(fmt.Sprintf("k%02d", i)), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 68 {
		t.Fatal("文件过短")
	}
	blocks := binary.LittleEndian.Uint64(data[len(data)-68+24:])
	if blocks != 1 {
		t.Fatalf("超大 blockSize 应被钳制而不是截断成小块，实际块数=%d", blocks)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != 20 {
		t.Fatalf("count=%d", r.Count())
	}
}

// 超大负 blockSize 不能被 C.int 截断成很小的正块大小。
func TestOpenWriterNegativeBlockSizeNoTruncation(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("仅在 64 位 int 下可构造超出 int32 的负值")
	}
	p := filepath.Join(t.TempDir(), "negblock.qzp")
	w, err := OpenWriter(p, -int(uint32(0xFFFFFFFF))+16) // 旧实现 C.int 截断成 16
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if err := w.Add([]byte(fmt.Sprintf("k%02d", i)), []byte("0123456789")); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 68 {
		t.Fatal("文件过短")
	}
	blocks := binary.LittleEndian.Uint64(data[len(data)-68+24:])
	if blocks != 1 {
		t.Fatalf("负 blockSize 应按默认 4096 单块，实际块数=%d", blocks)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != 20 {
		t.Fatalf("count=%d", r.Count())
	}
}

// 伪造超过 int 上限的 vlen：读端应在分配前拒绝。
func TestDecodeRejectsFieldLenBeyondInt(t *testing.T) {
	var pld []byte
	pld = appendUvarint(pld, 1)     // count
	pld = appendUvarint(pld, 0)     // shared
	pld = appendUvarint(pld, 1)     // slen
	pld = appendUvarint(pld, 1<<31) // vlen = INT_MAX+1
	pld = append(pld, 'a')          // key
	// 故意不提供 value 字节：即使范围检查失败也应在长度上限检查处被拒绝
	p := writeRaw(t, buildRaw(rawSpec{
		payloads:  [][]byte{pld},
		firstKeys: [][]byte{[]byte("a")},
	}))
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, _, err := r.Get([]byte("a")); err == nil {
		t.Fatal("超过 int 上限的 value 长度应被拒绝")
	}
}

// 目标文件名接近 NAME_MAX 时，临时文件不能再直接拼接长后缀。
func TestOpenWriterLongTargetName(t *testing.T) {
	dir := t.TempDir()
	longName := strings.Repeat("a", 250) + ".qzp" // 254 字节，合法文件名
	p := filepath.Join(dir, longName)
	if err := WriteFile(p, []Entry{{Key: []byte("k"), Value: []byte("v")}}, 0); err != nil {
		t.Fatalf("长文件名写入失败: %v", err)
	}
	if tmp := listTmp(t, dir, longName); len(tmp) != 0 {
		t.Fatalf("长文件名写入后残留临时文件: %v", tmp)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if v, ok, err := r.Get([]byte("k")); err != nil || !ok || string(v) != "v" {
		t.Fatalf("读取失败: %q %v %v", v, ok, err)
	}
}

// 反复打开损坏文件/正常文件不应泄漏文件描述符。
func TestOpenDoesNotLeakFD(t *testing.T) {
	const fdDir = "/proc/self/fd"
	before, err := os.ReadDir(fdDir)
	if err != nil {
		t.Skipf("无法读取 %s: %v", fdDir, err)
	}
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.qzp")
	if err := os.WriteFile(bad, []byte("not a qzpack file"), 0o644); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "good.qzp")
	if err := WriteFile(good, []Entry{{Key: []byte("a"), Value: []byte("b")}}, 0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if r, err := Open(bad); err == nil {
			r.Close()
		}
		r, err := Open(good)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := r.Get([]byte("a")); err != nil || !ok {
			t.Fatalf("get: %v %v", ok, err)
		}
		r.Close()
	}
	after, err := os.ReadDir(fdDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) > len(before)+2 {
		t.Fatalf("疑似 fd 泄漏: before=%d after=%d", len(before), len(after))
	}
}

func TestClosedReaderEmptyGetErrorsConsistently(t *testing.T) {
	p := filepath.Join(t.TempDir(), "closed.qzp")
	if err := WriteFile(p, []Entry{{Key: []byte("a"), Value: []byte("1")}}, 0); err != nil {
		t.Fatal(err)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, _, err := r.Get(nil); err == nil {
		t.Fatal("已关闭 reader 的空 key Get 也应报错")
	}
	if _, _, err := r.Get([]byte{}); err == nil {
		t.Fatal("已关闭 reader 的空切片 key Get 也应报错")
	}
}
