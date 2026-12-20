package crawler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"queryza/internal/algo"
	"queryza/internal/config"
	"queryza/internal/store"
)

// Indexer 由索引层实现，避免包循环依赖。
type Indexer interface {
	IndexDocument(ctx context.Context, doc *store.Document, tokens []string) error
}

// Ownership 判断域名（分片）是否由本节点负责，用于多节点分片。
type Ownership interface {
	OwnDomain(domain string) bool
	OwnedDomains() []string
	// AssignDomain 为新域名建立副本分配，返回主副本节点 ID（shard 0）
	AssignDomain(domain string) string
	// ShardOf 计算 URL 所属分片，ShardsOf 返回域名分片数
	ShardOf(domain, urlHash string) int
	ShardsOf(domain string) int
	// OwnRoute 判断本节点是否为该分片的主副本
	OwnRoute(domain string, shard int) bool
}

type Crawler struct {
	cfg      *config.Config
	db       *store.DB
	cache    store.Cache
	nodeID   string
	fetcher  *Fetcher
	frontier *Frontier
	indexer  Indexer
	owner    Ownership

	writer *batchWriter

	mu      sync.Mutex
	running bool
	stat    struct {
		fetched, indexed, failed, discovered int64
		skipped, duplicated                  int64
		lastErr                              string
		lastAt                               time.Time
	}

	// 常驻抓取的轮次状态：抓取不再「跑完一轮就停」，
	// 队列耗尽后自动补种、重扫 sitemap、开新一轮，持续发现新内容。
	round         int64     // 当前轮次（从 1 开始）
	roundStart    int64     // 本轮开始时的累计 fetched，用于「每轮上限」判定
	lastSeedAt    time.Time // 上次补种时间，节流用
	lastSitemapAt time.Time // 上次 sitemap 重扫时间，节流用
	lastIdleLog   time.Time // 队列空置日志节流

	// 站点权重缓存：原来每页查一次 seeds 表
	wMu  sync.RWMutex
	wMap map[string]float64
	wAt  time.Time

	// 自发现预算：非种子域名已入队页数（dMu 保护）
	discoveredPages map[string]int
	// 已登记到发现域名池的域名（dMu 保护），避免每页重复写库
	knownDomains map[string]struct{}

	// 精确内容去重：先查内存集合，未命中再落库核对
	dMu  sync.Mutex
	seen map[string]struct{}

	// 抓取并发上限，可在后台按节点单独调整并热生效
	concLimit atomic.Int64
	// 瞬时并发上限：同一时刻真正在途的请求数天花板，与 concLimit 取小
	inflightCap atomic.Int64
	inflight    atomic.Int64
	maxPages    atomic.Int64

	// 动态 worker 池：Run 期间保存通道与 WaitGroup，SetConcurrency 调大时可即时扩容。
	work      chan Task
	idxCh     chan indexJob
	fetchWG   *sync.WaitGroup
	workerN   int
	workerMu  sync.Mutex
	runCancel context.CancelFunc

	// sitemap 扫描状态（最近一次结果 + 是否在跑）
	sm sitemapLast
}

func New(cfg *config.Config, db *store.DB, cache store.Cache, nodeID string, proxies []string, indexer Indexer) *Crawler {
	c := &Crawler{
		cfg:    cfg,
		db:     db,
		cache:  cache,
		nodeID: nodeID,
		fetcher: NewFetcher(cfg.Crawler.DefaultHeaders, proxies, cfg.Crawler.TimeoutSec,
			cfg.Crawler.PerDomainIntervalMS, cfg.Crawler.UAOverride, uaPool(cfg)),
		frontier:        NewFrontier(db, nodeID, cfg.Limits.CrawlQueueMax),
		indexer:         indexer,
		writer:          newBatchWriter(db),
		knownDomains:    map[string]struct{}{},
		discoveredPages: map[string]int{},
	}
	c.fetcher.SetHostPolicy(c.domainAllowed)
	c.fetcher.SetAllowHTTP(cfg.Crawler.AllowHTTP)
	c.fetcher.SetAllowExpiredCert(cfg.Crawler.AllowExpiredCert)
	c.frontier.setSink(c.writer)
	// 瞬时待抓上限：与「表总行数上限」两道闸门，前者防积压冲爆，后者防历史行无限涨
	c.frontier.SetMaxPending(cfg.Crawler.QueueCap())
	conc := cfg.Crawler.Concurrency
	if conc <= 0 {
		conc = 8
	}
	c.concLimit.Store(int64(conc))
	c.inflightCap.Store(int64(cfg.Crawler.MaxInflightResolved()))
	c.maxPages.Store(int64(cfg.Crawler.MaxPagesPerRun))
	return c
}

