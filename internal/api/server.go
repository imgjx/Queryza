package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"queryza/frontend"
	"queryza/internal/auth"
	"queryza/internal/backup"
	"queryza/internal/cluster"
	"queryza/internal/config"
	"queryza/internal/crawler"
	"queryza/internal/index"
	"queryza/internal/search"
	"queryza/internal/store"
)

type Server struct {
	cfg      *config.Config
	db       *store.DB
	cache    store.Cache
	crawler  *crawler.Crawler
	indexer  *index.Indexer
	searcher *search.Searcher
	master   *cluster.Master
	keys     *auth.Manager
	admin    *auth.AdminAuth
	agent    *cluster.Agent
	// backup 节点间数据备份执行器（默认策略关闭，手动接口始终可用）
	backup *backup.Runner

	startAt time.Time

	crawlMu     sync.Mutex
	crawlCancel context.CancelFunc
	crawlCtx    context.Context

	loginMu    sync.Mutex
	loginFails map[string]*loginFailEntry
}

func NewServer(cfg *config.Config, db *store.DB, cache store.Cache, cw *crawler.Crawler,
	ix *index.Indexer, sr *search.Searcher, master *cluster.Master,
	keys *auth.Manager, admin *auth.AdminAuth, agent *cluster.Agent) *Server {
	return &Server{
		cfg: cfg, db: db, cache: cache, crawler: cw, indexer: ix, searcher: sr,
		master: master, keys: keys, admin: admin, agent: agent, startAt: time.Now(),
	}
}

// SetAgent 绑定子节点 Agent，供后台显示连接状态。
func (s *Server) SetAgent(a *cluster.Agent) { s.agent = a }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/internal/enroll", s.handleEnroll)
	mux.HandleFunc("/internal/crawl", s.handleInternalCrawl)
	mux.HandleFunc("/internal/register", s.handleRegister)
	mux.HandleFunc("/internal/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("/internal/search", s.handleInternalSearch)
	mux.HandleFunc("/internal/assign", s.handleAssign)
	mux.HandleFunc("/internal/ping", s.handlePing)
	mux.HandleFunc("/internal/docs", s.handleInternalDocs)
	mux.HandleFunc("/internal/logs", s.handleInternalLogs)
	mux.HandleFunc("/internal/owned", s.handleInternalOwned)
	// 建表语句由主节点生成、节点执行
	mux.HandleFunc("/internal/ddl", s.handleDDL)
	// 节点间数据备份：接收端
	mux.HandleFunc("/internal/backup/import", s.handleBackupImport)

	// 子节点与 db 节点只提供内部接口：不带管理界面，也不对外暴露检索 API
	if s.cfg.Cluster.Role == "node" || s.cfg.Cluster.Role == "db" {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			writeErr(w, http.StatusNotFound, s.cfg.Cluster.Role+" 仅提供内部接口")
		})
		return s.withCommon(mux)
	}

	mux.HandleFunc("/api/v1/", s.routeAPI)

	sub, _ := fs.Sub(frontend.FS, "admin")
	mux.Handle("/assets/", http.FileServer(http.FS(sub)))
	mux.HandleFunc(s.cfg.Server.AdminPath, s.handleIndex)
	mux.HandleFunc(s.cfg.Server.AdminPath+"/", s.handleIndex)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "not found")
	})
	return s.withCommon(mux)
}

func (s *Server) withCommon(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("X-Powered-By", "Queryza")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	b, err := frontend.FS.ReadFile("admin/index.html")
	if err != nil {
		writeErr(w, 500, "admin ui 未构建")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
}

// ---------- 内部接口 ----------

// requireInternal 读取请求体并校验节点签名，返回节点 ID。
// 密钥为节点各自的密钥：主节点按节点 ID 查库，子节点用自身密钥。
func (s *Server) requireInternal(w http.ResponseWriter, r *http.Request) (string, []byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeErr(w, 400, "读取请求体失败")
		return "", nil, false
	}
	r.Body.Close()
	if !s.cfg.Cluster.RequireAuth {
		return r.Header.Get(cluster.HdrNode), body, true
	}
	nodeID, err := cluster.VerifyRequest(r, body, s.secretResolver())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return "", nil, false
	}
	return nodeID, body, true
}

