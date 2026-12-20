package crawler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"

	"queryza/internal/store"
)

type Task struct {
	ID       int64
	URL      string
	URLHash  string
	Domain   string
	Shard    int
	Depth    int
	Priority int
}

type Frontier struct {
	db     *store.DB
	nodeID string
	max    int // 队列表总行数上限（含已完成历史行），兜底防表无限膨胀
	// maxPending 瞬时待抓上限：只算 status='pending' 的行。sitemap 一次能灌几十万条，
	// 没有这个闸门，库和内存会被瞬间冲爆；到顶就暂停入队，消费掉自然恢复。
	maxPending int
	domains    []string // 本节点负责的域名，非空时只领取这些域名的任务
	sink       *batchWriter

	// 队列长度缓存：原来每次入队都 COUNT(*) 全表
	cMu    sync.Mutex
	cCount int64
	cAt    time.Time
	warnAt time.Time

	// 待抓条数缓存（只算 pending），5 秒一刷
	pMu    sync.Mutex
	pCount int64
	pAt    time.Time

	// 新出现的域名：派发前统一做副本分配，避免「未分配 → 不在白名单 → 永不抓取」
	dMu     sync.Mutex
	newDoms map[string]struct{}

	// 环形游标：按域名轮转领取，避免同一站点占满批次
	cursor string
}

// DrainNewDomains 取出自上次调用以来新入队的域名。
func (f *Frontier) DrainNewDomains() []string {
	f.dMu.Lock()
	defer f.dMu.Unlock()
	if len(f.newDoms) == 0 {
		return nil
	}
	out := make([]string, 0, len(f.newDoms))
	for d := range f.newDoms {
		out = append(out, d)
	}
	f.newDoms = map[string]struct{}{}
	return out
}

func (f *Frontier) noteDomains(tasks []Task) {
	if len(tasks) == 0 {
		return
	}
	f.dMu.Lock()
	if f.newDoms == nil {
		f.newDoms = make(map[string]struct{}, 64)
	}
	for _, t := range tasks {
		if t.Domain != "" {
			f.newDoms[t.Domain] = struct{}{}
		}
	}
	f.dMu.Unlock()
}

func NewFrontier(db *store.DB, nodeID string, max int) *Frontier {
	if max <= 0 {
		max = 500000
	}
	return &Frontier{db: db, nodeID: nodeID, max: max, maxPending: 200000}
}

func (f *Frontier) setSink(w *batchWriter) { f.sink = w }

func URLHash(u string) string {
	h := sha256.Sum256([]byte(u))
	return hex.EncodeToString(h[:])
}

// hostOf 只取规范化主机名（小写、不含端口），避免 example.com:8080 这类写法
// 绕过 allow_domains / block_domains 的域名匹配。
func hostOf(u string) string {
	pu, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return strings.ToLower(pu.Hostname())
}

// Enqueue 批量入队，已存在则忽略。返回新增数量。
func (f *Frontier) Enqueue(ctx context.Context, tasks []Task) (int, error) {
	if len(tasks) == 0 {
		return 0, nil
	}
	room := f.max - int(f.queueLen(ctx))
	if p := f.maxPending - int(f.pendingLen(ctx)); p < room {
		room = p
	}
	if room <= 0 {
		f.warnFull()
		return 0, nil
	}
	if room < len(tasks) {
		tasks = tasks[:room]
	}
	added := 0
	// 多值 INSERT，几百个链接一次往返；分批避免 SQL 过长
	const chunk = 200
	for start := 0; start < len(tasks); start += chunk {
		end := start + chunk
		if end > len(tasks) {
			end = len(tasks)
		}
		batch := tasks[start:end]
		var sb strings.Builder
		sb.Grow(len(batch) * 24)
		sb.WriteString(`INSERT IGNORE INTO crawl_queue(url,url_hash,domain,shard,depth,priority,status,node_id) VALUES `)
		args := make([]interface{}, 0, len(batch)*6)
		for i, t := range batch {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`(?,?,?,?,?,?,'pending','')`)
			if t.URLHash == "" {
				t.URLHash = URLHash(t.URL)
			}
			args = append(args, t.URL, t.URLHash, t.Domain, t.Shard, t.Depth, t.Priority)
		}
		r, err := f.db.ExecContext(ctx, sb.String(), args...)
		if err != nil {
			continue
		}
		if n, _ := r.RowsAffected(); n > 0 {
			added += int(n)
		}
	}
	if added > 0 {
		f.noteDomains(tasks)
		f.cMu.Lock()
		f.cCount += int64(added)
		f.cAt = time.Now()
		f.cMu.Unlock()
	}
	return added, nil
}

// queueLen 队列长度，30 秒缓存并随入队增量更新。
func (f *Frontier) queueLen(ctx context.Context) int64 {
	f.cMu.Lock()
	if time.Since(f.cAt) < 30*time.Second {
		n := f.cCount
		f.cMu.Unlock()
		return n
	}
	f.cMu.Unlock()

	var cnt int64
	f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM crawl_queue`).Scan(&cnt)
	f.cMu.Lock()
	f.cCount, f.cAt = cnt, time.Now()
	f.cMu.Unlock()
	return cnt
}

// SetMaxPending 设置瞬时待抓上限（<=0 表示用默认 200000）。
func (f *Frontier) SetMaxPending(n int) {
	if n <= 0 {
		n = 200000
	}
	f.maxPending = n
}

// cachedPending 只读缓存，不触发查询——给 Stats 用，避免每次查统计都打一次 COUNT。
func (f *Frontier) cachedPending() int64 {
	f.pMu.Lock()
	defer f.pMu.Unlock()
	return f.pCount
}

// Pending 当前待抓条数（走同一份缓存，不额外压库）。
func (f *Frontier) Pending(ctx context.Context) int { return int(f.pendingLen(ctx)) }

// MaxPending 瞬时待抓上限。
func (f *Frontier) MaxPending() int { return f.maxPending }

// pendingLen 只统计待抓行。和 queueLen 分开缓存：前者看「积压」，
// 后者看表体积，两者涨落节奏不同，混在一起算会让闸门失灵。
func (f *Frontier) pendingLen(ctx context.Context) int64 {
	f.pMu.Lock()
	if time.Since(f.pAt) < 5*time.Second {
		n := f.pCount
		f.pMu.Unlock()
		return n
	}
	f.pMu.Unlock()

	var cnt int64
	f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM crawl_queue WHERE status='pending'`).Scan(&cnt)
	f.pMu.Lock()
	f.pCount, f.pAt = cnt, time.Now()
	f.pMu.Unlock()
	return cnt
}

