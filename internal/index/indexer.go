package index

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"

	"queryza/internal/config"
	"queryza/internal/store"
)

type Indexer struct {
	db       *store.DB
	cache    store.Cache
	limits   config.LimitsConfig
	embedder *Embedder
	// writeMu 串行化单篇回落写入：单篇文档会锁上千个 term 行，
	// 并发事务极易交叉死锁。常规路径都走批量引擎，这里只做兜底。
	writeMu sync.Mutex
	// batch 攒批写入引擎：把每篇一次的 redo fsync 摊到几十篇上
	batch *batcher
	// mem 内存倒排，写入成功后同步增量，检索立即可见
	mem *MemIndex
	// vec HNSW 向量索引，向量写入成功后同步增量
	vec *VecIndex
	// embedQ 向量化队列：按批合并，避免每篇文档开一个 goroutine 把本地模型打满
	embedQ chan embedJob
	// backfillMu 串行化历史向量补齐（自动 + 手动）
	backfillMu sync.Mutex
	backfillOn sync.Once
	// 补齐进度（原子计数，供后台轮询）
	bfRunning atomic.Bool
	bfDone    atomic.Int64
	bfTotal   atomic.Int64
}

// SetMemIndex 挂载内存倒排索引（可为 nil）。
func (ix *Indexer) SetMemIndex(m *MemIndex) { ix.mem = m }

// Mem 返回内存索引，供权重调整后同步。
func (ix *Indexer) Mem() *MemIndex { return ix.mem }

// SetVectorIndex 挂载 HNSW 向量索引（可为 nil）。
func (ix *Indexer) SetVectorIndex(v *VecIndex) { ix.vec = v }

// Vec 返回向量索引。
func (ix *Indexer) Vec() *VecIndex { return ix.vec }

func NewIndexer(db *store.DB, cache store.Cache, limits config.LimitsConfig, embedder *Embedder) *Indexer {
	ix := &Indexer{db: db, cache: cache, limits: limits, embedder: embedder}
	ix.batch = newBatcher(ix)
	ix.embedQ = make(chan embedJob, 8192)
	go ix.embedWorker()
	return ix
}

type embedJob struct {
	id     int64
	domain string
	text   string
}

func (ix *Indexer) Embedder() *Embedder { return ix.embedder }

// IndexDocument 写入正排、倒排、词项统计，并刷新 Redis 热数据。
// 常规路径交给批量引擎（40ms 窗口 / 64 篇一提交），单篇自动回落带重试。
func (ix *Indexer) IndexDocument(ctx context.Context, doc *store.Document, tokens []string) error {
	var err error
	if ix.batch != nil {
		err = ix.batch.submit(ctx, doc, tokens)
	} else {
		err = ix.indexSingle(ctx, doc, tokens)
	}
	if err != nil {
		return err
	}
	ix.afterIndex(ctx, doc, tokens)
	return nil
}

// indexSingle 单篇写入 + 有限重试（死锁 1213 / 锁等待 1205）。
func (ix *Indexer) indexSingle(ctx context.Context, doc *store.Document, tokens []string) error {
	ix.writeMu.Lock()
	defer ix.writeMu.Unlock()

	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(15*attempt) * time.Millisecond):
			}
		}
		err := ix.indexOnce(ctx, doc, tokens)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable(err) {
			return err
		}
	}
	return lastErr
}

// retryable 判断是否为死锁 / 锁等待超时
func retryable(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1213 || me.Number == 1205
	}
	return false
}

