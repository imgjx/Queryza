package crawler

// sitemap 自动发现：抓 robots.txt 里的 Sitemap 声明，回落到 /sitemap.xml，
// 支持 sitemapindex 递归、.xml.gz 解压，把 URL 灌进抓取队列。
// 目的：种子站点只有首页时，靠链接扩散很慢且容易漏掉深层文章，sitemap 能一次拿全。

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"log"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

var debugSitemap = os.Getenv("QZ_DEBUG_SITEMAP") != ""

// SitemapSummary 一次扫描的结果，直接给后台展示。
type SitemapSummary struct {
	Domains int      `json:"domains"`
	Files   int      `json:"files"`
	Found   int      `json:"found"`
	Queued  int      `json:"queued"`
	Skipped int      `json:"skipped"`
	Errors  int      `json:"errors"`
	TookMS  int64    `json:"took_ms"`
	At      string   `json:"at"`
	Detail  []string `json:"detail,omitempty"`
}

type sitemapLast struct {
	mu      sync.Mutex
	loaded  bool
	running bool
	sum     SitemapSummary
}

// SitemapStats 返回最近一次扫描结果与是否正在运行。
// 结果落 system_config，重启后仍能看到上一次扫描，不用等新一轮。
func (c *Crawler) SitemapStats() (SitemapSummary, bool) {
	c.sm.mu.Lock()
	defer c.sm.mu.Unlock()
	if !c.sm.loaded && c.db != nil {
		c.sm.loaded = true
		if raw := c.db.GetConfig("sitemap_last", ""); raw != "" {
			var s SitemapSummary
			if json.Unmarshal([]byte(raw), &s) == nil {
				c.sm.sum = s
			}
		}
	}
	return c.sm.sum, c.sm.running
}

// StartSitemapScan 后台扫描；已在运行时直接返回 false。
func (c *Crawler) StartSitemapScan(domains []string) bool {
	c.sm.mu.Lock()
	if c.sm.running {
		c.sm.mu.Unlock()
		return false
	}
	c.sm.running = true
	c.sm.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		c.DiscoverSitemaps(ctx, domains)
	}()
	return true
}

// DiscoverSitemaps 扫描给定域名；domains 为空时取本节点负责的域名。
func (c *Crawler) DiscoverSitemaps(ctx context.Context, domains []string) SitemapSummary {
	start := time.Now()
	if len(domains) == 0 {
		domains = c.sitemapDomains()
	}
	domains = dedupHosts(domains)
	if max := c.cfg.Crawler.SitemapMaxDomains; max > 0 && len(domains) > max {
		domains = domains[:max]
	}

	maxURLs := c.cfg.Crawler.SitemapMaxURLs
	if maxURLs <= 0 {
		maxURLs = 3000
	}
	maxFiles := c.cfg.Crawler.SitemapMaxFiles
	if maxFiles <= 0 {
		maxFiles = 20
	}

	sum := SitemapSummary{Domains: len(domains), At: time.Now().Format("2006-01-02 15:04:05")}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)

	for _, host := range domains {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(host string) {
			defer wg.Done()
			defer func() { <-sem }()
			r := c.scanDomain(ctx, host, maxURLs, maxFiles)
			mu.Lock()
			sum.Files += r.Files
			sum.Found += r.Found
			sum.Queued += r.Queued
			sum.Skipped += r.Skipped
			sum.Errors += r.Errors
			if r.Note != "" {
				if len(sum.Detail) < 30 {
					sum.Detail = append(sum.Detail, r.Note)
				}
			}
			mu.Unlock()
		}(host)
	}
	wg.Wait()

	sum.TookMS = time.Since(start).Milliseconds()
	c.sm.mu.Lock()
	c.sm.sum = sum
	c.sm.loaded = true
	c.sm.running = false
	c.sm.mu.Unlock()
	if c.db != nil {
		if b, err := json.Marshal(sum); err == nil {
			c.db.SetConfig("sitemap_last", string(b))
		}
	}
	log.Printf("[sitemap] 域名=%d 文件=%d 发现=%d 入队=%d 跳过=%d 失败=%d 耗时=%dms",
		sum.Domains, sum.Files, sum.Found, sum.Queued, sum.Skipped, sum.Errors, sum.TookMS)
	return sum
}

