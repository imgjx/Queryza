package crawler

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type FetchResult struct {
	URL         string
	FinalURL    string
	Status      int
	Body        []byte
	ContentType string
	Err         error
	DurationMS  int
	ViaProxy    string
}

// defaultUA 默认标识：可识别、可追溯、带项目地址。抓取一律用它，
// 除非使用者显式打开 ua_override 并给出自己的 UA 池。
const defaultUA = "QueryzaBot/0.1.7 (+https://github.com/imgjx/Queryza)"

// Fetcher 负责单页抓取：请求头、可选代理池、robots 强制遵循、同域限速。
// robots.txt 不可关闭：这是硬约束，不是配置项。
type Fetcher struct {
	headers map[string]string

	uaMu   sync.RWMutex
	uaOn   bool
	uaPool []string
	uaRR   uint64

	hostMu     sync.RWMutex
	hostPolicy func(string) bool

	proxyMu       sync.RWMutex
	proxies       []string
	rr            uint64
	timeout       time.Duration
	clients       sync.Map // proxy -> *http.Client
	robots        sync.Map // host -> *robotsEntry
	loading       sync.Map // host -> struct{}，robots 并发加载去重
	noProxyClient *http.Client

	// 同域最小请求间隔，避免把站点打出 429
	gateMu   sync.Mutex
	gateNext map[string]time.Time
	gateGapN atomic.Int64 // 同域最小间隔（纳秒），支持运行时热更

	// allowHTTP 是否允许抓取纯 HTTP 内容（默认允许）；关闭后仅接受 HTTPS 或会跳转到 HTTPS 的地址。
	allowHTTP atomic.Bool
	// allowExpiredCert 是否允许抓取证书已过期站点（仅放宽过期，无效证书仍拒绝）。
	allowExpiredCert atomic.Bool

	// 证书过期容忍客户端：按「代理 + 主机名」缓存，仅在标准校验因过期失败后重试使用
	expiredMu      sync.Mutex
	expiredClients map[string]*http.Client

	// rootsOnce/roots 系统根证书池缓存（测试可替换），用于过期场景下的重新链校验
	rootsOnce sync.Once
	roots     *x509.CertPool
}

type robotsEntry struct {
	rules   []robotsRule
	delay   time.Duration // 站点声明的 Crawl-delay（未声明为 0）
	expires time.Time
}

type robotsRule struct {
	allow bool
	path  string
}

func NewFetcher(headers map[string]string, proxies []string, timeoutSec int, perDomainMS int, uaOn bool, uaPool []string) *Fetcher {
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	f := &Fetcher{
		headers:  headers,
		proxies:  proxies,
		timeout:  time.Duration(timeoutSec) * time.Second,
		uaOn:     uaOn,
		uaPool:   cleanList(uaPool),
		gateNext: map[string]time.Time{},
	}
	f.gateGapN.Store(int64(perDomainMS) * int64(time.Millisecond))
	f.allowHTTP.Store(true) // 默认允许 HTTP；抓取前仍会先确认是否跳转到 HTTPS
	f.noProxyClient = f.newClient("")
	return f
}

// SetAllowHTTP 运行时切换「是否允许抓取纯 HTTP 站点」。
func (f *Fetcher) SetAllowHTTP(v bool) { f.allowHTTP.Store(v) }

// AllowHTTP 当前 HTTP 抓取开关。
func (f *Fetcher) AllowHTTP() bool { return f.allowHTTP.Load() }

// SetAllowExpiredCert 运行时切换「是否允许抓取证书过期站点」（仅过期，无效证书不放行）。
func (f *Fetcher) SetAllowExpiredCert(v bool) { f.allowExpiredCert.Store(v) }

// AllowExpiredCert 当前证书过期容忍开关。
func (f *Fetcher) AllowExpiredCert() bool { return f.allowExpiredCert.Load() }

func cleanList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if v := strings.TrimSpace(s); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// SetUA 热更新 UA 策略：enabled=false 时忽略任何自定义 UA，统一用 defaultUA。
func (f *Fetcher) SetUA(enabled bool, pool []string) {
	f.uaMu.Lock()
	f.uaOn = enabled
	f.uaPool = cleanList(pool)
	f.uaMu.Unlock()
}

