package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"queryza/internal/config"
)

// Provider 是向量化能力的统一接口。
type Provider interface {
	Name() string
	Enabled() bool
	Dim() int
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	Info() Status
	Close() error
}

// QueryPrefixer 可选：检索查询需要加的指令前缀（如 BGE）。
type QueryPrefixer interface {
	QueryPrefix() string
}

// ---------- OpenAI 兼容 ----------

// OpenAIProvider 调用 /v1/embeddings 接口。
type OpenAIProvider struct {
	cfg    config.EmbeddingConfig
	client *http.Client
}

func NewOpenAIProvider(cfg config.EmbeddingConfig) *OpenAIProvider {
	t := cfg.Timeout
	if t <= 0 {
		t = 20
	}
	return &OpenAIProvider{cfg: cfg, client: &http.Client{Timeout: time.Duration(t) * time.Second}}
}

func (p *OpenAIProvider) Name() string  { return "openai" }
func (p *OpenAIProvider) Enabled() bool { return p.cfg.Enabled && p.cfg.BaseURL != "" }

func (p *OpenAIProvider) Dim() int {
	if p.cfg.Dim > 0 {
		return p.cfg.Dim
	}
	return 1536
}

func (p *OpenAIProvider) Info() Status {
	return Status{
		State: "ready", Provider: "openai", Model: p.cfg.Model, ModelName: p.cfg.Model,
		Dim: p.Dim(), Endpoint: p.cfg.BaseURL, Ready: p.Enabled(),
		LoadedAt: time.Now().Format(time.RFC3339),
	}
}

func (p *OpenAIProvider) Close() error { return nil }

type embedReq struct {
	Input []string `json:"input"`
	Model string   `json:"model"`
}

type embedResp struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (p *OpenAIProvider) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if !p.Enabled() {
		return nil, fmt.Errorf("embedding 未启用")
	}
	if len(texts) == 0 {
		return nil, nil
	}
	clean := make([]string, len(texts))
	for i, t := range texts {
		t = strings.TrimSpace(t)
		if len([]rune(t)) > 8000 {
			t = string([]rune(t)[:8000])
		}
		clean[i] = t
	}
	body, _ := json.Marshal(embedReq{Input: clean, Model: p.cfg.Model})
	url := embeddingsURL(p.cfg.BaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("embedding 接口返回 %d: %s", resp.StatusCode, truncate(string(b), 200))
	}
	var er embedResp
	if err := json.Unmarshal(b, &er); err != nil {
		return nil, err
	}
	if er.Error != nil {
		return nil, fmt.Errorf("embedding 错误: %s", er.Error.Message)
	}
	if len(er.Data) != len(clean) {
		return nil, fmt.Errorf("embedding 返回条数不匹配: %d/%d", len(er.Data), len(clean))
	}
	out := make([][]float32, len(clean))
	for _, d := range er.Data {
		if d.Index < 0 || d.Index >= len(out) {
			continue
		}
		out[d.Index] = d.Embedding
	}
	for i := range out {
		if len(out[i]) == 0 {
			return nil, fmt.Errorf("embedding 第 %d 条为空", i)
		}
	}
	return out, nil
}

func embeddingsURL(base string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/embeddings") {
		return base
	}
	return base + "/embeddings"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ---------- 本地 ----------

// LocalProvider 在进程内跑 Transformer，不需要 Python 或 ONNX Runtime。
type LocalProvider struct {
	spec    *ModelSpec
	dir     string
	threads int
	tok     *Tokenizer
	enc     encoder

	quant string

	mu      sync.RWMutex
	cache   map[string][]float32
	hits    int64
	misses  int64
	lastUse time.Time
}

func LoadLocal(dir string, spec *ModelSpec, threads int, quantize string) (*LocalProvider, error) {
	tok, err := LoadTokenizer(dir + "/tokenizer.json")
	if err != nil {
		return nil, fmt.Errorf("加载分词器: %w", err)
	}
	enc, quant, err := newEncoder(dir, spec, threads, quantize)
	if err != nil {
		return nil, fmt.Errorf("加载模型: %w", err)
	}
	return &LocalProvider{
		spec: spec, dir: dir, threads: threads, tok: tok, enc: enc, quant: quant,
		cache: map[string][]float32{}, lastUse: time.Now(),
	}, nil
}

func (p *LocalProvider) Name() string  { return "local" }
func (p *LocalProvider) Enabled() bool { return true }
func (p *LocalProvider) Dim() int      { return p.enc.Dim() }

func (p *LocalProvider) QueryPrefix() string { return p.spec.QueryPrefix }

func (p *LocalProvider) Info() Status {
	p.mu.RLock()
	hits, misses := p.hits, p.misses
	p.mu.RUnlock()
	return Status{
		State: "ready", Provider: "local", Model: p.spec.ID, ModelName: p.spec.Name,
		Dim: p.enc.Dim(), Pooling: p.enc.Pooling(), Quant: p.quant, Threads: p.threads, Dir: p.dir,
		Ready: true, CacheHit: hits, CacheMiss: misses,
		LoadedAt: time.Now().Format(time.RFC3339),
	}
}

// TruncateDim 维度截断：只保留向量前 dim 维并重新做 L2 归一化。
// 截断后余弦检索的计算量与存储随维度线性下降；dim<=0 或 >=len(vec) 时原样返回拷贝。
func TruncateVec(vec []float32, dim int) []float32 {
	if dim <= 0 || dim >= len(vec) {
		out := make([]float32, len(vec))
		copy(out, vec)
		return out
	}
	out := make([]float32, dim)
	copy(out, vec[:dim])
	var norm float64
	for _, v := range out {
		norm += float64(v) * float64(v)
	}
	if norm > 0 {
		s := float32(1 / math.Sqrt(norm))
		for i := range out {
			out[i] *= s
		}
	}
	return out
}

func (p *LocalProvider) Close() error { return nil }

func (p *LocalProvider) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text = strings.TrimSpace(text)
		if text == "" {
			out[i] = make([]float32, p.enc.Dim())
			continue
		}
		if len([]rune(text)) > 4000 {
			text = string([]rune(text)[:4000])
		}
		p.mu.RLock()
		cached, ok := p.cache[text]
		p.mu.RUnlock()
		if ok {
			out[i] = append([]float32{}, cached...)
			p.mu.Lock()
			p.hits++
			p.mu.Unlock()
			continue
		}
		ids := p.tok.Encode(text)
		vec, err := p.enc.Encode(ids)
		if err != nil {
			return nil, err
		}
		p.mu.Lock()
		p.misses++
		if len(p.cache) >= 4096 {
			// 简单淘汰：清掉一半，避免无界增长
			n := 0
			for k := range p.cache {
				delete(p.cache, k)
				n++
				if n > 2048 {
					break
				}
			}
		}
		p.cache[text] = append([]float32{}, vec...)
		p.mu.Unlock()
		out[i] = vec
	}
	return out, nil
}
