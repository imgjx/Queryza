// Package qzpack 是 Queryza 自研超大文件 KV 数据格式（QZPACK）的 Go 封装。
//
// 文件不可变、按 key 字典序排列，读取端 mmap 整个文件，点查经过
// Bloom 过滤 → 索引二分 → 单块解压（前缀压缩）→ 块 CRC 校验，
// 范围扫描按索引顺序读块。适合百万级以上文档/向量元数据等「写一次读多次」
// 的超大数据集；需要更新时写新文件并原子替换（合并即重建）。
//
// 写入采用「临时文件 + 原子 rename」：Finish 前崩溃或出错都不会破坏已有文件。
// 格式细节见 algo/qzpack.h。C++ 实现走 cgo（静态链接进主二进制）。
package qzpack

/*
#cgo CFLAGS: -I${SRCDIR}/../../algo
#cgo LDFLAGS: -L${SRCDIR}/../../algo -lqzalgo -lstdc++ -lm
#include <stdlib.h>
#include "qzpack.h"
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// Entry 一条键值记录。
type Entry struct {
	Key   []byte
	Value []byte
}

var tmpSeq uint64

func validPath(path string) bool {
	return path != "" && !strings.ContainsRune(path, 0)
}

// Writer 流式写 QZPACK 文件：key 必须严格递增（调用方先排序）。
// 实际写入目标同目录下的 .qzpack.tmp.<pid>.<nanotime>.<seq>（避免长文件名
// 拼接后缀超过 NAME_MAX，也保证 rename 在同一文件系统内原子替换），
// Finish 时原子替换到 path。
// Writer 非并发安全，请由单个 goroutine 顺序调用 Add/Finish。
type Writer struct {
	w         *C.qzpack_writer
	path      string
	tmp       string
	closed    bool
	finished  bool
	committed bool
	last      []byte
	n         int64
}

// OpenWriter 创建写入器。blockSize 是目标块字节数，<=0 取默认 4096。
// 临时文件以独占方式创建（不跟随符号链接）；同名残留时换序号重试。
func OpenWriter(path string, blockSize int) (*Writer, error) {
	if !validPath(path) {
		return nil, errors.New("qzpack: 非法文件路径")
	}
	var w *C.qzpack_writer
	var tmp string
	bs := blockSize
	if bs <= 0 {
		bs = 0 // 交给 C 侧使用默认 4096；同时避免负值经 C.int 截断成意外正值
	} else if bs > math.MaxInt32 {
		bs = math.MaxInt32 // 防 int -> C.int 截断成负数或意外小值
	}
	dir := filepath.Dir(path)
	base := fmt.Sprintf(".qzpack.tmp.%d.%d", os.Getpid(), time.Now().UnixNano())
	for attempt := 0; attempt < 8 && w == nil; attempt++ {
		tmp = filepath.Join(dir, fmt.Sprintf("%s.%d", base, atomic.AddUint64(&tmpSeq, 1)))
		cp := C.CString(tmp)
		w = C.qzpack_writer_open(cp, C.int(bs))
		C.free(unsafe.Pointer(cp))
	}
	if w == nil {
		return nil, fmt.Errorf("qzpack: 无法创建文件 %q", path)
	}
	return &Writer{w: w, path: path, tmp: tmp}, nil
}

// Add 追加一条记录；key 必须大于上一条的 key。
func (w *Writer) Add(key, val []byte) error {
	if w == nil {
		return errors.New("qzpack: writer 为空")
	}
	if w.closed || w.finished {
		return errors.New("qzpack: writer 已关闭")
	}
	if len(key) == 0 {
		return errors.New("qzpack: key 不能为空")
	}
	if len(key) > math.MaxInt32 || len(val) > math.MaxInt32 {
		return errors.New("qzpack: key 或 value 超过 2GiB 上限")
	}
	if w.last != nil && string(key) <= string(w.last) {
		return errors.New("qzpack: key 必须严格递增")
	}
	var kp, vp unsafe.Pointer
	if len(key) > 0 {
		kp = unsafe.Pointer(&key[0])
	}
	if len(val) > 0 {
		vp = unsafe.Pointer(&val[0])
	}
	rc := C.qzpack_writer_add(w.w, kp, C.int(len(key)), vp, C.int(len(val)))
	if rc != 0 {
		return fmt.Errorf("qzpack: 追加失败 (code %d)", int(rc))
	}
	w.last = append(w.last[:0], key...)
	if w.last == nil {
		w.last = []byte{}
	}
	w.n++
	return nil
}

// Finish 写完索引、Bloom 与 footer，落盘后原子替换到目标路径。
func (w *Writer) Finish() error {
	if w == nil {
		return errors.New("qzpack: writer 为空")
	}
	if w.closed {
		return errors.New("qzpack: writer 已关闭")
	}
	if w.finished {
		return errors.New("qzpack: writer 已收尾")
	}
	if rc := C.qzpack_writer_finish(w.w); rc != 0 {
		return errors.New("qzpack: 写入收尾失败")
	}
	w.finished = true
	if err := os.Rename(w.tmp, w.path); err != nil {
		return fmt.Errorf("qzpack: 替换目标文件失败: %w", err)
	}
	if d, err := os.Open(filepath.Dir(w.path)); err == nil {
		_ = d.Sync() // 尽力保证 rename 目录项落盘；不支持的 FS 忽略错误
		_ = d.Close()
	}
	w.committed = true
	return nil
}

// Close 关闭写入器（未成功 Finish 时清理临时文件，不影响已有目标文件）。
func (w *Writer) Close() {
	if w == nil || w.closed {
		return
	}
	C.qzpack_writer_close(w.w)
	w.closed = true
	if !w.committed {
		_ = os.Remove(w.tmp)
	}
}

// WriteFile 便捷函数：把已按 key 排序的记录一次性写成 QZPACK 文件（原子替换）。
func WriteFile(path string, entries []Entry, blockSize int) error {
	w, err := OpenWriter(path, blockSize)
	if err != nil {
		return err
	}
	defer w.Close()
	for _, e := range entries {
		if err := w.Add(e.Key, e.Value); err != nil {
			return err
		}
	}
	return w.Finish()
}

// Reader 只读打开 QZPACK 文件。并发安全：内部锁串行化块缓存与关闭操作。
type Reader struct {
	mu     sync.RWMutex
	r      *C.qzpack_reader
	closed bool
	count  int64
	size   int64
}

// Open 打开并校验文件结构（footer / 索引 / Bloom / 块表布局）。
func Open(path string) (*Reader, error) {
	if !validPath(path) {
		return nil, errors.New("qzpack: 非法文件路径")
	}
	cp := C.CString(path)
	defer C.free(unsafe.Pointer(cp))
	errbuf := make([]byte, 256)
	r := C.qzpack_open(cp, (*C.char)(unsafe.Pointer(&errbuf[0])), C.int(len(errbuf)))
	if r == nil {
		return nil, fmt.Errorf("qzpack: 打开 %q 失败: %s", path, cstr(errbuf))
	}
	return &Reader{
		r:     r,
		count: int64(C.qzpack_count(r)),
		size:  int64(C.qzpack_file_size(r)),
	}, nil
}

func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

func keyPtr(key []byte) unsafe.Pointer {
	if len(key) == 0 {
		return nil
	}
	return unsafe.Pointer(&key[0])
}

// Count 文件内记录数；Size 文件字节数。nil reader 返回 0。
func (r *Reader) Count() int64 {
	if r == nil {
		return 0
	}
	return r.count
}

func (r *Reader) Size() int64 {
	if r == nil {
		return 0
	}
	return r.size
}

// BloomMaybe 仅 Bloom 过滤判断（调试/统计用），true 表示「可能存在」。
func (r *Reader) BloomMaybe(key []byte) bool {
	if r == nil || len(key) == 0 || len(key) > math.MaxInt32 {
		return false // 超过写端 2GiB key 上限，合法文件中不可能存在
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return false
	}
	return C.qzpack_bloom_maybe(r.r, keyPtr(key), C.int(len(key))) == 1
}

// Get 点查。返回 (值, 是否命中, 错误)；返回的切片为独立拷贝，可长期持有。
func (r *Reader) Get(key []byte) ([]byte, bool, error) {
	if r == nil {
		return nil, false, errors.New("qzpack: reader 为空")
	}
	if len(key) > math.MaxInt32 {
		return nil, false, errors.New("qzpack: key 超过 2GiB 上限")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, false, errors.New("qzpack: reader 已关闭")
	}
	if len(key) == 0 {
		return nil, false, nil
	}
	var vp unsafe.Pointer
	var vl C.int
	rc := C.qzpack_get(r.r, keyPtr(key), C.int(len(key)), &vp, &vl)
	if rc < 0 {
		if vp != nil {
			C.qzpack_free(vp)
		}
		return nil, false, errors.New("qzpack: 读取数据块失败（文件损坏或 IO 错误）")
	}
	if rc == 0 {
		return nil, false, nil
	}
	defer C.qzpack_free(vp)
	if vp == nil || vl <= 0 {
		return []byte{}, true, nil
	}
	out := C.GoBytes(vp, vl)
	return out, true, nil
}

// Scan 范围扫描 [start, end)，start/end 为 nil 表示该侧无界；limit<=0 不限。
// 返回结果按 key 升序。每次调用独立拷贝，可安全持有。
func (r *Reader) Scan(start, end []byte, limit int) ([]Entry, error) {
	if r == nil {
		return nil, errors.New("qzpack: reader 为空")
	}
	if len(start) > math.MaxInt32 || len(end) > math.MaxInt32 {
		return nil, errors.New("qzpack: 扫描边界超过 2GiB 上限")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errors.New("qzpack: reader 已关闭")
	}
	// 非 nil 的空 end 表示上界为空串：所有非空 key 都 >= ""，区间为空。
	if end != nil && len(end) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 0 // C 侧 0 表示不限；避免超大负 int 经 C.int 截断后变成正数上限
	} else if limit > math.MaxInt32 {
		limit = math.MaxInt32
	}
	var sp, ep unsafe.Pointer
	if len(start) > 0 {
		sp = keyPtr(start)
	}
	if len(end) > 0 {
		ep = keyPtr(end)
	}
	var out unsafe.Pointer
	var outlen C.int
	n := C.qzpack_scan(r.r, sp, C.int(len(start)), ep, C.int(len(end)), C.int(limit), &out, &outlen)
	if n < 0 {
		if out != nil {
			C.qzpack_free(out)
		}
		return nil, errors.New("qzpack: 扫描失败（文件损坏或 IO 错误）")
	}
	if n == 0 {
		if out != nil {
			C.qzpack_free(out) // 防御：无结果时不应带缓冲区返回
		}
		return nil, nil
	}
	if out == nil || outlen <= 0 {
		if out != nil {
			C.qzpack_free(out)
		}
		return nil, errors.New("qzpack: 扫描结果编码损坏")
	}
	defer C.qzpack_free(out)
	buf := C.GoBytes(out, outlen)
	// 每条结果最少 8 字节帧（klen/vlen 两个 uint32），先校验再分配，防伪造 n 造成巨量切片分配；
	// 预分配容量设上限，避免合法但巨大的扫描结果一次性预留数 GB 的 Entry 切片。
	if int64(n) > int64(len(buf))/8 {
		return nil, errors.New("qzpack: 扫描结果编码损坏")
	}
	capHint := int(n)
	if capHint > 1<<16 {
		capHint = 1 << 16
	}
	entries := make([]Entry, 0, capHint)
	pos := 0
	for len(entries) < int(n) {
		if len(buf)-pos < 4 {
			return nil, errors.New("qzpack: 扫描结果编码损坏")
		}
		kl := int(binary.LittleEndian.Uint32(buf[pos:]))
		pos += 4
		if kl < 0 || kl > len(buf)-pos {
			return nil, errors.New("qzpack: 扫描结果编码损坏")
		}
		key := append([]byte(nil), buf[pos:pos+kl]...)
		pos += kl
		if len(buf)-pos < 4 {
			return nil, errors.New("qzpack: 扫描结果编码损坏")
		}
		vl := int(binary.LittleEndian.Uint32(buf[pos:]))
		pos += 4
		if vl < 0 || vl > len(buf)-pos {
			return nil, errors.New("qzpack: 扫描结果编码损坏")
		}
		val := append([]byte(nil), buf[pos:pos+vl]...)
		pos += vl
		entries = append(entries, Entry{Key: key, Value: val})
	}
	if pos != len(buf) {
		return nil, errors.New("qzpack: 扫描结果编码损坏")
	}
	return entries, nil
}

// Close 取消映射并释放 reader。
func (r *Reader) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	C.qzpack_close(r.r)
	r.closed = true
}
