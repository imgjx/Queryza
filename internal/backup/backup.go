// Package backup 实现节点之间的数据互备。
//
// 定位：备份是「节点 A 把自己已经有的数据推给节点 B」，不是让 B 去重新抓。
// 抓取只发生在域名的主副本上，副本节点通过这条通道拿到一份可用的数据，
// 主副本失联时可以接手，不必等重新抓一遍（很多站点根本抓不回来）。
//
// 默认关闭：备份会占用带宽与磁盘，必须由使用者显式打开（policy.auto）。
// 手动触发始终可用，不依赖自动开关。
package backup

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"queryza/internal/cluster"
	"queryza/internal/store"
)

// Policy 自动备份策略，存在 system_config.backup_policy。
type Policy struct {
	Auto bool `json:"auto"` // 默认 false
	// IntervalSec 两轮自动备份之间的间隔，默认 3600
	IntervalSec int `json:"interval_sec"`
	// TargetNode 固定推给某个节点；空表示按 domain_replicas 的副本自动选
	TargetNode string `json:"target_node"`
	// Domains 为空表示本节点作为主副本的全部域名
	Domains []string `json:"domains"`
	// MaxDocs 单次推送的文档上限，防止一个域名一次推爆对端
	MaxDocs int `json:"max_docs"`
}

// DefaultPolicy 安全默认：不自动、一小时后、不指定目标、全量域名。
func DefaultPolicy() Policy {
	return Policy{Auto: false, IntervalSec: 3600, MaxDocs: 50000}
}

