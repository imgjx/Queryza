package index

// VecIndex 是检索侧的向量索引：HNSW 图常驻内存，替代"全表拉向量 + 暴力余弦"。
// 图由 C++ 的 hnswlib 维护（见 internal/index/hnsw_cgo.go），
// 这里负责：从库里构建、增量写入、按节点域名过滤、维度切换重建、统计。

import (
	"context"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"queryza/internal/store"
)

const (
	vecM         = 16
	vecEfBuild   = 128
	vecEfSearch  = 96
	maxCandidate = 4096
	// maxIndexBytes 限制向量常驻内存，768 维时约 26 万条；超出按最新文档截断。
	maxIndexBytes = 768 << 20
	maxPending    = 20000
)

// VecHit 是一条向量召回结果。
type VecHit struct {
	DocID int64
	Score float64 // 余弦相似度，越大越相似
}

type vecPending struct {
	docID  int64
	domain string
	vec    []float32
}

// VecIndex 线程安全：检索持读锁并发，写入持写锁；构建在临时图上完成后整体替换。
type VecIndex struct {
	mu      sync.RWMutex
	h       *hnswHandle
	dim     int
	model   string
	domains map[int64]string
	ready   bool
	loading bool
	trunc   bool
	built   time.Time
	err     string
	maxVecs int
	pending []vecPending
	queries atomic.Int64
	totalNs atomic.Int64
	buildMs atomic.Int64
}

func NewVecIndex(maxVecs int) *VecIndex {
	if maxVecs <= 0 {
		maxVecs = 100000
	}
	return &VecIndex{maxVecs: maxVecs, domains: map[int64]string{}}
}

