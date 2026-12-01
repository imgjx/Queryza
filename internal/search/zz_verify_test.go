package search

import (
	"strings"
	"testing"
)

func TestSnippetPrefix(t *testing.T) {
	content := "第一段正文内容。这里是开头，应当作为摘要前缀显示。" + strings.Repeat("填充内容", 100)
	got := snippet(content, []string{"填充"}, 20)
	if !strings.HasPrefix(got, "第一段正文内容") {
		t.Fatalf("摘要应取内容前缀，实际=%q", got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("超长摘要应以省略号结尾，实际=%q", got)
	}
	if strings.Contains(got, "…第") {
		t.Fatalf("不应围绕关键词截取窗口")
	}
}

func TestPositionalBoost(t *testing.T) {
	tokens := []string{"deepseek"}
	// 关键词在标题里、正文开头 → 两个 boost 都应接近 1
	tb, pb := positionalBoost("DeepSeek 发布新模型", "deepseek 今天发布了新模型，后面还有很多内容。", tokens)
	if tb < 0.99 {
		t.Fatalf("标题命中率应≈1，实际=%.3f", tb)
	}
	if pb < 0.9 {
		t.Fatalf("正文开头命中位置权重应接近 1，实际=%.3f", pb)
	}
	// 关键词只在正文很靠后 → 位置分应明显低于开头命中（旧公式 1-pos/len 在这里仍是 0.99）
	long := strings.Repeat("无关内容", 500) + "deepseek"
	_, pb2 := positionalBoost("别的标题", long, tokens)
	if pb2 >= 0.35 {
		t.Fatalf("靠后的位置分应显著低于开头，实际=%.3f", pb2)
	}
	if pb-pb2 < 0.5 {
		t.Fatalf("开头与靠后的位置分差距应明显，开头=%.3f 靠后=%.3f", pb, pb2)
	}
}

// 位置分必须对「前 200 字 / 2000 字 / 10000 字」给出递减结果，
// 否则长文里所有命中同分，位置加权形同虚设。
func TestPosScoreMonotonic(t *testing.T) {
	prev := 2.0
	for _, off := range []int{0, 150, 400, 900, 2000, 4000, 9000} {
		v := posScore(off)
		if v > prev {
			t.Fatalf("位置分应随偏移单调递减：off=%d v=%.2f", off, v)
		}
		prev = v
	}
	if posScore(100) != 1.0 {
		t.Fatalf("前 200 字应给满分")
	}
	if posScore(-1) != 0 {
		t.Fatalf("未命中应为 0")
	}
}

func TestNormalizeSingle(t *testing.T) {
	// 单元素 map 归一化应为 1，而不是 0（旧算法 bug）
	out := NormalizeMap(map[int64]float64{1: 3.14})
	if v, ok := out[1]; !ok || v != 1.0 {
		t.Fatalf("单元素归一化应为 1，实际=%v", out)
	}
}