// SetMaxPages 运行时调整单次运行抓取上限（0 表示不限）。
func (c *Crawler) SetMaxPages(n int) {
	if n < 0 {
		n = 0
	}
	c.maxPages.Store(int64(n))
}

// SetConcurrency 运行时调整本节点抓取并发（线程数），下一次派发立即生效。
// 不设人为上限：worker 池会按需扩容到该并发数（仅受机器资源约束）。
func (c *Crawler) SetConcurrency(n int) {
	if n <= 0 {
		return
	}
	c.concLimit.Store(int64(n))
}

// Concurrency 当前配置的并发数（worker 数量与派发目标，实际在途还受瞬时上限约束）。
func (c *Crawler) Concurrency() int { return int(c.concLimit.Load()) }

// SetInflightCap 运行时调整瞬时并发上限（在途请求数）。<=0 回到默认 64。
func (c *Crawler) SetInflightCap(n int) {
	if n <= 0 {
		n = 64
	}
	if n > 4096 {
		n = 4096
	}
	c.inflightCap.Store(int64(n))
}

// InflightCap 当前瞬时并发上限。
func (c *Crawler) InflightCap() int { return int(c.inflightCap.Load()) }

// InflightNow 当前在途请求数（监控用）。
func (c *Crawler) InflightNow() int64 { return c.inflight.Load() }

// limit 实际生效的并发：worker 数与瞬时上限取小。
// 后台把 concurrency 调大不会突破 max_inflight，这是硬闸门。
func (c *Crawler) limit() int {
	conc := int(c.concLimit.Load())
	if capN := int(c.inflightCap.Load()); capN > 0 && capN < conc {
		return capN
	}
	return conc
}

// SetProxies 运行时替换代理池（代理组切换后热生效）。
func (c *Crawler) SetProxies(list []string) { c.fetcher.SetProxies(list) }

// SetQueueCap 热更新瞬时待抓上限（<=0 用默认值）。
func (c *Crawler) SetQueueCap(n int) { c.frontier.SetMaxPending(n) }

// SetUA 热更新 UA 策略（enabled=false 时强制回到可识别的 QueryzaBot 标识）。
func (c *Crawler) SetUA(enabled bool, pool []string) { c.fetcher.SetUA(enabled, pool) }

// uaPool 汇总自定义 UA：user_agents 列表 + 兼容旧配置的 user_agent 单值。
func uaPool(cfg *config.Config) []string {
	pool := append([]string{}, cfg.Crawler.UserAgents...)
	if ua := strings.TrimSpace(cfg.Crawler.UserAgent); ua != "" {
		pool = append(pool, ua)
	}
	return pool
}

// ProxyCount 当前代理池大小。
func (c *Crawler) ProxyCount() int { return c.fetcher.ProxyCount() }

// SetPerDomainIntervalMS 运行时调整同域请求间隔。
func (c *Crawler) SetPerDomainIntervalMS(ms int) { c.fetcher.SetPerDomainIntervalMS(ms) }

// SetAllowHTTP 运行时切换 HTTP 站点抓取开关。
func (c *Crawler) SetAllowHTTP(v bool) { c.fetcher.SetAllowHTTP(v) }

// SetAllowExpiredCert 运行时切换「允许证书过期站点」开关。
func (c *Crawler) SetAllowExpiredCert(v bool) { c.fetcher.SetAllowExpiredCert(v) }

type seedDef struct {
	URL      string  `json:"url"`
	Name     string  `json:"name"`
	Category string  `json:"category"`
	Weight   float64 `json:"weight"`
	Depth    int     `json:"depth"`
	Enabled  *bool   `json:"enabled"`
}

