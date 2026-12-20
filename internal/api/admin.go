package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"queryza/internal/config"
	"queryza/internal/crawler"
	"queryza/internal/embedding"
	"queryza/internal/store"
)

func (s *Server) routeAdmin(w http.ResponseWriter, r *http.Request, sub string) {
	switch sub {
	case "overview":
		s.aOverview(w, r)
	case "nodes":
		s.aNodes(w, r)
	case "nodes/create":
		s.aNodeCreate(w, r)
	case "nodes/delete":
		s.aNodeDelete(w, r)
	case "nodes/reset":
		s.aNodeReset(w, r)
	case "nodes/weight":
		s.aNodeWeight(w, r)
	case "nodes/config":
		s.aNodeConfig(w, r)
	case "databases":
		s.aDatabases(w, r)
	case "backup":
		s.aBackup(w, r)
	case "rules":
		s.aRules(w, r)
	case "seeds":
		s.aSeeds(w, r)
	case "discovered":
		s.aDiscovered(w, r)
	case "crawl/stats":
		s.aCrawlStats(w, r)
	case "crawl/start":
		s.aCrawlStart(w, r)
	case "crawl/stop":
		s.aCrawlStop(w, r)
	case "crawl/enqueue":
		s.aCrawlEnqueue(w, r)
	case "crawl/sitemap":
		s.aCrawlSitemap(w, r)
	case "crawl/logs":
		s.aCrawlLogs(w, r)
	case "docs":
		s.aDocs(w, r)
	case "keys":
		s.aKeys(w, r)
	case "keys/toggle":
		s.aKeysToggle(w, r)
	case "keys/delete":
		s.aKeysDelete(w, r)
	case "config":
		s.aConfig(w, r)
	case "proxies":
		s.aProxies(w, r)
	case "assignments":
		s.aAssignments(w, r)
	case "assign/rebalance":
		s.aRebalance(w, r)
	case "assign/move":
		s.aAssignMove(w, r)
	case "shards":
		s.aShards(w, r)
	case "hot":
		s.aHot(w, r)
	case "suggest":
		s.aSuggest(w, r)
	case "search":
		s.aSearch(w, r)
	case "query-logs":
		s.aQueryLogs(w, r)
	case "embedding":
		s.aEmbedding(w, r)
	case "embedding/download":
		s.aEmbeddingDownload(w, r)
	case "embedding/backfill":
		s.aEmbeddingBackfill(w, r)
	default:
		writeErr(w, 404, "未知接口: "+sub)
	}
}

func (s *Server) aOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var docs, domains, todayFetched, todayQueries int64
	s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents`).Scan(&docs)
	s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT domain) FROM documents`).Scan(&domains)
	s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM crawl_logs WHERE created_at >= CURDATE()`).Scan(&todayFetched)
	s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM query_logs WHERE created_at >= CURDATE()`).Scan(&todayQueries)

	// 检索质量指标：今日查询、平均/慢查询耗时、零结果查询占比
	var avgLat, p95Lat, zeroHit int64
	s.db.QueryRowContext(ctx, `SELECT CAST(COALESCE(AVG(latency_ms),0) AS SIGNED) FROM query_logs
		WHERE created_at >= CURDATE()`).Scan(&avgLat)
	s.db.QueryRowContext(ctx, `SELECT CAST(COALESCE(MAX(latency_ms),0) AS SIGNED) FROM query_logs
		WHERE created_at >= CURDATE()`).Scan(&p95Lat)
	s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM query_logs WHERE created_at >= CURDATE() AND results=0`).Scan(&zeroHit)

	queue := s.crawler.Frontier().Stats(ctx)
	nodes := s.master.ListNodes()
	online := 0
	for _, n := range nodes {
		if n.Status == "online" {
			online++
		}
	}
	hot := s.hotQueries(ctx, 8)

	writeJSON(w, 200, map[string]interface{}{
		"docs":          docs,
		"domains":       domains,
		"queue":         queue,
		"nodes_total":   len(nodes),
		"nodes_online":  online,
		"today_fetched": todayFetched,
		"today_queries": todayQueries,
		"crawl":         s.crawler.Stats(),
		"crawl_running": s.crawlRunning(),
		"hot_queries":   hot,
		"role":          s.cfg.Cluster.Role,
		"node_id":       s.cfg.Cluster.NodeID,
		"uptime":        fmtDuration(time.Since(s.startAt)),
		"search_mode":   searchMode(s.cfg),
		"hot_cache":     s.hotCacheStats(),
		"query_avg_ms":  avgLat,
		"query_max_ms":  p95Lat,
		"query_zero":    zeroHit,
		"shards":        s.master.ShardPolicies(ctx),
	})
}

// hotCacheStats 本节点热门查询保活缓存的实时状态（被动加载，条数由配置决定）。
func (s *Server) hotCacheStats() map[string]interface{} {
	max := s.cfg.Limits.MaxHotCache
	if s.cache == nil {
		return map[string]interface{}{"count": 0, "max": max}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return map[string]interface{}{
		"count": s.cache.HotQueryCount(ctx, s.cfg.Cluster.NodeID),
		"max":   max,
	}
}

func searchMode(c *config.Config) string {
	if c.Search.Hybrid && c.Embedding.Enabled {
		return "hybrid"
	}
	return "keyword"
}

func (s *Server) aNodes(w http.ResponseWriter, r *http.Request) {
	// 每个节点承载的分片数：后台卡片上直接能看到分配是否均衡
	counts := map[string]int{}
	for _, a := range s.master.Assignments() {
		if a.Role == "primary" {
			counts[a.NodeID]++
		}
	}
	writeJSON(w, 200, map[string]interface{}{
		"nodes":          s.master.ListNodes(),
		"self_id":        s.cfg.Cluster.NodeID,
		"replica_factor": s.cfg.Cluster.ReplicaFactor,
		"require_auth":   s.cfg.Cluster.RequireAuth,
		"join_bases":     s.joinBases(),
		"primary_counts": counts,
	})
}

// aSuggest 搜索建议：按词项前缀补全，用于搜索框下拉。
func (s *Server) aSuggest(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{
		"items": s.suggest(r.Context(), r.URL.Query().Get("q")),
	})
}

// joinBases 节点加入时使用的主节点地址（优先用地址表首项）
func (s *Server) joinBases() []string {
	if len(s.cfg.Cluster.MasterAddrs) > 0 {
		return s.cfg.Cluster.MasterAddrs
	}
	if s.cfg.Cluster.AdvertiseAddr != "" {
		return []string{s.cfg.Cluster.AdvertiseAddr}
	}
	return nil
}

func (s *Server) aNodeCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NodeID string  `json:"node_id"`
		Name   string  `json:"name"`
		Addr   string  `json:"addr"`
		Role   string  `json:"role"`
		Weight float64 `json:"weight"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	// role 支持 node（抓取+检索）与 db（承载数据库，建表在本节点执行）
	switch body.Role {
	case "", "node", "db":
	default:
		writeErr(w, 400, "role 只支持 node 或 db")
		return
	}
	nodeID, token, err := s.master.CreateNode(body.NodeID, body.Name, body.Addr, body.Role, body.Weight)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	base := ""
	if b := s.joinBases(); len(b) > 0 {
		base = b[0]
	}
	role := body.Role
	if role == "" {
		role = "node"
	}
	cmd := fmt.Sprintf("./queryza -config configs/config.yaml -role %s -node-id %s -master %s -token %s",
		role, nodeID, base, token)
	writeJSON(w, 200, map[string]interface{}{
		"ok": true, "node_id": nodeID, "token": token, "command": cmd,
		"expires_in": 86400,
	})
}