// warnFull 队列顶到上限时提示一次（60 秒节流），否则使用者只会看到「抓取变慢了」。
func (f *Frontier) warnFull() {
	f.cMu.Lock()
	last := f.warnAt
	if time.Since(last) < time.Minute {
		f.cMu.Unlock()
		return
	}
	f.warnAt = time.Now()
	f.cMu.Unlock()
	log.Printf("[queue] 待抓队列已达上限 %d，暂停入队（消费后自动恢复）", f.maxPending)
}

// SetDomains 限定本节点可领取的域名；传 nil 表示不限制。
func (f *Frontier) SetDomains(ds []string) { f.domains = ds }

// Lease 原子领取任务。
// 按域名排序 + 环形游标领取：同一站点的链接在队列里往往成百上千连在一起，
// 若按优先级顺序领，会被单个站点占满批次，抓取并发退化成 1-2 个域名。
func (f *Frontier) Lease(ctx context.Context, n int) ([]Task, error) {
	if n <= 0 {
		n = 1
	}
	tasks, err := f.leaseFrom(ctx, f.cursor, n)
	if err != nil {
		return nil, err
	}
	if len(tasks) == 0 && f.cursor != "" {
		// 游标已到队尾，回绕到队首
		f.cursor = ""
		return f.leaseFrom(ctx, "", n)
	}
	if len(tasks) > 0 {
		f.cursor = tasks[len(tasks)-1].Domain
	}
	return tasks, nil
}

func (f *Frontier) leaseFrom(ctx context.Context, after string, n int) ([]Task, error) {
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q := `SELECT id,url,url_hash,domain,shard,depth,priority FROM crawl_queue WHERE status='pending'`
	var args []interface{}
	if len(f.domains) > 0 && len(f.domains) <= 800 {
		q += ` AND domain IN (` + placeholders(len(f.domains)) + `)`
		for _, d := range f.domains {
			args = append(args, d)
		}
	}
	if after != "" {
		q += ` AND domain > ?`
		args = append(args, after)
	}
	q += ` ORDER BY domain ASC, priority DESC, id ASC LIMIT ? FOR UPDATE SKIP LOCKED`
	args = append(args, n)

	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var tasks []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.URL, &t.URLHash, &t.Domain, &t.Shard, &t.Depth, &t.Priority); err == nil {
			tasks = append(tasks, t)
		}
	}
	rows.Close()
	if len(tasks) == 0 {
		return nil, nil
	}
	// 批量改状态，一条 SQL 代替逐行 UPDATE
	var sb strings.Builder
	sb.WriteString(`UPDATE crawl_queue SET status='fetching', node_id=?, updated_at=NOW() WHERE id IN (`)
	uargs := make([]interface{}, 0, len(tasks)+1)
	uargs = append(uargs, f.nodeID)
	for i, t := range tasks {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('?')
		uargs = append(uargs, t.ID)
	}
	sb.WriteByte(')')
	if _, err := tx.ExecContext(ctx, sb.String(), uargs...); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return tasks, nil
}

// Release 把任务放回队列（非本节点负责的域名用）
func (f *Frontier) Release(ctx context.Context, id int64) {
	if f.sink != nil {
		f.sink.queue(id, "pending", -1)
		return
	}
	f.db.ExecContext(ctx, `UPDATE crawl_queue SET status='pending', updated_at=NOW() WHERE id=?`, id)
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	b := make([]byte, 0, n*2)
	for i := 0; i < n; i++ {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, '?')
	}
	return string(b)
}

func (f *Frontier) Done(ctx context.Context, id int64) {
	if f.sink != nil {
		f.sink.queue(id, "done", -1)
		return
	}
	f.db.ExecContext(ctx, `UPDATE crawl_queue SET status='done', updated_at=NOW() WHERE id=?`, id)
}

func (f *Frontier) Fail(ctx context.Context, id int64, retries int) {
	status := "pending"
	if retries >= 3 {
		status = "error"
	}
	if f.sink != nil {
		f.sink.queue(id, status, retries)
		return
	}
	f.db.ExecContext(ctx, `UPDATE crawl_queue SET status=?, retries=?, updated_at=NOW() WHERE id=?`, status, retries, id)
}

func (f *Frontier) ResetStuck(ctx context.Context, olderThan time.Duration) {
	f.db.ExecContext(ctx, `UPDATE crawl_queue SET status='pending', updated_at=NOW()
		WHERE status='fetching' AND updated_at < DATE_SUB(NOW(), INTERVAL ? SECOND)`, int(olderThan.Seconds()))
}

func (f *Frontier) Stats(ctx context.Context) map[string]int64 {
	out := map[string]int64{"pending": 0, "fetching": 0, "done": 0, "error": 0}
	rows, err := f.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM crawl_queue GROUP BY status`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		var c int64
		if rows.Scan(&s, &c) == nil {
			out[s] = c
		}
	}
	return out
}