func (ix *Indexer) indexOnce(ctx context.Context, doc *store.Document, tokens []string) error {
	tf := make(map[string]int, len(tokens))
	for _, t := range tokens {
		if t != "" {
			tf[t]++
		}
	}
	if len(tf) == 0 {
		return nil
	}

	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `INSERT INTO documents
		(url,url_hash,domain,shard,title,content,content_kind,content_len,http_status,fetched_at,content_hash,simhash,
		 site_weight,dynamic_weight,trust_score,spam_score,is_hot,index_status)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1)
		ON DUPLICATE KEY UPDATE
		 title=VALUES(title),content=VALUES(content),content_kind=VALUES(content_kind),content_len=VALUES(content_len),
		 http_status=VALUES(http_status),fetched_at=VALUES(fetched_at),content_hash=VALUES(content_hash),
		 simhash=VALUES(simhash),site_weight=VALUES(site_weight),shard=VALUES(shard),index_status=1,id=LAST_INSERT_ID(id)`,
		doc.URL, doc.URLHash, doc.Domain, doc.Shard, doc.Title, doc.Content, doc.ContentKindOrDefault(), doc.ContentLen, doc.HTTPStatus,
		doc.FetchedAt, doc.ContentHash, doc.SimHash, doc.SiteWeight, doc.DynamicWeight, doc.TrustScore, doc.SpamScore, b2i(doc.IsHot))
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	// PostgreSQL 没有 LAST_INSERT_ID / LastInsertId 语义（尤其是 ON CONFLICT 命中时），
	// 按唯一键回查一次主键；MySQL 保持原路径，不多一次查询。
	if id == 0 {
		if err := tx.QueryRowContext(ctx, `SELECT id FROM documents WHERE url_hash=? LIMIT 1`,
			doc.URLHash).Scan(&id); err != nil {
			return err
		}
	}
	doc.ID = id

	if _, err := tx.ExecContext(ctx, `DELETE FROM postings WHERE doc_id=?`, id); err != nil {
		return err
	}

	// 按 term 字典序写入，固定加锁顺序，避免并发事务交叉等待
	terms := make([]string, 0, len(tf))
	for t := range tf {
		// term 列宽 80，超长词直接丢弃，避免整篇索引失败
		if len([]rune(t)) > 80 {
			continue
		}
		terms = append(terms, t)
	}
	sort.Strings(terms)

	// 批量多值写入：原实现每个词两次独立 INSERT，一篇 600 词要 1200 次往返，
	// 现在按 400 行一批，往返次数降到个位数。
	const chunk = 400
	for start := 0; start < len(terms); start += chunk {
		end := start + chunk
		if end > len(terms) {
			end = len(terms)
		}
		var sb strings.Builder
		sb.Grow((end - start) * 20)
		sb.WriteString(`INSERT IGNORE INTO postings(term,doc_id,tf) VALUES `)
		args := make([]interface{}, 0, (end-start)*3)
		for i := start; i < end; i++ {
			if i > start {
				sb.WriteByte(',')
			}
			sb.WriteString(`(?,?,?)`)
			args = append(args, terms[i], id, tf[terms[i]])
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}

		var tb strings.Builder
		tb.Grow((end - start) * 16)
		tb.WriteString(`INSERT INTO terms(term,df) VALUES `)
		targs := make([]interface{}, 0, (end-start)*2)
		for i := start; i < end; i++ {
			if i > start {
				tb.WriteByte(',')
			}
			tb.WriteString(`(?,?)`)
			targs = append(targs, terms[i], tf[terms[i]])
		}
		tb.WriteString(` ON DUPLICATE KEY UPDATE df=df+VALUES(df)`)
		if _, err := tx.ExecContext(ctx, tb.String(), targs...); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	doc.IndexStatus = 1
	return nil
}

// afterIndex 刷热榜。原来这里还会把整篇文档（含正文）JSON 序列化写进 Redis，
// 但没有任何读取方，纯属浪费带宽与 CPU，已移除。
func (ix *Indexer) afterIndex(ctx context.Context, doc *store.Document, tokens []string) {
	if ix.mem != nil && doc.ID != 0 && len(tokens) > 0 {
		ix.mem.Add(doc.ID, &DocMeta{
			DL: int32(doc.ContentLen), Site: float32(doc.SiteWeight), Dyn: float32(doc.DynamicWeight),
			Trust: float32(doc.TrustScore), Spam: float32(doc.SpamScore), Fetched: doc.FetchedAt.Unix(),
		}, tokens)
	}
	if ix.cache == nil || doc.ID == 0 {
		return
	}
	ix.cache.ZAddScored(ctx, "qz:hot:docs", redisScore(time.Now()), itoa(doc.ID))
	// 裁剪低频调用，避免每篇一次往返
	if doc.ID%64 == 0 {
		ix.cache.ZTrim(ctx, "qz:hot:docs", int64(ix.limits.MaxRedisDocs))
	}
	if ix.embedder != nil && ix.embedder.Enabled() && doc.ID != 0 {
		text := doc.Title + "\n" + doc.Content
		select {
		case ix.embedQ <- embedJob{id: doc.ID, domain: doc.Domain, text: text}:
		default:
			// 队列满时丢弃：历史补齐任务会把漏掉的文档补回来
		}
	}
}

