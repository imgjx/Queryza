package crawler

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type certBundle struct {
	pool  *x509.CertPool
	certs map[string]*x509.Certificate
	keys  map[string]*ecdsa.PrivateKey
}

func newTestCA(t *testing.T, cn string, notBefore, notAfter time.Time) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func issueCert(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, dns string, notBefore, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano() + 7),
		Subject:               pkix.Name{CommonName: dns},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{dns},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
}

// 生成一组测试证书：受信任 CA、过期叶子、有效叶子、尚未生效叶子、错误域名叶子、不可信 CA 签发的过期叶子。
func makeCertFixtures(t *testing.T) (*x509.CertPool, tls.Certificate, tls.Certificate, tls.Certificate, tls.Certificate, tls.Certificate) {
	t.Helper()
	now := time.Now()
	ca, caKey := newTestCA(t, "QZ Test Root", now.Add(-time.Hour), now.Add(24*time.Hour))
	otherCA, otherKey := newTestCA(t, "Untrusted Root", now.Add(-time.Hour), now.Add(24*time.Hour))
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	expired := issueCert(t, ca, caKey, "expired.test", now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	valid := issueCert(t, ca, caKey, "valid.test", now.Add(-time.Hour), now.Add(time.Hour))
	notYet := issueCert(t, ca, caKey, "future.test", now.Add(24*time.Hour), now.Add(48*time.Hour))
	wrongHost := issueCert(t, ca, caKey, "other.test", now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	untrusted := issueCert(t, otherCA, otherKey, "expired.test", now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	return pool, expired, valid, notYet, wrongHost, untrusted
}

func certOf(t *testing.T, c tls.Certificate) *x509.Certificate {
	t.Helper()
	x, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func TestVerifyCertsExpiredOnly(t *testing.T) {
	roots, expired, valid, notYet, wrongHost, untrusted := makeCertFixtures(t)
	cases := []struct {
		name         string
		certs        []*x509.Certificate
		host         string
		allowExpired bool
		wantErr      bool
	}{
		{"过期证书默认拒绝", []*x509.Certificate{certOf(t, expired)}, "expired.test", false, true},
		{"过期证书允许时放行", []*x509.Certificate{certOf(t, expired)}, "expired.test", true, false},
		{"有效证书正常放行", []*x509.Certificate{certOf(t, valid)}, "valid.test", true, false},
		{"尚未生效仍拒绝", []*x509.Certificate{certOf(t, notYet)}, "future.test", true, true},
		{"域名不匹配仍拒绝", []*x509.Certificate{certOf(t, wrongHost)}, "expired.test", true, true},
		{"不受信任 CA 仍拒绝", []*x509.Certificate{certOf(t, untrusted)}, "expired.test", true, true},
		{"空证书链拒绝", nil, "expired.test", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyCerts(tc.certs, tc.host, roots, tc.allowExpired)
			if tc.wantErr && err == nil {
				t.Fatal("应返回错误")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("应通过，实际错误: %v", err)
			}
		})
	}
}

func TestIsExpiredCertErrorExcludesOtherReasons(t *testing.T) {
	now := time.Now()
	cert := &x509.Certificate{NotBefore: now.Add(-2 * time.Hour), NotAfter: now.Add(-time.Hour)}
	if !isExpiredCertError(x509.CertificateInvalidError{Cert: cert, Reason: x509.Expired}) {
		t.Fatal("真正过期的错误应被识别")
	}
	future := &x509.Certificate{NotBefore: now.Add(time.Hour), NotAfter: now.Add(2 * time.Hour)}
	if isExpiredCertError(x509.CertificateInvalidError{Cert: future, Reason: x509.Expired}) {
		t.Fatal("尚未生效不能被当作过期放行")
	}
	if isExpiredCertError(errors.New("other")) {
		t.Fatal("其他错误不能被当作过期")
	}
	if isExpiredCertError(nil) {
		t.Fatal("nil 不能被当作过期")
	}
}

func startTLSServer(t *testing.T, cert tls.Certificate) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestDoRetryExpiredCertGate(t *testing.T) {
	roots, expired, _, _, _, untrusted := makeCertFixtures(t)
	srv := startTLSServer(t, expired)

	f := NewFetcher(nil, nil, 5, 0, false, nil)
	f.roots = roots
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	f.noProxyClient = &http.Client{Timeout: 5 * time.Second, Transport: tr}

	newReq := func() *http.Request {
		req, err := http.NewRequest(http.MethodGet, "https://expired.test/", nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}

	// 关闭过期容忍：过期证书必须失败
	f.SetAllowExpiredCert(false)
	if resp, err := f.do(newReq(), ""); err == nil {
		resp.Body.Close()
		t.Fatal("过期证书在开关关闭时应被拒绝")
	} else if !isExpiredCertError(err) {
		t.Fatalf("应识别为过期错误，实际: %v", err)
	}

	// 预热过期重试客户端并换上测试拨号器（生产环境由 safeDialContext 拨号）
	ec := f.expiredClient("", "expired.test")
	if ec == nil {
		t.Fatal("应创建过期证书专用客户端")
	}
	ec.Transport.(*http.Transport).DialContext = tr.DialContext

	f.SetAllowExpiredCert(true)
	resp, err := f.do(newReq(), "")
	if err != nil {
		t.Fatalf("允许过期后应重试成功: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}

	// 不受信任的过期证书：即使打开开关也必须拒绝
	us := startTLSServer(t, untrusted)
	utr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, us.Listener.Addr().String())
		},
	}
	f2 := NewFetcher(nil, nil, 5, 0, false, nil)
	f2.roots = roots
	f2.noProxyClient = &http.Client{Timeout: 5 * time.Second, Transport: utr}
	f2.SetAllowExpiredCert(true)
	req, _ := http.NewRequest(http.MethodGet, "https://expired.test/", nil)
	if resp, err := f2.do(req, ""); err == nil {
		resp.Body.Close()
		t.Fatal("不受信任 CA 的过期证书不能放行")
	}
}