func (f *Fetcher) pickUA() string {
	f.uaMu.RLock()
	defer f.uaMu.RUnlock()
	if f.uaOn && len(f.uaPool) > 0 {
		return f.uaPool[int(atomic.AddUint64(&f.uaRR, 1))%len(f.uaPool)]
	}
	return defaultUA
}

// botTokens 判断 UA 能不能被站点认出来是机器人。UA 里连一个这样的词都没有，
// 站点就无法把请求对应到自己的 robots 段落，也无法联系你——所以给一条明确警告。
var botTokens = []string{"bot", "spider", "crawler", "crawl", "slurp", "archiver", "search", "scanner"}

// LooksLikeBot UA 是否包含可识别的机器人标识。
func LooksLikeBot(ua string) bool {
	l := strings.ToLower(ua)
	for _, t := range botTokens {
		if strings.Contains(l, t) {
			return true
		}
	}
	return false
}

// UAWarning 自定义 UA 的可识别性检查，返回空串表示没问题。
// 只提醒、不阻断：怎么标识自己由使用者决定，但后果也由使用者承担。
func UAWarning(enabled bool, pool []string) string {
	if !enabled || len(pool) == 0 {
		return ""
	}
	var bad []string
	for _, ua := range pool {
		if !LooksLikeBot(ua) {
			bad = append(bad, ua)
		}
	}
	if len(bad) == 0 {
		return ""
	}
	return "自定义 UA 中缺少可识别的机器人标识（bot / spider / crawler 等）：" +
		strings.Join(bad, " | ") +
		"。站点无法把这类请求对应到自己的 robots 段落，也无法联系你；" +
		"建议写成 \"YourBot/1.0 (+https://your-site/bot)\" 这种可追溯形式。"
}

func (f *Fetcher) transport(proxy string) *http.Transport {
	t := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		DisableCompression:  false,
	}
	if proxy != "" {
		if pu, err := url.Parse(proxy); err == nil {
			t.Proxy = http.ProxyURL(pu)
		}
	} else {
		// 直连：拨号前解析并拒绝内网/保留 IP（含 DNS rebinding 防护）
		t.DialContext = safeDialContext()
	}
	return t
}

func (f *Fetcher) newClient(proxy string) *http.Client {
	return &http.Client{
		Timeout:       f.timeout,
		Transport:     f.transport(proxy),
		CheckRedirect: f.checkRedirect,
	}
}

func (f *Fetcher) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 8 {
		return errors.New("重定向次数过多")
	}
	// 重定向目标同样过协议/域名策略/公网地址校验，防止借跳转进入内网
	return f.validateURLResolved(req.Context(), req.URL)
}

func (f *Fetcher) client(proxy string) *http.Client {
	if proxy == "" {
		return f.noProxyClient
	}
	if v, ok := f.clients.Load(proxy); ok {
		return v.(*http.Client)
	}
	c := f.newClient(proxy)
	f.clients.Store(proxy, c)
	return c
}

func (f *Fetcher) pickProxy() string {
	f.proxyMu.RLock()
	n := len(f.proxies)
	if n == 0 {
		f.proxyMu.RUnlock()
		return ""
	}
	i := int(atomic.AddUint64(&f.rr, 1) % uint64(n))
	p := f.proxies[i]
	f.proxyMu.RUnlock()
	return p
}

// SetProxies 运行时替换代理池（代理组切换 / 后台改代理列表后热生效）。
// 空切片表示直连。
func (f *Fetcher) SetProxies(list []string) {
	cp := make([]string, 0, len(list))
	for _, p := range list {
		if s := strings.TrimSpace(p); s != "" {
			cp = append(cp, s)
		}
	}
	f.proxyMu.Lock()
	f.proxies = cp
	f.proxyMu.Unlock()
}

// ProxyCount 当前代理池大小。
func (f *Fetcher) ProxyCount() int {
	f.proxyMu.RLock()
	defer f.proxyMu.RUnlock()
	return len(f.proxies)
}

func (f *Fetcher) Fetch(ctx context.Context, rawURL string) *FetchResult {
	return f.fetch(ctx, rawURL, true)
}

// FetchScheduled 用于调度器已经通过 TakeSlot 预约过时隙的任务，不再二次等待。
func (f *Fetcher) FetchScheduled(ctx context.Context, rawURL string) *FetchResult {
	return f.fetch(ctx, rawURL, false)
}

