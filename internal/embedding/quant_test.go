package embedding

import (
	"math"
	"testing"
	"time"
)

func cosOf(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	return dot / (math.Sqrt(na)*math.Sqrt(nb) + 1e-12)
}

func TestQuantCompare(t *testing.T) {
	cases := []struct{ id, dir string }{
		{"awaembedding-v1-flash", "/workspace/queryza/data/models/awaembedding-v1-flash"},
		{"bge-zh-small", "/workspace/queryza/data/models/bge-zh-small"},
		{"m3e", "/workspace/queryza/data/models/m3e"},
	}
	texts := []string{
		"人工智能大模型的发展趋势",
		"向量检索如何提升搜索质量",
		"分布式爬虫的调度与分片",
	}
	for _, c := range cases {
		spec := ResolveModel(c.id)
		if spec == nil {
			continue
		}
		tok, err := LoadTokenizer(c.dir + "/tokenizer.json")
		if err != nil {
			t.Skip(err)
		}
		e32, q32, err := newEncoder(c.dir, spec, 8, "off")
		if err != nil {
			t.Fatalf("%s fp32 加载失败: %v", c.id, err)
		}
		e8, q8, err := newEncoder(c.dir, spec, 8, "int8")
		if err != nil {
			t.Fatalf("%s int8 加载失败: %v", c.id, err)
		}
		e4, q4, err := newEncoder(c.dir, spec, 8, "int4")
		if err != nil {
			t.Fatalf("%s int4 加载失败: %v", c.id, err)
		}
		for _, text := range texts {
			ids := tok.Encode(text)
			v32, _ := e32.Encode(ids)
			v8, _ := e8.Encode(ids)
			v4, _ := e4.Encode(ids)
			c8, c4 := cosOf(v32, v8), cosOf(v32, v4)
			t.Logf("%s %q int8=%.8f int4=%.8f", c.id, text, c8, c4)
			if c8 < 0.995 {
				t.Errorf("%s int8 偏差过大 cos=%.6f", c.id, c8)
			}
			// int4 只有 15 个量化级，偏差约 0.02~0.035，属于"内存优先"档
			if c4 < 0.96 {
				t.Errorf("%s int4 偏差过大 cos=%.6f", c.id, c4)
			}
		}
		// 简单延迟对比
		ids := tok.Encode("人工智能大模型的发展趋势与行业应用")
		bench := func(e encoder) time.Duration {
			start := time.Now()
			for i := 0; i < 10; i++ {
				e.Encode(ids)
			}
			return time.Since(start) / 10
		}
		t.Logf("%s quant: fp32=%s int8=%s int4=%s (%s -> %s -> %s)", c.id, q32, q8, q4, bench(e32), bench(e8), bench(e4))
	}
}
