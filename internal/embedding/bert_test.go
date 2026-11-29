package embedding

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

func TestBertModels(t *testing.T) {
	cases := []struct {
		id  string
		dir string
		ref string
	}{
		{"bge-zh-small", "/workspace/queryza/data/models/bge-zh-small", "/tmp/bge-zh-small_ref.json"},
		{"m3e", "/workspace/queryza/data/models/m3e", "/tmp/m3e_ref.json"},
	}
	for _, c := range cases {
		t.Run(c.id, func(t *testing.T) {
			b, err := os.ReadFile(c.ref)
			if err != nil {
				t.Skip("缺少参考向量")
			}
			var r refFile
			if err := json.Unmarshal(b, &r); err != nil {
				t.Fatal(err)
			}
			spec := ResolveModel(c.id)
			if spec == nil {
				t.Fatalf("模型 %s 不在目录中", c.id)
			}
			tok, err := LoadTokenizer(c.dir + "/tokenizer.json")
			if err != nil {
				t.Fatal(err)
			}
			for i, text := range r.Texts {
				got := tok.Encode(text)
				want := r.IDs[i]
				if len(got) != len(want) {
					t.Fatalf("%q 分词长度 got=%v want=%v", text, got, want)
				}
				for j := range got {
					if got[j] != want[j] {
						t.Fatalf("%q 第 %d 个 token got=%v want=%v", text, j, got, want)
					}
				}
			}
			enc, _, err := newEncoder(c.dir, spec, 4, "off")
			if err != nil {
				t.Fatal(err)
			}
			for i, text := range r.Texts {
				vec, err := enc.Encode(tok.Encode(text))
				if err != nil {
					t.Fatal(err)
				}
				want := r.Vectors[i]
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
				t.Logf("%q cos=%.7f maxdiff=%.6f", text, cos, maxDiff)
				if cos < 0.9995 || maxDiff > 5e-3 {
					t.Fatalf("%q 向量偏差过大 cos=%.7f maxdiff=%.6f", text, cos, maxDiff)
				}
			}
		})
	}
}
