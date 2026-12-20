package embedding

import (
	"archive/zip"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSafetensors(t *testing.T, header string, data []byte) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "model.safetensors")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	n := uint64(len(header))
	if err := binary.Write(f, binary.LittleEndian, n); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(header); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

func TestSafetensorsRejectsOutOfRangeOffsets(t *testing.T) {
	hdr, _ := json.Marshal(map[string]interface{}{
		"w": map[string]interface{}{"dtype": "F32", "shape": []int{16}, "data_offsets": []int{0, 1 << 20}},
	})
	p := writeSafetensors(t, string(hdr), []byte{0, 0, 0, 0})
	if err := loadSafetensors(p, map[string]*Tensor{}); err == nil {
		t.Fatal("越界 data_offsets 应返回错误而不是分配巨量内存")
	}
}

func TestTorchMalformedPickleDoesNotPanic(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "model.pt")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("archive/data.pkl")
	if err != nil {
		t.Fatal(err)
	}
	// 截断的 pickle：BININT1 缺少后续字节，过去会直接越界 panic
	if _, err := w.Write([]byte{0x80, 0x02, 0x4B}); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	_, _, err = loadTorch(p)
	if err == nil || !strings.Contains(err.Error(), "解析失败") {
		t.Fatalf("损坏的 pickle 应返回解析错误，err=%v", err)
	}
}