type domainResult struct {
	Files, Found, Queued, Skipped, Errors int
	Note                                  string
}

// sitemapDomains 本节点负责的域名；单机时用白名单/种子域名。
func (c *Crawler) sitemapDomains() []string {
	if c.owner != nil {
		if ds := c.owner.OwnedDomains(); len(ds) > 0 {
			return ds
		}
	}
	return append([]string(nil), c.cfg.Crawler.AllowDomains...)
}

func dedupHosts(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, h := range in {
		h = strings.TrimSpace(strings.ToLower(h))
		h = strings.TrimPrefix(h, "http://")
		h = strings.TrimPrefix(h, "https://")
		h = strings.TrimSuffix(h, "/")
		if h == "" || strings.ContainsAny(h, " /?#") || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

func (c *Crawler) scanDomain(ctx context.Context, host string, maxURLs, maxFiles int) domainResult {
	var r domainResult
	candidates, err := c.sitemapCandidates(ctx, host)
	if err != nil || len(candidates) == 0 {
		r.Errors++
		return r
	}

	seenFile := map[string]bool{}
	seenURL := map[string]bool{}
	var urls []string
	queue := candidates

	okFiles := 0 // 只统计读取成功的文件，404 不占配额
	maxAttempts := maxFiles * 3
	if maxAttempts < 10 {
		maxAttempts = 10
	}
	attempts, fails := 0, 0
	for len(queue) > 0 && okFiles < maxFiles && len(urls) < maxURLs && attempts < maxAttempts {
		if ctx.Err() != nil {
			break
		}
		sm := queue[0]
		queue = queue[1:]
		if seenFile[sm] {
			continue
		}
		seenFile[sm] = true

		res := c.fetcher.Fetch(ctx, sm)
		r.Files++
		attempts++
		if res.Err != nil || res.Status >= 400 || len(res.Body) == 0 {
			if debugSitemap {
				log.Printf("[sitemap] 失败 %s -> err=%v status=%d len=%d", sm, res.Err, res.Status, len(res.Body))
			}
			r.Errors++
			fails++
			if fails >= 6 { // 连续失败说明剩下的地址基本都失效了，别把配额耗在这
				break
			}
			continue
		}
		fails = 0
		okFiles++
		body := maybeGunzip(res.Body)
		kids, locs, ok := parseSitemapXML(body)
		if !ok {
			if debugSitemap {
				n := len(body)
				if n > 60 {
					n = 60
				}
				log.Printf("[sitemap] 解析失败 %s ct=%s len=%d first=%q", sm, res.ContentType, len(body), string(body[:n]))
			}
			r.Errors++
			continue
		}
		if len(kids) > 0 {
			// 子地图插到队首：索引是权威来源，别让 robots 里的失效地址把配额耗光
			var front []string
			for _, k := range kids {
				abs := absURL(sm, k)
				if abs == "" || !sameSite(host, abs) || seenFile[abs] {
					continue
				}
				front = append(front, abs)
			}
			queue = append(front, queue...)
			continue
		}
		for _, l := range locs {
			abs := absURL(sm, l)
			if abs == "" || !sameSite(host, abs) {
				r.Skipped++
				continue
			}
			if !looksLikePage(abs) || seenURL[abs] {
				r.Skipped++
				continue
			}
			seenURL[abs] = true
			urls = append(urls, abs)
			if len(urls) >= maxURLs {
				break
			}
		}
	}

	r.Found = len(urls)
	if r.Found == 0 {
		return r
	}
	n, err := c.EnqueueURLs(ctx, urls, 1, 50) // 优先级高于普通扩散链接，低于种子
	if debugSitemap {
		log.Printf("[sitemap] 入队 %s urls=%d queued=%d err=%v", host, len(urls), n, err)
	}
	if err != nil {
		r.Errors++
		return r
	}
	r.Queued = n
	r.Note = host + " +" + itoa(n)
	return r
}

// sitemapCandidates 先读 robots.txt 的 Sitemap 声明，再补上默认路径。
// robots 里的地址经常失效（站改版后没更新），所以默认路径总是排在后面兜底。
func (c *Crawler) sitemapCandidates(ctx context.Context, host string) ([]string, error) {
	for _, scheme := range []string{"https", "http"} {
		base := scheme + "://" + host
		res := c.fetcher.Fetch(ctx, base+"/robots.txt")
		if res.Err != nil || res.Status >= 400 {
			continue
		}
		// 默认路径排在前面：不少站点的 robots 还挂着几年前的失效地址
		list := []string{base + "/sitemap.xml", base + "/sitemap_index.xml"}
		for _, u := range parseRobotsSitemaps(string(res.Body), base) {
			dup := false
			for _, v := range list {
				if v == u {
					dup = true
					break
				}
			}
			if !dup {
				list = append(list, u)
			}
		}
		return list, nil
	}
	return []string{"https://" + host + "/sitemap.xml", "https://" + host + "/sitemap_index.xml",
		"http://" + host + "/sitemap.xml"}, nil
}

// parseRobotsSitemaps 取 robots.txt 中的 Sitemap: 行。
func parseRobotsSitemaps(body, base string) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if len(line) < 9 || !strings.EqualFold(line[:8], "sitemap:") {
			continue
		}
		u := strings.TrimSpace(line[8:])
		if u == "" {
			continue
		}
		abs := absURL(base+"/", u)
		if abs == "" || seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, abs)
	}
	return out
}