// TakeSlot 若该域名当前可发起请求，则预约下一个时隙并返回 true。
// 由调度器在派发前调用，把「等间隔」放到派发侧，避免 worker 空转。
func (f *Fetcher) TakeSlot(host string) bool {
	if host == "" {
		return true
	}
	// 首见的域名先同步取一次 robots（含 Crawl-delay），否则派发节奏会按
	// 全局间隔跑，等真正发请求才发现站点要求更慢，白冲几发。
	f.ensureRobots(context.Background(), "https", host)
	gap := f.effectiveGap(host)
	if gap <= 0 {
		return true
	}
	f.gateMu.Lock()
	defer f.gateMu.Unlock()
	now := time.Now()
	if next := f.gateNext[host]; next.After(now) {
		return false
	}
	f.gateNext[host] = now.Add(gap)
	return true
}

func (f *Fetcher) fetch(ctx context.Context, rawURL string, throttle bool) *FetchResult {
	start := time.Now()
	res := &FetchResult{URL: rawURL}

	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		res.Err = fmt.Errorf("非法 URL")
		res.DurationMS = int(time.Since(start).Milliseconds())
		return res
	}

	// 安全边界：只抓公网 http(s)；协议/域名策略/字面保留 IP 先静态拒绝
	if err := f.validateURL(u); err != nil {
		res.Err = err
		res.DurationMS = int(time.Since(start).Milliseconds())
		return res
	}

	// robots.txt 强制遵循（不可关闭）。放在限速之前：拉规则的同时拿到站点
	// 声明的 Crawl-delay，本次请求就能按站点的要求等，而不是先冲一下再说。
	if !f.allowed(ctx, u) {
		res.Err = fmt.Errorf("robots.txt 禁止抓取")
		res.Status = -1
		res.DurationMS = int(time.Since(start).Milliseconds())
		return res
	}

	if throttle && !f.waitDomain(ctx, u.Host) {
		res.Err = ctx.Err()
		res.DurationMS = int(time.Since(start).Milliseconds())
		return res
	}

	proxy := f.pickProxy()
	res.ViaProxy = proxy
	if proxy != "" {
		// 走代理时本机不直连目标，需在发请求前解析目标主机并确认全是公网地址
		if err := f.validateURLResolved(ctx, u); err != nil {
			res.Err = err
			res.DurationMS = int(time.Since(start).Milliseconds())
			return res
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		res.Err = err
		return res
	}
	for k, v := range f.headers {
		// UA 一律由 pickUA 决定：默认是可识别标识，只有显式开启 ua_override 才用自定义池
		if strings.EqualFold(k, "User-Agent") {
			continue
		}
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", f.pickUA())

	resp, err := f.do(req, proxy)
	if err != nil {
		res.Err = err
		res.DurationMS = int(time.Since(start).Milliseconds())
		return res
	}
	defer resp.Body.Close()

	res.Status = resp.StatusCode
	res.FinalURL = resp.Request.URL.String()
	// 未能停留在 HTTPS（纯 HTTP 且未跳转，或从 HTTPS 跳回 HTTP）时，关闭 HTTP 抓取则拒绝。
	// 默认 HTTP 允许时也会自动跟随 301/302/307/308 到 HTTPS。
	if resp.Request.URL.Scheme != "https" && !f.allowHTTP.Load() {
		res.Err = errors.New("HTTP 抓取已关闭：目标未跳转到 HTTPS")
		res.DurationMS = int(time.Since(start).Milliseconds())
		return res
	}
	res.ContentType = resp.Header.Get("Content-Type")
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20)) // 单页上限 8MB
	if err != nil {
		res.Err = err
	}
	res.Body = body
	res.DurationMS = int(time.Since(start).Milliseconds())
	return res
}

// allowed 基于 robots.txt 判断；抓不到 robots（404/超时）视为放行，
// 但一旦拿到明确规则就严格执行，没有「忽略 robots」的开关。
func (f *Fetcher) allowed(ctx context.Context, u *url.URL) bool {
	f.ensureRobots(ctx, u.Scheme, u.Host)
	if v, ok := f.robots.Load(u.Host); ok {
		return matchRobots(v.(*robotsEntry).rules, u.Path)
	}
	return true
}

