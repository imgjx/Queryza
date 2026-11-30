package embedding

import (
	"testing"
)

func benchModel(b *testing.B, id, dir string) {
	spec := ResolveModel(id)
	enc, _, err := newEncoder(dir, spec, 8, "off")
	if err != nil {
		b.Fatal(err)
	}
	tok, err := LoadTokenizer(dir + "/tokenizer.json")
	if err != nil {
		b.Fatal(err)
	}
	ids := tok.Encode("人工智能大模型是如何改变搜索体验的？Deepseek-V4.1 发布之后，向量检索成为标配。")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := enc.Encode(ids); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAwa(b *testing.B) {
	benchModel(b, "awaembedding-v1-flash", "/workspace/queryza/data/models/awaembedding-v1-flash")
}

func BenchmarkBGE(b *testing.B) {
	benchModel(b, "bge-zh-small", "/workspace/queryza/data/models/bge-zh-small")
}

func BenchmarkM3E(b *testing.B) {
	benchModel(b, "m3e", "/workspace/queryza/data/models/m3e")
}