type sitemapDoc struct {
	XMLName  xml.Name
	URLs     []sitemapLoc `xml:"url"`
	Sitemaps []sitemapLoc `xml:"sitemap"`
}

type sitemapLoc struct {
	Loc string `xml:"loc"`
}

// parseSitemapXML 返回子 sitemap 与页面 URL；ok=false 表示不是合法 sitemap。
func parseSitemapXML(body []byte) (kids, locs []string, ok bool) {
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF}) // 有的站点带 UTF-8 BOM
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '<' {
		return nil, nil, false
	}
	var doc sitemapDoc
	if err := xml.Unmarshal(body, &doc); err != nil {
		return nil, nil, false
	}
	switch strings.ToLower(doc.XMLName.Local) {
	case "sitemapindex":
		for _, s := range doc.Sitemaps {
			if v := strings.TrimSpace(s.Loc); v != "" {
				kids = append(kids, v)
			}
		}
		return kids, nil, true
	case "urlset":
		for _, u := range doc.URLs {
			if v := strings.TrimSpace(u.Loc); v != "" {
				locs = append(locs, v)
			}
		}
		return nil, locs, true
	}
	return nil, nil, false
}

func maybeGunzip(body []byte) []byte {
	if len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		return body
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return body
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, 16<<20))
	if err != nil || len(out) == 0 {
		return body
	}
	return out
}

func absURL(base, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	b, err := url.Parse(base)
	if err != nil {
		return ""
	}
	u, err := b.Parse(ref)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

// sameSite 只接受同一站点（含 www 互换）的 URL，避免 sitemap 把我们带去别的站。
func sameSite(host, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	host = strings.ToLower(host)
	return h == host || h == "www."+host || "www."+h == host
}

var skipExt = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".svg": true,
	".ico": true, ".css": true, ".js": true, ".json": true, ".xml": true, ".txt": true,
	".pdf": true, ".zip": true, ".rar": true, ".7z": true, ".gz": true, ".tar": true,
	".mp3": true, ".mp4": true, ".avi": true, ".mov": true, ".woff": true, ".woff2": true,
	".ttf": true, ".eot": true, ".exe": true, ".dmg": true, ".apk": true,
}

func looksLikePage(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 {
		return false
	}
	ext := strings.ToLower(path.Ext(u.Path))
	return !skipExt[ext]
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