// LoadSeeds 导入基本索引表（种子站点），并把启用的种子入队。
func (c *Crawler) LoadSeeds(ctx context.Context) (int, error) {
	path := c.cfg.Crawler.SeedFile
	if path == "" {
		path = "seeds/seeds.json"
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("读取种子文件失败: %w", err)
	}
	var seeds []seedDef
	if err := json.Unmarshal(b, &seeds); err != nil {
		return 0, fmt.Errorf("解析种子文件失败: %w", err)
	}
	added := 0
	var tasks []Task
	for _, s := range seeds {
		host := hostOf(s.URL)
		if host == "" {
			continue
		}
		enabled := true
		if s.Enabled != nil {
			enabled = *s.Enabled
		}
		if s.Weight <= 0 {
			s.Weight = 1
		}
		if s.Depth <= 0 {
			s.Depth = c.cfg.Crawler.MaxDepth
		}
		res, err := c.db.ExecContext(ctx, `INSERT IGNORE INTO seeds(url,url_hash,domain,name,category,weight,enabled,depth)
			VALUES(?,?,?,?,?,?,?,?)`, s.URL, URLHash(s.URL), host, s.Name, s.Category, s.Weight, enabled, s.Depth)
		if err != nil {
			continue
		}
		// 只对本次新插入的种子入队：已存在的种子不再重复排队，
		// 否则每次启动/补种都会把整个种子表重新抓一遍。
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		added++
		if enabled && c.domainAllowed(host) {
			tasks = append(tasks, Task{
				URL: s.URL, URLHash: URLHash(s.URL), Domain: host,
				Depth: 0, Priority: int(s.Weight * 100),
			})
		}
	}
	_, _ = c.frontier.Enqueue(ctx, c.prepareTasks(tasks))
	return added, nil
}

// registerDiscovered 把抓取中发现的域名登记进「发现域名池」（异步、幂等、去重），
// 并立即上报主节点完成分配（建立副本/分片归属），让新站点马上进入抓取体系。
func (c *Crawler) registerDiscovered(_ context.Context, domain, source string) {
	if domain == "" {
		return
	}
	c.dMu.Lock()
	if _, ok := c.knownDomains[domain]; ok {
		c.dMu.Unlock()
		return
	}
	c.knownDomains[domain] = struct{}{}
	c.dMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.db.UpsertDiscoveredDomain(ctx, domain, source, c.nodeID); err != nil {
			// 写失败就放开，下一轮再补登
			c.dMu.Lock()
			delete(c.knownDomains, domain)
			c.dMu.Unlock()
			return
		}
		// 站点发现后上报分配：主节点据此为本域名建立主副本/分片归属。
		// 单机模式下 AssignDomain 返回本节点，无额外副作用。
		if c.owner != nil {
			c.owner.AssignDomain(domain)
		}
	}()
}

// LoadDiscovered 从发现域名池补种：把池里尚未抓完的域名重新纳入抓取。
// 入口用站点根地址兜底，同时异步扫 sitemap 找真正的内容页。
func (c *Crawler) LoadDiscovered(ctx context.Context) int {
	domains, err := c.db.PendingDiscoveredDomains(ctx, 3000)
	if err != nil || len(domains) == 0 {
		return 0
	}
	urls := make([]string, 0, len(domains))
	hosts := make([]string, 0, len(domains))
	for _, d := range domains {
		if !c.domainAllowed(d) {
			continue
		}
		urls = append(urls, "https://"+d+"/")
		hosts = append(hosts, d)
	}
	if len(urls) == 0 {
		return 0
	}
	n, _ := c.EnqueueURLs(ctx, urls, 0, 0)
	if len(hosts) > 0 {
		c.StartSitemapScan(hosts)
	}
	return n
}

// isSeedDomain 判断域名是否在种子表里（复用 domainWeight 的 60s 缓存）。
func (c *Crawler) isSeedDomain(ctx context.Context, domain string) bool {
	c.wMu.RLock()
	fresh := c.wMap != nil && time.Since(c.wAt) < 60*time.Second
	c.wMu.RUnlock()
	if !fresh {
		c.domainWeight(ctx, domain) // 触发刷新
	}
	c.wMu.RLock()
	defer c.wMu.RUnlock()
	_, ok := c.wMap[domain]
	return ok
}

// discoverBudgetLeft 非种子域名的入队预算：超过 discover_max_pages_per_domain
// 就不再为该域名入队新链接（已入队的仍会抓完）。
func (c *Crawler) discoverBudgetLeft(ctx context.Context, domain string) bool {
	max := c.cfg.Crawler.DiscoverMaxPagesPerDomain
	if max <= 0 {
		return true
	}
	if c.isSeedDomain(ctx, domain) {
		return true
	}
	c.dMu.Lock()
	defer c.dMu.Unlock()
	if c.discoveredPages == nil {
		c.discoveredPages = map[string]int{}
	}
	n := c.discoveredPages[domain]
	if n >= max {
		return false
	}
	c.discoveredPages[domain] = n + 1
	return true
}