// secretResolver 按节点 ID 查密钥：本节点、主节点、其他注册节点三种来源。
func (s *Server) secretResolver() func(string) (string, error) {
	return func(id string) (string, error) {
		if id == s.cfg.Cluster.NodeID {
			return s.cfg.Cluster.Secret, nil
		}
		// 子节点库里没有主节点记录，用 enroll 时下发的主节点密钥校验
		if id == s.cfg.Cluster.MasterID && s.cfg.Cluster.MasterSecret != "" {
			return s.cfg.Cluster.MasterSecret, nil
		}
		sec, err := s.master.NodeSecret(id)
		if err == nil {
			return sec, nil
		}
		// 内存节点表在启动时加载，之后通过心跳同步的新节点不在里面，
		// 回退查库一次，避免「刚同步过来的节点仍被判未注册」。
		var dbSec string
		var enabled int
		e := s.db.QueryRow(`SELECT secret,enabled FROM nodes WHERE node_id=? LIMIT 1`, id).Scan(&dbSec, &enabled)
		if e == nil && enabled == 1 && dbSec != "" {
			return dbSec, nil
		}
		return "", err
	}
}

func clientIP(r *http.Request) string {
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		if i := strings.IndexByte(v, ','); i > 0 {
			return strings.TrimSpace(v[:i])
		}
		return strings.TrimSpace(v)
	}
	if v := r.Header.Get("X-Real-IP"); v != "" {
		return v
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req cluster.RegisterReq
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 200, cluster.EnrollResp{OK: false, Err: "请求格式错误"})
		return
	}
	nodeID, secret, err := s.master.Enroll(req.Token)
	if err != nil {
		writeJSON(w, 200, cluster.EnrollResp{OK: false, Err: err.Error()})
		return
	}
	writeJSON(w, 200, cluster.EnrollResp{
		OK: true, NodeID: nodeID, Secret: secret,
		MasterID: s.cfg.Cluster.NodeID, MasterSecret: s.cfg.Cluster.Secret,
	})
}

// handleInternalCrawl 由主节点下发抓取开关。
func (s *Server) handleInternalCrawl(w http.ResponseWriter, r *http.Request) {
	_, body, ok := s.requireInternal(w, r)
	if !ok {
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	switch req.Action {
	case "start":
		if err := s.startCrawl(r.Context()); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	case "stop":
		s.stopCrawl()
	default:
		writeErr(w, 400, "未知动作")
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "running": s.crawlRunning()})
}

// handleInternalOwned 把「本节点负责哪些域名分片」下发给子节点。
func (s *Server) handleInternalOwned(w http.ResponseWriter, r *http.Request) {
	nodeID, _, ok := s.requireInternal(w, r)
	if !ok {
		return
	}
	if q := strings.TrimSpace(r.URL.Query().Get("node_id")); q != "" && q != nodeID {
		writeErr(w, http.StatusForbidden, "节点标识与签名不一致")
		return
	}
	routes, shards := s.master.OwnedRoutes(nodeID)
	writeJSON(w, 200, map[string]interface{}{"ok": true, "routes": routes, "shards": shards})
}

func (s *Server) handleInternalDocs(w http.ResponseWriter, r *http.Request) {
	_, body, ok := s.requireInternal(w, r)
	if !ok {
		return
	}
	var req cluster.InternalDocsReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, 200, cluster.InternalDocsResp{OK: false, Err: "bad request"})
		return
	}
	q := store.DocQuery{Page: req.Page, Size: req.Size, Q: req.Q, Domain: req.Domain, Shard: -1}
	if req.Shard != nil {
		q.Shard = *req.Shard
	}
	docs, total, err := s.db.QueryDocs(r.Context(), q)
	if err != nil {
		writeJSON(w, 200, cluster.InternalDocsResp{OK: false, Err: err.Error()})
		return
	}
	st := s.db.Stats(r.Context())
	writeJSON(w, 200, cluster.InternalDocsResp{
		OK: true, Docs: docs, Total: total, Page: q.Page, Size: q.Size,
		Stats: &st, TopDomains: s.db.TopDomains(r.Context(), 12),
	})
}

