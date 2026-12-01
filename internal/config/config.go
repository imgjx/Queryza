package config

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 为系统总配置；节点未覆盖的字段一律继承此处。
type Config struct {
	Server    ServerConfig            `yaml:"server"`
	Database  DatabaseConfig          `yaml:"database"`
	Redis     RedisConfig             `yaml:"redis"`
	Cluster   ClusterConfig           `yaml:"cluster"`
	Crawler   CrawlerConfig           `yaml:"crawler"`
	Search    SearchConfig            `yaml:"search"`
	Embedding EmbeddingConfig         `yaml:"embedding"`
	Limits    LimitsConfig            `yaml:"limits"`
	Nodes     map[string]NodeOverride `yaml:"nodes"`
	raw       map[string]interface{}
	// embeddingBase 保存全局向量配置。节点选择「继承」时从这里恢复，
	// 避免节点独立配置被反复覆盖后无法还原。
	embeddingBase EmbeddingConfig
}

type ServerConfig struct {
	Addr            string `yaml:"addr"`
	AdminPath       string `yaml:"admin_path"`
	AdminPathRandom bool   `yaml:"admin_path_random"`
	ReadTimeoutSec  int    `yaml:"read_timeout_sec"`
	WriteTimeoutSec int    `yaml:"write_timeout_sec"`
}

type DatabaseConfig struct {
	// Engine 存储引擎：mysql | pgsql。
	// db 节点用它声明自己承载哪种数据库；建表语句由主节点按该引擎生成后下发。
	Engine          string `yaml:"engine"`
	DSN             string `yaml:"dsn"`
	MaxOpenConns    int    `yaml:"max_open_conns"`
	MaxIdleConns    int    `yaml:"max_idle_conns"`
	ConnMaxLifetime int    `yaml:"conn_max_lifetime_sec"`
}

