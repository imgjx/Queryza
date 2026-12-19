// Package embedding 提供文本向量化能力：本地推理（纯 Go，无外部运行时）
// 与 OpenAI 兼容接口两种 Provider，并负责模型目录、下载与热切换。
package embedding

import (
	"strings"
	"time"
)

// ModelSpec 描述一个内置向量模型。
// 列表顺序即后台展示顺序，第一个是默认推荐模型。
type ModelSpec struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Repo        string   `json:"repo"`
	URL         string   `json:"url"`
	Arch        string   `json:"arch"`    // awa | bert
	Dim         int      `json:"dim"`     // 输出维度
	Pooling     string   `json:"pooling"` // mean | cls
	QueryPrefix string   `json:"query_prefix,omitempty"`
	Files       []string `json:"files"`
	SizeMB      int      `json:"size_mb"`
	Languages   []string `json:"languages"`
	Desc        string   `json:"desc"`
	DescEN      string   `json:"desc_en"`
	// QuantFiles 模型仓库自带的量化权重（如 model.int8.safetensors）。
	// 存在时优先使用，避免节点重复量化；为空则在本机做 int8 量化。
	QuantFiles []string `json:"quant_files,omitempty"`
	// Eps 层归一化 epsilon，0 表示按模型类型取默认值。
	Eps float64 `json:"-"`
}

// Catalog 内置模型。顺序固定，第一个是主推模型（awa）。
var Catalog = []ModelSpec{
	{
		ID: "awaembedding-v1-flash-1217", Name: "awaembedding-v1-flash-1217",
		Repo: "imgjx/awaembedding-v1-flash-1217", URL: "https://huggingface.co/imgjx/awaembedding-v1-flash-1217",
		Arch: "awa", Dim: 256, Pooling: "mean",
		Files:     []string{"model.pt", "tokenizer.json", "README.md"},
		SizeMB:    48,
		Languages: []string{"zh"},
		Desc:      "快。256 维，CPU 上最快。",
		DescEN:    "Fast. 256-dim, fastest on CPU.",
	},
	{
		ID: "bge-zh-small", Name: "bge-small-zh-v1.5",
		Repo: "BAAI/bge-small-zh-v1.5", URL: "https://huggingface.co/BAAI/bge-small-zh-v1.5",
		Arch: "bert", Dim: 512, Pooling: "cls",
		QueryPrefix: "为这个句子生成表示以用于检索相关文章：",
		Files:       []string{"model.safetensors", "tokenizer.json", "config.json", "1_Pooling/config.json"},
		SizeMB:      95,
		Languages:   []string{"zh", "en"},
		Desc:        "BGE 中文小模型，4 层 512 维，中文语义匹配稳定，检索时自动加查询指令。",
		DescEN:      "BGE small Chinese model, 4 layers / 512-dim. Stable Chinese semantics; query instruction is added automatically.",
	},
	{
		ID: "bge-zh-base", Name: "bge-base-zh-v1.5",
		Repo: "BAAI/bge-base-zh-v1.5", URL: "https://huggingface.co/BAAI/bge-base-zh-v1.5",
		Arch: "bert", Dim: 768, Pooling: "cls",
		QueryPrefix: "为这个句子生成表示以用于检索相关文章：",
		// 该仓库只提供 pytorch_model.bin（无 safetensors）
		Files:     []string{"pytorch_model.bin", "tokenizer.json", "config.json", "1_Pooling/config.json"},
		SizeMB:    400,
		Languages: []string{"zh", "en"},
		Desc:      "BGE 中文 base 模型，12 层 768 维，语义质量比 small 更好，占用也更大。",
		DescEN:    "BGE base Chinese model, 12 layers / 768-dim. Better semantic quality than small, at higher memory cost.",
	},
	{
		ID: "m3e", Name: "m3e-small",
		Repo: "moka-ai/m3e-small", URL: "https://huggingface.co/moka-ai/m3e-small",
		Arch: "bert", Dim: 512, Pooling: "mean",
		Files:     []string{"pytorch_model.bin", "tokenizer.json", "config.json", "1_Pooling/config.json"},
		SizeMB:    100,
		Languages: []string{"zh"},
		Desc:      "M3E 中文小模型，均值池化，对长句与口语化文本更稳。",
		DescEN:    "M3E small Chinese model with mean pooling; steadier on long and colloquial text.",
	},
	{
		ID: "m3e-base", Name: "m3e-base",
		Repo: "moka-ai/m3e-base", URL: "https://huggingface.co/moka-ai/m3e-base",
		Arch: "bert", Dim: 768, Pooling: "mean",
		Files:     []string{"model.safetensors", "tokenizer.json", "config.json", "1_Pooling/config.json"},
		SizeMB:    400,
		Languages: []string{"zh"},
		Desc:      "M3E 中文 base 模型，12 层 768 维，长文本语义更丰富。",
		DescEN:    "M3E base Chinese model, 12 layers / 768-dim; richer semantics on long text.",
	},
	{
		ID: "awaembedding-v1-flash", Name: "awaembedding-v1-flash",
		Repo: "imgjx/awaembedding-v1-flash", URL: "https://huggingface.co/imgjx/awaembedding-v1-flash",
		Arch: "awa", Dim: 256, Pooling: "mean",
		Files:     []string{"model.pt", "tokenizer.json", "README.md"},
		SizeMB:    48,
		Languages: []string{"zh"},
		Desc:      "快（旧版）。256 维，已被 v1-flash-1217 取代。",
		DescEN:    "Fast (legacy). 256-dim, superseded by v1-flash-1217.",
	},
}