func (s *Server) handleInternalLogs(w http.ResponseWriter, r *http.Request) {
	_, body, ok := s.requireInternal(w, r)
	if !ok {
		return
	}
	var req cluster.InternalLogsReq
	if len(body) > 0 {
		_ = json.Unmarshal(body, &req)
	}
	logs, err := s.db.RecentCrawlLogs(r.Context(), req.Limit)
	if err != nil {
		writeJSON(w, 200, cluster.InternalLogsResp{OK: false, Err: err.Error()})
		return
	}
	writeJSON(w, 200, cluster.InternalLogsResp{OK: true, Logs: logs})
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{
		"ok": true, "node_id": s.cfg.Cluster.NodeID, "role": s.cfg.Cluster.Role,
	})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	nodeID, body, ok := s.requireInternal(w, r)
	if !ok {
		return
	}
	var req cluster.RegisterReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	if req.NodeID == "" {
		req.NodeID = nodeID
	}
	if req.NodeID != nodeID {
		writeErr(w, 403, "节点标识与签名不一致")
		return
	}
	req.IP = clientIP(r)
	if err := s.master.Register(req); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "master": s.cfg.Cluster.NodeID})
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	nodeID, body, ok := s.requireInternal(w, r)
	if !ok {
		return
	}
	var req cluster.RegisterReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	if req.NodeID != "" && req.NodeID != nodeID {
		writeErr(w, http.StatusForbidden, "节点标识与签名不一致")
		return
	}
	id := nodeID
	if err := s.master.Heartbeat(id, req.DocCount, req.Config, req.Version, clientIP(r)); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	// 节点上报的域名文档量：超过单分片容量就拆片，下次同步归属后新任务按新分片落位
	if len(req.DomainDocs) > 0 {
		if n := s.master.ReportShardPressure(req.ShardDocs, req.DomainDocs); n > 0 {
			log.Printf("按节点 %s 上报调整了 %d 个域名的分片", id, n)
		}
	}
	// 节点独立配置与全局向量配置以主节点为准，随心跳下发
	ov := s.nodeOverrides()[id]
	global := s.cfg.GlobalEmbedding()
	writeJSON(w, 200, map[string]interface{}{
		"ok": true, "override": ov, "embedding_global": global,
		"allow_http":         s.cfg.GlobalAllowHTTP(),
		"allow_expired_cert": s.cfg.GlobalAllowExpiredCert(),
		"heartbeat_sec":      s.cfg.Cluster.HeartbeatSec,
		// 节点表随心跳下发：接收方要能验证任意节点发起的备份请求
		"peers": s.master.PeerList(),
	})
}

func (s *Server) handleInternalSearch(w http.ResponseWriter, r *http.Request) {
	nodeID, body, ok := s.requireInternal(w, r)
	if !ok {
		return
	}
	var req cluster.InternalSearchReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, 200, cluster.InternalSearchResp{OK: false, Err: "bad request"})
		return
	}
	// 只在本节点负责的域名内召回，主节点按副本归并，避免同一文档被多节点重复返回
	_ = nodeID
	allow := s.ownedDomains()
	if len(req.Domains) > 0 {
		// 主节点指定代查域名（副本接管故障节点）
		allow = make(map[string]bool, len(req.Domains))
		for _, d := range req.Domains {
			allow[d] = true
		}
	}
	res, err := s.searcher.SearchLocalWithin(r.Context(), req.Query, req.TopK, allow)
	if err != nil {
		writeJSON(w, 200, cluster.InternalSearchResp{OK: false, Err: err.Error()})
		return
	}
	writeJSON(w, 200, cluster.InternalSearchResp{OK: true, Result: res})
}

func (s *Server) ownedDomains() map[string]bool {
	list := s.master.DomainsOf(s.cfg.Cluster.NodeID)
	if len(list) == 0 {
		return nil
	}
	out := make(map[string]bool, len(list))
	for _, d := range list {
		out[d] = true
	}
	return out
}

func (s *Server) handleAssign(w http.ResponseWriter, r *http.Request) {
	// 会新建域名归属并写库，属于内部状态变更，必须走节点签名校验
	if _, _, ok := s.requireInternal(w, r); !ok {
		return
	}
	domain := strings.TrimSpace(r.URL.Query().Get("domain"))
	if domain == "" {
		writeErr(w, 400, "缺少 domain 参数")
		return
	}
	node := s.master.AssignDomain(domain)
	writeJSON(w, 200, map[string]interface{}{"domain": domain, "node_id": node})
}

// ---------- API 路由 ----------

// maxQueryBytes 单次查询/前缀补全的最大长度，避免超长输入拖垮分词、缓存与数据库。
const maxQueryBytes = 2048