func (s *Server) aNodeDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NodeID string `json:"node_id"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if err := s.master.DeleteNode(body.NodeID); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

func (s *Server) aNodeReset(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NodeID string `json:"node_id"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	token, err := s.master.ResetNodeSecret(body.NodeID)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	base := ""
	if b := s.joinBases(); len(b) > 0 {
		base = b[0]
	}
	writeJSON(w, 200, map[string]interface{}{
		"ok": true, "token": token,
		"command": fmt.Sprintf("./queryza -config configs/config.yaml -role node -node-id %s -master %s -token %s",
			body.NodeID, base, token),
	})
}

func (s *Server) aNodeWeight(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NodeID string  `json:"node_id"`
		Weight float64 `json:"weight"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if err := s.master.SetNodeWeight(body.NodeID, body.Weight); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

// inflightNow 当前在途抓取数；爬虫未初始化（纯检索节点）时为 0。
func (s *Server) inflightNow() int64 {
	if s.crawler == nil {
		return 0
	}
	return s.crawler.InflightNow()
}

// aNodeConfig 读取 / 保存单个节点的独立配置（并发、同域间隔、代理组、请求头等）。
func (s *Server) aNodeConfig(w http.ResponseWriter, r *http.Request) {
	nodeID := r.URL.Query().Get("node_id")
	if r.Method == http.MethodGet {
		ov := s.nodeOverrides()
		if nodeID == "" {
			writeJSON(w, 200, map[string]interface{}{"overrides": ov})
			return
		}
		writeJSON(w, 200, map[string]interface{}{
			"node_id":  nodeID,
			"override": ov[nodeID],
			"defaults": map[string]interface{}{
				"concurrency":            s.cfg.Crawler.Concurrency,
				"max_inflight":           s.cfg.Crawler.MaxInflightResolved(),
				"per_domain_interval_ms": s.cfg.Crawler.PerDomainIntervalMS,
				"max_pages_per_run":      s.cfg.Crawler.MaxPagesPerRun,
				"max_db_docs":            s.cfg.Limits.MaxDBDocsPerNode,
				"max_docs_per_node":      s.cfg.Limits.MaxDocsPerNode,
				"max_redis_docs":         s.cfg.Limits.MaxRedisDocs,
				"max_hot_cache":          s.cfg.Limits.MaxHotCache,
				"mode":                   s.cfg.Crawler.Mode,
				"proxy_group":            s.cfg.Crawler.ProxyGroup,
				"shard_docs":             s.cfg.Cluster.ShardDocsPerNode,
				"allow_http":             s.cfg.GlobalAllowHTTP(),
				"allow_expired_cert":     s.cfg.GlobalAllowExpiredCert(),
			},
			"hot_fields":         []string{"concurrency", "per_domain_interval_ms", "max_pages_per_run", "weight", "max_hot_cache", "max_docs_per_node", "embedding", "allow_http", "allow_expired_cert"},
			"self_id":            s.cfg.Cluster.NodeID,
			"models":             s.embeddingModels(),
			"quant_modes":        embedding.QuantModes,
			"embedding_global":   publicEmbedding(s.cfg.GlobalEmbedding()),
			"embedding_override": ov[nodeID].Embedding,
			"embedding_status":   s.embeddingStatusFor(nodeID),
		})
		return
	}

	var body struct {
		NodeID string `json:"node_id"`
		config.NodeOverride
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.NodeID == "" {
		writeErr(w, 400, "参数错误")
		return
	}
	all := s.nodeOverrides()
	all[body.NodeID] = body.NodeOverride
	b, _ := json.Marshal(all)
	if err := s.db.SetConfig("node_override", string(b)); err != nil {
		writeErr(w, 500, err.Error())
		return
	}

	// 本节点立即热生效；其它节点在 20 秒内的配置轮询中自动应用
	applied := false
	if body.NodeID == s.cfg.Cluster.NodeID {
		s.applyHotConfig(body.NodeOverride)
		applied = true
	}
	writeJSON(w, 200, map[string]interface{}{
		"ok": true, "applied_now": applied,
		"note": "并发、同域间隔、单次上限、权重、HTTP/证书抓取开关立即生效；模式/代理组/请求头在节点下一轮轮询后生效",
	})
}

func (s *Server) applyHotConfig(o config.NodeOverride) {
	if o.Concurrency != nil {
		s.crawler.SetConcurrency(*o.Concurrency)
	}
	if o.PerDomainIntervalMS != nil {
		s.crawler.SetPerDomainIntervalMS(*o.PerDomainIntervalMS)
	}
	if o.MaxPagesPerRun != nil {
		s.crawler.SetMaxPages(*o.MaxPagesPerRun)
	}
	if s.crawler != nil {
		allowHTTP := s.cfg.GlobalAllowHTTP()
		if o.AllowHTTP != nil {
			allowHTTP = *o.AllowHTTP
		}
		allowExpired := s.cfg.GlobalAllowExpiredCert()
		if o.AllowExpiredCert != nil {
			allowExpired = *o.AllowExpiredCert
		}
		s.crawler.SetAllowHTTP(allowHTTP)
		s.crawler.SetAllowExpiredCert(allowExpired)
	}
	if o.Weight != nil && *o.Weight > 0 {
		s.master.SetNodeWeight(s.cfg.Cluster.NodeID, *o.Weight)
	}
	// 向量配置热切换：切换 provider / 模型 / 线程都在后台完成
	emb := s.cfg.EmbeddingFor(o)
	s.cfg.Embedding = emb
	if s.indexer != nil && s.indexer.Embedder() != nil {
		s.indexer.Embedder().Reload(emb)
	}
}

func (s *Server) nodeOverrides() map[string]config.NodeOverride {
	out := map[string]config.NodeOverride{}
	raw := s.db.GetConfig("node_override", "")
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func (s *Server) aRules(w http.ResponseWriter, r *http.Request) {
	list := crawler.RuleList()
	writeJSON(w, 200, map[string]interface{}{"rules": list, "total": len(list)})
}

func (s *Server) aSeeds(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method == http.MethodGet {
		// 域名 → 主副本节点，用于后台按节点分组展示种子归属
		owner := map[string]string{}
		if orow, err := s.db.Query(`SELECT domain,node_id FROM domain_replicas WHERE role='primary'`); err == nil {
			for orow.Next() {
				var dom, nid string
				if orow.Scan(&dom, &nid) == nil {
					owner[dom] = nid
				}
			}
			orow.Close()
		}
		rows, err := s.db.QueryContext(ctx, `SELECT id,url,domain,name,category,weight,enabled,depth
			FROM seeds ORDER BY weight DESC, id ASC`)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		defer rows.Close()
		var out []store.Seed
		for rows.Next() {
			var sd store.Seed
			if rows.Scan(&sd.ID, &sd.URL, &sd.Domain, &sd.Name, &sd.Category, &sd.Weight, &sd.Enabled, &sd.Depth) == nil {
				if nid, ok := owner[sd.Domain]; ok {
					sd.NodeID = nid
				} else {
					sd.NodeID = s.cfg.Cluster.NodeID
				}
				out = append(out, sd)
			}
		}
		writeJSON(w, 200, map[string]interface{}{"seeds": out, "total": len(out)})
		return
	}
	var body struct {
		URL      string  `json:"url"`
		Name     string  `json:"name"`
		Category string  `json:"category"`
		Weight   float64 `json:"weight"`
		Depth    int     `json:"depth"`
		Enqueue  bool    `json:"enqueue"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.URL == "" {
		writeErr(w, 400, "参数错误")
		return
	}
	if body.Weight <= 0 {
		body.Weight = 1
	}
	if body.Depth <= 0 {
		body.Depth = s.cfg.Crawler.MaxDepth
	}
	host := hostOfURL(body.URL)
	_, err := s.db.ExecContext(ctx, `INSERT INTO seeds(url,url_hash,domain,name,category,weight,enabled,depth)
		VALUES(?,?,?,?,?,?,1,?) ON DUPLICATE KEY UPDATE name=VALUES(name),category=VALUES(category),weight=VALUES(weight)`,
		body.URL, hashOf(body.URL), host, body.Name, body.Category, body.Weight, body.Depth)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if body.Enqueue {
		s.crawler.EnqueueURLs(ctx, []string{body.URL}, 0, int(body.Weight*100))
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

// aDiscovered 发现域名池：抓取过程中自动登记的新站点，可供按节点查看。
func (s *Server) aDiscovered(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	list, err := s.db.ListDiscoveredDomains(r.Context(), nodeID, 500)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"domains": list, "total": len(list), "node_id": nodeID})
}

