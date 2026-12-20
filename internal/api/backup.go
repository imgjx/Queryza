package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"queryza/internal/backup"
	"queryza/internal/cluster"
)

// SetBackup 绑定备份执行器（未启用时为空，相关接口返回“未启用”）。
func (s *Server) SetBackup(b *backup.Runner) {
	s.backup = b
	if b != nil {
		// 任务状态落到 backup_jobs，后台直接查表，不必额外拉内存状态
		b.OnJob = s.recordBackupJob
	}
}

// handleBackupImport 接收对端节点推来的数据流。
//
// body 是 gzip 压缩的 JSON Lines，体积可能很大，不能先读进内存再做签名校验。
// 因此发送端与接收端约定：签名对「空 body + 时间戳 + 路径」计算，
// 数据完整性由 gzip 的 CRC 与 JSON 结构校验兜底。
func (s *Server) handleBackupImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	if s.backup == nil {
		writeErr(w, http.StatusServiceUnavailable, "备份接收入口未启用")
		return
	}
	// 导入是长连接：一个域名可能几十万条倒排，几秒钟根本读不完。
	// 服务器的 ReadTimeout/WriteTimeout 是为普通 API 设的，这里单独放开，
	// 否则传到一半连接被切断，接收方会报 context canceled。
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	nodeID := strings.TrimSpace(r.Header.Get(cluster.HdrNode))
	if s.cfg.Cluster.RequireAuth {
		id, err := cluster.VerifyRequest(r, nil, s.secretResolver())
		if err != nil {
			writeErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		nodeID = id
	}
	domain := strings.TrimSpace(r.URL.Query().Get("domain"))
	if domain == "" {
		writeErr(w, 400, "缺少 domain 参数")
		return
	}

	docs, posts, err := s.backup.Import(r.Context(), domain, r.Body)
	if err != nil {
		writeErr(w, 500, "接收失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"ok": true, "domain": domain, "from": nodeID,
		"docs": docs, "postings": posts,
	})
}

// aBackup 后台备份管理：
//
//	GET  backup               策略 + 运行状态 + 最近任务
//	PUT  backup               保存策略（auto 默认 false，打开才自动推）
//	POST backup               立即执行一次（domains 为空表示本节点全部主副本域名）
func (s *Server) aBackup(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil {
		writeErr(w, http.StatusServiceUnavailable, "备份未启用")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]interface{}{
			"ok":     true,
			"status": s.backup.Healthz(),
			"policy": s.backup.LoadPolicy(),
			"jobs":   s.backupJobs(r.Context(), 50),
		})
	case http.MethodPut:
		var p backup.Policy
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p); err != nil {
			writeErr(w, 400, "解析失败: "+err.Error())
			return
		}
		if err := s.backup.SavePolicy(p); err != nil {
			writeErr(w, 500, "保存失败: "+err.Error())
			return
		}
		s.backupAutoNote(p.Auto)
		writeJSON(w, 200, map[string]interface{}{"ok": true, "policy": s.backup.LoadPolicy()})
	case http.MethodPost:
		var req struct {
			Domains []string `json:"domains"`
			DstNode string   `json:"dst_node"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req)
		domains := req.Domains
		if len(domains) == 0 {
			domains = s.backup.DomainsOf(r.Context())
		}
		if len(domains) == 0 {
			writeErr(w, 400, "本节点没有可备份的域名（需要先成为某些域名的主副本）")
			return
		}
		// 异步执行：一次备份可能跑几分钟，HTTP 请求不该挂着
		go s.runBackup(context.Background(), domains, req.DstNode)
		writeJSON(w, 200, map[string]interface{}{
			"ok": true, "queued": len(domains), "dst_node": req.DstNode,
			"message": "已开始备份，进度见任务列表",
		})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "不支持的方法")
	}
}

func (s *Server) runBackup(ctx context.Context, domains []string, dstNode string) {
	for _, d := range domains {
		select {
		case <-ctx.Done():
			return
		default:
		}
		targets := s.backup.TargetsOf(ctx, d)
		if dstNode != "" {
			filtered := targets[:0]
			for _, t := range targets {
				if t.NodeID == dstNode {
					filtered = append(filtered, t)
				}
			}
			targets = filtered
		}
		if len(targets) == 0 {
			// 没有副本节点时留一条失败记录，避免「点了没反应」
			s.recordBackupJob(backup.Job{
				SrcNode: s.cfg.Cluster.NodeID, DstNode: dstNode, Domain: d,
				Trigger: "manual", Status: "failed", Err: "没有可用的副本节点",
			})
			continue
		}
		for _, tg := range targets {
			s.backup.RunDomain(ctx, d, tg.NodeID, tg.Addr, "manual")
		}
	}
}

func (s *Server) backupJobs(ctx context.Context, limit int) []backup.Job {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id,src_node,dst_node,domain,trigger_type,status,docs,postings,bytes,
		       COALESCE(err,''),started_at,finished_at
		FROM backup_jobs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]backup.Job, 0, limit)
	for rows.Next() {
		var j backup.Job
		var started, finished sql.NullTime
		if err := rows.Scan(&j.ID, &j.SrcNode, &j.DstNode, &j.Domain, &j.Trigger, &j.Status,
			&j.Docs, &j.Postings, &j.Bytes, &j.Err, &started, &finished); err != nil {
			continue
		}
		j.StartedAt, j.FinishedAt = started.Time, finished.Time
		out = append(out, j)
	}
	return out
}

// recordBackupJob 落一条任务记录，供后台排查。
func (s *Server) recordBackupJob(j backup.Job) {
	ctx, cancel := context.WithTimeout(context.Background(), 5e9)
	defer cancel()
	status := j.Status
	if status == "" {
		status = "done"
	}
	var started, finished interface{}
	if !j.StartedAt.IsZero() {
		started = j.StartedAt
	}
	if !j.FinishedAt.IsZero() {
		finished = j.FinishedAt
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO backup_jobs(src_node,dst_node,domain,trigger_type,status,docs,postings,bytes,err,started_at,finished_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		j.SrcNode, j.DstNode, j.Domain, j.Trigger, status, j.Docs, j.Postings, j.Bytes, j.Err, started, finished)
	if err != nil {
		return
	}
}

// backupAutoNote 开关变化时打一行日志，避免运营者不知道自动备份已经开跑。
func (s *Server) backupAutoNote(on bool) {
	if on {
		log.Printf("[backup] 自动互备已开启")
	} else {
		log.Printf("[backup] 自动互备已关闭")
	}
}

// aBackupRun 保留独立路径（前端按钮用），等价于 POST backup。
func (s *Server) aBackupRun(w http.ResponseWriter, r *http.Request) { s.aBackup(w, r) }

// parseIntDefault 解析查询参数里的整数。
func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}