func (s *Server) routeAPI(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimSuffix(r.URL.Path, "/")
	switch {
	case p == "/api/v1/auth/login" && r.Method == http.MethodPost:
		s.handleLogin(w, r)
	case p == "/api/v1/search":
		s.handlePublicSearch(w, r)
	case p == "/api/v1/suggest":
		s.handleSuggest(w, r)
	case strings.HasPrefix(p, "/api/v1/manage/"):
		s.routeManage(w, r, strings.TrimPrefix(p, "/api/v1/manage/"))
	case strings.HasPrefix(p, "/api/v1/admin/"):
		if !s.checkAdmin(r) {
			writeErr(w, http.StatusUnauthorized, "未登录或登录已过期")
			return
		}
		s.routeAdmin(w, r, strings.TrimPrefix(p, "/api/v1/admin/"))
	default:
		writeErr(w, 404, "not found")
	}
}

// loginFailEntry 记录某个来源 IP 的连续登录失败。
type loginFailEntry struct {
	fails int
	until time.Time
	last  time.Time
}

const (
	loginMaxFails   = 8
	loginLockout    = 10 * time.Minute
	loginMaxEntries = 4096
)

// loginKey 取直连来源地址（不信任客户端可伪造的 X-Forwarded-For）。
func loginKey(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

func (s *Server) loginLocked(key string, now time.Time) bool {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	e := s.loginFails[key]
	return e != nil && now.Before(e.until)
}

func (s *Server) loginFail(key string, now time.Time) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if s.loginFails == nil {
		s.loginFails = map[string]*loginFailEntry{}
	}
	// 控制表大小：清理 30 分钟前的陈旧记录；仍然满载时淘汰任意一条，防止伪造来源堆积内存
	if len(s.loginFails) > 1024 {
		for k, v := range s.loginFails {
			if now.Sub(v.last) > 30*time.Minute {
				delete(s.loginFails, k)
			}
		}
	}
	e := s.loginFails[key]
	if e == nil {
		if len(s.loginFails) >= loginMaxEntries {
			for k := range s.loginFails {
				delete(s.loginFails, k)
				break
			}
		}
		e = &loginFailEntry{}
		s.loginFails[key] = e
	}
	e.fails++
	e.last = now
	if e.fails >= loginMaxFails {
		e.until = now.Add(loginLockout)
		e.fails = 0
	}
}

func (s *Server) loginOK(key string) {
	s.loginMu.Lock()
	delete(s.loginFails, key)
	s.loginMu.Unlock()
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "只支持 POST")
		return
	}
	key := loginKey(r)
	now := time.Now()
	if s.loginLocked(key, now) {
		writeErr(w, 429, "登录失败次数过多，请稍后再试")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	tok, ok := s.admin.Login(req.Username, req.Password)
	if !ok {
		s.loginFail(key, now)
		writeErr(w, 401, "用户名或密码错误")
		return
	}
	s.loginOK(key)
	writeJSON(w, 200, map[string]interface{}{"token": tok, "expires_in": 86400})
}

func (s *Server) checkAdmin(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return s.admin.Verify(strings.TrimPrefix(h, "Bearer "))
	}
	return false
}

func (s *Server) extractAPIKey(r *http.Request) string {
	if k := r.Header.Get("X-API-Key"); k != "" {
		return k
	}
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer qz_") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	return ""
}

