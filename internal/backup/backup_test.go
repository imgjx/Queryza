package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func gzLine(t *testing.T, v interface{}) *bytes.Buffer {
	t.Helper()
	var raw bytes.Buffer
	if err := json.NewEncoder(&raw).Encode(v); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	if _, err := zw.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return &out
}

func TestImportRejectsDomainMismatch(t *testing.T) {
	r := &Runner{}
	body := gzLine(t, rec{T: "doc", Doc: &Doc{
		URL: "http://evil.example/x", URLHash: "h", Domain: "evil.example",
	}})
	_, _, err := r.Import(context.Background(), "expected.example", body)
	if err == nil || !strings.Contains(err.Error(), "域名不匹配") {
		t.Fatalf("跨域名导入应被拒绝，err=%v", err)
	}
}

func TestImportRejectsEmptyDomain(t *testing.T) {
	r := &Runner{}
	if _, _, err := r.Import(context.Background(), "", strings.NewReader("")); err == nil {
		t.Fatal("缺少 domain 应返回错误")
	}
}