func (c *Crawler) domainAllowed(host string) bool {
	if host == "" {
		return false
	}
	for _, b := range c.cfg.Crawler.BlockDomains {
		if host == b || strings.HasSuffix(host, "."+b) {
			return false
		}
	}
	// allow_domains 非空时作为白名单（两种模式均生效）；为空则不限制
	if len(c.cfg.Crawler.AllowDomains) > 0 {
		for _, a := range c.cfg.Crawler.AllowDomains {
			if host == a || strings.HasSuffix(host, "."+a) {
				return true
			}
		}
		return false
	}
	return true
}

type indexJob struct {
	doc    *store.Document
	tokens []string
}

// Run 以流水线方式抓取：调度器按域名时隙派发，抓取 worker 只管取页面，
// 索引写入交给独立 worker，互不阻塞。
func (c *Crawler) Run(ctx context.Context) {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return
	}
	c.running = true
	c.round = 1
	c.roundStart = c.stat.fetched
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = false
		c.mu.Unlock()
	}()

	c.frontier.ResetStuck(ctx, 5*time.Minute)

	// 启动后先扫一遍 sitemap：种子往往只有首页，靠链接扩散会漏掉深层文章
	if c.cfg.Crawler.Sitemap {
		go func() {
			sleepCtx(ctx, 3*time.Second)
			if ctx.Err() == nil {
				c.StartSitemapScan(nil)
			}
		}()
	}

	// 动态 worker 池：初始按当前并发数起 worker，运行中调大并发会即时扩容（不限上限）。
	work := make(chan Task, 4096)
	idxCh := make(chan indexJob, 2048)
	var fetchWG sync.WaitGroup

	c.workerMu.Lock()
	c.work, c.idxCh, c.fetchWG = work, idxCh, &fetchWG
	c.workerN = 0
	c.workerMu.Unlock()
	c.spawnWorkers(ctx, c.limit())

	// 索引写库与抓取解耦：抓取不再等事务提交，索引也可批量攒批
	var idxWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		idxWG.Add(1)
		go func() {
			defer idxWG.Done()
			for j := range idxCh {
				c.writeIndex(j)
			}
		}()
	}

	c.dispatch(ctx, work)

	close(work)
	fetchWG.Wait()
	close(idxCh)
	idxWG.Wait()

	c.workerMu.Lock()
	c.work, c.idxCh, c.fetchWG = nil, nil, nil
	c.workerN = 0
	c.workerMu.Unlock()
}

// spawnWorkers 把 worker 数扩到 n（只增不减）。运行时调大并发即靠它即时扩容，
// 因此并发数不再受固定池大小限制。
func (c *Crawler) spawnWorkers(ctx context.Context, n int) {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	if n > c.limit() {
		n = c.limit()
	}
	if c.work == nil || c.fetchWG == nil || n <= c.workerN {
		return
	}
	work, idxCh, wg := c.work, c.idxCh, c.fetchWG
	for i := c.workerN; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range work {
				c.process(ctx, t, idxCh)
				c.inflight.Add(-1)
			}
		}()
	}
	c.workerN = n
}

func (c *Crawler) workerCount() int {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	return c.workerN
}

// dispatch 只把「该域名此刻允许发起请求」的任务放进 work，
// 否则留在内存里等下一轮，worker 不会卡在 sleep 上白占并发。
func (c *Crawler) dispatch(ctx context.Context, out chan<- Task) {
	// 按域名分桶：队列里同一站点的链接往往成百上千连在一起，
	// 若按顺序派发会被单个域名的间隔限制卡死（曾经只有 5 页/秒）。
	buckets := map[string][]Task{}
	lastDomains := time.Time{}
	lastLog := time.Now()
	for {
		if ctx.Err() != nil {
			return
		}
		// 并发调大后即时扩容 worker 池，并随并发数放大在途缓冲，避免高并发下 worker 空转。
		conc := c.limit()
		if conc > c.workerCount() {
			c.spawnWorkers(ctx, conc)
		}
		poolMax := conc * 2
		if poolMax < 1024 {
			poolMax = 1024
		}
		lowWater := conc
		if lowWater < 256 {
			lowWater = 256
		}
		// 新入队的域名先落副本分配，否则不会出现在本节点的可领取白名单里
		if c.owner != nil {
			for _, d := range c.frontier.DrainNewDomains() {
				c.owner.AssignDomain(d)
			}
			if time.Since(lastDomains) > 5*time.Second {
				c.frontier.SetDomains(c.owner.OwnedDomains())
				lastDomains = time.Now()
			}
		}

		limit := int64(conc)
		sent := 0
		for dom, list := range buckets {
			if c.inflight.Load() >= limit {
				break
			}
			if len(list) == 0 {
				delete(buckets, dom)
				continue
			}
			if !c.fetcher.TakeSlot(dom) {
				continue
			}
			select {
			case out <- list[0]:
				c.inflight.Add(1)
				sent++
				buckets[dom] = list[1:]
			case <-ctx.Done():
				return
			}
		}

		total := 0
		for _, l := range buckets {
			total += len(l)
		}
		if total < lowWater && !c.overLimit() {
			n := poolMax - total
			if n > conc {
				n = conc
			}
			if n < 64 {
				n = 64
			}
			if tasks, err := c.frontier.Lease(ctx, n); err == nil && len(tasks) > 0 {
				for _, t := range tasks {
					buckets[t.Domain] = append(buckets[t.Domain], t)
				}
			}
		}

		if debugDispatch && time.Since(lastLog) > time.Second {
			lastLog = time.Now()
			log.Printf("[dispatch] sent=%d buckets=%d total=%d inflight=%d limit=%d", sent, len(buckets), total, c.inflight.Load(), limit)
		}

		switch {
		case sent > 0:
			// 有进展，立即继续
		case total == 0 && c.inflight.Load() == 0:
			// 队列耗尽且没有在途任务：常驻模式自动开下一轮
			c.nextRound(ctx)
			sleepCtx(ctx, 2*time.Second)
		case total == 0:
			sleepCtx(ctx, 250*time.Millisecond)
		default:
			// 全在等各域名时隙，短暂等待后重试
			sleepCtx(ctx, 15*time.Millisecond)
		}
	}
}

