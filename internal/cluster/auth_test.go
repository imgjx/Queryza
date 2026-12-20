package cluster

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestVerifyRequestCoversQueryString(t *testing.T) {
	secretFor := func(id string) (string, error) {
		if id == "n1" {
			return "s3cret", nil
		}
		return "", ErrNodeDenied
	}
	req := httptest.NewRequest(http.MethodGet, "http://node/internal/owned?node_id=n1", nil)
	SignRequest(req, "s3cret", "n1", nil)
	if _, err := VerifyRequest(req, nil, secretFor); err != nil {
		t.Fatalf("合法签名应通过: %v", err)
	}
	// 篡改查询参数后签名必须失败
	req.URL.RawQuery = "node_id=other"
	if _, err := VerifyRequest(req, nil, secretFor); err == nil {
		t.Fatal("查询串被篡改后应验签失败")
	}
	// 追加参数同样失败
	req2 := httptest.NewRequest(http.MethodGet, "http://node/internal/owned?node_id=n1", nil)
	SignRequest(req2, "s3cret", "n1", nil)
	req2.URL.RawQuery = "node_id=n1&extra=1"
	if _, err := VerifyRequest(req2, nil, secretFor); err == nil {
		t.Fatal("追加查询参数后应验签失败")
	}
}
