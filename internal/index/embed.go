package index

import (
	"context"

	"queryza/internal/config"
	"queryza/internal/embedding"
)

// Embedder 是向量化门面：底层由 embedding.Manager 管理，
// 支持 OpenAI 兼容接口与本地模型，并可在后台热切换。
type Embedder struct {
	mgr *embedding.Manager
}

func NewEmbedder(cfg config.EmbeddingConfig) *Embedder {
	return &Embedder{mgr: embedding.NewManager(cfg)}
}

// Manager 暴露底层管理器，供后台状态/下载/测试接口使用。
func (e *Embedder) Manager() *embedding.Manager {
	if e == nil {
		return nil
	}
	return e.mgr
}

func (e *Embedder) Reload(cfg config.EmbeddingConfig) {
	if e == nil || e.mgr == nil {
		return
	}
	e.mgr.Reload(cfg)
}

func (e *Embedder) Enabled() bool {
	return e != nil && e.mgr != nil && e.mgr.Enabled()
}

func (e *Embedder) Dim() int {
	if e == nil || e.mgr == nil {
		return 0
	}
	return e.mgr.Dim()
}

// Embed 用于文档入库。
func (e *Embedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.mgr.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, nil
	}
	return vecs[0], nil
}

// EmbedBatch 批量向量化，供索引攒批与历史补齐使用。
func (e *Embedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	return e.mgr.Embed(ctx, texts)
}

// EmbedQuery 用于检索查询（本地模型会自动加查询指令）。
func (e *Embedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	return e.mgr.EmbedQuery(ctx, text)
}

func (e *Embedder) Status() embedding.Status {
	if e == nil || e.mgr == nil {
		return embedding.Status{State: "disabled"}
	}
	return e.mgr.Status()
}

func (e *Embedder) BatchSize() int {
	if e == nil || e.mgr == nil {
		return 8
	}
	n := e.mgr.Config().BatchSize
	if n <= 0 {
		n = 8
	}
	return n
}

func (e *Embedder) Config() config.EmbeddingConfig {
	if e == nil || e.mgr == nil {
		return config.EmbeddingConfig{}
	}
	return e.mgr.Config()
}