func (s *Server) aCrawlStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{
		"stats":   s.crawler.Stats(),
		"queue":   s.crawler.Frontier().Stats(r.Context()),
		"running": s.crawlRunning(),
	})
}

func (s *Server) aCrawlStart(w http.ResponseWriter, r *http.Request) {
	// 队列被清空后仍能一键恢复：种子表入库并补入队（幂等）
	if n, err := s.crawler.LoadSeeds(r.Context()); err == nil && n > 0 {
		_ = n
	}
	if err := s.startCrawl(r.Context()); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// 节点不带界面，抓取由主节点统一下发
	failed := s.master.BroadcastCrawl(r.Context(), "start")
	writeJSON(w, 200, map[string]interface{}{"ok": true, "running": true, "failed_nodes": failed})
}

func (s *Server) aCrawlStop(w http.ResponseWriter, r *http.Request) {
	s.stopCrawl()
	failed := s.master.BroadcastCrawl(r.Context(), "stop")
	writeJSON(w, 200, map[string]interface{}{"ok": true, "running": false, "failed_nodes": failed})
}

func (s *Server) aCrawlEnqueue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URLs     []string `json:"urls"`
		URL      string   `json:"url"`
		Depth    int      `json:"depth"`
		Priority int      `json:"priority"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	if body.URL != "" {
		body.URLs = append(body.URLs, body.URL)
	}
	n, err := s.crawler.EnqueueURLs(r.Context(), body.URLs, body.Depth, body.Priority)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "added": n})
}

func (s *Server) aCrawlLogs(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	limit := atoiDefault(r.URL.Query().Get("limit"), 120)
	// 日志只存在各节点本地；主节点按需远程拉取，不落副本。
	logs, err := s.master.NodeLogs(r.Context(), nodeID, limit)
	if err != nil {
		writeErr(w, 502, "读取节点日志失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"logs": logs, "node_id": nodeID, "total": len(logs)})
}

func (s *Server) aDocs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	nodeID := strings.TrimSpace(q.Get("node_id"))
	page := atoiDefault(q.Get("page"), 1)
	size := atoiDefault(q.Get("size"), 20)
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 200 {
		size = 20
	}
	shard := atoiDefault(q.Get("shard"), -1)
	dq := store.DocQuery{
		Page:   page,
		Size:   size,
		Q:      strings.TrimSpace(q.Get("q")),
		Domain: strings.TrimSpace(q.Get("domain")),
		Shard:  shard,
	}
	res, err := s.master.NodeDocs(r.Context(), nodeID, dq)
	if err != nil {
		writeErr(w, 502, "读取节点文档失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"node_id":     nodeID,
		"docs":        res.Docs,
		"total":       res.Total,
		"page":        page,
		"size":        size,
		"pages":       pagesOf(res.Total, size),
		"stats":       res.Stats,
		"top_domains": res.TopDomains,
	})
}

func pagesOf(total int64, size int) int {
	if size <= 0 || total <= 0 {
		return 0
	}
	return int((total + int64(size) - 1) / int64(size))
}

func (s *Server) aKeys(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method == http.MethodGet {
		list, _ := s.keys.List(ctx)
		writeJSON(w, 200, map[string]interface{}{"keys": list})
		return
	}
	var body struct {
		Name      string   `json:"name"`
		QPS       int      `json:"qps_limit"`
		Daily     int      `json:"daily_quota"`
		ResultMax int      `json:"result_max"`
		Scopes    []string `json:"scopes"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	raw, k, err := s.keys.Create(ctx, body.Name, body.QPS, body.Daily, body.ResultMax, body.Scopes)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "key": raw, "info": k})
}

