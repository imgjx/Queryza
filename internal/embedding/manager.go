package embedding

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"queryza/internal/config"
)

// Manager 管理当前生效的 Provider，并支持运行时热切换。
// 本地模型加载/下载在后台进行，旧 Provider 在新模型就绪前继续服务。
type Manager struct {
	mu       sync.RWMutex
	cfg      config.EmbeddingConfig
	hub      *Hub
	provider Provider
	status   Status
	gen      int
	cancel   context.CancelFunc
	docs     int64

	dlMu sync.Mutex
}

func NewManager(cfg config.EmbeddingConfig) *Manager {
	cfg = normCfg(cfg)
	m := &Manager{
		cfg: cfg,
		hub: NewHub(cfg.ModelsDir, cfg.Endpoint),
		status: Status{
			State: "idle", Provider: cfg.Provider, Model: cfg.Model, ModelName: cfg.Model,
			Dim: cfg.Dim, Threads: cfg.Threads, Endpoint: cfg.Endpoint, Dir: cfg.ModelsDir,
		},
	}
	m.Reload(cfg)
	return m
}

func normCfg(c config.EmbeddingConfig) config.EmbeddingConfig {
	if c.Provider == "" {
		c.Provider = "openai"
	}
	if c.ModelsDir == "" {
		c.ModelsDir = "data/models"
	}
	if c.Endpoint == "" {
		c.Endpoint = "auto"
	}
	if c.BatchSize <= 0 {
		c.BatchSize = 8
	}
	c.Quantize = NormalizeQuant(c.Quantize)
	if c.TruncateDim < 0 {
		c.TruncateDim = 0
	}
	return c
}

// effectiveTruncateDim 返回生效的截断维度：0 表示不截断。
// 只有配置值小于模型输出维度时才截断，否则视为无效回退全维度。
func (m *Manager) effectiveTruncateDim(modelDim int) int {
	t := m.cfg.TruncateDim
	if t > 0 && modelDim > 0 && t < modelDim {
		return t
	}
	return 0
}

func (m *Manager) Config() config.EmbeddingConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

func (m *Manager) Hub() *Hub { return m.hub }

// Reload 应用新配置。OpenAI 模式立即生效；本地模式在后台下载/加载。
func (m *Manager) Reload(cfg config.EmbeddingConfig) {
	cfg = normCfg(cfg)
	m.mu.Lock()
	m.cfg = cfg
	m.gen++
	gen := m.gen
	if m.cancel != nil {
		m.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	old := m.provider
	m.status.Provider = cfg.Provider
	m.status.Model = cfg.Model
	m.status.Threads = cfg.Threads
	m.status.Dim = cfg.Dim
	m.status.Error = ""
	m.status.Message = ""
	m.status.Progress = 0
	m.status.Downloaded = 0
	m.status.Total = 0
	m.status.SpeedBPS = 0
	m.status.Ready = false
	if !cfg.Enabled {
		m.provider = nil
		m.status.State = "disabled"
		m.status.Message = "向量模型未启用"
	}
	m.mu.Unlock()

	if !cfg.Enabled {
		if old != nil {
			old.Close()
		}
		return
	}

	if strings.EqualFold(cfg.Provider, "local") {
		m.setStatus(func(s *Status) {
			s.State = "loading"
			s.Message = "正在准备本地模型"
			// 立即展示目标模型的维度与名称，避免加载期间沿用上一个模型的数字
			if spec := ResolveModel(cfg.Model); spec != nil {
				s.Model = spec.ID
				s.ModelName = spec.Name
				s.Dim = spec.Dim
				s.Pooling = spec.Pooling
			}
		})
		go m.loadLocal(ctx, gen, cfg)
		return
	}

	// OpenAI 兼容
	p := NewOpenAIProvider(cfg)
	if !p.Enabled() {
		m.setStatus(func(s *Status) {
			s.State = "error"
			s.Error = "OpenAI 兼容模式需要填写 base_url"
		})
		return
	}
	m.mu.Lock()
	if gen == m.gen {
		m.provider = p
		m.status.State = "ready"
		m.status.Ready = true
		m.status.Dim = p.Dim()
		m.status.ModelName = cfg.Model
		m.status.LoadedAt = time.Now().Format(time.RFC3339)
		m.status.Message = "OpenAI 兼容接口"
	}
	m.mu.Unlock()
	if old != nil && old != p {
		old.Close()
	}
}

func (m *Manager) loadLocal(ctx context.Context, gen int, cfg config.EmbeddingConfig) {
	spec := ResolveModel(cfg.Model)
	if spec == nil {
		m.setStatus(func(s *Status) {
			s.State = "error"
			s.Error = fmt.Sprintf("未知的本地模型 %q", cfg.Model)
		})
		return
	}
	dir := m.hub.ModelDir(spec)
	if !m.hub.Local(spec) {
		if !cfg.AutoDownload {
			m.setStatus(func(s *Status) {
				s.State = "error"
				s.Error = "模型文件不存在，且未开启自动下载"
			})
			return
		}
		m.setStatus(func(s *Status) {
			s.State = "downloading"
			s.Message = "正在下载模型 " + spec.ID
			s.ModelName = spec.Name
			s.Dim = spec.Dim
		})
		m.dlMu.Lock()
		_, err := m.hub.Ensure(ctx, spec, func(fp FileProgress) {
			m.mu.Lock()
			if gen != m.gen {
				m.mu.Unlock()
				return
			}
			m.status.CurrentFile = fp.File
			m.status.Downloaded = fp.Downloaded
			m.status.Total = fp.Total
			m.status.SpeedBPS = fp.SpeedBPS
			if fp.Total > 0 {
				m.status.Progress = float64(fp.Downloaded) / float64(fp.Total) * 100
			}
			if fp.Done {
				m.status.Progress = 100
			}
			m.mu.Unlock()
		})
		m.dlMu.Unlock()
		if err != nil {
			m.setStatus(func(s *Status) {
				s.State = "error"
				s.Error = err.Error()
			})
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	m.setStatus(func(s *Status) {
		s.State = "loading"
		s.Message = "正在加载模型"
		s.Progress = 100
		s.Dir = dir
		s.Quant = cfg.Quantize
	})
	p, err := LoadLocal(dir, spec, cfg.Threads, cfg.Quantize)
	if err != nil {
		m.setStatus(func(s *Status) {
			s.State = "error"
			s.Error = err.Error()
		})
		return
	}
	m.mu.Lock()
	if gen != m.gen {
		m.mu.Unlock()
		p.Close()
		return
	}
	old := m.provider
	m.provider = p
	m.status.State = "ready"
	m.status.Ready = true
	m.status.Provider = "local"
	m.status.Model = spec.ID
	m.status.ModelName = spec.Name
	m.status.Dim = p.Dim()
	m.status.Pooling = p.Info().Pooling
	m.status.Quant = p.Info().Quant
	m.status.Threads = p.Info().Threads
	m.status.Dir = dir
	m.status.Endpoint = cfg.Endpoint
	m.status.LoadedAt = time.Now().Format(time.RFC3339)
	m.status.Message = "本地推理已就绪"
	m.status.Error = ""
	m.mu.Unlock()
	if old != nil && old != p {
		old.Close()
	}
}

// EnsureModel 主动下载某个内置模型（不改变当前 Provider）。
func (m *Manager) EnsureModel(ctx context.Context, id string) (string, error) {
	spec := ResolveModel(id)
	if spec == nil {
		return "", fmt.Errorf("未知模型: %s", id)
	}
	if m.hub.Local(spec) {
		return m.hub.ModelDir(spec), nil
	}
	m.dlMu.Lock()
	defer m.dlMu.Unlock()
	return m.hub.Ensure(ctx, spec, func(fp FileProgress) {
		m.mu.Lock()
		m.status.State = "downloading"
		m.status.CurrentFile = fp.File
		m.status.Downloaded = fp.Downloaded
		m.status.Total = fp.Total
		m.status.SpeedBPS = fp.SpeedBPS
		m.status.Model = spec.ID
		m.status.ModelName = spec.Name
		m.status.Dim = spec.Dim
		if fp.Total > 0 {
			m.status.Progress = float64(fp.Downloaded) / float64(fp.Total) * 100
		}
		if fp.Done {
			m.status.Progress = 100
			m.status.State = "ready"
			m.status.Message = "模型已下载"
			m.status.Ready = m.provider != nil
		}
		m.mu.Unlock()
	})
}

func (m *Manager) setStatus(fn func(*Status)) {
	m.mu.Lock()
	fn(&m.status)
	m.mu.Unlock()
}

func (m *Manager) ProviderName() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.provider == nil {
		return ""
	}
	return m.provider.Name()
}

func (m *Manager) Enabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.Enabled && m.provider != nil
}

func (m *Manager) Dim() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.provider == nil {
		return 0
	}
	d := m.provider.Dim()
	if t := m.effectiveTruncateDim(d); t > 0 {
		return t
	}
	return d
}