type RedisConfig struct {
	Addr     string `yaml:"addr"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
	PoolSize int    `yaml:"pool_size"`
}

type ClusterConfig struct {
	Role       string `yaml:"role"` // standalone | master | node | db
	NodeID     string `yaml:"node_id"`
	NodeName   string `yaml:"node_name"`
	MasterAddr string `yaml:"master_addr"`
	// MasterAddrs 主节点地址表，按顺序尝试：CDN 入口 → 备用 CDN → 直连 IP
	MasterAddrs   []string `yaml:"master_addrs"`
	AdvertiseAddr string   `yaml:"advertise_addr"`
	Weight        float64  `yaml:"weight"`
	HeartbeatSec  int      `yaml:"heartbeat_sec"`
	FanoutMode    string   `yaml:"fanout_mode"` // all | weighted
	// Secret 节点与主节点之间的通信密钥（HMAC-SHA256）；写入配置即固定，否则由主节点下发
	Secret string `yaml:"secret"`
	// ReplicaFactor 每个域名保存的副本数，1 表示单副本
	ReplicaFactor int `yaml:"replica_factor"`
	// RequireAuth 是否强制校验节点签名
	RequireAuth bool `yaml:"require_auth"`
	// IdentityFile 节点身份文件（保存下发的主节点地址、节点 ID 与密钥）
	IdentityFile string `yaml:"identity_file"`
	// Token 加入令牌，仅用于首次 enroll
	Token string `yaml:"token"`
	// ShardDocsPerNode 单节点期望承载的文档数，超过则把该域名拆成多个分片
	ShardDocsPerNode int `yaml:"shard_docs_per_node"`
	// AutoShard 是否按文档量自动调整分片
	AutoShard bool `yaml:"auto_shard"`
	// MasterID / MasterSecret 由节点 enroll 时下发，用于校验主节点签名
	MasterID     string `yaml:"-"`
	MasterSecret string `yaml:"-"`
	// Version 由主程序写入，随注册上报
	Version string `yaml:"-"`
}

type CrawlerConfig struct {
	Enabled        bool   `yaml:"enabled"`
	Mode           string `yaml:"mode"` // full | targeted
	TimeoutSec     int    `yaml:"timeout_sec"`
	MaxDepth       int    `yaml:"max_depth"`
	MaxPagesPerRun int    `yaml:"max_pages_per_run"`
	Concurrency    int    `yaml:"concurrency"`

	// UAOverride 是否启用自定义 UA 池。默认关闭——抓取一律使用可识别、
	// 可追溯的 QueryzaBot 标识；要改成浏览器 UA 必须显式打开，属于使用者的主动决策。
	UAOverride bool     `yaml:"ua_override"`
	UserAgents []string `yaml:"user_agents"`
	// UserAgent 单值形式（兼容旧配置），仅在 ua_override 打开时参与轮询。
	UserAgent string `yaml:"user_agent"`

	// PerDomainIntervalMS 同一域名两次请求的最小间隔（毫秒），0 表示不限制。
	// 站点 robots.txt 里的 Crawl-delay 更大时以站点声明为准（取两者最大值）。
	PerDomainIntervalMS int               `yaml:"per_domain_interval_ms"`
	DefaultHeaders      map[string]string `yaml:"default_headers"`

	// ProxyEnabled 代理池总开关。默认关闭：即使配了 proxies/proxy_groups 也不会启用，
	// 必须显式置 true。把「规避」从默认能力改成使用者主动决策。
	ProxyEnabled bool `yaml:"proxy_enabled"`
	// ProxyGroup 当前生效的代理组名（从代理池中选取一组）。
	ProxyGroup string `yaml:"proxy_group"`
	// Proxies 代理池：不分组时直接从这里轮询。支持 http:// 与 socks5://。
	Proxies []string `yaml:"proxies"`
	// ProxyGroups 代理组：一组一池，proxy_group 指定用哪一组；DB system_config.proxy_groups 可覆盖。
	ProxyGroups map[string][]string `yaml:"proxy_groups"`

	// SnippetOnly 只存摘要不存全文：入库只保留标题 + 正文前缀，不落全文档。
	// 最省硬盘，也是规避「向公众传播作品」争议最直接的一招——检索仍基于词项统计，
	// 但拿不到原文，只能定位到来源链接。默认关闭（存全文）。
	SnippetOnly bool `yaml:"snippet_only"`
	// SnippetOnlyLen 只存摘要模式保留的正文字数（默认 480）。
	SnippetOnlyLen int `yaml:"snippet_only_len"`

	AllowDomains []string `yaml:"allow_domains"`
	BlockDomains []string `yaml:"block_domains"`
	SeedFile     string   `yaml:"seed_file"`
	// DiscoverMaxPagesPerDomain 链接自发现的新域名（非种子）每域名入队预算，
	// 防止扩散到低质站点后失控；种子域名不受限。0 表示不限制。
	DiscoverMaxPagesPerDomain int `yaml:"discover_max_pages_per_domain"`
	// AutoStart 启动即常驻抓取（默认开）：队列耗尽后自动补种、重扫 sitemap、开下一轮，
	// 不需要再手动点「启动抓取」。max_pages_per_run 从「总上限」变为「每轮上限」。
	AutoStart bool `yaml:"auto_start"`

	// Sitemap 自动发现：抓取开始后先读 robots.txt / sitemap.xml，把站点地图里的 URL 灌进队列
	Sitemap           bool `yaml:"sitemap" json:"sitemap"`
	SitemapMaxURLs    int  `yaml:"sitemap_max_urls" json:"sitemap_max_urls"`
	SitemapMaxFiles   int  `yaml:"sitemap_max_files" json:"sitemap_max_files"`
	SitemapMaxDomains int  `yaml:"sitemap_max_domains" json:"sitemap_max_domains"`
}

type SearchConfig struct {
	TopK           int     `yaml:"top_k" json:"top_k"`
	BM25K1         float64 `yaml:"bm25_k1" json:"bm25_k1"`
	BM25B          float64 `yaml:"bm25_b" json:"bm25_b"`
	RRFK           float64 `yaml:"rrf_k" json:"rrf_k"`
	VectorWeight   float64 `yaml:"vector_weight" json:"vector_weight"`
	KeywordWeight  float64 `yaml:"keyword_weight" json:"keyword_weight"`
	SiteWeightW    float64 `yaml:"site_weight_w" json:"site_weight_w"`
	DynamicWeightW float64 `yaml:"dynamic_weight_w" json:"dynamic_weight_w"`
	TrustWeightW   float64 `yaml:"trust_weight_w" json:"trust_weight_w"`
	FreshnessW     float64 `yaml:"freshness_w" json:"freshness_w"`
	SpamPenaltyW   float64 `yaml:"spam_penalty_w" json:"spam_penalty_w"`
	// TitleWeight 查询词命中标题的加权：标题命中越多、越集中分越高。
	TitleWeight float64 `yaml:"title_weight" json:"title_weight"`
	// PositionWeight 查询词在正文中出现越靠前分越高的位置权重（0 关闭）。
	PositionWeight float64 `yaml:"position_weight" json:"position_weight"`
	Hybrid         bool    `yaml:"hybrid" json:"hybrid"`
	RerankTopN     int     `yaml:"rerank_top_n" json:"rerank_top_n"`
	SnippetLen     int     `yaml:"snippet_len" json:"snippet_len"`
}

type EmbeddingConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Provider：openai（OpenAI 兼容接口，可多节点共用）| local（本节点本地推理）
	Provider string `yaml:"provider" json:"provider"`
	BaseURL  string `yaml:"base_url" json:"base_url"` // OpenAI 兼容，如 https://api.openai.com/v1
	APIKey   string `yaml:"api_key" json:"api_key"`
	Model    string `yaml:"model" json:"model"` // local 为内置模型 ID；openai 为接口模型名
	Dim      int    `yaml:"dim" json:"dim"`
	Timeout  int    `yaml:"timeout_sec" json:"timeout_sec"`
	// Threads 本地推理线程数，0 表示自动
	Threads int `yaml:"threads" json:"threads"`
	// ModelsDir 本地模型存放目录
	ModelsDir string `yaml:"models_dir" json:"models_dir"`
	// Endpoint：auto（先官方后镜像）| official | mirror
	Endpoint string `yaml:"endpoint" json:"endpoint"`
	// AutoDownload 本地模型缺失时自动下载
	AutoDownload bool `yaml:"auto_download" json:"auto_download"`
	// AutoBackfill 向量模型就绪后自动补齐历史文档
	AutoBackfill bool `yaml:"auto_backfill" json:"auto_backfill"`
	// BatchSize 索引向量化的批大小
	BatchSize int `yaml:"batch_size" json:"batch_size"`
	// QueryPrefix 覆盖模型自带的查询指令前缀
	QueryPrefix string `yaml:"query_prefix" json:"query_prefix"`
	// Quantize 本地模型量化档位：int8（默认，模型自带 int8 权重优先）| int4 | off(fp32)。
	// 只在节点独立配置里生效：量化是部署期行为，跟机器内存与模型文件绑定。
	Quantize string `yaml:"quantize" json:"quantize"`
}

// NodeEmbedding 是节点级向量配置；nil 表示继承全局（即共用主配置）。
// 本地部署模型必须写在节点独立配置里，因为模型文件与线程数都是节点本地的。
type NodeEmbedding struct {
	Enabled      *bool   `yaml:"enabled" json:"enabled,omitempty"`
	Provider     *string `yaml:"provider" json:"provider,omitempty"` // local | openai | off
	Model        *string `yaml:"model" json:"model,omitempty"`
	BaseURL      *string `yaml:"base_url" json:"base_url,omitempty"`
	APIKey       *string `yaml:"api_key" json:"api_key,omitempty"`
	Dim          *int    `yaml:"dim" json:"dim,omitempty"`
	Threads      *int    `yaml:"threads" json:"threads,omitempty"`
	AutoDownload *bool   `yaml:"auto_download" json:"auto_download,omitempty"`
	// Quantize 本地部署的量化档位：int8（默认）| int4 | off
	Quantize *string `yaml:"quantize" json:"quantize,omitempty"`
}

type LimitsConfig struct {
	MaxDBDocsPerNode int `yaml:"max_db_docs_per_node" json:"max_db_docs_per_node"`
	// MaxDocsPerNode 单节点承载文档总数上限。节点文档数达到该值即判「满」：
	// 主节点停止向它派新任务，并把它名下的域名分片均分迁到其他在线节点。
	// 0 表示不限制。
	MaxDocsPerNode int `yaml:"max_docs_per_node" json:"max_docs_per_node"`
	MaxRedisDocs   int `yaml:"max_redis_docs" json:"max_redis_docs"`
	MaxRedisHot    int `yaml:"max_redis_hot" json:"max_redis_hot"`
	// MaxHotCache 本节点「热门查询保活缓存」的最大条数（Redis）。
	// 热门查询的结果被动写入，命中续保活，超限淘汰最久没人查的；0 表示关闭。
	MaxHotCache   int `yaml:"max_hot_cache" json:"max_hot_cache"`
	CrawlQueueMax int `yaml:"crawl_queue_max" json:"crawl_queue_max"`
	// MaxMemDocs 内存倒排索引的文档上限；超过则检索回落 SQL
	MaxMemDocs int `yaml:"max_mem_docs" json:"max_mem_docs"`
	// MaxVectors HNSW 向量索引的向量条数上限（另受 768MB 内存上限约束）
	MaxVectors int `yaml:"max_vectors" json:"max_vectors"`
}

// NodeOverride 节点级覆盖：只写需要覆盖的字段。
// 这些字段可以在管理后台「节点管理」里逐个节点单独设置，落库后热生效。
type NodeOverride struct {
	Weight         *float64          `yaml:"weight" json:"weight,omitempty"`
	CrawlerEnabled *bool             `yaml:"crawler_enabled" json:"crawler_enabled,omitempty"`
	ProxyGroup     *string           `yaml:"proxy_group" json:"proxy_group,omitempty"`
	Headers        map[string]string `yaml:"headers" json:"headers,omitempty"`
	MaxDBDocs      *int              `yaml:"max_db_docs" json:"max_db_docs,omitempty"`
	MaxRedisDocs   *int              `yaml:"max_redis_docs" json:"max_redis_docs,omitempty"`
	// MaxDocsPerNode 本节点文档总数上限；达到即判满并把任务卸走。0 表示继承全局
	MaxDocsPerNode *int `yaml:"max_docs_per_node" json:"max_docs_per_node,omitempty"`
	// MaxHotCache 本节点热门查询缓存条数；0 表示继承全局
	MaxHotCache *int    `yaml:"max_hot_cache" json:"max_hot_cache,omitempty"`
	Mode        *string `yaml:"mode" json:"mode,omitempty"`
	// Concurrency 本节点抓取并发（线程数）；0 表示继承全局
	Concurrency *int `yaml:"concurrency" json:"concurrency,omitempty"`
	// PerDomainIntervalMS 本节点同域请求最小间隔（毫秒）
	PerDomainIntervalMS *int `yaml:"per_domain_interval_ms" json:"per_domain_interval_ms,omitempty"`
	// MaxPagesPerRun 本节点单次运行抓取上限
	MaxPagesPerRun *int `yaml:"max_pages_per_run" json:"max_pages_per_run,omitempty"`
	// ShardDocs 本节点单分片承载的文档上限；超限上报主节点拆片。0 表示继承全局
	ShardDocs *int `yaml:"shard_docs" json:"shard_docs,omitempty"`
	// Embedding 节点独立向量配置；nil 表示继承全局配置（共用 OpenAI 兼容服务）。
	Embedding *NodeEmbedding `yaml:"embedding" json:"embedding,omitempty"`
}

func defaults() *Config {
	return &Config{
		Server: ServerConfig{Addr: ":8080", AdminPath: "", AdminPathRandom: true, ReadTimeoutSec: 15, WriteTimeoutSec: 60},
		Database: DatabaseConfig{
			DSN:          "queryza:queryza@tcp(127.0.0.1:3306)/queryza?charset=utf8mb4&parseTime=true&loc=Local",
			MaxOpenConns: 64, MaxIdleConns: 16, ConnMaxLifetime: 300,
		},
		Redis: RedisConfig{Addr: "127.0.0.1:6379", DB: 0, PoolSize: 64},
		Cluster: ClusterConfig{
			Role: "standalone", NodeID: "node-local", NodeName: "本地节点", Weight: 1, HeartbeatSec: 10,
			FanoutMode: "all", ReplicaFactor: 1, RequireAuth: true, IdentityFile: "data/node_identity.json",
			ShardDocsPerNode: 20000, AutoShard: true,
		},
		Crawler: CrawlerConfig{
			Enabled: true, Mode: "targeted", TimeoutSec: 15, MaxDepth: 2, MaxPagesPerRun: 200,
			Concurrency: 8, SeedFile: "seeds/seeds.json", PerDomainIntervalMS: 250,
			// 合规默认：不伪装 UA、不走代理、存全文；前两项必须使用者显式开启。
			UAOverride: false, ProxyEnabled: false, SnippetOnly: false, SnippetOnlyLen: 480,
			AutoStart: true, DiscoverMaxPagesPerDomain: 50,
			Sitemap: true, SitemapMaxURLs: 3000, SitemapMaxFiles: 20, SitemapMaxDomains: 200,
			// 默认头里不再放浏览器 UA：UA 由抓取器统一注入可识别标识，
			// 避免「开箱即伪装」——UA 覆盖只有在 ua_override 显式打开时才生效。
			DefaultHeaders: map[string]string{
				"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
				"Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
			},
		},
		Search: SearchConfig{
			TopK: 20, BM25K1: 1.2, BM25B: 0.75, RRFK: 60, VectorWeight: 0.5, KeywordWeight: 1.0,
			SiteWeightW: 1.0, DynamicWeightW: 0.5, TrustWeightW: 1.0, FreshnessW: 0.3, SpamPenaltyW: 2.0,
			TitleWeight: 0.8, PositionWeight: 0.6,
			Hybrid: true, RerankTopN: 100, SnippetLen: 160,
		},
		Embedding: EmbeddingConfig{
			Enabled: false, Provider: "openai", BaseURL: "https://api.openai.com/v1",
			Model: "text-embedding-3-small", Dim: 1536, Timeout: 20,
			ModelsDir: "data/models", Endpoint: "auto", AutoDownload: true, AutoBackfill: true, BatchSize: 8,
		},
		Limits: LimitsConfig{MaxDBDocsPerNode: 1000000, MaxDocsPerNode: 10000, MaxRedisDocs: 20000, MaxRedisHot: 200, MaxHotCache: 500, CrawlQueueMax: 500000, MaxMemDocs: 200000, MaxVectors: 100000},
		Nodes:  map[string]NodeOverride{},
	}
}

func Load(path string) (*Config, error) {
	c := defaults()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取配置失败: %w", err)
		}
		if err := yaml.Unmarshal(b, c); err != nil {
			return nil, fmt.Errorf("解析配置失败: %w", err)
		}
	}
	c.normalize()
	return c, nil
}

func (c *Config) normalize() {
	if c.Server.AdminPath == "" {
		if c.Server.AdminPathRandom {
			c.Server.AdminPath = "/qz-" + randToken(12)
		} else {
			c.Server.AdminPath = "/admin"
		}
	}
	if c.Cluster.Weight <= 0 {
		c.Cluster.Weight = 1
	}
	if c.Cluster.FanoutMode == "" {
		c.Cluster.FanoutMode = "all"
	}
	if c.Cluster.ReplicaFactor <= 0 {
		c.Cluster.ReplicaFactor = 1
	}
	if len(c.Cluster.MasterAddrs) == 0 && c.Cluster.MasterAddr != "" {
		c.Cluster.MasterAddrs = []string{c.Cluster.MasterAddr}
	}
	if c.Cluster.IdentityFile == "" {
		c.Cluster.IdentityFile = "data/node_identity.json"
	}
	if c.Embedding.Provider == "" {
		c.Embedding.Provider = "openai"
	}
	if c.Embedding.ModelsDir == "" {
		c.Embedding.ModelsDir = "data/models"
	}
	if c.Embedding.Endpoint == "" {
		c.Embedding.Endpoint = "auto"
	}
	if c.Embedding.BatchSize <= 0 {
		c.Embedding.BatchSize = 8
	}
	c.embeddingBase = c.Embedding
}

// SetGlobalEmbedding 更新全局向量配置（管理后台保存时调用）。
func (c *Config) SetGlobalEmbedding(e EmbeddingConfig) {
	if e.Provider == "" {
		e.Provider = "openai"
	}
	if e.ModelsDir == "" {
		e.ModelsDir = "data/models"
	}
	if e.Endpoint == "" {
		e.Endpoint = "auto"
	}
	if e.BatchSize <= 0 {
		e.BatchSize = 8
	}
	c.embeddingBase = e
}

func randToken(n int) string {
	const alpha = "abcdefghijklmnopqrstuvwxyz0123456789"
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	b := make([]byte, n)
	for i := range b {
		b[i] = alpha[r.Intn(len(alpha))]
	}
	return string(b)
}

// EmbeddingFor 计算某节点最终生效的向量配置：nil 表示继承全局。
func (c *Config) EmbeddingFor(o NodeOverride) EmbeddingConfig {
	return EmbeddingFrom(c.embeddingBase, o)
}

// EmbeddingFrom 以给定全局配置为基线，叠加节点独立配置。
func EmbeddingFrom(base EmbeddingConfig, o NodeOverride) EmbeddingConfig {
	e := base
	if o.Embedding == nil {
		return e
	}
	ne := o.Embedding
	if ne.Enabled != nil {
		e.Enabled = *ne.Enabled
	}
	if ne.Provider != nil {
		switch strings.ToLower(*ne.Provider) {
		case "off", "none", "disabled":
			e.Enabled = false
		case "local":
			e.Provider = "local"
			e.Enabled = true
		case "openai":
			e.Provider = "openai"
			e.Enabled = true
		}
	}
	if ne.Model != nil {
		e.Model = *ne.Model
	}
	if ne.BaseURL != nil {
		e.BaseURL = *ne.BaseURL
	}
	if ne.APIKey != nil {
		e.APIKey = *ne.APIKey
	}
	if ne.Dim != nil {
		e.Dim = *ne.Dim
	}
	if ne.Threads != nil {
		e.Threads = *ne.Threads
	}
	if ne.AutoDownload != nil {
		e.AutoDownload = *ne.AutoDownload
	}
	if ne.Quantize != nil {
		e.Quantize = *ne.Quantize
	}
	return e
}

// GlobalEmbedding 返回全局（共用）向量配置。
func (c *Config) GlobalEmbedding() EmbeddingConfig { return c.embeddingBase }

// ApplyNodeOverride 将节点级配置覆盖到主配置副本上。
func (c *Config) ApplyNodeOverride(nodeID string) {
	o, ok := c.Nodes[nodeID]
	if !ok {
		return
	}
	c.ApplyValues(o)
}

// ApplyValues 应用一份节点级覆盖（YAML 或后台下发的都走这里）。
func (c *Config) ApplyValues(o NodeOverride) {
	if o.Weight != nil {
		c.Cluster.Weight = *o.Weight
	}
	if o.CrawlerEnabled != nil {
		c.Crawler.Enabled = *o.CrawlerEnabled
	}
	if o.ProxyGroup != nil {
		c.Crawler.ProxyGroup = *o.ProxyGroup
	}
	if o.Mode != nil {
		c.Crawler.Mode = *o.Mode
	}
	if o.MaxDBDocs != nil {
		c.Limits.MaxDBDocsPerNode = *o.MaxDBDocs
	}
	if o.MaxDocsPerNode != nil && *o.MaxDocsPerNode >= 0 {
		c.Limits.MaxDocsPerNode = *o.MaxDocsPerNode
	}
	if o.MaxRedisDocs != nil {
		c.Limits.MaxRedisDocs = *o.MaxRedisDocs
	}
	if o.MaxHotCache != nil && *o.MaxHotCache >= 0 {
		c.Limits.MaxHotCache = *o.MaxHotCache
	}
	if o.Concurrency != nil && *o.Concurrency > 0 {
		c.Crawler.Concurrency = *o.Concurrency
	}
	if o.PerDomainIntervalMS != nil && *o.PerDomainIntervalMS >= 0 {
		c.Crawler.PerDomainIntervalMS = *o.PerDomainIntervalMS
	}
	if o.MaxPagesPerRun != nil && *o.MaxPagesPerRun >= 0 {
		c.Crawler.MaxPagesPerRun = *o.MaxPagesPerRun
	}
	if o.ShardDocs != nil && *o.ShardDocs > 0 {
		c.Cluster.ShardDocsPerNode = *o.ShardDocs
	}
	c.Embedding = c.EmbeddingFor(o)
	if len(o.Headers) > 0 {
		if c.Crawler.DefaultHeaders == nil {
			c.Crawler.DefaultHeaders = map[string]string{}
		}
		for k, v := range o.Headers {
			c.Crawler.DefaultHeaders[k] = v
		}
	}
}

// SelfConfig 返回节点自身覆盖后的快照（供 API 展示）。
func (c *Config) SelfConfig() map[string]interface{} {
	return map[string]interface{}{
		"role":                   c.Cluster.Role,
		"node_id":                c.Cluster.NodeID,
		"node_name":              c.Cluster.NodeName,
		"weight":                 c.Cluster.Weight,
		"crawler_mode":           c.Crawler.Mode,
		"crawler_on":             c.Crawler.Enabled,
		"concurrency":            c.Crawler.Concurrency,
		"per_domain_interval_ms": c.Crawler.PerDomainIntervalMS,
		"max_pages_per_run":      c.Crawler.MaxPagesPerRun,
		"proxy_group":            c.Crawler.ProxyGroup,
		"proxy_count":            len(c.Crawler.Proxies),
		"headers":                c.Crawler.DefaultHeaders,
		"max_db_docs":            c.Limits.MaxDBDocsPerNode,
		"max_docs_per_node":      c.Limits.MaxDocsPerNode,
		"max_redis_docs":         c.Limits.MaxRedisDocs,
		"embedding_enabled":      c.Embedding.Enabled,
		"embedding_provider":     c.Embedding.Provider,
		"embedding_model":        c.Embedding.Model,
		"embedding_dim":          c.Embedding.Dim,
		"embedding_threads":      c.Embedding.Threads,
	}
}

// RuntimeConfig 可在管理后台热更新的配置子集。
type RuntimeConfig struct {
	Search         *SearchConfig       `json:"search,omitempty"`
	Limits         *LimitsConfig       `json:"limits,omitempty"`
	Embedding      *EmbeddingConfig    `json:"embedding,omitempty"`
	CrawlerMode    *string             `json:"crawler_mode,omitempty"`
	ProxyGroup     *string             `json:"proxy_group,omitempty"`
	Proxies        []string            `json:"proxies,omitempty"`
	ProxyGroups    map[string][]string `json:"proxy_groups,omitempty"`
	Concurrency    *int                `json:"concurrency,omitempty"`
	CrawlerEnabled *bool               `json:"crawler_enabled,omitempty"`
	CrawlerSitemap *bool               `json:"crawler_sitemap,omitempty"`
	DefaultHeaders map[string]string   `json:"default_headers,omitempty"`
	// 以下三项是合规开关，默认全为关闭；要打开必须显式提交 true
	ProxyEnabled   *bool    `json:"proxy_enabled,omitempty"`
	UAOverride     *bool    `json:"ua_override,omitempty"`
	UserAgents     []string `json:"user_agents,omitempty"`
	SnippetOnly    *bool    `json:"snippet_only,omitempty"`
	SnippetOnlyLen *int     `json:"snippet_only_len,omitempty"`
}

func (c *Config) ApplyRuntimeJSON(s string) error {
	if s == "" {
		return nil
	}
	var probe struct {
		Search map[string]json.RawMessage `json:"search"`
		Limits map[string]json.RawMessage `json:"limits"`
	}
	_ = json.Unmarshal([]byte(s), &probe)
	var rc RuntimeConfig
	if err := json.Unmarshal([]byte(s), &rc); err != nil {
		return err
	}
	if rc.Search != nil {
		// 字段级合并：后台可能只提交一两个权重，整体覆盖会把 BM25 等其余参数清零，
		// 导致搜索质量莫名劣化。这里只覆盖请求里真正出现的键。
		mergeJSONFields(&c.Search, rc.Search, probe.Search)
	}
	if rc.Limits != nil {
		mergeJSONFields(&c.Limits, rc.Limits, probe.Limits)
	}
	if rc.Embedding != nil {
		c.SetGlobalEmbedding(*rc.Embedding)
	}
	if rc.CrawlerMode != nil {
		c.Crawler.Mode = *rc.CrawlerMode
	}
	if rc.ProxyGroup != nil {
		c.Crawler.ProxyGroup = *rc.ProxyGroup
	}
	if rc.Proxies != nil {
		c.Crawler.Proxies = rc.Proxies
	}
	if rc.ProxyGroups != nil {
		c.Crawler.ProxyGroups = rc.ProxyGroups
	}
	if rc.Concurrency != nil && *rc.Concurrency > 0 {
		c.Crawler.Concurrency = *rc.Concurrency
	}
	if rc.CrawlerEnabled != nil {
		c.Crawler.Enabled = *rc.CrawlerEnabled
	}
	if rc.CrawlerSitemap != nil {
		c.Crawler.Sitemap = *rc.CrawlerSitemap
	}
	if len(rc.DefaultHeaders) > 0 {
		c.Crawler.DefaultHeaders = rc.DefaultHeaders
	}
	if rc.ProxyEnabled != nil {
		c.Crawler.ProxyEnabled = *rc.ProxyEnabled
	}
	if rc.UAOverride != nil {
		c.Crawler.UAOverride = *rc.UAOverride
	}
	if rc.UserAgents != nil {
		c.Crawler.UserAgents = rc.UserAgents
	}
	if rc.SnippetOnly != nil {
		c.Crawler.SnippetOnly = *rc.SnippetOnly
	}
	if rc.SnippetOnlyLen != nil && *rc.SnippetOnlyLen > 0 {
		c.Crawler.SnippetOnlyLen = *rc.SnippetOnlyLen
	}
	return nil
}

// mergeJSONFields 把 src 中「请求里确实出现过的字段」写回 dst，未出现的保留原值。
// changed 为空（调用方直接构造结构体再序列化，没有原始 JSON 键信息）时退化为整体覆盖。
func mergeJSONFields(dst, src interface{}, changed map[string]json.RawMessage) {
	dv := reflect.ValueOf(dst)
	sv := reflect.ValueOf(src)
	if dv.Kind() != reflect.Ptr || sv.Kind() != reflect.Ptr || dv.IsNil() || sv.IsNil() {
		return
	}
	dv, sv = dv.Elem(), sv.Elem()
	if dv.Type() != sv.Type() {
		return
	}
	if len(changed) == 0 {
		dv.Set(sv)
		return
	}
	t := dv.Type()
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name == "" || name == "-" {
			continue
		}
		if _, ok := changed[name]; !ok {
			continue
		}
		if dv.Field(i).CanSet() {
			dv.Field(i).Set(sv.Field(i))
		}
	}
}

func (c *Config) RuntimeJSON() string {
	base := c.embeddingBase
	rc := RuntimeConfig{
		Search: &c.Search, Limits: &c.Limits, Embedding: &base,
		CrawlerMode: &c.Crawler.Mode, ProxyGroup: &c.Crawler.ProxyGroup,
		Proxies: c.Crawler.Proxies, ProxyGroups: c.Crawler.ProxyGroups,
		Concurrency:    &c.Crawler.Concurrency,
		CrawlerEnabled: &c.Crawler.Enabled, CrawlerSitemap: &c.Crawler.Sitemap,
		DefaultHeaders: c.Crawler.DefaultHeaders,
	}
	b, _ := json.Marshal(rc)
	return string(b)
}