func (v *VecIndex) Dim() int {
	if v == nil {
		return 0
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.dim
}

func (v *VecIndex) Ready() bool {
	if v == nil {
		return false
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.ready && v.h != nil
}

// NeedsBuild 判断是否需要（重新）构建：未就绪、维度变了、或上次失败。
func (v *VecIndex) NeedsBuild(dim int) bool {
	if v == nil || dim <= 0 {
		return false
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.loading {
		return false
	}
	if v.ready && v.dim == dim {
		return false
	}
	return true
}

func (v *VecIndex) capacityFor(dim int) int {
	c := v.maxVecs
	if c <= 0 {
		c = 100000
	}
	byBytes := maxIndexBytes / (dim * 4)
	if byBytes < 1024 {
		byBytes = 1024
	}
	if c > byBytes {
		c = byBytes
	}
	return c
}

// Build 从数据库加载当前维度的全部向量建图。后台调用，构建完成前检索走回退路径。
func (v *VecIndex) Build(db *store.DB, dim int, model string) {
	if v == nil || dim <= 0 || db == nil {
		return
	}
	v.mu.Lock()
	if v.loading || (v.ready && v.dim == dim && v.h != nil) {
		v.mu.Unlock()
		return
	}
	v.loading = true
	v.err = ""
	v.mu.Unlock()

	defer func() {
		v.mu.Lock()
		v.loading = false
		v.mu.Unlock()
	}()

	start := time.Now()
	ctx := context.Background()
	limit := v.capacityFor(dim)

	var total int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM documents WHERE embedding IS NOT NULL AND embedding_dim=?`, dim).Scan(&total); err != nil {
		log.Printf("向量索引: 统计失败 %v", err)
		v.setErr(err.Error())
		return
	}
	if total == 0 {
		log.Printf("向量索引: 暂无 %d 维向量，等待入库或补齐", dim)
		return
	}
	trunc := false
	if total > limit {
		trunc = true
		log.Printf("向量索引: %d 条向量超过上限 %d，只索引最新 %d 条", total, limit, limit)
	}

	h, err := newHNSW(dim, vecM, vecEfBuild, vecEfSearch, limit+1024)
	if err != nil {
		log.Printf("向量索引: %v", err)
		v.setErr(err.Error())
		return
	}

	rows, err := db.QueryContext(ctx, `SELECT id,domain,embedding FROM documents
		WHERE embedding IS NOT NULL AND embedding_dim=? ORDER BY id DESC LIMIT ?`, dim, limit)
	if err != nil {
		h.Close()
		log.Printf("向量索引: 读取向量失败 %v", err)
		v.setErr(err.Error())
		return
	}
	domains := make(map[int64]string, limit)
	n := 0
	for rows.Next() {
		var id int64
		var domain string
		var raw []byte
		if rows.Scan(&id, &domain, &raw) != nil {
			continue
		}
		vec := BytesToFloats(raw)
		if len(vec) != dim {
			continue
		}
		nv := normalizeCopy(vec)
		if nv == nil {
			continue
		}
		if h.Add(id, nv) < 0 {
			continue
		}
		domains[id] = domain
		n++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		h.Close()
		v.setErr(err.Error())
		return
	}

	old := v.replace(h, dim, model, domains, trunc)

	if old != nil {
		old.Close()
	}
	v.buildMs.Store(time.Since(start).Milliseconds())

	// 构建期间入库的文档：补进新图
	v.mu.RLock()
	pend := v.pending
	v.pending = nil
	v.mu.RUnlock()
	for _, p := range pend {
		v.Add(p.docID, p.domain, p.vec)
	}

	log.Printf("向量索引: HNSW 就绪 %d 条 / %d 维，耗时 %s", n, dim, time.Since(start).Round(time.Millisecond))
}

func (v *VecIndex) replace(h *hnswHandle, dim int, model string, domains map[int64]string, trunc bool) *hnswHandle {
	v.mu.Lock()
	defer v.mu.Unlock()
	old := v.h
	v.h, v.dim, v.model = h, dim, model
	v.domains = domains
	v.trunc = trunc
	v.ready = true
	v.built = time.Now()
	v.err = ""
	return old
}

func (v *VecIndex) setErr(msg string) {
	v.mu.Lock()
	v.err = msg
	v.mu.Unlock()
}

// Add 写入/更新一篇文档的向量。索引未就绪时先挂起，构建完成后回放。
func (v *VecIndex) Add(docID int64, domain string, vec []float32) {
	if v == nil || docID == 0 || len(vec) == 0 {
		return
	}
	v.mu.RLock()
	ready := v.ready && v.h != nil && len(vec) == v.dim
	v.mu.RUnlock()
	if !ready {
		v.mu.Lock()
		if len(v.pending) < maxPending {
			v.pending = append(v.pending, vecPending{docID, domain, append([]float32(nil), vec...)})
		}
		v.mu.Unlock()
		return
	}
	nv := normalizeCopy(vec)
	if nv == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.ready || v.h == nil || len(nv) != v.dim {
		return
	}
	if v.h.Add(docID, nv) >= 0 {
		v.domains[docID] = domain
	}
}

// Remove 逻辑删除一篇文档（删除文档时调用）。
func (v *VecIndex) Remove(docID int64) {
	if v == nil || docID == 0 {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.h != nil {
		v.h.Delete(docID)
	}
	delete(v.domains, docID)
}

// Search 返回与 q 最相似的 k 条。allow 非 nil 时只保留这些域名（节点归属过滤）。
// 索引未就绪、维度不匹配或查询为空时返回 nil，由调用方回退到其他路径。
func (v *VecIndex) Search(q []float32, k int, allow map[string]bool) []VecHit {
	if v == nil || k <= 0 || len(q) == 0 {
		return nil
	}
	qn := normalizeCopy(q)
	if qn == nil {
		return nil
	}
	start := time.Now()

	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.ready || v.h == nil || len(qn) != v.dim {
		return nil
	}

	out := make([]VecHit, 0, k)
	tried := k
	for attempt := 0; attempt < 4; attempt++ {
		if tried < 64 {
			tried = 64
		}
		if tried > maxCandidate {
			tried = maxCandidate
		}
		labels, dists := v.h.Search(qn, tried)
		out = out[:0]
		for i, id := range labels {
			if allow != nil && !allow[v.domains[id]] {
				continue
			}
			out = append(out, VecHit{DocID: id, Score: float64(1 - dists[i])})
			if len(out) >= k {
				break
			}
		}
		// 够数，或图里可达候选本来就不足 tried：无需再放大
		if len(out) >= k || len(labels) < tried {
			break
		}
		tried *= 4
	}
	v.queries.Add(1)
	v.totalNs.Add(time.Since(start).Nanoseconds())
	return out
}

// Stats 供后台展示索引状态。state: idle | building | ready | error
func (v *VecIndex) Stats() map[string]interface{} {
	if v == nil {
		return map[string]interface{}{"state": "idle"}
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	state := "idle"
	switch {
	case v.loading:
		state = "building"
	case v.ready && v.h != nil:
		state = "ready"
	case v.err != "":
		state = "error"
	}
	out := map[string]interface{}{
		"state":     state,
		"dim":       v.dim,
		"model":     v.model,
		"truncated": v.trunc,
		"built_at":  v.built,
		"error":     v.err,
		"queries":   v.queries.Load(),
		"max":       v.maxVecs,
	}
	if v.dim > 0 {
		out["max"] = v.capacityFor(v.dim)
	}
	if v.h != nil {
		out["vectors"] = v.h.Count()
		out["capacity"] = v.h.Capacity()
	}
	out["build_ms"] = v.buildMs.Load()
	if q := v.queries.Load(); q > 0 {
		out["avg_ms"] = float64(v.totalNs.Load()) / float64(q) / 1e6
	}
	out["pending"] = len(v.pending)
	return out
}

// normalizeCopy 返回 L2 归一化的副本；零向量返回 nil。
// HNSW 用内积空间，只有归一化后 1-dot 才是余弦距离。
func normalizeCopy(vec []float32) []float32 {
	var sum float64
	for _, x := range vec {
		sum += float64(x) * float64(x)
	}
	if sum <= 1e-20 {
		return nil
	}
	inv := float32(1 / math.Sqrt(sum))
	out := make([]float32, len(vec))
	for i, x := range vec {
		out[i] = x * inv
	}
	return out
}

// KeepVecIndex 周期检查：向量模型就绪且维度变化时重建索引。
// 维度不变则不动，避免反复重建；切换同维模型需重新补齐向量（后台有提示）。
func KeepVecIndex(ctx context.Context, v *VecIndex, db *store.DB, emb *Embedder) {
	if v == nil || db == nil || emb == nil {
		return
	}
	time.Sleep(3 * time.Second)
	t := time.NewTicker(6 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !emb.Enabled() {
			continue
		}
		st := emb.Status()
		dim := st.Dim
		if dim <= 0 {
			dim = emb.Dim()
		}
		if dim <= 0 {
			continue
		}
		if v.NeedsBuild(dim) {
			go v.Build(db, dim, st.Model)
		}
	}
}