// 轮间冷却与各续轮动作的节流间隔。
const (
	roundCooldown  = 30 * time.Second // 单轮抓满后的冷却时间
	seedRetryEvery = 20 * time.Second // 补种最小间隔
	sitemapEvery   = 10 * time.Minute // sitemap 重扫最小间隔
	idleLogEvery   = 5 * time.Minute  // 队列空置日志间隔
)

// nextRound 在队列耗尽后准备下一轮：补种、按需重扫 sitemap、重置轮计数。
// 种子页已抓过不会重复入队（url_hash 唯一键），这里补的是配置里新增的种子
// 与 sitemap 里新出现的文章页，保证抓取可持续发现新内容而不是抓完即止。
func (c *Crawler) nextRound(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := time.Now()

	c.mu.Lock()
	round := c.round
	over := c.maxPages.Load() > 0 && c.stat.fetched-c.roundStart >= c.maxPages.Load()
	needSeed := now.Sub(c.lastSeedAt) >= seedRetryEvery
	needSitemap := now.Sub(c.lastSitemapAt) >= sitemapEvery
	if needSeed {
		c.lastSeedAt = now
	}
	if needSitemap {
		c.lastSitemapAt = now
	}
	logIdle := now.Sub(c.lastIdleLog) >= idleLogEvery
	if logIdle {
		c.lastIdleLog = now
	}
	c.mu.Unlock()

	if logIdle {
		log.Printf("[crawl] 第 %d 轮队列耗尽，等待新内容（已抓 %d 篇）", round, func() int64 {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.stat.fetched
		}())
	}

	// 单轮抓满：冷却后再开新一轮，避免对同一批站点连续施压
	if over {
		log.Printf("[crawl] 第 %d 轮达到单轮上限 %d 篇，%s 后开新一轮", round, c.maxPages.Load(), roundCooldown)
		sleepCtx(ctx, roundCooldown)
		if ctx.Err() != nil {
			return
		}
	}

	// 卡在 fetching 的任务（上次进程中断遗留）复位回队列
	c.frontier.ResetStuck(ctx, 5*time.Minute)

	if needSeed {
		if n, err := c.LoadSeeds(ctx); err != nil {
			log.Printf("[crawl] 补种失败: %v", err)
		} else if n > 0 {
			log.Printf("[crawl] 补种入队 %d 条", n)
		}
	}
	if needSitemap {
		// StartSitemapScan 自带防重入；sm.loaded 保证只查一次库，重扫只发现新 URL
		c.StartSitemapScan(nil)
	}

	c.mu.Lock()
	c.round++
	c.roundStart = c.stat.fetched
	c.mu.Unlock()
}

var debugDispatch = os.Getenv("QZ_DEBUG_DISPATCH") != ""

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// overLimit 判断本轮抓取量是否达到上限。
// maxPagesPerRun 是「每轮」上限：常驻模式下达到后冷却片刻即开新一轮，
// 而不是停在那里等人手动重启。
func (c *Crawler) overLimit() bool {
	max := c.maxPages.Load()
	if max <= 0 {
		return false
	}
	c.mu.Lock()
	n := c.stat.fetched - c.roundStart
	c.mu.Unlock()
	return n >= max
}

