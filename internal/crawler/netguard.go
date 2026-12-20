package crawler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// 抓取安全边界：只允许访问公网 http(s) 地址，防止被抓取入队/重定向/robots/sitemap
// 引导去访问本机、内网、链路本地（云元数据）等敏感地址（SSRF）。
//
// 三道检查：
//  1. validateURL：协议、主机、域名白/黑名单、字面 IP 是否保留地址；
//  2. validateURLResolved：额外解析 DNS，任一结果为保留地址即拒绝（用于走代理时，
//     代理自行连接目标，本地拨号钩子看不到目标地址）；
//  3. safeDialContext：直连时在真正拨号前再次解析并只拨公网 IP（防 DNS rebinding）。

var errBlockedAddr = errors.New("拒绝访问内网/保留地址（SSRF 防护）")

// isBlockedIP 判断 IP 是否属于不允许抓取的地址段。
func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 0 { // 0.0.0.0/8
			return true
		}
		if v4[0] >= 240 { // 240.0.0.0/4 保留 + 广播
			return true
		}
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 { // 100.64.0.0/10 CGNAT
			return true
		}
		if v4[0] == 192 && v4[1] == 0 && v4[2] == 0 { // 192.0.0.0/24
			return true
		}
		if v4[0] == 192 && v4[1] == 0 && v4[2] == 2 { // 192.0.2.0/24 TEST-NET-1
			return true
		}
		if v4[0] == 198 && (v4[1] == 18 || v4[1] == 19) { // 198.18.0.0/15
			return true
		}
		if v4[0] == 198 && v4[1] == 51 && v4[2] == 100 { // 198.51.100.0/24
			return true
		}
		if v4[0] == 203 && v4[1] == 0 && v4[2] == 113 { // 203.0.113.0/24
			return true
		}
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsUnspecified() ||
			ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsUnspecified() ||
		ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	if len(ip) == 16 {
		// NAT64 64:ff9b::/96：内嵌 IPv4 也要检查
		if ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b &&
			ip[4] == 0 && ip[5] == 0 && ip[6] == 0 && ip[7] == 0 &&
			ip[8] == 0 && ip[9] == 0 && ip[10] == 0 && ip[11] == 0 {
			return isBlockedIP(net.IPv4(ip[12], ip[13], ip[14], ip[15]))
		}
		if ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0x0d && ip[3] == 0xb8 { // 2001:db8::/32 文档
			return true
		}
		if ip[0] == 0xfe && (ip[1]&0xc0) == 0xc0 { // fec0::/10 已废弃站点本地
			return true
		}
	}
	return false
}

// SetHostPolicy 设置域名准入判断（空表示不额外限制，仅靠公网地址检查）。
func (f *Fetcher) SetHostPolicy(fn func(host string) bool) {
	f.hostMu.Lock()
	f.hostPolicy = fn
	f.hostMu.Unlock()
}

func (f *Fetcher) hostAllowed(host string) bool {
	f.hostMu.RLock()
	fn := f.hostPolicy
	f.hostMu.RUnlock()
	if fn == nil {
		return true
	}
	return fn(host)
}

// validateURL 不解析 DNS 的静态校验：协议、主机名、域名策略、字面 IP。
func (f *Fetcher) validateURL(u *url.URL) error {
	if u == nil {
		return errors.New("非法 URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("非法 URL 协议")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return errors.New("缺少主机名")
	}
	if !f.hostAllowed(host) {
		return errors.New("域名不在允许范围或已被屏蔽")
	}
	if ip := net.ParseIP(host); ip != nil && isBlockedIP(ip) {
		return errBlockedAddr
	}
	return nil
}

// validateURLResolved 在静态校验之上解析 DNS，任一解析结果落在保留地址段即拒绝。
func (f *Fetcher) validateURLResolved(ctx context.Context, u *url.URL) error {
	if err := f.validateURL(u); err != nil {
		return err
	}
	host := strings.ToLower(u.Hostname())
	if net.ParseIP(host) != nil {
		return nil // 字面 IP 已在 validateURL 检查
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("域名解析失败: %w", err)
	}
	if len(ips) == 0 {
		return errors.New("域名无解析结果")
	}
	for _, a := range ips {
		if isBlockedIP(a.IP) {
			return errBlockedAddr
		}
	}
	return nil
}

// safeDialContext 只向解析出的公网 IP 拨号，防 DNS rebinding 与直连内网。
func safeDialContext() func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		host = strings.ToLower(host)
		var ips []net.IP
		if ip := net.ParseIP(host); ip != nil {
			ips = []net.IP{ip}
		} else {
			addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, a := range addrs {
				ips = append(ips, a.IP)
			}
		}
		if len(ips) == 0 {
			return nil, errors.New("域名无解析结果")
		}
		for _, ip := range ips {
			if isBlockedIP(ip) {
				return nil, errBlockedAddr
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			lastErr = errors.New("连接失败")
		}
		return nil, lastErr
	}
}
