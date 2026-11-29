package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"

	"queryza/internal/auth"
	"queryza/internal/crawler"
)

// routeManage 是给 API Key 用的管理接口（不依赖后台登录），按密钥的 scopes 授权。
// 与 /api/v1/admin/* 的区别：那边是浏览器里管理员登录后的全量操作，
// 这边只开放可安全自动化的几件事：调页面/站点权重、提交抓取。
func (s *Server) routeManage(w http.ResponseWriter, r *http.Request, sub string) {
	key, err := s.keys.Verify(r.Context(), s.extractAPIKey(r))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	switch sub {
	case "whoami":
		writeJSON(w, 200, map[string]interface{}{
			"ok": true, "key_id": key.ID, "name": key.Name, "scopes": auth.HasScope(key, "admin"),
			"scope_list": strings.Split(key.Scopes, ","), "qps_limit": key.QPSLimit,
			"daily_quota": key.DailyQuota, "daily_used": key.DailyUsed,
			"result_max": key.ResultMax, "all_scopes": auth.AllScopes,
		})
	case "weight/doc":
		if !auth.HasScope(key, "doc:weight") {
			writeErr(w, http.StatusForbidden, auth.ErrForbidden.Error())
			return
		}
		s.mDocWeight(w, r)
	case "weight/domain":
		if !auth.HasScope(key, "domain:weight") {
			writeErr(w, http.StatusForbidden, auth.ErrForbidden.Error())
			return
		}
		s.mDomainWeight(w, r)
	case "crawl":
		if !auth.HasScope(key, "crawl:submit") {
			writeErr(w, http.StatusForbidden, auth.ErrForbidden.Error())
			return
		}
		s.mCrawlSubmit(w, r)
	default:
		writeErr(w, http.StatusNotFound, "未知接口: "+sub)
	}
}

func clampWeight(v float64) float64 {
	if v < 0.1 {
		return 0.1
	}
	if v > 5 {
		return 5
	}
	return v
}

// mDocWeight 调整单个页面的站点权重：按文档 id 或 URL 定位。
func (s *Server) mDocWeight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "只支持 POST")
		return
	}
	var body struct {
		ID     int64   `json:"id"`
		URL    string  `json:"url"`
		Weight float64 `json:"weight"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || (body.ID <= 0 && body.URL == "") {
		writeErr(w, 400, "需要 id 或 url，以及 weight")
		return
	}
	wgt := clampWeight(body.Weight)
	var (
		res      sql.Result
		err      error
		docIDs   []int64
		targetID int64
	)
	if body.ID > 0 {
		targetID = body.ID
	} else {
		_ = s.db.QueryRowContext(r.Context(), `SELECT id FROM documents WHERE url_hash=?`,
			crawler.URLHash(strings.TrimSpace(body.URL))).Scan(&targetID)
	}
	if targetID <= 0 {
		writeErr(w, 404, "文档不存在")
		return
	}
	res, err = s.db.ExecContext(r.Context(), `UPDATE documents SET site_weight=? WHERE id=?`, wgt, targetID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	affected, _ := res.RowsAffected()
	docIDs = []int64{targetID}
	s.syncMemWeight(docIDs, wgt)
	writeJSON(w, 200, map[string]interface{}{"ok": true, "id": targetID, "updated": affected, "weight": wgt})
}

// mDomainWeight 调整整个站点的权重：批量更新该域名下所有文档。
func (s *Server) mDomainWeight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "只支持 POST")
		return
	}
	var body struct {
		Domain string  `json:"domain"`
		Weight float64 `json:"weight"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Domain) == "" {
		writeErr(w, 400, "需要 domain 与 weight")
		return
	}
	domain := strings.TrimSpace(body.Domain)
	wgt := clampWeight(body.Weight)
	rows, err := s.db.QueryContext(r.Context(), `SELECT id FROM documents WHERE domain=? LIMIT 500000`, domain)
	ids := make([]int64, 0, 1024)
	if err == nil {
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
	}
	res, err := s.db.ExecContext(r.Context(), `UPDATE documents SET site_weight=? WHERE domain=?`, wgt, domain)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	affected, _ := res.RowsAffected()
	s.syncMemWeight(ids, wgt)
	writeJSON(w, 200, map[string]interface{}{"ok": true, "domain": domain,
		"updated": affected, "weight": wgt})
}

// mCrawlSubmit 手动提交页面抓取：只入队，不直接抓，遵循节点分片归属。
func (s *Server) mCrawlSubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "只支持 POST")
		return
	}
	var body struct {
		URLs     []string `json:"urls"`
		URL      string   `json:"url"`
		Priority int      `json:"priority"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	urls := body.URLs
	if body.URL != "" {
		urls = append(urls, body.URL)
	}
	// 去空、去重、只收 http(s)
	seen := map[string]bool{}
	var list []string
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" || seen[u] {
			continue
		}
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			continue
		}
		seen[u] = true
		list = append(list, u)
	}
	if len(list) == 0 {
		writeErr(w, 400, "没有可提交的 URL")
		return
	}
	if len(list) > 500 {
		list = list[:500]
	}
	priority := body.Priority
	if priority <= 0 || priority > 100 {
		priority = 80 // 高于 sitemap（50）与普通扩散（0），低于种子（100）
	}
	n, err := s.crawler.EnqueueURLs(r.Context(), list, 0, priority)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "submitted": len(list), "queued": n})
}

func (s *Server) syncMemWeight(ids []int64, w float64) {
	if m := s.indexer.Mem(); m != nil {
		m.SetSiteWeight(ids, float32(w))
	}
}
