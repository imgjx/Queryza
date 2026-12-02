package search

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"queryza/internal/algo"
	"queryza/internal/config"
	"queryza/internal/index"
	"queryza/internal/store"
)

type Searcher struct {
	db       *store.DB
	cache    store.Cache
	cfg      atomic.Pointer[config.SearchConfig]
	embedder *index.Embedder
	nodeID   string
	mem      *index.MemIndex
	vec      *index.VecIndex
	// hotMax 热门查询保活缓存容量（条数），0 关闭；节点独立配置可覆盖并热生效
	hotMax atomic.Int64
	// cfgVer 配置版本：权重一变缓存键就变，旧结果立刻失效，无需等 60 秒过期
	cfgVer atomic.Int64

	// 语料统计缓存（N 与 avgdl）。BM25 的这两个量只随入库量缓慢变化，
	// 却要一条 COUNT(*)+AVG(content_len) 才能拿到——7 万行全表扫实测 8.8 秒，
	// 每个查询都付一次，检索延迟就从几十毫秒变成十秒。缓存 60 秒足够。
	statMu sync.Mutex
	statN  int
	statDL float64
	statAt time.Time
}

// corpusStats 返回 (文档数, 平均正文长度)，60 秒内复用。
func (s *Searcher) corpusStats(ctx context.Context) (int, float64) {
	s.statMu.Lock()
	if s.statN > 0 && time.Since(s.statAt) < 60*time.Second {
		n, dl := s.statN, s.statDL
		s.statMu.Unlock()
		return n, dl
	}
	s.statMu.Unlock()

	var n int
	var avg float64
	s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(AVG(content_len),1) FROM documents WHERE index_status=1`).Scan(&n, &avg)
	if avg <= 0 {
		avg = 1
	}
	if n > 0 {
		s.statMu.Lock()
		s.statN, s.statDL, s.statAt = n, avg, time.Now()
		s.statMu.Unlock()
	}
	return n, avg
}

// sc 取当前生效的搜索配置。
// 早先这里存的是 SearchConfig 值拷贝，后台调权重只改了 Server 侧那份，
// 检索器始终跑启动时的旧值——表现为「权重怎么调排序都不变」。
func (s *Searcher) sc() *config.SearchConfig { return s.cfg.Load() }

// SetConfig 热替换搜索配置（后台保存配置后调用），进行中的查询不受影响。
func (s *Searcher) SetConfig(c config.SearchConfig) {
	s.cfg.Store(&c)
	s.cfgVer.Add(1)
}

// hotQueryMin 是「热门」的门槛：同一查询当天被搜到第 hotQueryMin 次时，
// 它的结果才会被被动写进保活缓存——冷门查询不占缓存空间。
const hotQueryMin = 3

func New(db *store.DB, cache store.Cache, cfg config.SearchConfig, embedder *index.Embedder, nodeID string) *Searcher {
	s := &Searcher{db: db, cache: cache, embedder: embedder, nodeID: nodeID}
	s.cfg.Store(&cfg)
	s.hotMax.Store(500)
	return s
}

// SetHotCacheMax 设置热门查询缓存容量（后台按节点调整后热生效）。
func (s *Searcher) SetHotCacheMax(n int64) {
	if n < 0 {
		n = 0
	}
	s.hotMax.Store(n)
}

// SetMemIndex 挂载内存倒排索引；就绪后检索走内存，否则回落 SQL。
func (s *Searcher) SetMemIndex(m *index.MemIndex) { s.mem = m }

// SetVectorIndex 挂载 HNSW 向量索引；就绪后向量召回走图，否则回落全表扫描。
func (s *Searcher) SetVectorIndex(v *index.VecIndex) { s.vec = v }

type Result struct {
	Query  string            `json:"query"`
	Tokens []string          `json:"tokens"`
	Mode   string            `json:"mode"`
	Total  int               `json:"total"`
	TookMS int               `json:"took_ms"`
	Hits   []store.SearchHit `json:"hits"`
	Cached bool              `json:"cached"`
	NodeID string            `json:"node_id"`
	// 分页元信息：page 从 1 开始，pages 为总页数（total 为真实召回量）
	Page  int `json:"page"`
	Size  int `json:"size"`
	Pages int `json:"pages"`
	// Degraded 记录本次检索失败的节点，便于观察集群健康
	Degraded []string `json:"degraded,omitempty"`
}

// Paginate 按 page/size 设置分页元信息（不修改 Hits）。
func (r *Result) Paginate(page, size int) {
	if size <= 0 {
		size = 10
	}
	if page <= 0 {
		page = 1
	}
	r.Page, r.Size = page, size
	if r.Total <= 0 {
		r.Pages = 0
	} else {
		r.Pages = (r.Total + size - 1) / size
	}
}

func (s *Searcher) SearchLocal(ctx context.Context, query string, topK int) (*Result, error) {
	return s.search(ctx, query, topK, nil)
}

// SearchLocalWithin 只在本节点负责的域名内检索。
// allow 为 nil 表示不限制；空 map 表示一个域名都不属于本节点，直接返回空。
func (s *Searcher) SearchLocalWithin(ctx context.Context, query string, topK int, allow map[string]bool) (*Result, error) {
	if allow != nil && len(allow) == 0 {
		return &Result{Query: query, Hits: []store.SearchHit{}, NodeID: s.nodeID}, nil
	}
	return s.search(ctx, query, topK, allow)
}

func (s *Searcher) search(ctx context.Context, query string, topK int, allow map[string]bool) (*Result, error) {
	start := time.Now()
	query = strings.TrimSpace(query)
	if query == "" {
		return &Result{Query: query, Hits: []store.SearchHit{}}, nil
	}
	if topK <= 0 {
		topK = s.sc().TopK
	}

	ck := "qz:q:" + hashHex(s.nodeID+"|"+query+"|"+fmt.Sprint(topK)+"|"+fmt.Sprint(s.cfgVer.Load()))
	// 带域名过滤时结果依赖副本分配，不走共享缓存
	if s.cache != nil && allow == nil {
		// 先查热门查询保活缓存（被动写入、命中续保活），再查 60 秒短缓存
		if b, ok := s.cache.HotQueryGet(ctx, s.nodeID, ck); ok {
			var r Result
			if json.Unmarshal(b, &r) == nil {
				r.Cached = true
				return &r, nil
			}
		}
		if b, ok := s.cache.GetJSON(ctx, ck); ok {
			var r Result
			if json.Unmarshal(b, &r) == nil {
				r.Cached = true
				return &r, nil
			}
		}
	}

	tokens := algo.Tokenize(query)
	if len(tokens) == 0 {
		tokens = []string{strings.ToLower(query)}
	}

	// 内存索引就绪时走内存检索（毫秒级），否则回落 SQL
	if s.mem != nil && s.mem.Ready() {
		return s.searchMem(ctx, query, tokens, topK, allow, ck, start)
	}

	N, avgdl := s.corpusStats(ctx)

	kw := map[int64]float64{}
	if N > 0 {
		ph := placeholders(len(tokens))
		args := toArgs(tokens)
		dfs := map[string]int{}
		if rows, err := s.db.QueryContext(ctx, `SELECT term,df FROM terms WHERE term IN (`+ph+`)`, args...); err == nil {
			for rows.Next() {
				var t string
				var d int
				if rows.Scan(&t, &d) == nil {
					dfs[t] = d
				}
			}
			rows.Close()
		}
		if rows, err := s.db.QueryContext(ctx, `SELECT p.doc_id,p.term,p.tf,d.content_len
			FROM postings p JOIN documents d ON d.id=p.doc_id
			WHERE p.term IN (`+ph+`)`, args...); err == nil {
			for rows.Next() {
				var did int64
				var term string
				var tf, dl int
				if rows.Scan(&did, &term, &tf, &dl) == nil {
					df := dfs[term]
					if df <= 0 {
						df = 1
					}
					kw[did] += algo.BM25(tf, df, dl, avgdl, N, s.sc().BM25K1, s.sc().BM25B)
				}
			}
			rows.Close()
		}
	}

	vec := map[int64]float64{}
	mode := "keyword"
	if s.sc().Hybrid && s.embedder != nil && s.embedder.Enabled() {
		if qv, err := s.embedder.EmbedQuery(ctx, query); err == nil && len(qv) > 0 {
			mode = "hybrid"
			vec = s.vectorScores(ctx, qv, vecCandidates, allow)
		}
	}

	kwN := NormalizeMap(kw)
	vecN := NormalizeMap(vec)
	cand := map[int64]float64{}
	for id, v := range kwN {
		cand[id] += v * s.sc().KeywordWeight
	}
	for id, v := range vecN {
		cand[id] += v * s.sc().VectorWeight
	}
	if len(cand) == 0 {
		r := &Result{Query: query, Tokens: tokens, Mode: mode, Total: 0, TookMS: int(time.Since(start).Milliseconds()), Hits: []store.SearchHit{}, NodeID: s.nodeID}
		return r, nil
	}

	limit := topK
	if s.sc().RerankTopN > limit {
		limit = s.sc().RerankTopN
	}
	if limit > 500 {
		limit = 500
	}
	ids := topN(cand, limit)

	hits, err := s.loadHits(ctx, ids, cand, kw, vec, tokens, allow)
	if err != nil {
		return nil, err
	}

	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	total := len(cand)
	if len(hits) > topK {
		hits = hits[:topK]
	}

	res := &Result{Query: query, Tokens: tokens, Mode: mode, Total: total, TookMS: int(time.Since(start).Milliseconds()), Hits: hits, NodeID: s.nodeID}
	if allow == nil {
		s.storeResult(ctx, ck, query, res)
	}
	return res, nil
}

// storeResult 写两级缓存：60 秒短缓存人人有份；保活缓存只收热门查询——
// 同一查询当天被搜到第 hotQueryMin 次，结果才被动转入长存，超过容量由 Redis
// 按「最久没人查」淘汰。全量数据永远只在 MySQL，Redis 不做数据库的替代。
func (s *Searcher) storeResult(ctx context.Context, ck, query string, res *Result) {
	if s.cache == nil {
		return
	}
	b, err := json.Marshal(res)
	if err != nil {
		return
	}
	s.cache.SetJSON(ctx, ck, b, 60*time.Second)
	if s.hotMax.Load() > 0 && s.cache.IncrHot(ctx, query) >= hotQueryMin {
		s.cache.HotQueryPut(ctx, s.nodeID, ck, b, s.hotMax.Load())
	}
}

func (s *Searcher) loadHits(ctx context.Context, ids []int64, cand, kw, vec map[int64]float64, tokens []string, allow map[string]bool) ([]store.SearchHit, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ph := placeholders(len(ids))
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,url,title,domain,LEFT(content,6000),fetched_at,
		site_weight,dynamic_weight,trust_score,spam_score
		FROM documents WHERE id IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []store.SearchHit
	for rows.Next() {
		var id int64
		var url, title, domain, content string
		var fetched time.Time
		var site, dyn, trust, spam float64
		if err := rows.Scan(&id, &url, &title, &domain, &content, &fetched, &site, &dyn, &trust, &spam); err != nil {
			continue
		}
		if allow != nil && !allow[domain] {
			continue
		}
		age := time.Since(fetched).Hours() / 24
		fresh := math.Exp(-age / 30)
		tb, pb := positionalBoost(title, content, tokens)
		// 位置/标题权重乘性放大「相关性分」，而不是整体加一个常数：
		// 加性写法下每条命中都吃到同样的 0.8+0.6，差距被抹平，实测排序完全不敏感。
		rel := cand[id] * (1 + s.sc().TitleWeight*tb + s.sc().PositionWeight*pb)
		score := rel + s.sc().SiteWeightW*site + s.sc().DynamicWeightW*dyn +
			s.sc().TrustWeightW*trust - s.sc().SpamPenaltyW*spam + s.sc().FreshnessW*fresh

		src := "keyword"
		if _, ok := vec[id]; ok && s.sc().Hybrid {
			if _, ok2 := kw[id]; ok2 {
				src = "hybrid"
			} else {
				src = "vector"
			}
		}
		hits = append(hits, store.SearchHit{
			DocID: id, URL: url, Title: title, Domain: domain,
			Snippet: snippet(content, tokens, s.sc().SnippetLen),
			Score:   round4(score), BM25: round4(kw[id]), Vector: round4(vec[id]),
			SiteWeight: site, FetchedAt: fetched.Format("2006-01-02 15:04"), Source: src,
		})
	}
	return hits, nil
}

// snippet 生成 Bing 式摘要：取正文开头前缀（折叠空白），超长截断加省略号。
// 不再围绕命中词截取窗口——用户要求「显示内容前缀」。
func snippet(content string, tokens []string, n int) string {
	if n <= 0 {
		n = 160
	}
	_ = tokens
	s := strings.Join(strings.Fields(content), " ")
	if s == "" {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}

// positionalBoost 计算两条与「关键词靠前」相关的加权：
//   - titleB：查询词命中标题的比例（0~1），标题命中越多越高；
//   - posB：查询词在正文中首次出现越靠前越高（分段衰减，前 200 字满分）。
func positionalBoost(title, content string, tokens []string) (titleB, posB float64) {
	if len(tokens) == 0 {
		return 0, 0
	}
	lt := strings.ToLower(title)
	lc := strings.ToLower(content)
	hit := 0
	for _, t := range tokens {
		if t != "" && strings.Contains(lt, t) {
			hit++
		}
	}
	titleB = float64(hit) / float64(len(tokens))

	first := -1
	for _, t := range tokens {
		if t == "" {
			continue
		}
		if idx := strings.Index(lc, t); idx >= 0 {
			if first < 0 || idx < first {
				first = idx
			}
		}
	}
	posB = posScore(first)
	return titleB, posB
}

// posScore 把「首次命中偏移」映射成位置分。
// 早期用 1-first/总长 计算：长文里前 300 字和 5000 字都是 0.99，
// 几乎恒定不变，等于没做位置加权。这里改成分段衰减——越靠前越高，
// 且前 200 字给满分，符合「开头出现即最相关」的直觉。
func posScore(first int) float64 {
	switch {
	case first < 0:
		return 0
	case first <= 200:
		return 1.0
	case first <= 600:
		return 0.85
	case first <= 1200:
		return 0.7
	case first <= 2500:
		return 0.5
	case first <= 5000:
		return 0.35
	default:
		return 0.2
	}
}

func NormalizeMap(m map[int64]float64) map[int64]float64 {
	out := make(map[int64]float64, len(m))
	if len(m) == 0 {
		return out
	}
	mn, mx := math.Inf(1), math.Inf(-1)
	for _, v := range m {
		if v < mn {
			mn = v
		}
		if v > mx {
			mx = v
		}
	}
	span := mx - mn
	for k, v := range m {
		if span <= 1e-12 {
			// 所有候选同分（含只有 1 个候选）：给满分而不是 0，
			// 否则单命中页会因归一化失效被打到 0 分——这是旧算法不靠谱的主因。
			out[k] = 1.0
		} else {
			out[k] = (v - mn) / span
		}
	}
	return out
}

func topN(m map[int64]float64, n int) []int64 {
	type kv struct {
		id int64
		v  float64
	}
	arr := make([]kv, 0, len(m))
	for k, v := range m {
		arr = append(arr, kv{k, v})
	}
	sort.Slice(arr, func(i, j int) bool { return arr[i].v > arr[j].v })
	if n > len(arr) {
		n = len(arr)
	}
	out := make([]int64, n)
	for i := 0; i < n; i++ {
		out[i] = arr[i].id
	}
	return out
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func toArgs(ss []string) []interface{} {
	a := make([]interface{}, len(ss))
	for i, s := range ss {
		a[i] = s
	}
	return a
}

func hashHex(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func round4(f float64) float64 { return math.Round(f*10000) / 10000 }