func (s *Server) aKeysToggle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID      int64 `json:"id"`
		Enabled bool  `json:"enabled"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	s.keys.SetEnabled(r.Context(), body.ID, body.Enabled)
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

func (s *Server) aKeysDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID int64 `json:"id"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	s.keys.Delete(r.Context(), body.ID)
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

func (s *Server) aProxies(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		groups := s.cfg.Crawler.ProxyGroups
		if raw := s.db.GetConfig("proxy_groups", ""); raw != "" {
			var g map[string][]string
			if json.Unmarshal([]byte(raw), &g) == nil && len(g) > 0 {
				groups = g
			}
		}
		writeJSON(w, 200, map[string]interface{}{
			"groups":       groups,
			"proxies":      s.cfg.Crawler.Proxies,
			"active_group": s.cfg.Crawler.ProxyGroup,
			"enabled":      s.cfg.Crawler.ProxyEnabled,
			"effective":    s.effectiveProxies(),
			"note":         "代理池默认关闭；需显式设置 proxy_enabled=true 才会真正启用",
		})
		return
	}
	var body struct {
		Groups      map[string][]string `json:"groups"`
		Proxies     []string            `json:"proxies"`
		ActiveGroup *string             `json:"active_group"`
		Enabled     *bool               `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	if body.Enabled != nil {
		s.cfg.Crawler.ProxyEnabled = *body.Enabled
	}
	if body.Groups != nil {
		if b, err := json.Marshal(body.Groups); err == nil {
			s.db.SetConfig("proxy_groups", string(b))
		}
		s.cfg.Crawler.ProxyGroups = body.Groups
	}
	if body.Proxies != nil {
		s.cfg.Crawler.Proxies = body.Proxies
	}
	if body.ActiveGroup != nil {
		s.cfg.Crawler.ProxyGroup = *body.ActiveGroup
	}
	list := s.effectiveProxies()
	if s.crawler != nil {
		s.crawler.SetProxies(list)
	}
	resp := map[string]interface{}{
		"ok": true, "count": len(list), "active_group": s.cfg.Crawler.ProxyGroup,
		"enabled": s.cfg.Crawler.ProxyEnabled,
	}
	if !s.cfg.Crawler.ProxyEnabled {
		resp["note"] = "代理池未启用（proxy_enabled=false），代理列表已保存但不会用于抓取"
	}
	writeJSON(w, 200, resp)
}

// effectiveProxies 计算当前生效的代理列表：代理组 > 直连池。
// DB 里的 system_config.proxy_groups 优先于配置文件。
func (s *Server) effectiveProxies() []string {
	// 代理池总开关：默认关闭。配了列表也不生效，必须显式 proxy_enabled=true，
	// 让「用代理隐藏来源」从默认能力变成使用者的主动决策。
	if !s.cfg.Crawler.ProxyEnabled {
		return nil
	}
	if g := s.cfg.Crawler.ProxyGroup; g != "" {
		if raw := s.db.GetConfig("proxy_groups", ""); raw != "" {
			var groups map[string][]string
			if json.Unmarshal([]byte(raw), &groups) == nil {
				if list, ok := groups[g]; ok {
					return list
				}
			}
		}
		if list, ok := s.cfg.Crawler.ProxyGroups[g]; ok {
			return list
		}
	}
	return s.cfg.Crawler.Proxies
}

// clientUAPool 汇总自定义 UA（列表 + 兼容单值），仅在 ua_override 打开时被使用。
func clientUAPool(c *config.Config) []string {
	pool := append([]string{}, c.Crawler.UserAgents...)
	if ua := strings.TrimSpace(c.Crawler.UserAgent); ua != "" {
		pool = append(pool, ua)
	}
	return pool
}

func (s *Server) aConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, 200, s.configSnapshot())
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, 400, "读取参数失败")
		return
	}
	var rc config.RuntimeConfig
	if err := json.Unmarshal(raw, &rc); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	if rc.Embedding != nil {
		old := s.cfg.GlobalEmbedding()
		if rc.Embedding.APIKey == "" {
			rc.Embedding.APIKey = old.APIKey
		}
		// 共用配置只承载 OpenAI 兼容服务：本地模型目录、线程数、量化档位都是
		// 节点本地的，必须写在节点独立配置里，否则多节点会共用一份错误路径。
		rc.Embedding.Provider = "openai"
		rc.Embedding.Quantize = ""
		if rc.Embedding.ModelsDir == "" {
			rc.Embedding.ModelsDir = old.ModelsDir
		}
		if rc.Embedding.ModelsDir == "" {
			rc.Embedding.ModelsDir = "data/models"
		}
	}
	// 透传原始 JSON（仅补全 embedding 后回写）。若先反序列化再整体序列化，
	// 未提交的字段会被写成 0，字段级合并就失效了——曾导致后台调一个权重
	// 就把 BM25 的 k1/b 一起清零，搜索质量莫名其妙劣化。
	out := raw
	if rc.Embedding != nil {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) == nil && m != nil {
			if eb, err := json.Marshal(rc.Embedding); err == nil {
				m["embedding"] = eb
				if merged, err := json.Marshal(m); err == nil {
					out = merged
				}
			}
		}
	}
	// 全文模式必须显式确认：只写 store_mode: full 不给 full_text_ack，直接拒绝而不是
	// 悄悄降级——静默降级会让运营者以为自己开了全文，实际没开，反而更难排查。
	if rc.StoreMode != nil && strings.EqualFold(strings.TrimSpace(*rc.StoreMode), "full") {
		ack := s.cfg.Crawler.FullTextAck
		if rc.FullTextAck != nil {
			ack = *rc.FullTextAck
		}
		if !ack {
			writeErr(w, 400, "存全文等于在你的服务器上复制整篇作品，需要同时提交 full_text_ack: true 表示你自己确认过这件事（"+
				"见 USAGE-POLICY.md 的说明，那是作者立场，不是许可条件）；"+
				"否则请用默认的 auto（站点 meta 摘要优先）或 snippet（只存正文前缀）")
			return
		}
	}
	if err := s.cfg.ApplyRuntimeJSON(string(out)); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.db.SetConfig("runtime_config", s.cfg.RuntimeJSON())
	s.applyGlobalEmbedding()
	// 并发/代理池改动热生效，无需重启
	if s.crawler != nil {
		s.crawler.SetConcurrency(s.cfg.Crawler.Concurrency)
		s.crawler.SetInflightCap(s.cfg.Crawler.MaxInflightResolved())
		s.crawler.SetProxies(s.effectiveProxies())
		s.crawler.SetUA(s.cfg.Crawler.UAOverride, clientUAPool(s.cfg))
		s.crawler.SetQueueCap(s.cfg.Crawler.QueueCap())
		// 本节点若设置了独立覆盖，全局开关改动不应越权覆盖它
		allowHTTP := s.cfg.GlobalAllowHTTP()
		allowExpired := s.cfg.GlobalAllowExpiredCert()
		if o, ok := s.nodeOverrides()[s.cfg.Cluster.NodeID]; ok {
			if o.AllowHTTP != nil {
				allowHTTP = *o.AllowHTTP
			}
			if o.AllowExpiredCert != nil {
				allowExpired = *o.AllowExpiredCert
			}
		}
		s.crawler.SetAllowHTTP(allowHTTP)
		s.crawler.SetAllowExpiredCert(allowExpired)
	}
	// 搜索权重同样热生效：检索器改持配置指针 + 版本化缓存键，
	// 权重一改旧缓存立即失效，不用等重启或缓存过期。
	if s.searcher != nil {
		s.searcher.SetConfig(s.cfg.Search)
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "note": "已保存；搜索权重等部分配置在重启后完全生效"})
}

// applyGlobalEmbedding 全局向量配置保存后：没有节点独立配置的节点立即热切换。
func (s *Server) applyGlobalEmbedding() {
	o := s.nodeOverrides()[s.cfg.Cluster.NodeID]
	if o.Embedding != nil {
		return
	}
	emb := s.cfg.GlobalEmbedding()
	s.cfg.Embedding = emb
	if s.indexer != nil && s.indexer.Embedder() != nil {
		s.indexer.Embedder().Reload(emb)
	}
}

func publicEmbedding(e config.EmbeddingConfig) map[string]interface{} {
	return map[string]interface{}{
		"enabled": e.Enabled, "provider": e.Provider, "base_url": e.BaseURL,
		"model": e.Model, "dim": e.Dim, "threads": e.Threads,
		"models_dir": e.ModelsDir, "endpoint": e.Endpoint,
		"auto_download": e.AutoDownload, "auto_backfill": e.AutoBackfill,
		"batch_size": e.BatchSize, "timeout_sec": e.Timeout,
		"quantize":     e.Quantize,
		"truncate_dim": e.TruncateDim,
		"api_key_set":  e.APIKey != "",
	}
}

func (s *Server) embeddingStatusFor(nodeID string) embedding.Status {
	if nodeID == "" || nodeID == s.cfg.Cluster.NodeID || s.indexer == nil {
		if s.indexer == nil {
			return embedding.Status{State: "disabled"}
		}
		return s.indexer.Embedder().Status()
	}
	for _, n := range s.master.ListNodes() {
		if n.NodeID != nodeID || n.Config == "" {
			continue
		}
		var snap map[string]interface{}
		if json.Unmarshal([]byte(n.Config), &snap) != nil {
			continue
		}
		raw, ok := snap["embedding_status"]
		if !ok {
			continue
		}
		b, _ := json.Marshal(raw)
		var st embedding.Status
		if json.Unmarshal(b, &st) == nil {
			return st
		}
	}
	return embedding.Status{State: "unknown", Message: "节点尚未上报"}
}

func (s *Server) configSnapshot() map[string]interface{} {
	return map[string]interface{}{
		"search": s.cfg.Search,
		"limits": s.cfg.Limits,
		"crawler": map[string]interface{}{
			"mode": s.cfg.Crawler.Mode, "enabled": s.cfg.Crawler.Enabled,
			"proxy_group": s.cfg.Crawler.ProxyGroup, "default_headers": s.cfg.Crawler.DefaultHeaders,
			"seed_file": s.cfg.Crawler.SeedFile,
			// robots.txt 强制遵循，不再作为可配置项暴露
			"respect_robots":   true,
			"ua_override":      s.cfg.Crawler.UAOverride,
			"proxy_enabled":    s.cfg.Crawler.ProxyEnabled,
			"snippet_only":     s.cfg.Crawler.SnippetOnly,
			"snippet_only_len": s.cfg.Crawler.SnippetOnlyLen,
			// 正文入库策略：auto=站点 meta 摘要优先 / snippet=只存前缀 / full=存全文（需确认）
			"store_mode":        s.cfg.Crawler.StoreModeResolved(),
			"full_text_ack":     s.cfg.Crawler.FullTextAck,
			"queue_max_pending": s.cfg.Crawler.QueueCap(),
			// 自定义 UA 不像机器人时给前端一条明确提示
			"ua_warning": crawler.UAWarning(s.cfg.Crawler.UAOverride, clientUAPool(s.cfg)),
			"max_depth":  s.cfg.Crawler.MaxDepth, "concurrency": s.cfg.Crawler.Concurrency,
			// 瞬时并发上限与实际在途数：调并发后能立刻看出天花板有没有顶住
			"max_inflight": s.cfg.Crawler.MaxInflightResolved(), "inflight_now": s.inflightNow(),
			"max_pages_per_run": s.cfg.Crawler.MaxPagesPerRun,
			"allow_domains":     s.cfg.Crawler.AllowDomains, "block_domains": s.cfg.Crawler.BlockDomains,
			"sitemap":            s.cfg.Crawler.Sitemap,
			"allow_http":         s.cfg.GlobalAllowHTTP(),
			"allow_expired_cert": s.cfg.GlobalAllowExpiredCert(),
		},
		"embedding": publicEmbedding(s.cfg.GlobalEmbedding()),
		"cluster": map[string]interface{}{
			"role": s.cfg.Cluster.Role, "node_id": s.cfg.Cluster.NodeID, "node_name": s.cfg.Cluster.NodeName,
			"weight": s.cfg.Cluster.Weight, "fanout_mode": s.cfg.Cluster.FanoutMode,
		},
	}
}

func (s *Server) aAssignments(w http.ResponseWriter, r *http.Request) {
	list := s.master.Assignments()
	// 汇总每个节点承载的分片数，后台直接看是否均衡
	counts := map[string]int{}
	for _, a := range list {
		if a.Role == "primary" {
			counts[a.NodeID]++
		}
	}
	writeJSON(w, 200, map[string]interface{}{"assignments": list, "primary_counts": counts})
}

// aRebalance 按节点权重重算分配：权重越高，分到的域名分片越多。
func (s *Server) aRebalance(w http.ResponseWriter, r *http.Request) {
	moved := s.master.Rebalance()
	writeJSON(w, 200, map[string]interface{}{"ok": true, "moved": moved,
		"note": "已按权重把超载节点上的分片搬到低载节点"})
}

// aAssignMove 手动把某个 (域名, 分片) 的主副本指定到节点。
func (s *Server) aAssignMove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Domain string `json:"domain"`
		Shard  int    `json:"shard"`
		NodeID string `json:"node_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Domain == "" || body.NodeID == "" {
		writeErr(w, 400, "参数错误")
		return
	}
	if err := s.master.MoveRoute(body.Domain, body.Shard, body.NodeID); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true})
}