func (c *Crawler) process(ctx context.Context, t Task, idxCh chan<- indexJob) {
	if !c.domainAllowed(t.Domain) {
		c.frontier.Done(ctx, t.ID)
		return
	}
	// 多节点下按「域名+分片」归属：非本节点分片不重复抓取同一份数据
	if !c.ownsRoute(t.Domain, t.Shard) {
		c.frontier.Release(ctx, t.ID)
		return
	}
	res := c.fetcher.FetchScheduled(ctx, t.URL)

	// 先解析，日志里带上命中的清洗规则，便于观察规则库效果
	var page *Page
	ruleID := ""
	okBody := res.Err == nil && res.Status >= 200 && res.Status < 400 &&
		(res.ContentType == "" || strings.Contains(strings.ToLower(res.ContentType), "html"))
	if okBody {
		page = Parse(t.URL, res.Body)
		ruleID = page.Rule
	}
	c.logFetch(ctx, t, res, ruleID)

	c.mu.Lock()
	c.stat.fetched++
	c.stat.lastAt = time.Now()
	c.mu.Unlock()

	if res.Err != nil || res.Status < 200 || res.Status >= 400 {
		c.mu.Lock()
		c.stat.failed++
		if res.Err != nil {
			c.stat.lastErr = res.Err.Error()
		} else {
			c.stat.lastErr = fmt.Sprintf("HTTP %d", res.Status)
		}
		c.mu.Unlock()
		c.frontier.Fail(ctx, t.ID, 0)
		return
	}
	if page == nil {
		c.frontier.Done(ctx, t.ID)
		return
	}

	// 链接扩散先做：列表页 / 导航页同样承载链接，必须参与扩散（全网收）。
	// 仅 meta robots 的 nofollow 会阻止链接扩散。
	if !page.NoFollow && c.cfg.Crawler.Mode == "full" && t.Depth < c.cfg.Crawler.MaxDepth {
		tasks := make([]Task, 0, len(page.Links))
		seedsDepth := t.Depth + 1
		for _, link := range page.Links {
			h := hostOf(link)
			if !c.domainAllowed(h) {
				continue
			}
			depth := seedsDepth
			if h != t.Domain {
				// 站外链接：已是新域名首见时重置 depth 当新种子对待（否则外站
				// 链接到达时 depth 早已耗尽，只能抓单页，域名自发现形同虚设），
				// 同时受每域名入队预算约束，防止扩散到低质站点后失控。
				if !c.discoverBudgetLeft(ctx, h) {
					continue
				}
				if !c.isSeedDomain(ctx, h) {
					depth = 0
					// 新发现的域名沉淀进发现域名池，重启后从这里继续
					c.registerDiscovered(ctx, h, t.Domain)
				}
			}
			tasks = append(tasks, Task{URL: link, URLHash: URLHash(link), Domain: h, Depth: depth, Priority: 10})
		}
		if n, _ := c.frontier.Enqueue(ctx, c.prepareTasks(tasks)); n > 0 {
			c.mu.Lock()
			c.stat.discovered += int64(n)
			c.mu.Unlock()
		}
	}
	c.frontier.Done(ctx, t.ID)

	// 收录判定：只排除 meta robots 明确禁止(noindex) 与内容过空的页面。
	// 列表页 / 导航页不再丢弃——非文章页面同样收录（全网收）。
	if page.NoIndex {
		c.bumpSkip()
		return
	}
	if len(page.Text) < 20 {
		c.bumpSkip()
		return
	}

	ch := sha256.Sum256([]byte(page.Text))
	contentHash := hex.EncodeToString(ch[:])

	tokens := algo.Tokenize(page.Title + " " + page.Text)

	// 精确内容去重：内存集合挡住绝大多数重复页，未命中再落库核对
	if c.alreadySeen(ctx, contentHash) {
		c.mu.Lock()
		c.stat.duplicated++
		c.mu.Unlock()
		return
	}

	storedText, contentKind := c.storableText(page)

	doc := &store.Document{
		URL:           t.URL,
		URLHash:       t.URLHash,
		Domain:        t.Domain,
		Shard:         t.Shard,
		Title:         page.Title,
		Content:       storedText,
		ContentKind:   contentKind,
		ContentLen:    len(tokens),
		HTTPStatus:    res.Status,
		FetchedAt:     time.Now(),
		ContentHash:   contentHash,
		SimHash:       simhash64(tokens),
		SiteWeight:    c.domainWeight(ctx, t.Domain),
		DynamicWeight: 1,
		IsHot:         false,
		IndexStatus:   0,
		CreatedAt:     time.Now(),
	}

	select {
	case idxCh <- indexJob{doc: doc, tokens: tokens}:
	case <-ctx.Done():
	}
}