func (m *Manager) providerSnapshot() Provider {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.provider
}

func (m *Manager) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	p := m.providerSnapshot()
	if p == nil {
		return nil, fmt.Errorf("向量模型未就绪")
	}
	vecs, err := p.Embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	t := m.effectiveTruncateDim(p.Dim())
	m.mu.RUnlock()
	if t > 0 {
		for i := range vecs {
			vecs[i] = TruncateVec(vecs[i], t)
		}
	}
	return vecs, nil
}

// EmbedQuery 对检索查询做向量化：本地模型若声明了查询指令，自动加前缀。
func (m *Manager) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	p := m.providerSnapshot()
	if p == nil {
		return nil, fmt.Errorf("向量模型未就绪")
	}
	if qp, ok := p.(QueryPrefixer); ok {
		if pre := strings.TrimSpace(qp.QueryPrefix()); pre != "" {
			text = pre + text
		}
	}
	vecs, err := p.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, fmt.Errorf("向量为空")
	}
	m.mu.RLock()
	t := m.effectiveTruncateDim(p.Dim())
	m.mu.RUnlock()
	return TruncateVec(vecs[0], t), nil
}

func (m *Manager) SetEmbeddedDocs(n int64) {
	m.mu.Lock()
	m.docs = n
	m.mu.Unlock()
}

func (m *Manager) Status() Status {
	m.mu.RLock()
	st := m.status
	p := m.provider
	docs := m.docs
	m.mu.RUnlock()
	if p != nil {
		info := p.Info()
		if st.State == "ready" {
			st.Provider = info.Provider
			st.Dim = info.Dim
			st.TruncateDim = m.effectiveTruncateDim(info.Dim)
			if st.TruncateDim > 0 {
				st.Dim = st.TruncateDim
			}
			st.Pooling = info.Pooling
			st.Threads = info.Threads
			st.Dir = info.Dir
			st.CacheHit = info.CacheHit
			st.CacheMiss = info.CacheMiss
			if st.ModelName == "" {
				st.ModelName = info.ModelName
			}
		}
	}
	st.EmbeddedDocs = docs
	st.UpdatedAt = time.Now()
	return st
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		m.cancel()
	}
	if m.provider != nil {
		m.provider.Close()
		m.provider = nil
	}
}