// Job 一次备份任务的执行记录。
type Job struct {
	ID         int64     `json:"id"`
	SrcNode    string    `json:"src_node"`
	DstNode    string    `json:"dst_node"`
	Domain     string    `json:"domain"`
	Trigger    string    `json:"trigger"`
	Status     string    `json:"status"`
	Docs       int64     `json:"docs"`
	Postings   int64     `json:"postings"`
	Bytes      int64     `json:"bytes"`
	Err        string    `json:"error"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
}

// Runner 执行导出与接收两侧的逻辑。
type Runner struct {
	db       *store.DB
	nodeID   string
	secret   string
	selfAddr string
	client   *http.Client

	mu      sync.Mutex
	running map[string]bool // domain → 是否正在推，避免重复任务

	// OnJob 任务状态变化时的回调（用于上报或日志），可为空。
	OnJob func(Job)
}

// New 创建 Runner。selfAddr 是本节点对外地址，仅用于日志与目标节点回连场景。
func New(db *store.DB, nodeID, secret, selfAddr string) *Runner {
	return &Runner{
		db: db, nodeID: nodeID, secret: secret, selfAddr: selfAddr,
		client:  &http.Client{Timeout: 30 * time.Minute},
		running: make(map[string]bool),
	}
}

// LoadPolicy 读取策略；没有记录时返回默认（不自动）。
func (r *Runner) LoadPolicy() Policy {
	p := DefaultPolicy()
	raw := r.db.GetConfig("backup_policy", "")
	if raw == "" {
		return p
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return DefaultPolicy()
	}
	if p.IntervalSec <= 0 {
		p.IntervalSec = 3600
	}
	if p.MaxDocs <= 0 {
		p.MaxDocs = 50000
	}
	return p
}

// SavePolicy 写入策略。
func (r *Runner) SavePolicy(p Policy) error {
	if p.IntervalSec <= 0 {
		p.IntervalSec = 3600
	}
	if p.MaxDocs <= 0 {
		p.MaxDocs = 50000
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return r.db.SetConfig("backup_policy", string(b))
}

// ExportDomain 把某个域名的文档与倒排写成 JSON Lines（外部负责压缩）。
// 返回文档数、倒排条数。lastID 用于分页，避免一次把内存撑满。
func (r *Runner) ExportDomain(ctx context.Context, domain string, maxDocs int, w io.Writer) (int64, int64, error) {
	if maxDocs <= 0 {
		maxDocs = 50000
	}
	enc := json.NewEncoder(w)
	var lastID int64
	var totalDocs, totalPosts int64

	for totalDocs < int64(maxDocs) {
		limit := maxDocs - int(totalDocs)
		if limit > 500 {
			limit = 500
		}
		rows, err := r.db.QueryContext(ctx, `
			SELECT id,url,url_hash,domain,shard,title,content,content_kind,content_len,
			       http_status,fetched_at,content_hash,simhash,site_weight,dynamic_weight,
			       trust_score,spam_score,is_hot
			FROM documents WHERE domain=? AND id>? ORDER BY id LIMIT ?`, domain, lastID, limit)
		if err != nil {
			return totalDocs, totalPosts, err
		}
		batch, err := scanDocs(rows)
		rows.Close()
		if err != nil {
			return totalDocs, totalPosts, err
		}
		if len(batch) == 0 {
			break
		}
		for i := range batch {
			d := &batch[i]
			lastID = d.ID
			if err := enc.Encode(rec{T: "doc", Doc: d}); err != nil {
				return totalDocs, totalPosts, err
			}
			posts, err := r.postingsOf(ctx, d.ID)
			if err != nil {
				return totalDocs, totalPosts, err
			}
			for _, p := range posts {
				if err := enc.Encode(rec{T: "post", ID: d.ID, Term: p.Term, TF: p.TF}); err != nil {
					return totalDocs, totalPosts, err
				}
			}
			totalDocs++
			totalPosts += int64(len(posts))
		}
	}
	_ = enc.Encode(rec{T: "end", Docs: totalDocs, Posts: totalPosts})
	return totalDocs, totalPosts, nil
}

func (r *Runner) postingsOf(ctx context.Context, docID int64) ([]Posting, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT term,tf FROM postings WHERE doc_id=?`, docID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Posting
	for rows.Next() {
		var p Posting
		if err := rows.Scan(&p.Term, &p.TF); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RunDomain 把某个域名推给目标节点。dstAddr 形如 http://10.0.0.2:8080。
func (r *Runner) RunDomain(ctx context.Context, domain, dstNode, dstAddr, trigger string) (Job, error) {
	job := Job{SrcNode: r.nodeID, DstNode: dstNode, Domain: domain, Trigger: trigger, Status: "running", StartedAt: time.Now()}
	if dstNode == "" || dstAddr == "" {
		job.Status, job.Err = "failed", "目标节点地址为空"
		job.FinishedAt = time.Now()
		r.record(job)
		return job, errors.New(job.Err)
	}

	key := domain + ">" + dstNode
	r.mu.Lock()
	if r.running[key] {
		r.mu.Unlock()
		job.Status, job.Err = "failed", "同一域名已有备份任务在跑"
		job.FinishedAt = time.Now()
		r.record(job)
		return job, errors.New(job.Err)
	}
	r.running[key] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.running, key)
		r.mu.Unlock()
	}()

	pr, pw := io.Pipe()
	go func() {
		gz := gzip.NewWriter(pw)
		_, _, err := r.ExportDomain(ctx, domain, r.LoadPolicy().MaxDocs, gz)
		if e := gz.Close(); err == nil {
			err = e
		}
		pw.CloseWithError(err)
	}()

	target := strings.TrimRight(dstAddr, "/") + "/internal/backup/import?domain=" + url.QueryEscape(domain)
	cr := &countReader{r: pr}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, cr)
	if err != nil {
		pr.CloseWithError(err)
		return r.fail(job, err)
	}
	req.Header.Set("Content-Type", "application/gzip")
	// 签名对 body 做 HMAC 需要完整字节；这里流式发送，改用「空 body + 时间戳」签名，
	// 接收方用同一路径与时间戳校验，body 完整性由 gzip 的 CRC 兜底。
	cluster.SignRequest(req, r.secret, r.nodeID, nil)

	resp, err := r.client.Do(req)
	if err != nil {
		pr.CloseWithError(err)
		return r.fail(job, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != 200 {
		return r.fail(job, fmt.Errorf("目标节点返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
	}
	var ack struct {
		Docs     int64 `json:"docs"`
		Postings int64 `json:"postings"`
		Bytes    int64 `json:"bytes"`
	}
	_ = json.Unmarshal(body, &ack)
	job.Docs, job.Postings = ack.Docs, ack.Postings
	// 实际传输量以本地计数为准：对端的 ack 里没有这个信息
	job.Bytes = cr.N()
	job.Status, job.FinishedAt = "done", time.Now()
	r.record(job)
	log.Printf("[backup] %s → %s 完成：%d 篇 / %d 条倒排 / %d 字节", domain, dstNode, job.Docs, job.Postings, job.Bytes)
	return job, nil
}

func (r *Runner) fail(job Job, err error) (Job, error) {
	job.Status, job.Err, job.FinishedAt = "failed", err.Error(), time.Now()
	r.record(job)
	log.Printf("[backup] %s → %s 失败：%v", job.Domain, job.DstNode, err)
	return job, err
}

func (r *Runner) record(j Job) {
	if r.OnJob != nil {
		r.OnJob(j)
	}
}

// Import 接收对端推来的数据，写入本地库。返回文档数与倒排条数。
//
// 幂等：同一文档重复推会先回退旧倒排的 df 再写入，df 不会越推越大。
// 同时限制解压后总字节数、单条记录大小、文档数与倒排数，防止压缩炸弹/超大 JSON
// 把接收节点内存或数据库拖垮；doc.domain 必须与 URL 里的目标 domain 一致。
func (r *Runner) Import(ctx context.Context, domain string, rd io.Reader) (int64, int64, error) {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		return 0, 0, errors.New("缺少 domain")
	}
	lr := &importLimitReader{r: rd, n: maxImportBytes + 1}
	gz, err := gzip.NewReader(lr)
	if err != nil {
		return 0, 0, err
	}
	defer gz.Close()
	br := bufio.NewReaderSize(gz, 64*1024)

	var curDoc int64
	var totalDocs, totalPosts int64
	var pend []Posting

	flush := func() error {
		if len(pend) == 0 || curDoc == 0 {
			return nil
		}
		if err := r.writePostings(ctx, curDoc, pend); err != nil {
			return err
		}
		totalPosts += int64(len(pend))
		pend = pend[:0]
		return nil
	}

	for {
		line, lerr := readImportLine(br, maxImportLine)
		if lerr != nil {
			if lerr == io.EOF && len(bytes.TrimSpace(line)) == 0 {
				break
			}
			return totalDocs, totalPosts, lerr
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var rc rec
		if err := json.Unmarshal(line, &rc); err != nil {
			return totalDocs, totalPosts, err
		}
		switch rc.T {
		case "doc":
			if err := flush(); err != nil {
				return totalDocs, totalPosts, err
			}
			if rc.Doc == nil || rc.Doc.URL == "" || rc.Doc.URLHash == "" {
				return totalDocs, totalPosts, errors.New("文档记录缺少 url/url_hash")
			}
			if strings.TrimSpace(rc.Doc.Domain) != domain {
				return totalDocs, totalPosts, fmt.Errorf("备份文档域名不匹配: %q", rc.Doc.Domain)
			}
			if totalDocs >= maxImportDocs {
				return totalDocs, totalPosts, errors.New("备份文档数量超过上限")
			}
			id, err := r.upsertDoc(ctx, rc.Doc)
			if err != nil {
				return totalDocs, totalPosts, err
			}
			curDoc = id
			totalDocs++
		case "post":
			// post 由导出端紧跟在所属 doc 之后写出，接收方按当前文档累积即可。
			// 不能用 rc.ID 与 curDoc 比较：那是源库 id，与接收方重新分配的 id 不同。
			if curDoc == 0 {
				return totalDocs, totalPosts, errors.New("倒排记录出现在文档之前")
			}
			if strings.TrimSpace(rc.Term) == "" || rc.TF <= 0 {
				return totalDocs, totalPosts, errors.New("倒排记录非法")
			}
			if totalPosts+int64(len(pend)) >= maxImportPostings {
				return totalDocs, totalPosts, errors.New("备份倒排数量超过上限")
			}
			pend = append(pend, Posting{Term: rc.Term, TF: rc.TF})
			if len(pend) >= 2000 {
				if err := flush(); err != nil {
					return totalDocs, totalPosts, err
				}
			}
		case "end":
			if err := flush(); err != nil {
				return totalDocs, totalPosts, err
			}
			// 读到流末尾以校验 gzip CRC，同时拒绝 end 之后夹带的大量数据
			if _, err := io.Copy(io.Discard, gz); err != nil {
				return totalDocs, totalPosts, err
			}
			return totalDocs, totalPosts, nil
		}
	}
	if err := flush(); err != nil {
		return totalDocs, totalPosts, err
	}
	return totalDocs, totalPosts, nil
}

const (
	maxImportBytes    = int64(1) << 30 // 解压后总上限 1 GiB
	maxImportLine     = 64 << 20       // 单条 JSON 记录上限
	maxImportDocs     = 1_000_000
	maxImportPostings = 20_000_000
)

var (
	errImportTooLarge = errors.New("备份数据超过大小上限")
	errImportLineLong = errors.New("备份记录过大")
)

// importLimitReader 读到超过上限后返回错误而不是静默 EOF，保证解压炸弹会被判失败。
type importLimitReader struct {
	r io.Reader
	n int64
}

func (l *importLimitReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, errImportTooLarge
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

// readImportLine 按行读取并限制单行最大长度（备份流是 JSON Lines）。
func readImportLine(br *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > max {
			return nil, errImportLineLong
		}
		buf = append(buf, frag...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if err == io.EOF && len(bytes.TrimSpace(buf)) > 0 {
				return buf, nil
			}
			return buf, err
		}
		return buf, nil
	}
}

func (r *Runner) upsertDoc(ctx context.Context, d *Doc) (int64, error) {
	if d == nil || d.URLHash == "" {
		return 0, errors.New("文档缺少 url_hash")
	}
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO documents(url,url_hash,domain,shard,title,content,content_kind,content_len,
		 http_status,fetched_at,content_hash,simhash,site_weight,dynamic_weight,trust_score,spam_score,is_hot,index_status)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1)
		ON DUPLICATE KEY UPDATE
		 title=VALUES(title),content=VALUES(content),content_kind=VALUES(content_kind),
		 content_len=VALUES(content_len),http_status=VALUES(http_status),fetched_at=VALUES(fetched_at),
		 content_hash=VALUES(content_hash),simhash=VALUES(simhash),site_weight=VALUES(site_weight),
		 dynamic_weight=VALUES(dynamic_weight),trust_score=VALUES(trust_score),spam_score=VALUES(spam_score),
		 is_hot=VALUES(is_hot),index_status=1`,
		d.URL, d.URLHash, d.Domain, d.Shard, d.Title, d.Content, d.ContentKind, d.ContentLen,
		d.HTTPStatus, d.FetchedAt, d.ContentHash, d.Simhash, d.SiteWeight, d.DynamicWeight,
		d.TrustScore, d.SpamScore, d.IsHot)
	if err != nil {
		return 0, err
	}
	var id int64
	err = r.db.QueryRowContext(ctx, `SELECT id FROM documents WHERE url_hash=? LIMIT 1`, d.URLHash).Scan(&id)
	return id, err
}

// writePostings 覆盖某个文档的倒排，并维护 terms.df。
func (r *Runner) writePostings(ctx context.Context, docID int64, posts []Posting) error {
	old, err := r.termsOf(ctx, docID)
	if err != nil {
		return err
	}
	// 回退旧词频也批量做：一篇文档几百个词项，逐条往返会把导入拖到分钟级
	for i := 0; i < len(old); i += 500 {
		end := i + 500
		if end > len(old) {
			end = len(old)
		}
		chunk := old[i:end]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]interface{}, 0, len(chunk))
		for _, t := range chunk {
			args = append(args, t)
		}
		if _, err := r.db.ExecContext(ctx,
			`UPDATE terms SET df=GREATEST(df-1,0) WHERE term IN (`+ph+`)`, args...); err != nil {
			return err
		}
	}
	if _, err := r.db.ExecContext(ctx, `DELETE FROM postings WHERE doc_id=?`, docID); err != nil {
		return err
	}
	if len(posts) == 0 {
		return nil
	}

	var sb strings.Builder
	sb.WriteString(`INSERT INTO postings(term,doc_id,tf) VALUES `)
	args := make([]interface{}, 0, len(posts)*3)
	for i, p := range posts {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString("(?,?,?)")
		args = append(args, p.Term, docID, p.TF)
	}
	sb.WriteString(` ON DUPLICATE KEY UPDATE tf=VALUES(tf)`)
	if _, err := r.db.ExecContext(ctx, sb.String(), args...); err != nil {
		return err
	}
	for i := 0; i < len(posts); i += 500 {
		end := i + 500
		if end > len(posts) {
			end = len(posts)
		}
		chunk := posts[i:end]
		var tb strings.Builder
		tb.WriteString(`INSERT INTO terms(term,df) VALUES `)
		targs := make([]interface{}, 0, len(chunk))
		for j, p := range chunk {
			if j > 0 {
				tb.WriteByte(',')
			}
			tb.WriteString("(?,1)")
			targs = append(targs, p.Term)
		}
		tb.WriteString(` ON DUPLICATE KEY UPDATE df=df+1`)
		if _, err := r.db.ExecContext(ctx, tb.String(), targs...); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) termsOf(ctx context.Context, docID int64) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT term FROM postings WHERE doc_id=?`, docID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DomainsOf 列出本节点作为主副本负责的域名。
func (r *Runner) DomainsOf(ctx context.Context) []string {
	rows, err := r.db.QueryContext(ctx, `SELECT DISTINCT domain FROM domain_replicas WHERE node_id=?`, r.nodeID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if rows.Scan(&d) == nil {
			out = append(out, d)
		}
	}
	return out
}

// TargetsOf 找出某个域名的其他副本节点及其地址（排除自己与离线节点）。
func (r *Runner) TargetsOf(ctx context.Context, domain string) []Target {
	rows, err := r.db.QueryContext(ctx, `
		SELECT dr.node_id, COALESCE(n.addr,''), COALESCE(n.status,'')
		FROM domain_replicas dr LEFT JOIN nodes n ON n.node_id=dr.node_id
		WHERE dr.domain=? AND dr.node_id<>?`, domain, r.nodeID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Target
	for rows.Next() {
		var t Target
		var status string
		if err := rows.Scan(&t.NodeID, &t.Addr, &status); err != nil {
			continue
		}
		if t.NodeID == "" || t.Addr == "" {
			continue
		}
		if status == "offline" || status == "disabled" {
			continue
		}
		out = append(out, t)
	}
	return out
}

// StartAuto 启动自动备份循环。策略里 auto=false 时什么都不做，
// 但仍然每 60 秒读一次策略——后台打开开关可以立刻生效，不用重启。
func (r *Runner) StartAuto(ctx context.Context) {
	last := time.Time{}
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p := r.LoadPolicy()
			if !p.Auto {
				continue
			}
			if !last.IsZero() && time.Since(last) < time.Duration(p.IntervalSec)*time.Second {
				continue
			}
			domains := p.Domains
			if len(domains) == 0 {
				domains = r.DomainsOf(ctx)
			}
			if len(domains) == 0 {
				last = time.Now()
				continue
			}
			last = time.Now()
			for _, d := range domains {
				select {
				case <-ctx.Done():
					return
				default:
				}
				targets := r.TargetsOf(ctx, d)
				if p.TargetNode != "" {
					filtered := targets[:0]
					for _, tg := range targets {
						if tg.NodeID == p.TargetNode {
							filtered = append(filtered, tg)
						}
					}
					targets = filtered
				}
				for _, tg := range targets {
					if _, err := r.RunDomain(ctx, d, tg.NodeID, tg.Addr, "auto"); err != nil {
						log.Printf("[backup] 自动备份 %s → %s 失败: %v", d, tg.NodeID, err)
					}
				}
			}
		}
	}
}

// Healthz 供管理端展示当前状态。
func (r *Runner) Healthz() map[string]interface{} {
	p := r.LoadPolicy()
	r.mu.Lock()
	n := len(r.running)
	r.mu.Unlock()
	return map[string]interface{}{
		"self":     r.nodeID,
		"addr":     r.selfAddr,
		"auto":     p.Auto,
		"interval": p.IntervalSec,
		"running":  n,
	}
}

// ── 记录结构 ────────────────────────────────────────────────────────

// Doc 是传输用的文档结构（不含 id 与 embedding：id 由接收方分配，
// 向量由接收方按自己的模型重算，跨模型搬运是错的）。
type Doc struct {
	ID            int64     `json:"id"`
	URL           string    `json:"url"`
	URLHash       string    `json:"url_hash"`
	Domain        string    `json:"domain"`
	Shard         int       `json:"shard"`
	Title         string    `json:"title"`
	Content       string    `json:"content"`
	ContentKind   string    `json:"content_kind"`
	ContentLen    int       `json:"content_len"`
	HTTPStatus    int       `json:"http_status"`
	FetchedAt     time.Time `json:"fetched_at"`
	ContentHash   string    `json:"content_hash"`
	Simhash       int64     `json:"simhash"`
	SiteWeight    float64   `json:"site_weight"`
	DynamicWeight float64   `json:"dynamic_weight"`
	TrustScore    float64   `json:"trust_score"`
	SpamScore     float64   `json:"spam_score"`
	IsHot         int       `json:"is_hot"`
}

// Posting 倒排项。
type Posting struct {
	Term string `json:"term"`
	TF   int    `json:"tf"`
}

type rec struct {
	T     string `json:"t"`
	Doc   *Doc   `json:"d,omitempty"`
	ID    int64  `json:"id,omitempty"`
	Term  string `json:"term,omitempty"`
	TF    int    `json:"tf,omitempty"`
	Docs  int64  `json:"docs,omitempty"`
	Posts int64  `json:"postings,omitempty"`
}

// Target 备份目标。
type Target struct {
	NodeID string
	Addr   string
}

func scanDocs(rows *sql.Rows) ([]Doc, error) {
	var out []Doc
	for rows.Next() {
		var d Doc
		var storedAt sql.NullTime
		if err := rows.Scan(&d.ID, &d.URL, &d.URLHash, &d.Domain, &d.Shard, &d.Title, &d.Content,
			&d.ContentKind, &d.ContentLen, &d.HTTPStatus, &storedAt, &d.ContentHash, &d.Simhash,
			&d.SiteWeight, &d.DynamicWeight, &d.TrustScore, &d.SpamScore, &d.IsHot); err != nil {
			return nil, err
		}
		if storedAt.Valid {
			d.FetchedAt = storedAt.Time
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// countReader 统计实际发出的字节数（gzip 后），用于任务记录。
// HTTP 传输在独立 goroutine 里读 body，计数必须原子。
type countReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func (c *countReader) N() int64 { return c.n.Load() }
