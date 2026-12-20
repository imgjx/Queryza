package crawler

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func plainHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("plain-ok"))
	})
}

// localURL 把测试服务器地址里的 127.0.0.1 换成 localhost，
// 绕过字面内网 IP 静态拦截，同时用本地测试传输真正走完 fetch 流程。
func localURL(u string) string { return strings.Replace(u, "127.0.0.1", "localhost", 1) }

// localClient 仅用于测试：替换直连传输以允许访问本机 httptest 服务。
func localClient(f *Fetcher, insecure bool) *http.Client {
	tr := &http.Transport{}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: tr}
}

func TestHTTPFetchAllowedByDefault(t *testing.T) {
	srv := httptest.NewServer(plainHandler())
	defer srv.Close()
	f := NewFetcher(nil, nil, 5, 0, false, nil)
	f.noProxyClient = localClient(f, false)
	if !f.AllowHTTP() {
		t.Fatal("HTTP 抓取应默认开启")
	}
	res := f.Fetch(context.Background(), localURL(srv.URL)+"/page")
	if res.Err != nil {
		t.Fatalf("默认应允许抓取 HTTP 站点: %v", res.Err)
	}
	if res.Status != 200 || string(res.Body) != "plain-ok" {
		t.Fatalf("抓取结果异常: status=%d body=%q", res.Status, res.Body)
	}
}

func TestHTTPFetchDisabledRejectsPlainHTTP(t *testing.T) {
	srv := httptest.NewServer(plainHandler())
	defer srv.Close()
	f := NewFetcher(nil, nil, 5, 0, false, nil)
	f.noProxyClient = localClient(f, false)
	f.SetAllowHTTP(false)
	res := f.Fetch(context.Background(), localURL(srv.URL)+"/page")
	if res.Err == nil || !strings.Contains(res.Err.Error(), "HTTP 抓取已关闭") {
		t.Fatalf("关闭后纯 HTTP 应被拒绝，实际 err=%v status=%d", res.Err, res.Status)
	}
	if len(res.Body) != 0 {
		t.Fatalf("被拒绝的 HTTP 内容不应进入正文: %q", res.Body)
	}
}

func TestHTTPFetchDisabledAllowsHTTPSDirect(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(plainHandler())
	defer tlsSrv.Close()
	f := NewFetcher(nil, nil, 5, 0, false, nil)
	f.noProxyClient = localClient(f, true)
	f.SetAllowHTTP(false)
	res := f.Fetch(context.Background(), localURL(tlsSrv.URL)+"/page")
	if res.Err != nil {
		t.Fatalf("关闭 HTTP 后 HTTPS 仍应可抓: %v", res.Err)
	}
	if res.Status != 200 || string(res.Body) != "plain-ok" {
		t.Fatalf("抓取结果异常: status=%d body=%q", res.Status, res.Body)
	}
}

func TestHTTPRedirectToHTTPSAllowedWhenHTTPDisabled(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(plainHandler())
	defer tlsSrv.Close()
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, localURL(tlsSrv.URL)+"/page", http.StatusFound)
	}))
	defer httpSrv.Close()

	f := NewFetcher(nil, nil, 5, 0, false, nil)
	f.noProxyClient = localClient(f, true)
	f.SetAllowHTTP(false)
	res := f.Fetch(context.Background(), localURL(httpSrv.URL)+"/page")
	if res.Err != nil {
		t.Fatalf("HTTP 302 到 HTTPS 应在关闭后放行: %v", res.Err)
	}
	if res.Status != 200 || !strings.HasPrefix(res.FinalURL, localURL(tlsSrv.URL)) {
		t.Fatalf("应跟随 302 到 HTTPS: status=%d final=%s", res.Status, res.FinalURL)
	}
	if string(res.Body) != "plain-ok" {
		t.Fatalf("正文来自 HTTPS 目标: %q", res.Body)
	}
}

func TestHTTPSRedirectDowngradeToHTTPRejectedWhenDisabled(t *testing.T) {
	httpSrv := httptest.NewServer(plainHandler())
	defer httpSrv.Close()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, localURL(httpSrv.URL)+"/page", http.StatusFound)
	}))
	defer tlsSrv.Close()

	f := NewFetcher(nil, nil, 5, 0, false, nil)
	f.noProxyClient = localClient(f, true)
	f.SetAllowHTTP(false)
	res := f.Fetch(context.Background(), localURL(tlsSrv.URL)+"/page")
	if res.Err == nil || !strings.Contains(res.Err.Error(), "HTTP 抓取已关闭") {
		t.Fatalf("HTTPS 降级到 HTTP 应被拒绝: err=%v", res.Err)
	}
}

func TestHTTPPolicyRuntimeToggle(t *testing.T) {
	f := NewFetcher(nil, nil, 5, 0, false, nil)
	if f.AllowHTTP() != true || f.AllowExpiredCert() != false {
		t.Fatal("Fetcher 默认策略不符")
	}
	f.SetAllowHTTP(false)
	f.SetAllowExpiredCert(true)
	if f.AllowHTTP() != false || f.AllowExpiredCert() != true {
		t.Fatal("Fetcher 运行时切换未生效")
	}
}
