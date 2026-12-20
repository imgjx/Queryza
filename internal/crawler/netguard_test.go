package crawler

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"queryza/internal/config"
)

func TestIsBlockedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "10.0.0.1", "172.16.0.1", "172.31.255.255", "192.168.1.1",
		"169.254.169.254", "100.64.0.1", "100.127.255.254", "0.0.0.0", "224.0.0.1",
		"192.0.0.8", "192.0.2.1", "198.18.0.1", "198.51.100.1", "203.0.113.1",
		"240.0.0.1", "255.255.255.255", "::1", "::", "fc00::1", "fd12::1",
		"fe80::1", "ff02::1", "2001:db8::1", "::ffff:127.0.0.1", "64:ff9b::7f00:1",
	}
	for _, s := range blocked {
		if !isBlockedIP(net.ParseIP(s)) {
			t.Errorf("应拦截 %s", s)
		}
	}
	allowed := []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700:4700::1111", "64:ff9b::808:808"}
	for _, s := range allowed {
		if isBlockedIP(net.ParseIP(s)) {
			t.Errorf("不应拦截公网地址 %s", s)
		}
	}
	if !isBlockedIP(nil) {
		t.Error("nil IP 应拦截")
	}
}

func TestFetcherBlocksLocalBeforeConnect(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("<html>ok</html>"))
	}))
	defer srv.Close()

	f := NewFetcher(nil, nil, 5, 0, false, nil)
	res := f.Fetch(context.Background(), srv.URL)
	if res.Err == nil {
		t.Fatalf("本机地址应被拒绝，实际 status=%d body=%q", res.Status, res.Body)
	}
	if hits.Load() != 0 {
		t.Fatalf("被拦截的地址不应真的收到请求，hits=%d", hits.Load())
	}
	// 字面 IP 与明显非法协议直接拒绝
	for _, u := range []string{"http://127.0.0.1:80/", "http://169.254.169.254/latest/meta-data", "http://[::1]/", "file:///etc/passwd", "ftp://example.com/"} {
		if res := f.Fetch(context.Background(), u); res.Err == nil {
			t.Errorf("%s 应被拒绝", u)
		}
	}
}

func TestFetcherHostPolicyApplied(t *testing.T) {
	f := NewFetcher(nil, nil, 5, 0, false, nil)
	f.SetHostPolicy(func(host string) bool { return host == "allowed.example" })
	if err := f.validateURL(mustURL(t, "http://blocked.example/")); err == nil {
		t.Fatal("策略外域名应被拒绝")
	}
	// 本地测试：即使命中策略也仍被公网地址检查拦截
	if res := f.Fetch(context.Background(), "http://127.0.0.1/"); res.Err == nil {
		t.Fatal("保留地址应被拒绝")
	}
}

func TestHostOfStripsPortForDomainPolicy(t *testing.T) {
	c := &Crawler{cfg: &config.Config{}}
	c.cfg.Crawler.BlockDomains = []string{"blocked.com"}
	c.cfg.Crawler.AllowDomains = []string{"allowed.com"}
	if got := hostOf("http://blocked.com:8080/x"); got != "blocked.com" {
		t.Fatalf("hostOf 应去端口，实际 %q", got)
	}
	if c.domainAllowed(hostOf("http://blocked.com:8080/x")) {
		t.Fatal("blocked.com 不应因带端口绕过黑名单")
	}
	if !c.domainAllowed(hostOf("https://allowed.com:8443/x")) {
		t.Fatal("allowed.com 带端口不应被白名单误拒")
	}
	if got := hostOf("https://EXAMPLE.COM/Path"); got != "example.com" {
		t.Fatalf("hostOf 应小写规范化，实际 %q", got)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