func (c *Crawler) bumpSkip() {
	c.mu.Lock()
	c.stat.skipped++
	c.mu.Unlock()
}

func (c *Crawler) writeIndex(j indexJob) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := c.indexer.IndexDocument(ctx, j.doc, j.tokens); err != nil {
		c.mu.Lock()
		c.stat.failed++
		c.stat.lastErr = err.Error()
		c.mu.Unlock()
		return
	}
	c.mu.Lock()
	c.stat.indexed++
	c.mu.Unlock()
}

// storableText 决定正文怎么落库，返回 (入库文本, 类型标签)。
//
// 默认 auto 的顺序是「先问站点、再自己裁」：
//  1. 页面里声明了 meta 摘要（description / og:description…）→ 直接用站点给的那段。
//     这是站点自己发布、希望被引用的内容，最合规，也通常比机器截取更像人写的摘要。
//  2. 没声明 → 降级存正文前缀（默认 480 字），库里没有全文。
//
// store_mode: snippet 跳过第 1 步，一律裁前缀；store_mode: full 存全文，
// 但必须先 full_text_ack: true（配置层已把它降级成 auto，这里拿到的不会是未确认的 full）。
//
// 注意：倒排仍按整页分词建立（postings 只有 term/doc_id/tf，不存原文），
// 所以召回不受影响，但库里确实没有全文——读者只能看摘要并回源。
func (c *Crawler) storableText(page *Page) (string, string) {
	switch c.cfg.Crawler.StoreModeResolved() {
	case "full":
		return page.Text, "full"
	case "snippet":
		return c.snippetOf(page.Text), "snippet"
	default:
		if s := strings.TrimSpace(page.Summary); s != "" {
			from := page.SummaryFrom
			if from == "" {
				from = "meta"
			}
			return s, "meta:" + from
		}
		return c.snippetOf(page.Text), "snippet"
	}
}

// snippetOf 取正文前 N 字（默认 480）。
func (c *Crawler) snippetOf(text string) string {
	n := c.cfg.Crawler.SnippetOnlyLen
	if n <= 0 {
		n = 480
	}
	rs := []rune(text)
	if len(rs) <= n {
		return text
	}
	return string(rs[:n])
}

// alreadySeen 判断内容是否已入库；内存命中直接返回，未命中查库并回填。
func (c *Crawler) alreadySeen(ctx context.Context, hash string) bool {
	c.dMu.Lock()
	if _, ok := c.seen[hash]; ok {
		c.dMu.Unlock()
		return true
	}
	c.dMu.Unlock()

	var id int64
	err := c.db.QueryRowContext(ctx, `SELECT id FROM documents WHERE content_hash=? LIMIT 1`, hash).Scan(&id)
	if err == nil && id > 0 {
		c.rememberHash(hash)
		return true
	}
	return false
}

func (c *Crawler) rememberHash(hash string) {
	c.dMu.Lock()
	if c.seen == nil {
		c.seen = make(map[string]struct{}, 1024)
	}
	if len(c.seen) > 500000 {
		// 简单裁剪：超限后清空，重复内容由数据库唯一键兜底
		c.seen = make(map[string]struct{}, 1024)
	}
	c.seen[hash] = struct{}{}
	c.dMu.Unlock()
}

func (c *Crawler) domainWeight(ctx context.Context, domain string) float64 {
	c.wMu.RLock()
	if c.wMap != nil && time.Since(c.wAt) < 60*time.Second {
		w := c.wMap[domain]
		c.wMu.RUnlock()
		if w <= 0 {
			w = 1
		}
		return w
	}
	c.wMu.RUnlock()

	c.wMu.Lock()
	defer c.wMu.Unlock()
	if c.wMap != nil && time.Since(c.wAt) < 60*time.Second {
		if w := c.wMap[domain]; w > 0 {
			return w
		}
		return 1
	}
	next := map[string]float64{}
	rows, err := c.db.QueryContext(ctx, `SELECT domain, MAX(weight) FROM seeds GROUP BY domain`)
	if err == nil {
		for rows.Next() {
			var d string
			var w float64
			if rows.Scan(&d, &w) == nil && w > 0 {
				next[d] = w
			}
		}
		rows.Close()
	}
	c.wMap, c.wAt = next, time.Now()
	if w := next[domain]; w > 0 {
		return w
	}
	return 1.0
}

