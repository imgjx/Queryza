package embedding

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

type refFile struct {
	Texts   []string    `json:"texts"`
	Vectors [][]float32 `json:"vectors"`
	IDs     [][]int     `json:"ids"`
}

func loadRef(t *testing.T) refFile {
	b, err := os.ReadFile("/tmp/awa_ref.json")
	if err != nil {
		t.Skip("缺少参考向量")
	}
	var r refFile
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAwaTokenizer(t *testing.T) {
	r := loadRef(t)
	tok, err := LoadTokenizer("/workspace/queryza/data/models/awaembedding-v1-flash/tokenizer.json")
	if err != nil {
		t.Fatal(err)
	}
	for i, text := range r.Texts {
		got := tok.Encode(text)
		want := r.IDs[i]
		if len(got) != len(want) {
			t.Fatalf("%q: 分词长度不一致 got=%v want=%v", text, got, want)
		}
		for j := range got {
			if got[j] != want[j] {
				t.Fatalf("%q: 第 %d 个 token 不一致 got=%v want=%v", text, j, got, want)
			}
		}
	}
}

func TestAwaEncode(t *testing.T) {
	r := loadRef(t)
	spec := ResolveModel("awaembedding-v1-flash")
	enc, _, err := newEncoder("/workspace/queryza/data/models/awaembedding-v1-flash", spec, 4, "off")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := LoadTokenizer("/workspace/queryza/data/models/awaembedding-v1-flash/tokenizer.json")
	if err != nil {
		t.Fatal(err)
	}
	for i, text := range r.Texts {
		vec, err := enc.Encode(tok.Encode(text))
		if err != nil {
			t.Fatal(err)
		}
		want := r.Vectors[i]
		if len(vec) != len(want) {
			t.Fatalf("维度不一致 %d/%d", len(vec), len(want))
		}
		var dot, na, nb, maxDiff float64
		for j := range vec {
			dot += float64(vec[j]) * float64(want[j])
			na += float64(vec[j]) * float64(vec[j])
			nb += float64(want[j]) * float64(want[j])
			if d := math.Abs(float64(vec[j] - want[j])); d > maxDiff {
				maxDiff = d
			}
		}
		cos := dot / (math.Sqrt(na)*math.Sqrt(nb) + 1e-12)
		t.Logf("%q cos=%.8f maxdiff=%.6f", text, cos, maxDiff)
		if cos < 0.9999 || maxDiff > 2e-3 {
			t.Fatalf("%q 向量偏差过大 cos=%.8f maxdiff=%.6f", text, cos, maxDiff)
		}
	}
}