// embedWorker 按批向量化：最多等 60ms 攒一批，再一次性送入模型。
func (ix *Indexer) embedWorker() {
	for job := range ix.embedQ {
		batch := []embedJob{job}
		size := 8
		if ix.embedder != nil {
			size = ix.embedder.BatchSize()
		}
		timer := time.NewTimer(60 * time.Millisecond)
	collect:
		for len(batch) < size {
			select {
			case j, ok := <-ix.embedQ:
				if !ok {
					break collect
				}
				batch = append(batch, j)
			case <-timer.C:
				break collect
			}
		}
		timer.Stop()
		if ix.embedder == nil || !ix.embedder.Enabled() {
			continue
		}
		texts := make([]string, len(batch))
		for i, b := range batch {
			texts[i] = truncateRunes(b.text, 4000)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		vecs, err := ix.embedder.EmbedBatch(ctx, texts)
		cancel()
		if err != nil || len(vecs) != len(batch) {
			continue
		}
		tx, err := ix.db.Begin()
		if err != nil {
			continue
		}
		stmt, err := tx.Prepare(`UPDATE documents SET embedding=?, embedding_dim=? WHERE id=?`)
		if err != nil {
			tx.Rollback()
			continue
		}
		for i, b := range batch {
			if len(vecs[i]) == 0 {
				continue
			}
			stmt.ExecContext(context.Background(), FloatsToBytes(vecs[i]), len(vecs[i]), b.id)
		}
		stmt.Close()
		if err := tx.Commit(); err != nil {
			continue
		}
		if ix.vec != nil {
			for i, b := range batch {
				if len(vecs[i]) > 0 {
					ix.vec.Add(b.id, b.domain, vecs[i])
				}
			}
		}
	}
}

// StartAutoBackfill 在向量模型就绪后自动补齐历史文档（每轮有上限，避免打满 CPU）。
func (ix *Indexer) StartAutoBackfill(ctx context.Context) {
	ix.backfillOn.Do(func() {
		go func() {
			t := time.NewTicker(20 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
				if ix.embedder == nil || !ix.embedder.Enabled() {
					continue
				}
				if !ix.embedder.Config().AutoBackfill {
					continue
				}
				n, _ := ix.BackfillEmbeddings(ctx, 2000)
				if n == 0 {
					time.Sleep(40 * time.Second)
				}
			}
		}()
	})
}

// BackfillEmbeddings 为 embedding 为空的历史文档补向量。
func (ix *Indexer) BackfillEmbeddings(ctx context.Context, limit int) (int, error) {
	if ix.embedder == nil || !ix.embedder.Enabled() {
		return 0, errors.New("向量模型未启用")
	}
	if limit <= 0 {
		limit = 5000
	}
	ix.backfillMu.Lock()
	defer ix.backfillMu.Unlock()
	ix.bfRunning.Store(true)
	ix.bfDone.Store(0)
	ix.bfTotal.Store(int64(limit))
	defer ix.bfRunning.Store(false)

	done := 0
	batch := 32
	for done < limit {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		rows, err := ix.db.QueryContext(ctx, `SELECT id,domain,title,LEFT(content,6000) FROM documents
			WHERE embedding IS NULL ORDER BY id LIMIT ?`, batch)
		if err != nil {
			return done, err
		}
		type item struct {
			id     int64
			domain string
			title  string
			body   string
		}
		var items []item
		for rows.Next() {
			var it item
			if rows.Scan(&it.id, &it.domain, &it.title, &it.body) == nil {
				items = append(items, it)
			}
		}
		rows.Close()
		if len(items) == 0 {
			// 没有待补的文档：把总量对齐成实际处理量，避免后台出现「0 / 2000」
			ix.bfTotal.Store(int64(done))
			return done, nil
		}
		texts := make([]string, len(items))
		for i, it := range items {
			texts[i] = truncateRunes(it.title+"\n"+it.body, 4000)
		}
		vecs, err := ix.embedder.EmbedBatch(ctx, texts)
		if err != nil {
			return done, err
		}
		tx, err := ix.db.Begin()
		if err != nil {
			return done, err
		}
		stmt, err := tx.Prepare(`UPDATE documents SET embedding=?, embedding_dim=? WHERE id=?`)
		if err != nil {
			tx.Rollback()
			return done, err
		}
		for i, it := range items {
			if i >= len(vecs) || len(vecs[i]) == 0 {
				continue
			}
			stmt.ExecContext(ctx, FloatsToBytes(vecs[i]), len(vecs[i]), it.id)
			done++
			ix.bfDone.Store(int64(done))
		}
		stmt.Close()
		if err := tx.Commit(); err != nil {
			return done, err
		}
		if ix.vec != nil {
			for i, it := range items {
				if i < len(vecs) && len(vecs[i]) > 0 {
					ix.vec.Add(it.id, it.domain, vecs[i])
				}
			}
		}
		if done < limit {
			time.Sleep(120 * time.Millisecond)
		}
	}
	return done, nil
}

// BackfillProgress 返回当前补齐进度。
func (ix *Indexer) BackfillProgress() (done, total int64, running bool) {
	return ix.bfDone.Load(), ix.bfTotal.Load(), ix.bfRunning.Load()
}

// EmbeddingStats 返回文档总量与已向量化数量。
func (ix *Indexer) EmbeddingStats(ctx context.Context) (total, embedded int64) {
	ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents`).Scan(&total)
	ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM documents WHERE embedding IS NOT NULL`).Scan(&embedded)
	return
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func FloatToBytes(f float32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, math.Float32bits(f))
	return b
}

func FloatsToBytes(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

func BytesToFloats(b []byte) []float32 {
	n := len(b) / 4
	v := make([]float32, n)
	for i := 0; i < n; i++ {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

func redisScore(t time.Time) float64 { return float64(t.Unix()) }

func itoa(i int64) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	p := len(b)
	for i > 0 {
		p--
		b[p] = byte('0' + i%10)
		i /= 10
	}
	return string(b[p:])
}

// b2i 布尔转 0/1。PG 的 int2 列不接受 bool 参数（pgx 严格编码），
// MySQL 虽然能隐式转换，但统一按整数传更省心。
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