func (c *Crawler) logFetch(ctx context.Context, t Task, res *FetchResult, ruleID string) {
	errStr := ""
	if res.Err != nil {
		errStr = res.Err.Error()
	}
	if len(errStr) > 500 {
		errStr = errStr[:500]
	}
	c.writer.log(logRec{
		url: t.URL, domain: t.Domain, status: statusOf(res), httpCode: res.Status,
		bytes: len(res.Body), errStr: errStr, durMS: res.DurationMS, nodeID: c.nodeID, ruleID: ruleID,
	})
}

func statusOf(res *FetchResult) string {
	if res.Err != nil {
		return "error"
	}
	if res.Status >= 200 && res.Status < 400 {
		return "ok"
	}
	return "http_error"
}

func (c *Crawler) Stats() map[string]interface{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]interface{}{
		"running":     c.running,
		"fetched":     c.stat.fetched,
		"indexed":     c.stat.indexed,
		"failed":      c.stat.failed,
		"discovered":  c.stat.discovered,
		"skipped":     c.stat.skipped,
		"duplicated":  c.stat.duplicated,
		"inflight":    c.inflight.Load(),
		"concurrency": c.concLimit.Load(),
		"last_error":  c.stat.lastErr,
		"last_at":     c.stat.lastAt,
		"mode":        c.cfg.Crawler.Mode,
		"round":       c.round,
		"round_done":  c.stat.fetched - c.roundStart, // 本轮已抓
		"round_max":   c.maxPages.Load(),             // 每轮上限
		// 队列水位：pending 是瞬时积压，queue_max 是闸门；到顶就不再入队
		"queue_pending":     c.frontier.cachedPending(),
		"queue_max_pending": c.frontier.MaxPending(),
		// 入库策略：auto（meta 摘要优先）/ snippet / full（需确认条款）
		"store_mode": c.cfg.Crawler.StoreModeResolved(),
	}
}

func (c *Crawler) EnqueueURLs(ctx context.Context, urls []string, depth, priority int) (int, error) {
	var tasks []Task
	for _, u := range urls {
		h := hostOf(u)
		if h == "" || !c.domainAllowed(h) {
			continue
		}
		tasks = append(tasks, Task{URL: u, URLHash: URLHash(u), Domain: h, Depth: depth, Priority: priority})
	}
	return c.frontier.Enqueue(ctx, c.prepareTasks(tasks))
}

func (c *Crawler) Frontier() *Frontier { return c.frontier }

// SetOwnership 设置域名归属判断；为空表示单机模式，全部由本节点处理。
func (c *Crawler) SetOwnership(o Ownership) { c.owner = o }

// prepareTasks 给任务标上分片，并丢弃不属于本节点的分片。
// 不做这一步的话，每个节点都会把所有域名领一遍再释放，
// 队列里几万个任务反复空转，看起来就是「另一个节点完全不干活」。
func (c *Crawler) prepareTasks(tasks []Task) []Task {
	if len(tasks) == 0 {
		return tasks
	}
	out := tasks[:0]
	for _, t := range tasks {
		if t.URLHash == "" {
			t.URLHash = URLHash(t.URL)
		}
		if c.owner != nil {
			shards := c.owner.ShardsOf(t.Domain)
			if shards > 1 {
				t.Shard = c.owner.ShardOf(t.Domain, t.URLHash)
			}
			if !c.owner.OwnRoute(t.Domain, t.Shard) {
				continue
			}
		}
		out = append(out, t)
	}
	return out
}

func (c *Crawler) ownsRoute(domain string, shard int) bool {
	if c.owner == nil {
		return true
	}
	return c.owner.OwnRoute(domain, shard)
}

func (c *Crawler) owns(domain string) bool {
	if c.owner == nil {
		return true
	}
	return c.owner.OwnDomain(domain)
}

func simhash64(tokens []string) int64 {
	var v [64]int
	for _, t := range tokens {
		x := fnv1a64(t)
		for i := 0; i < 64; i++ {
			if x&(1<<uint(i)) != 0 {
				v[i]++
			} else {
				v[i]--
			}
		}
	}
	var f uint64
	for i := 0; i < 64; i++ {
		if v[i] > 0 {
			f |= 1 << uint(i)
		}
	}
	return int64(f)
}

// fnv1a64 内联 FNV-1a，避免每个词项都分配一个 hash.Hash。
func fnv1a64(s string) uint64 {
	const (
		offset = 14695981039346656037
		prime  = 1099511628211
	)
	h := uint64(offset)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime
	}
	return h
}
