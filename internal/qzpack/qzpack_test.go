package qzpack

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteReadGetScan(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "docs.qzp")

	w, err := OpenWriter(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	const n = 5000
	for i := 0; i < n; i++ {
		k := []byte(fmt.Sprintf("doc:%08d", i))
		v := []byte(fmt.Sprintf(`{"id":%d,"title":"中文标题 %d","body":"content-%d"}`, i, i, i))
		if err := w.Add(k, v); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	w.Close()

	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Count() != n {
		t.Fatalf("count=%d want %d", r.Count(), n)
	}
	if r.Size() <= 0 {
		t.Fatalf("size=%d", r.Size())
	}

	// 点查命中/未命中
	val, ok, err := r.Get([]byte("doc:00000123"))
	if err != nil || !ok {
		t.Fatalf("get hit: ok=%v err=%v", ok, err)
	}
	if want := `{"id":123,"title":"中文标题 123","body":"content-123"}`; string(val) != want {
		t.Fatalf("value=%q want %q", val, want)
	}
	if _, ok, err := r.Get([]byte("doc:99999999")); err != nil || ok {
		t.Fatalf("get miss: ok=%v err=%v", ok, err)
	}
	if _, ok, err := r.Get([]byte("a-before-first")); err != nil || ok {
		t.Fatalf("get before-first: ok=%v err=%v", ok, err)
	}

	// 范围扫描：包含起点、不包含终点
	got, err := r.Scan([]byte("doc:00001000"), []byte("doc:00001005"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || string(got[0].Key) != "doc:00001000" || string(got[4].Key) != "doc:00001004" {
		t.Fatalf("scan range: %d %q", len(got), got)
	}
	// limit 截断
	got, err = r.Scan([]byte("doc:00000000"), nil, 3)
	if err != nil || len(got) != 3 {
		t.Fatalf("scan limit: %d %v", len(got), err)
	}
	// 无界扫描到尾部
	got, err = r.Scan([]byte("doc:00004997"), nil, 0)
	if err != nil || len(got) != 3 {
		t.Fatalf("scan tail: %d %v", len(got), err)
	}
	// 空区间
	got, err = r.Scan([]byte("zzz"), nil, 0)
	if err != nil || len(got) != 0 {
		t.Fatalf("scan empty: %d %v", len(got), err)
	}
}

func TestWriterRejectsUnordered(t *testing.T) {
	w, err := OpenWriter(filepath.Join(t.TempDir(), "x.qzp"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.Add([]byte("b"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := w.Add([]byte("a"), []byte("2")); err == nil {
		t.Fatal("应拒绝逆序 key")
	}
	if err := w.Add([]byte("b"), []byte("3")); err == nil {
		t.Fatal("应拒绝重复 key")
	}
}

func TestEmptyValueAndLargeValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.qzp")
	big := make([]byte, 128<<10)
	for i := range big {
		big[i] = byte(i)
	}
	entries := []Entry{
		{Key: []byte("a"), Value: []byte{}},
		{Key: []byte("b"), Value: big},
		{Key: []byte("c"), Value: []byte("end")},
	}
	if err := WriteFile(path, entries, 256); err != nil {
		t.Fatal(err)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	v, ok, err := r.Get([]byte("a"))
	if err != nil || !ok || len(v) != 0 {
		t.Fatalf("empty value: ok=%v len=%d err=%v", ok, len(v), err)
	}
	v, ok, err = r.Get([]byte("b"))
	if err != nil || !ok || len(v) != len(big) || v[len(big)-1] != big[len(big)-1] {
		t.Fatalf("large value: ok=%v len=%d err=%v", ok, len(v), err)
	}
	all, err := r.Scan(nil, nil, 0)
	if err != nil || len(all) != 3 {
		t.Fatalf("scan all: %d %v", len(all), err)
	}
}

func TestCorruptionDetected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.qzp")
	entries := []Entry{{Key: []byte("k1"), Value: []byte("v1")}, {Key: []byte("k2"), Value: []byte("v2")}}
	if err := WriteFile(path, entries, 0); err != nil {
		t.Fatal(err)
	}
	// 破坏 footer 的 magic
	b, _ := os.ReadFile(path)
	b[len(b)-1] ^= 0xFF
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("破坏 footer 后应打开失败")
	}
}
