package qzpack

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// 各种 key 数量（含 Bloom 位图字节对齐边界 1..40、跨块）下读写一致。
func TestBloomAlignmentAllSmallCounts(t *testing.T) {
	dir := t.TempDir()
	for n := 0; n <= 40; n++ {
		p := filepath.Join(dir, fmt.Sprintf("n%d.qzp", n))
		entries := make([]Entry, n)
		for i := 0; i < n; i++ {
			entries[i] = Entry{
				Key:   []byte(fmt.Sprintf("k:%02d", i)),
				Value: []byte(fmt.Sprintf("v:%d", i)),
			}
		}
		if err := WriteFile(p, entries, 32); err != nil {
			t.Fatalf("n=%d write: %v", n, err)
		}
		r, err := Open(p)
		if err != nil {
			t.Fatalf("n=%d open: %v", n, err)
		}
		if r.Count() != int64(n) {
			t.Fatalf("n=%d count=%d", n, r.Count())
		}
		for _, e := range entries {
			v, ok, err := r.Get(e.Key)
			if err != nil || !ok || string(v) != string(e.Value) {
				t.Fatalf("n=%d get %q: ok=%v err=%v val=%q", n, e.Key, ok, err, v)
			}
		}
		// 每个条目都能通过 Bloom，否则点查已失败（这里额外确认位图无假阴性）
		for _, e := range entries {
			if !r.BloomMaybe(e.Key) {
				t.Fatalf("n=%d Bloom 假阴性 key=%q", n, e.Key)
			}
		}
		all, err := r.Scan(nil, nil, 0)
		if err != nil || len(all) != n {
			t.Fatalf("n=%d scan=%d err=%v", n, len(all), err)
		}
		r.Close()
	}
}

func listTmp(t *testing.T, dir, base string) []string {
	t.Helper()
	_ = base
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.Contains(e.Name(), ".qzpack.tmp.") {
			out = append(out, e.Name())
		}
	}
	return out
}

// Finish 失败（逆序）不得破坏已有目标文件，且临时文件必须清理。
func TestFailedWriteKeepsOldFileAndCleansTmp(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "target.qzp")
	old := []Entry{{Key: []byte("a"), Value: []byte("old")}}
	if err := WriteFile(p, old, 0); err != nil {
		t.Fatal(err)
	}
	// 构造乱序写入
	err := WriteFile(p, []Entry{
		{Key: []byte("b"), Value: []byte("1")},
		{Key: []byte("a"), Value: []byte("2")},
	}, 0)
	if err == nil {
		t.Fatal("乱序写入应失败")
	}
	if tmp := listTmp(t, dir, "target.qzp"); len(tmp) != 0 {
		t.Fatalf("失败后残留临时文件: %v", tmp)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	v, ok, err := r.Get([]byte("a"))
	if err != nil || !ok || string(v) != "old" {
		t.Fatalf("旧文件被破坏: %q %v %v", v, ok, err)
	}
}

// 放弃 Finish 直接 Close 不得影响目标，且清理临时文件。
func TestAbandonWriterCleansTmp(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "target.qzp")
	if err := WriteFile(p, []Entry{{Key: []byte("a"), Value: []byte("old")}}, 0); err != nil {
		t.Fatal(err)
	}
	w, err := OpenWriter(p, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Add([]byte("b"), []byte("new")); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if tmp := listTmp(t, dir, "target.qzp"); len(tmp) != 0 {
		t.Fatalf("放弃写入后残留临时文件: %v", tmp)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if v, ok, _ := r.Get([]byte("a")); !ok || string(v) != "old" {
		t.Fatalf("旧文件应保留: %q %v", v, ok)
	}
	if _, ok, _ := r.Get([]byte("b")); ok {
		t.Fatal("未提交的新数据不应出现在目标文件")
	}
}

// 覆盖已有文件：新内容完整可见，旧内容消失，无临时文件残留。
func TestOverwriteExistingAtomically(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "target.qzp")
	if err := WriteFile(p, []Entry{{Key: []byte("old"), Value: []byte("1")}}, 0); err != nil {
		t.Fatal(err)
	}
	es := make([]Entry, 100)
	for i := range es {
		es[i] = Entry{Key: []byte(fmt.Sprintf("new:%03d", i)), Value: []byte("v")}
	}
	if err := WriteFile(p, es, 64); err != nil {
		t.Fatal(err)
	}
	if tmp := listTmp(t, dir, "target.qzp"); len(tmp) != 0 {
		t.Fatalf("覆盖写残留临时文件: %v", tmp)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != 100 {
		t.Fatalf("count=%d", r.Count())
	}
	if _, ok, _ := r.Get([]byte("old")); ok {
		t.Fatal("旧 key 不应存在")
	}
	if v, ok, err := r.Get([]byte("new:050")); err != nil || !ok || string(v) != "v" {
		t.Fatalf("新 key 读取失败: %q %v %v", v, ok, err)
	}
}

// 多个 writer 并发写同一目标：各自临时文件唯一，最终目标是某个完整有效版本。
func TestConcurrentWritersSameTarget(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "target.qzp")
	const writers = 8
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			es := make([]Entry, 200)
			for j := range es {
				es[j] = Entry{
					Key:   []byte(fmt.Sprintf("w%02d:%04d", id, j)),
					Value: []byte(fmt.Sprintf("%d", id)),
				}
			}
			if err := WriteFile(p, es, 128); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if tmp := listTmp(t, dir, "target.qzp"); len(tmp) != 0 {
		t.Fatalf("并发写残留临时文件: %v", tmp)
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != 200 {
		t.Fatalf("count=%d", r.Count())
	}
	all, err := r.Scan(nil, nil, 0)
	if err != nil || len(all) != 200 {
		t.Fatalf("scan=%d err=%v", len(all), err)
	}
	winner := string(all[0].Value)
	for _, e := range all {
		if string(e.Key) == "" || string(e.Value) != winner {
			t.Fatalf("混写了不同 writer 的记录: %q=%q winner=%q", e.Key, e.Value, winner)
		}
	}
}

// 已打开的 Reader 是旧 inode 的稳定快照：目标文件被原子替换后仍读到旧数据。
func TestReaderSnapshotAcrossReplace(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "target.qzp")
	if err := WriteFile(p, []Entry{{Key: []byte("k"), Value: []byte("old")}}, 0); err != nil {
		t.Fatal(err)
	}
	oldR, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer oldR.Close()
	if err := WriteFile(p, []Entry{{Key: []byte("k"), Value: []byte("new")}}, 0); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := oldR.Get([]byte("k")); err != nil || !ok || string(v) != "old" {
		t.Fatalf("旧 reader 应读旧快照: %q %v %v", v, ok, err)
	}
	newR, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer newR.Close()
	if v, ok, err := newR.Get([]byte("k")); err != nil || !ok || string(v) != "new" {
		t.Fatalf("新 reader 应读新数据: %q %v %v", v, ok, err)
	}
}
