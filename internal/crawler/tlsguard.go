package crawler

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"time"
)

// 证书策略：
//  1. 默认走标准 TLS 校验（不受信任的 CA、签名错误、主机名不匹配、过期等一律失败）；
//  2. 仅当 allow_expired_cert 打开且失败原因确实只是「证书已过期」时，
//     才用针对该主机的专用客户端重试；重试仍完整校验证书链、签名与主机名，
//     只把有效期检查放宽，其他任何无效证书依旧拒绝。

var errNoPeerCert = errors.New("TLS: 对端未提供证书")

// isExpiredCertError 判断错误是否由证书有效期（已过期）引起。
// 证书不受信任、签名无效、主机名不匹配、「尚未生效」等都不算。
func isExpiredCertError(err error) bool {
	if err == nil {
		return false
	}
	var cie x509.CertificateInvalidError
	if !errors.As(err, &cie) {
		var cip *x509.CertificateInvalidError
		if !errors.As(err, &cip) || cip == nil {
			return false
		}
		cie = *cip
	}
	if cie.Reason != x509.Expired {
		return false
	}
	// Go 把「尚未生效」也归到 Expired，这里明确排除
	if cie.Cert != nil && time.Now().Before(cie.Cert.NotBefore) {
		return false
	}
	return true
}

func (f *Fetcher) systemRoots() *x509.CertPool {
	f.rootsOnce.Do(func() {
		if f.roots != nil {
			return
		}
		if p, err := x509.SystemCertPool(); err == nil && p != nil {
			f.roots = p
		} else {
			f.roots = x509.NewCertPool()
		}
	})
	return f.roots
}

// verifyCerts 校验证书链与主机名；allowExpired 时只放宽证书有效期这一项。
func verifyCerts(certs []*x509.Certificate, host string, roots *x509.CertPool, allowExpired bool) error {
	if len(certs) == 0 {
		return errNoPeerCert
	}
	if host == "" {
		return errors.New("TLS: 缺少主机名，无法校验证书")
	}
	if roots == nil {
		roots = x509.NewCertPool()
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	opts := x509.VerifyOptions{
		DNSName:       host,
		Roots:         roots,
		Intermediates: inter,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	_, err := certs[0].Verify(opts)
	if err == nil {
		return nil
	}
	if !allowExpired || !isExpiredCertError(err) {
		return err
	}
	// 忽略有效期重新走一遍完整校验：确认 CA 可信、签名有效、主机名匹配、用途正确。
	if err2 := verifyCertsIgnoringValidity(certs, opts); err2 != nil {
		return err
	}
	return nil
}

// verifyCertsIgnoringValidity 仅在副本上放宽 NotBefore/NotAfter 做完整链校验，
// 原始证书字节不变，签名、主机名、用途等仍按标准规则验证。
func verifyCertsIgnoringValidity(certs []*x509.Certificate, opts x509.VerifyOptions) error {
	now := time.Now()
	clone := func(c *x509.Certificate) *x509.Certificate {
		cp := *c
		cp.NotBefore = now.Add(-24 * time.Hour)
		cp.NotAfter = now.Add(24 * time.Hour)
		return &cp
	}
	leaf := clone(certs[0])
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(clone(c))
	}
	o := opts
	o.Intermediates = inter
	_, err := leaf.Verify(o)
	return err
}

// expiredClient 为指定目标主机构造「仅放行过期证书」的客户端。
// 只会在标准客户端因过期失败后按需创建，并按「代理 + 主机」缓存复用。
func (f *Fetcher) expiredClient(proxy, host string) *http.Client {
	if host == "" {
		return nil
	}
	key := proxy + "\x00" + host
	f.expiredMu.Lock()
	defer f.expiredMu.Unlock()
	if f.expiredClients == nil {
		f.expiredClients = map[string]*http.Client{}
	}
	if c, ok := f.expiredClients[key]; ok {
		return c
	}
	if len(f.expiredClients) >= 512 {
		for k, c := range f.expiredClients {
			delete(f.expiredClients, k)
			c.CloseIdleConnections()
			break
		}
	}
	tr := f.transport(proxy)
	// 标准校验因过期失败后才会走到这里；VerifyConnection 会重新做完整校验，
	// 只把「证书过期」这一项放宽，其余无效证书依旧拒绝。
	tr.TLSClientConfig = &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         host,
		InsecureSkipVerify: true, // #nosec G402 -- 由 VerifyConnection 完成完整校验证书链/主机名
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyCerts(cs.PeerCertificates, host, f.systemRoots(), true)
		},
	}
	c := &http.Client{
		Timeout:       f.timeout,
		Transport:     tr,
		CheckRedirect: f.checkRedirect,
	}
	f.expiredClients[key] = c
	return c
}

// do 发起请求；证书过期且允许放行时，仅针对「过期」错误用专用客户端重试一次。
func (f *Fetcher) do(req *http.Request, proxy string) (*http.Response, error) {
	resp, err := f.client(proxy).Do(req)
	if err == nil {
		return resp, nil
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return nil, err
	}
	if !f.allowExpiredCert.Load() || !isExpiredCertError(err) {
		return nil, err
	}
	ec := f.expiredClient(proxy, req.URL.Hostname())
	if ec == nil {
		return nil, err
	}
	retry := req.Clone(req.Context())
	if req.Body == nil {
		retry.Body = nil
	}
	return ec.Do(retry)
}
