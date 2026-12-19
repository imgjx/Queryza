package embedding

import (
	"math"
	"testing"
)

func TestTruncateVec(t *testing.T) {
	// 构造一个 256 维的单位向量
	full := make([]float32, 256)
	for i := range full {
		full[i] = 1 / float32(math.Sqrt(256))
	}
	if got := TruncateVec(full, 0); len(got) != 256 {
		t.Fatalf("truncate_dim=0 应保持全维度, got %d", len(got))
	}
	if got := TruncateVec(full, 300); len(got) != 256 {
		t.Fatalf("truncate_dim 超过模型维度应回退全维度, got %d", len(got))
	}
	got := TruncateVec(full, 128)
	if len(got) != 128 {
		t.Fatalf("应截断到 128 维, got %d", len(got))
	}
	// 重新归一化后前缀方向不变：比例应为 sqrt(256/128)=sqrt(2)
	ratio := float32(math.Sqrt(2))
	for i := range got {
		if math.Abs(float64(got[i]-full[i]*ratio)) > 1e-5 {
			t.Fatalf("截断应保留前缀方向: got[%d]=%v full[%d]*sqrt2=%v", i, got[i], i, full[i]*ratio)
		}
	}
	var norm float64
	for _, v := range got {
		norm += float64(v) * float64(v)
	}
	if math.Abs(math.Sqrt(norm)-1) > 1e-5 {
		t.Fatalf("截断后应重新归一化, norm=%v", norm)
	}
	// 截断前后前缀方向一致：余弦 = sqrt(128/256)
	var dot float64
	for i := range got {
		dot += float64(got[i]) * float64(full[i])
	}
	if math.Abs(dot-math.Sqrt(0.5)) > 1e-5 {
		t.Fatalf("余弦应约为 sqrt(0.5), got %v", dot)
	}
}
