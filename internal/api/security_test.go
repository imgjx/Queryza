package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"queryza/internal/auth"
	"queryza/internal/config"
)

func TestAssignRequiresInternalSignature(t *testing.T) {
	s := &Server{cfg: &config.Config{Cluster: config.ClusterConfig{RequireAuth: true}}}
	req := httptest.NewRequest(http.MethodGet, "http://host/internal/assign?domain=example.com", nil)
	rec := httptest.NewRecorder()
	s.handleAssign(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未签名调用 /internal/assign 应返回 401，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestLoginRateLimited(t *testing.T) {
	s := &Server{admin: auth.NewAdminAuth("admin", "correct-pass", 1)}
	do := func(ip, user, pass string) int {
		req := httptest.NewRequest(http.MethodPost, "http://host/api/v1/auth/login",
			strings.NewReader(`{"username":"`+user+`","password":"`+pass+`"}`))
		req.RemoteAddr = ip
		rec := httptest.NewRecorder()
		s.handleLogin(rec, req)
		return rec.Code
	}
	for i := 0; i < loginMaxFails; i++ {
		if code := do("10.0.0.9:1234", "admin", "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次失败应 401，实际 %d", i+1, code)
		}
	}
	if code := do("10.0.0.9:1234", "admin", "correct-pass"); code != http.StatusTooManyRequests {
		t.Fatalf("连续失败后应锁定返回 429，实际 %d", code)
	}
	// 其他来源不受影响，正确密码可登录
	if code := do("10.0.0.10:1234", "admin", "correct-pass"); code != http.StatusOK {
		t.Fatalf("其他来源正确登录应 200，实际 %d", code)
	}
	// 伪造 X-Forwarded-For 不能绕过按直连地址的限速
	req := httptest.NewRequest(http.MethodPost, "http://host/api/v1/auth/login",
		strings.NewReader(`{"username":"admin","password":"correct-pass"}`))
	req.RemoteAddr = "10.0.0.9:5555"
	req.Header.Set("X-Forwarded-For", "8.8.8.8")
	rec := httptest.NewRecorder()
	s.handleLogin(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("伪造 XFF 不应绕过限速，实际 %d", rec.Code)
	}
}

func TestHeartbeatAndOwnedRejectNodeIDMismatch(t *testing.T) {
	s := &Server{cfg: &config.Config{Cluster: config.ClusterConfig{RequireAuth: false}}}
	// 心跳请求体声明的节点必须与签名头一致
	req := httptest.NewRequest(http.MethodPost, "http://host/internal/heartbeat",
		strings.NewReader(`{"node_id":"node-b"}`))
	req.Header.Set("X-QZ-Node", "node-a")
	rec := httptest.NewRecorder()
	s.handleHeartbeat(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("心跳冒充其他节点应返回 403，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	// 归属查询不能通过 query 参数读取别的节点路由
	req = httptest.NewRequest(http.MethodGet, "http://host/internal/owned?node_id=node-b", nil)
	req.Header.Set("X-QZ-Node", "node-a")
	rec = httptest.NewRecorder()
	s.handleInternalOwned(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("查询其他节点归属应返回 403，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestEscapeLikeEscapesWildcards(t *testing.T) {
	got := escapeLike(`a%b_c\d`)
	want := `a\%b\_c\\d`
	if got != want {
		t.Fatalf("escapeLike = %q, want %q", got, want)
	}
}