// ensureRobots 确保该 host 的 robots 规则与 Crawl-delay 已加载（幂等，带超时）。
func (f *Fetcher) ensureRobots(ctx context.Context, scheme, host string) {
	if v, ok := f.robots.Load(host); ok && time.Now().Before(v.(*robotsEntry).expires) {
		return
	}
	if _, busy := f.loading.LoadOrStore(host, struct{}{}); busy {
		return
	}
	defer f.loading.Delete(host)

	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	rules, delay := f.loadRobots(lctx, scheme, host)
	f.robots.Store(host, &robotsEntry{rules: rules, delay: delay, expires: time.Now().Add(time.Hour)})
}

// hostDelay 返回站点声明的 Crawl-delay（未声明或未加载为 0）。
func (f *Fetcher) hostDelay(host string) time.Duration {
	if v, ok := f.robots.Load(host); ok {
		if e := v.(*robotsEntry); time.Now().Before(e.expires) {
			return e.delay
		}
	}
	return 0
}

func (f *Fetcher) loadRobots(ctx context.Context, scheme, host string) ([]robotsRule, time.Duration) {
	if scheme == "" {
		scheme = "https"
	}
	robotsURL := scheme + "://" + host + "/robots.txt"
	ru, err := url.Parse(robotsURL)
	if err != nil || f.validateURL(ru) != nil {
		return nil, 0
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, robotsURL, nil)
	if err != nil {
		return nil, 0
	}
	// robots.txt 也用当前生效的 UA：站点的规则是按「谁在抓」给的，
	// 问规则的人和使用规则的人必须是同一个身份，否则点名段落会对不上。
	req.Header.Set("User-Agent", f.pickUA())
	resp, err := f.do(req, "")
	if err != nil {
		return nil, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, 0
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	return parseRobots(string(b))
}

// parseRobots 解析 robots.txt：同时支持 * 段与专门写给 QueryzaBot 的段
// （站点点名要求时优先级一致、规则合并），并取出最大的 Crawl-delay。
func parseRobots(body string) ([]robotsRule, time.Duration) {
	var rules []robotsRule
	var delay time.Duration
	inScope := false
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.Index(line, ":")
		if idx < 0 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(line[:idx]))
		v := strings.TrimSpace(line[idx+1:])
		switch k {
		case "user-agent":
			ua := strings.ToLower(v)
			inScope = ua == "*" || strings.Contains(ua, "queryza")
		case "disallow":
			if inScope && v != "" {
				rules = append(rules, robotsRule{allow: false, path: v})
			}
		case "allow":
			if inScope && v != "" {
				rules = append(rules, robotsRule{allow: true, path: v})
			}
		case "crawl-delay":
			if inScope {
				if sec, err := strconv.ParseFloat(v, 64); err == nil && sec > 0 {
					if d := time.Duration(sec * float64(time.Second)); d > delay {
						delay = d
					}
				}
			}
		}
	}
	return rules, delay
}

func matchRobots(rules []robotsRule, path string) bool {
	bestLen := -1
	allow := true
	for _, r := range rules {
		if r.path == "" {
			continue
		}
		if strings.HasPrefix(path, r.path) {
			if len(r.path) > bestLen {
				bestLen = len(r.path)
				allow = r.allow
			}
		}
	}
	return allow
}

// effectiveGap 同域请求间隔 = max(配置间隔, 站点声明的 Crawl-delay)。
// 全局的 400ms 不允许把站点明确写下的 Crawl-delay: 5 盖掉。
func (f *Fetcher) effectiveGap(host string) time.Duration {
	gap := f.gap()
	if d := f.hostDelay(host); d > gap {
		gap = d
	}
	return gap
}

// waitDomain 保证同一域名两次请求之间至少间隔 effectiveGap。
func (f *Fetcher) waitDomain(ctx context.Context, host string) bool {
	gap := f.effectiveGap(host)
	if gap <= 0 || host == "" {
		return true
	}
	f.gateMu.Lock()
	next := f.gateNext[host]
	now := time.Now()
	if next.Before(now) {
		next = now
	}
	f.gateNext[host] = next.Add(gap)
	f.gateMu.Unlock()

	if d := time.Until(next); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
	return true
}

// SetPerDomainIntervalMS 运行时调整同域请求间隔（0 表示不限制）。
func (f *Fetcher) SetPerDomainIntervalMS(ms int) {
	if ms < 0 {
		ms = 0
	}
	f.gateGapN.Store(int64(ms) * int64(time.Millisecond))
}

func (f *Fetcher) gap() time.Duration { return time.Duration(f.gateGapN.Load()) }
