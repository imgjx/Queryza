package index

import (
	"math"
	"math/rand"
	"sort"
	"sync"
	"testing"
)

// randUnitVec 生成单位向量：HNSW 走内积空间，必须归一化后 1-dot 才是余弦。
func randUnitVec(rng *rand.Rand, dim int) []float32 {
	v := make([]float32, dim)
	var sum float64
	for i := range v {
		x := rng.NormFloat64()
		v[i] = float32(x)
		sum += x * x
	}
	inv := float32(1 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
	return v
}

func bruteTopK(q []float32, vecs [][]float32, k int) []int {
	type pair struct {
		id int
		d  float32
	}
	all := make([]pair, len(vecs))
	for i, v := range vecs {
		var s float32
		for j := range q {
			s += q[j] * v[j]
		}
		all[i] = pair{i, 1 - s}
	}
	sort.Slice(all, func(a, b int) bool { return all[a].d < all[b].d })
	out := make([]int, k)
	for i := 0; i < k; i++ {
		out[i] = all[i].id
	}
	return out
}

func TestHNSWRecall(t *testing.T) {
	const (
		dim = 128
		n   = 6000
		k   = 10
		qn  = 60
	)
	rng := rand.New(rand.NewSource(7))
	vecs := make([][]float32, n)
	h, err := newHNSW(dim, vecM, vecEfBuild, vecEfSearch, n+64)
	if err != nil {
		t.Fatalf("newHNSW: %v", err)
	}
	defer h.Close()
	for i := 0; i < n; i++ {
		vecs[i] = randUnitVec(rng, dim)
		if r := h.Add(int64(i), vecs[i]); r < 0 {
			t.Fatalf("add %d 失败", i)
		}
	}
	if got := h.Count(); got != n {
		t.Fatalf("count=%d want %d", got, n)
	}

	hit, total := 0, 0
	for q := 0; q < qn; q++ {
		qv := vecs[(q*37)%n]
		labels, dists := h.Search(qv, k)
		if len(labels) == 0 {
			t.Fatal("检索无结果")
		}
		if labels[0] != int64((q*37)%n) {
			t.Fatalf("自命中失败: got %d", labels[0])
		}
		want := bruteTopK(qv, vecs, k)
		set := make(map[int64]bool, k)
		for _, id := range labels {
			set[id] = true
		}
		for _, id := range want {
			if set[int64(id)] {
				hit++
			}
		}
		total += k
		if dists[0] > 1e-3 {
			t.Fatalf("自相似度异常: %f", dists[0])
		}
	}
	recall := float64(hit) / float64(total)
	t.Logf("召回率 %.4f (%d/%d)", recall, hit, total)
	if recall < 0.97 {
		t.Fatalf("召回率过低: %.4f", recall)
	}
}

func TestHNSWUpdateAndDelete(t *testing.T) {
	const dim = 32
	rng := rand.New(rand.NewSource(11))
	h, err := newHNSW(dim, vecM, vecEfBuild, vecEfSearch, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	base := randUnitVec(rng, dim)
	other := randUnitVec(rng, dim)
	if r := h.Add(1, base); r != 0 {
		t.Fatalf("首次写入应返回 0，得到 %d", r)
	}
	if r := h.Add(1, other); r != 1 {
		t.Fatalf("重复写入应返回 1，得到 %d (%s)", r, h.LastError())
	}
	if got := h.Count(); got != 1 {
		t.Fatalf("更新后条数应为 1，得到 %d", got)
	}
	labels, _ := h.Search(other, 1)
	if len(labels) != 1 || labels[0] != 1 {
		t.Fatalf("更新后应命中新向量，得到 %v", labels)
	}

	if !h.Delete(1) {
		t.Fatal("删除应成功")
	}
	if labels, _ := h.Search(other, 1); len(labels) != 0 {
		t.Fatalf("删除后不应再命中，得到 %v", labels)
	}
}

func TestVecIndexFilter(t *testing.T) {
	const dim = 64
	rng := rand.New(rand.NewSource(3))
	v := NewVecIndex(1000)
	h, err := newHNSW(dim, vecM, vecEfBuild, vecEfSearch, 2048)
	if err != nil {
		t.Fatal(err)
	}
	domains := map[int64]string{}
	for i := 0; i < 500; i++ {
		vec := randUnitVec(rng, dim)
		h.Add(int64(i), vec)
		if i%2 == 0 {
			domains[int64(i)] = "a.com"
		} else {
			domains[int64(i)] = "b.com"
		}
	}
	v.replace(h, dim, "test", domains, false)

	allow := map[string]bool{"a.com": true}
	hits := v.Search(randUnitVec(rng, dim), 20, allow)
	if len(hits) != 20 {
		t.Fatalf("过滤后应返回 20 条，得到 %d", len(hits))
	}
	for _, hit := range hits {
		if domains[hit.DocID] != "a.com" {
			t.Fatalf("返回了非允许域名: %d", hit.DocID)
		}
	}
	if hits[0].Score < hits[len(hits)-1].Score {
		t.Fatal("结果应按相似度降序")
	}
}

func TestVecIndexScaleAndConcurrency(t *testing.T) {
	const dim = 128
	v := NewVecIndex(20000)
	h, err := newHNSW(dim, vecM, vecEfBuild, vecEfSearch, 20000)
	if err != nil {
		t.Fatal(err)
	}
	domains := map[int64]string{}
	rng := rand.New(rand.NewSource(99))
	for i := 0; i < 8000; i++ {
		h.Add(int64(i), randUnitVec(rng, dim))
		domains[int64(i)] = "d.com"
	}
	v.replace(h, dim, "test", domains, false)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			r := rand.New(rand.NewSource(seed))
			for i := 0; i < 50; i++ {
				hits := v.Search(randUnitVec(r, dim), 10, nil)
				if len(hits) != 10 {
					t.Errorf("并发检索返回 %d 条", len(hits))
					return
				}
			}
		}(int64(g))
	}
	wg.Wait()
}

func BenchmarkHNSWSearch(b *testing.B) {
	const dim = 256
	v := NewVecIndex(20000)
	h, _ := newHNSW(dim, vecM, vecEfBuild, vecEfSearch, 20000)
	rng := rand.New(rand.NewSource(1))
	domains := map[int64]string{}
	for i := 0; i < 10000; i++ {
		h.Add(int64(i), randUnitVec(rng, dim))
		domains[int64(i)] = "d.com"
	}
	v.replace(h, dim, "bench", domains, false)
	q := randUnitVec(rng, dim)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v.Search(q, 100, nil)
	}
}