// ResolveModel 按 ID / 别名（不区分大小写、忽略连字符）查内置模型。
func ResolveModel(id string) *ModelSpec {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" {
		return &Catalog[0]
	}
	norm := func(s string) string {
		s = strings.ToLower(s)
		s = strings.ReplaceAll(s, "-", "")
		s = strings.ReplaceAll(s, "_", "")
		return s
	}
	// 常见别名
	switch norm(id) {
	case "awa", "awaembeddingv1flash1217", "flash", "flash1217", "1217":
		return &Catalog[0]
	case "bge", "bgezh", "bgesmall", "bgezhsmall", "bgesmallzhv15":
		return &Catalog[1]
	case "bgebase", "bgezhbase", "bgebasezhv15":
		return &Catalog[2]
	case "m3esmall", "m3e":
		return &Catalog[3]
	case "m3ebase":
		return &Catalog[4]
	case "awaembeddingv1flash", "flashv1", "oldflash":
		return &Catalog[5]
	}
	for i := range Catalog {
		if norm(Catalog[i].ID) == norm(id) || norm(Catalog[i].Name) == norm(id) {
			return &Catalog[i]
		}
	}
	return nil
}

// QuantMode 是部署时可选的量化档位。
type QuantMode struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Desc   string `json:"desc"`
	DescEN string `json:"desc_en"`
}

// QuantModes 是后台下拉可选项，顺序即展示顺序，第一项为默认。
var QuantModes = []QuantMode{
	{ID: "int8", Name: "int8 分块量化", Desc: "权重约占 fp32 的 1/4，余弦偏差 <0.001，默认推荐", DescEN: "1/4 of fp32 size, cosine drift <0.001. Default."},
	{ID: "int4", Name: "int4 分组量化", Desc: "权重约占 fp32 的 1/5，内存优先，余弦偏差约 0.03", DescEN: "~1/5 of fp32 size, memory-first; cosine drift around 0.03."},
	{ID: "off", Name: "fp32 全精度", Desc: "不量化，精度最高，内存与首次加载开销最大", DescEN: "No quantization. Best quality, highest memory."},
}

// NormalizeQuant 把配置里的量化档位归一到 int8 / int4 / off，空值与旧值按 int8 处理。
func NormalizeQuant(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "off", "none", "fp32", "float", "false", "0":
		return "off"
	case "int4", "q4", "4bit", "4":
		return "int4"
	case "int8", "q8", "8bit", "8", "auto", "":
		return "int8"
	}
	return "int8"
}

// LoadedModel 是当前 Provider 的只读快照。
type LoadedModel struct {
	Spec    *ModelSpec
	Dir     string
	Dim     int
	Threads int
}

// Status 供后台与心跳展示，字段全部可 JSON 序列化。
type Status struct {
	State     string `json:"state"` // disabled | idle | downloading | loading | ready | error
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	ModelName string `json:"model_name"`
	Dim       int    `json:"dim"`
	// TruncateDim 生效的维度截断（0 = 不截断）。Dim 是截断后的实际维度。
	TruncateDim  int       `json:"truncate_dim"`
	Pooling      string    `json:"pooling"`
	Quant        string    `json:"quant"` // off | int8-model | int8-mixed | int8-local | int4-local
	Threads      int       `json:"threads"`
	Endpoint     string    `json:"endpoint"`
	Dir          string    `json:"dir"`
	Progress     float64   `json:"progress"`
	Downloaded   int64     `json:"downloaded"`
	Total        int64     `json:"total"`
	CurrentFile  string    `json:"current_file"`
	SpeedBPS     int64     `json:"speed_bps"`
	Message      string    `json:"message"`
	Error        string    `json:"error"`
	Ready        bool      `json:"ready"`
	LoadedAt     string    `json:"loaded_at"`
	CacheHit     int64     `json:"cache_hit"`
	CacheMiss    int64     `json:"cache_miss"`
	QueueDepth   int       `json:"queue_depth"`
	EmbeddedDocs int64     `json:"embedded_docs"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (s Status) Clone() Status { return s }

// FileProgress 下载进度回调。
type FileProgress struct {
	File       string
	Downloaded int64
	Total      int64
	SpeedBPS   int64
	Done       bool
}