// aShards 分片策略：GET 列表，POST 调整某域名的分片数。
func (s *Server) aShards(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var body struct {
			Domain string `json:"domain"`
			Shards int    `json:"shards"`
			Auto   bool   `json:"auto"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, 400, "参数错误")
			return
		}
		if body.Auto {
			n := 0
			if body.Shards > 0 {
				n = s.master.EnsureAutoShards(body.Shards)
			} else {
				n = s.master.EnsureAutoShards(s.cfg.Cluster.ShardDocsPerNode)
			}
			writeJSON(w, 200, map[string]interface{}{"ok": true, "adjusted": n})
			return
		}
		if body.Domain == "" {
			writeErr(w, 400, "缺少 domain")
			return
		}
		if err := s.master.SetShards(body.Domain, body.Shards); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "domain": body.Domain, "shards": body.Shards})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"shards": s.master.ShardPolicies(r.Context())})
}

func (s *Server) aHot(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{"hot": s.hotQueries(r.Context(), 20)})
}

func (s *Server) hotQueries(ctx context.Context, n int) []map[string]interface{} {
	if s.cache == nil {
		return nil
	}
	key := "qz:hot:" + time.Now().Format("2006-01-02")
	res, err := s.cache.ZRevAll(ctx, key, n)
	if err != nil {
		return nil
	}
	out := make([]map[string]interface{}, 0, len(res))
	for _, z := range res {
		out = append(out, map[string]interface{}{"query": z.Member, "count": int64(z.Score)})
	}
	return out
}

func (s *Server) aSearch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query  string `json:"query"`
		TopK   int    `json:"top_k"`
		Size   int    `json:"size"`
		Page   int    `json:"page"`
		Offset int    `json:"offset"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	size := body.Size
	if size <= 0 {
		size = body.TopK
	}
	if size <= 0 {
		size = s.cfg.Search.TopK
	}
	if size > 100 {
		size = 100
	}
	page := body.Page
	if page < 1 {
		page = 1
	}
	offset := 0
	if body.Offset > 0 {
		// 显式指定 offset 时以它为准
		offset = body.Offset
		page = offset/size + 1
	} else {
		offset = (page - 1) * size
	}
	res, err := s.master.Search(r.Context(), body.Query, size, offset)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	res.Paginate(page, size)
	writeJSON(w, 200, res)
}

func (s *Server) aQueryLogs(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.QueryContext(r.Context(), `SELECT query,results,latency_ms,created_at
		FROM query_logs ORDER BY id DESC LIMIT 80`)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()
	var out []map[string]interface{}
	for rows.Next() {
		var q string
		var res, lat int
		var at time.Time
		if rows.Scan(&q, &res, &lat, &at) == nil {
			out = append(out, map[string]interface{}{"query": q, "results": res, "latency_ms": lat, "created_at": at.Format("01-02 15:04:05")})
		}
	}
	writeJSON(w, 200, map[string]interface{}{"logs": out})
}

func hostOfURL(u string) string {
	pu, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return strings.ToLower(pu.Hostname())
}

func hashOf(u string) string { return crawler.URLHash(u) }

// ---------- 向量模型 ----------

// vecStats 返回本节点 HNSW 索引状态。
func (s *Server) vecStats() map[string]interface{} {
	if s.indexer == nil || s.indexer.Vec() == nil {
		return map[string]interface{}{"state": "idle"}
	}
	return s.indexer.Vec().Stats()
}

// aEmbedding 返回内置模型、当前节点状态、所有节点上报的状态与补齐进度。
// embeddingModels 返回模型目录 + 本节点是否已下载，供后台页面与节点配置共用。
func (s *Server) embeddingModels() []map[string]interface{} {
	hub := embedding.NewHub(s.cfg.Embedding.ModelsDir, s.cfg.Embedding.Endpoint)
	out := make([]map[string]interface{}, 0, len(embedding.Catalog))
	for i := range embedding.Catalog {
		sp := &embedding.Catalog[i]
		out = append(out, map[string]interface{}{
			"spec": sp, "downloaded": hub.Local(sp), "dir": hub.ModelDir(sp),
		})
	}
	return out
}

func (s *Server) aEmbedding(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	total, embedded := s.indexer.EmbeddingStats(ctx)
	st := s.indexer.Embedder().Status()
	st.EmbeddedDocs = embedded
	s.indexer.Embedder().Manager().SetEmbeddedDocs(embedded)

	models := s.embeddingModels()
	nodes := make([]map[string]interface{}, 0, 8)
	for _, n := range s.master.ListNodes() {
		nodes = append(nodes, map[string]interface{}{
			"node_id": n.NodeID, "name": n.Name, "status": n.Status, "role": n.Role,
			"is_self":   n.NodeID == s.cfg.Cluster.NodeID,
			"embedding": s.embeddingStatusFor(n.NodeID),
		})
	}
	bfDone, bfTotal, bfRunning := s.indexer.BackfillProgress()
	writeJSON(w, 200, map[string]interface{}{
		"status": st, "models": models, "nodes": nodes,
		"global":     publicEmbedding(s.cfg.GlobalEmbedding()),
		"docs_total": total, "docs_embedded": embedded,
		"backfill": map[string]interface{}{"done": bfDone, "total": bfTotal, "running": bfRunning},
		"index":    s.vecStats(), "quant_modes": embedding.QuantModes,
		"self_id": s.cfg.Cluster.NodeID,
	})
}

// aEmbeddingDownload 触发某个内置模型的下载（仅本节点；远程节点靠配置生效后自行下载）。
func (s *Server) aEmbeddingDownload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model  string `json:"model"`
		NodeID string `json:"node_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model == "" {
		writeErr(w, 400, "参数错误")
		return
	}
	if embedding.ResolveModel(body.Model) == nil {
		writeErr(w, 400, "未知模型: "+body.Model)
		return
	}
	if body.NodeID != "" && body.NodeID != s.cfg.Cluster.NodeID {
		writeJSON(w, 200, map[string]interface{}{"ok": true, "queued": true,
			"note": "已提交到该节点；节点在下一轮配置轮询后自动下载"})
		return
	}
	mgr := s.indexer.Embedder().Manager()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if _, err := mgr.EnsureModel(ctx, body.Model); err != nil {
			return
		}
		cfg := mgr.Config()
		if cfg.Provider == "local" && cfg.Enabled {
			spec := embedding.ResolveModel(cfg.Model)
			if spec != nil && spec.ID == embedding.ResolveModel(body.Model).ID {
				mgr.Reload(cfg)
			}
		}
	}()
	writeJSON(w, 200, map[string]interface{}{"ok": true, "queued": true,
		"note": "下载已在后台开始，可在本页查看进度"})
}

// aCrawlSitemap 查看/触发 sitemap 扫描。GET 返回最近结果，POST 启动后台扫描。
func (s *Server) aCrawlSitemap(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		sum, running := s.crawler.SitemapStats()
		writeJSON(w, 200, map[string]interface{}{
			"ok": true, "running": running, "enabled": s.cfg.Crawler.Sitemap, "summary": sum,
		})
		return
	}
	if !s.cfg.Crawler.Sitemap {
		writeErr(w, 400, "sitemap 自动发现未启用，请先在系统配置中打开")
		return
	}
	var body struct {
		Domains []string `json:"domains"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if !s.crawler.StartSitemapScan(body.Domains) {
		writeJSON(w, 200, map[string]interface{}{"ok": true, "running": true, "note": "已有扫描正在进行"})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "started": true, "note": "已在后台扫描 sitemap"})
}

// aEmbeddingBackfill 为历史文档补向量（后台执行，进度见 /admin/embedding）。
func (s *Server) aEmbeddingBackfill(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Limit int `json:"limit"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if body.Limit <= 0 {
		body.Limit = 2000
	}
	if body.Limit > 50000 {
		body.Limit = 50000
	}
	if !s.indexer.Embedder().Enabled() {
		writeErr(w, 400, "向量模型未就绪，无法补齐")
		return
	}
	_, _, running := s.indexer.BackfillProgress()
	if running {
		writeJSON(w, 200, map[string]interface{}{"ok": true, "running": true, "note": "已有补齐任务在运行"})
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		s.indexer.BackfillEmbeddings(ctx, body.Limit)
	}()
	writeJSON(w, 200, map[string]interface{}{"ok": true, "queued": true, "limit": body.Limit})
}