func (s *Server) handlePublicSearch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query  string `json:"query"`
		Q      string `json:"q"`
		TopK   int    `json:"top_k"`
		Size   int    `json:"size"`
		Page   int    `json:"page"`
		Offset int    `json:"offset"`
	}
	q := r.URL.Query().Get("q")
	req.Size = atoiDefault(r.URL.Query().Get("size"), 0)
	if req.Size == 0 {
		req.Size = atoiDefault(r.URL.Query().Get("top_k"), 0)
	}
	req.Page = atoiDefault(r.URL.Query().Get("page"), 1)
	req.Offset = atoiDefault(r.URL.Query().Get("offset"), -1)

	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			if req.Query != "" {
				q = req.Query
			} else if req.Q != "" {
				q = req.Q
			}
		}
	}
	if len(q) > maxQueryBytes {
		writeErr(w, 400, "查询语句过长")
		return
	}
	key, err := s.keys.Verify(r.Context(), s.extractAPIKey(r))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	if !auth.HasScope(key, "search") {
		writeErr(w, http.StatusForbidden, auth.ErrForbidden.Error())
		return
	}

	size := req.Size
	if size <= 0 {
		size = s.cfg.Search.TopK
	}
	if size > 100 {
		size = 100
	}
	if key.ResultMax > 0 && size > key.ResultMax {
		size = key.ResultMax
	}
	page := req.Page
	if page < 1 {
		page = 1
	}
	offset := req.Offset
	if offset < 0 {
		offset = (page - 1) * size
	} else {
		page = offset/size + 1
	}

	res, err := s.master.Search(r.Context(), q, size, offset)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	res.Paginate(page, size)
	s.db.ExecContext(r.Context(), `INSERT INTO query_logs(query,results,latency_ms,key_id,node_id) VALUES(?,?,?,?,?)`,
		q, len(res.Hits), res.TookMS, key.ID, s.cfg.Cluster.NodeID)
	writeJSON(w, 200, res)
}

// handleSuggest 前缀补全，供搜索框联想；与检索共用 API 密钥。
func (s *Server) handleSuggest(w http.ResponseWriter, r *http.Request) {
	key, err := s.keys.Verify(r.Context(), s.extractAPIKey(r))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	if !auth.HasScope(key, "search") {
		writeErr(w, http.StatusForbidden, auth.ErrForbidden.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"query": r.URL.Query().Get("q"),
		"items": s.suggest(r.Context(), r.URL.Query().Get("q")),
	})
}

// escapeLike 把 LIKE 前缀里的通配符转义成字面量，避免用户输入 % 或 _ 扫全表。
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// suggest 联想词：优先历史真实查询（完整短语），再用词项前缀兜底。
// bigram 索引里没有完整中文词，只靠 terms 前缀补全效果很差。
func (s *Server) suggest(ctx context.Context, prefix string) []string {
	prefix = strings.TrimSpace(prefix)
	items := []string{}
	if prefix == "" || len(prefix) > 200 {
		return items
	}
	like := escapeLike(prefix) + "%"
	seen := map[string]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT query FROM query_logs
		WHERE query LIKE ? AND CHAR_LENGTH(query) <= 40
		GROUP BY query ORDER BY COUNT(*) DESC LIMIT 10`, like)
	if err == nil {
		for rows.Next() {
			var t string
			if rows.Scan(&t) == nil && !seen[t] {
				seen[t] = true
				items = append(items, t)
			}
		}
		rows.Close()
	}
	if len(items) < 8 {
		rows, err := s.db.QueryContext(ctx, `SELECT term FROM terms
			WHERE term LIKE ? ORDER BY df DESC LIMIT 10`, like)
		if err == nil {
			for rows.Next() {
				var t string
				if rows.Scan(&t) == nil && !seen[t] {
					seen[t] = true
					items = append(items, t)
				}
			}
			rows.Close()
		}
	}
	if len(items) > 10 {
		items = items[:10]
	}
	return items
}

func (s *Server) startCrawl(ctx context.Context) error {
	s.crawlMu.Lock()
	defer s.crawlMu.Unlock()
	if s.crawlCancel != nil {
		return nil
	}
	if _, err := s.crawler.LoadSeeds(ctx); err != nil {
		return err
	}
	cctx, cancel := context.WithCancel(context.Background())
	s.crawlCtx = cctx
	s.crawlCancel = cancel
	go func() {
		s.crawler.Run(cctx)
		s.crawlMu.Lock()
		s.crawlCancel = nil
		s.crawlMu.Unlock()
	}()
	return nil
}

func (s *Server) stopCrawl() {
	s.crawlMu.Lock()
	defer s.crawlMu.Unlock()
	if s.crawlCancel != nil {
		s.crawlCancel()
		s.crawlCancel = nil
	}
}

func (s *Server) crawlRunning() bool {
	s.crawlMu.Lock()
	defer s.crawlMu.Unlock()
	return s.crawlCancel != nil
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]interface{}{"error": msg, "status": status})
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func fmtDuration(d time.Duration) string {
	d = d.Round(time.Second)
	h := d / time.Hour
	d -= h * time.Hour
	m := d / time.Minute
	d -= m * time.Minute
	s := d / time.Second
	if h > 0 {
		return fmt.Sprintf("%dh%dm", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dm%ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}
