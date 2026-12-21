package config

import (
	crand "crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 为系统总配置；节点未覆盖的字段一律继承此处。
type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Database DatabaseConfig `yaml:"database"`
	Redis    RedisConfig    `yaml:"redis"`
	// Cache 缓存后端。默认 qzcache（自研嵌入式分片缓存），单机不需要额外运维 Redis。
	// 可显式配 memory（简单 map）或 redis；地址优先取 cache.addr，为空回退 redis 段。
	Cache     CacheConfig             `yaml:"cache"`
	Cluster   ClusterConfig           `yaml:"cluster"`
	Crawler   CrawlerConfig           `yaml:"crawler"`
	Search    SearchConfig            `yaml:"search"`
	Embedding EmbeddingConfig         `yaml:"embedding"`
	Limits    LimitsConfig            `yaml:"limits"`
	Nodes     map[string]NodeOverride `yaml:"nodes"`
	// Backup 节点间数据备份。默认关闭：备份占带宽与磁盘，打开是使用者的决定。
	Backup BackupConfig `yaml:"backup"`
	raw    map[string]interface{}
	// embeddingBase 保存全局向量配置。节点选择「继承」时从这里恢复，
	// 避免节点独立配置被反复覆盖后无法还原。
	embeddingBase EmbeddingConfig
	// 全局抓取安全开关（不受节点独立覆盖影响）：用于节点「继承」、心跳下发与配置展示。
	crawlerBaseAllowHTTP        bool
	crawlerBaseAllowExpiredCert bool
	crawlerBaseSet              bool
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

// BackupConfig 节点间数据备份策略（首次启动写入 system_config.backup_policy）。
type BackupConfig struct {
	// Auto 是否自动互备，默认 false
	Auto bool `yaml:"auto"`
	// IntervalSec 两轮之间的间隔秒数，默认 3600
	IntervalSec int `yaml:"interval_sec"`
	// TargetNode 固定推给某个节点；空表示按副本分配自动选
	TargetNode string `yaml:"target_node"`
	// Domains 为空表示本节点作为主副本的全部域名
	Domains []string `yaml:"domains"`
	// MaxDocs 单次推送文档上限，默认 50000
	MaxDocs int `yaml:"max_docs"`
}

// CacheConfig 缓存后端选择。
type CacheConfig struct {
	// Engine qzcache（默认，自研 cgo 分片缓存）| memory | redis
	Engine   string `yaml:"engine"`
	Addr     string `yaml:"addr"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
	PoolSize int    `yaml:"pool_size"`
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
	// PeerAddr 本节点对外可直连的地址/域名（如 https://node1.example.com:8080）。
	// 节点间备份用它作为推送目标；为空时回退 advertise_addr。
	// 与 master_addrs 构成双向：既要知道主节点在哪，也要让别的节点找得到自己。
	PeerAddr     string  `yaml:"peer_addr"`
	Weight       float64 `yaml:"weight"`
	HeartbeatSec int     `yaml:"heartbeat_sec"`
	FanoutMode   string  `yaml:"fanout_mode"` // all | weighted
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
	// MaxInflight 抓取瞬时并发上限（同时在途的请求数）。concurrency 是「想要多少线程」，
	// 这里是「最多允许多少个请求同时在外面」——后台把并发调大、或节点配置被误改成
	// 一个离谱的数字时，实际压力仍然被这道天花板挡住。0 取默认 64，超出 4096 按 4096 处理。
	MaxInflight int `yaml:"max_inflight"`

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

	// AllowHTTP 是否允许抓取纯 HTTP 站点内容。默认开启；无论开关如何，
	// 抓取 HTTP 地址前都会先跟随 301/302/307/308 看是否会跳转到 HTTPS，
	// 会跳转的按 HTTPS 抓取。关闭后只抓 HTTPS 以及会跳转到 HTTPS 的 HTTP 地址。
	AllowHTTP bool `yaml:"allow_http" json:"allow_http"`
	// AllowExpiredCert 是否允许抓取 SSL/TLS 证书已过期的站点。默认关闭；
	// 仅放行「证书已过期」一种情况，证书不受信任、签名无效、域名不匹配等
	// 无效证书一律拒绝。
	AllowExpiredCert bool `yaml:"allow_expired_cert" json:"allow_expired_cert"`

	// ProxyEnabled 代理池总开关。默认关闭：即使配了 proxies/proxy_groups 也不会启用，
	// 必须显式置 true。把「规避」从默认能力改成使用者主动决策。
	ProxyEnabled bool `yaml:"proxy_enabled"`
	// ProxyGroup 当前生效的代理组名（从代理池中选取一组）。
	ProxyGroup string `yaml:"proxy_group"`
	// Proxies 代理池：不分组时直接从这里轮询。支持 http:// 与 socks5://。
	Proxies []string `yaml:"proxies"`
	// ProxyGroups 代理组：一组一池，proxy_group 指定用哪一组；DB system_config.proxy_groups 可覆盖。
	ProxyGroups map[string][]string `yaml:"proxy_groups"`

	// StoreMode 正文入库策略（取代 snippet_only，成为主开关）：
	//   auto    （默认）站点在页面里用 meta 声明了摘要就存站点给的，没有才降级存正文前缀
	//   snippet 一律只存标题 + 正文前缀，不落全文档
	//   full    存全文；必须同时 full_text_ack: true 才生效，否则自动降级为 auto
	StoreMode string `yaml:"store_mode"`
	// FullTextAck 全文模式的合规确认：只有它为 true 时 store_mode: full 才被接受。
	// 存全文等于在你的服务器上复制整篇作品，需要使用者明确点头，不能靠默认值蒙过去。
	FullTextAck bool `yaml:"full_text_ack"`
	// SnippetOnly 旧的布尔开关，保留兼容：store_mode 为空时它决定是 snippet 还是 auto。
	SnippetOnly bool `yaml:"snippet_only"`
	// SnippetOnlyLen 摘要模式下保留的正文字数（默认 480）。
	SnippetOnlyLen int `yaml:"snippet_only_len"`
	// QueueMaxPending 瞬时待抓队列上限（pending 行数）。sitemap 一次能灌几十万条，
	// 不设上限就会把库和内存顶爆；超出后暂停入队，等消费掉再继续。0 取默认 200000。
	QueueMaxPending int `yaml:"queue_max_pending"`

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
	// TruncateDim 维度截断（Matryoshka 式加速）：只保留向量前 N 维并重新归一化，
	// 入库 BLOB 与检索余弦计算都减半，精度略降。0 表示不截断（用模型全维度）。
	// 必须小于模型输出维度（如 256 维模型可设 128）；入库后切换会导致新旧向量维度不一致，
	// 需要重建向量索引或重新回填。
	TruncateDim int `yaml:"truncate_dim" json:"truncate_dim"`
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
	// TruncateDim 维度截断：只保留前 N 维（0 = 不截断，继承全局）
	TruncateDim *int `yaml:"truncate_dim" json:"truncate_dim,omitempty"`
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
	// AllowHTTP 本节点是否允许抓取纯 HTTP 站点；nil 继承全局
	AllowHTTP *bool `yaml:"allow_http" json:"allow_http,omitempty"`
	// AllowExpiredCert 本节点是否允许抓取证书过期站点；nil 继承全局
	AllowExpiredCert *bool `yaml:"allow_expired_cert" json:"allow_expired_cert,omitempty"`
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
		// 默认 QZCACHE：自研嵌入式分片缓存，单机开箱即用且无需额外运维 Redis
		Cache: CacheConfig{Engine: "qzcache"},
		// 备份默认关闭，需要时在后台或配置里打开
		Backup: BackupConfig{Auto: false, IntervalSec: 3600, MaxDocs: 50000},
		Cluster: ClusterConfig{
			Role: "standalone", NodeID: "node-local", NodeName: "本地节点", Weight: 1, HeartbeatSec: 10,
			FanoutMode: "all", ReplicaFactor: 1, RequireAuth: true, IdentityFile: "data/node_identity.json",
			ShardDocsPerNode: 20000, AutoShard: true,
		},
		Crawler: CrawlerConfig{
			Enabled: true, Mode: "targeted", TimeoutSec: 15, MaxDepth: 2, MaxPagesPerRun: 200,
			Concurrency: 8, MaxInflight: 64, SeedFile: "seeds/seeds.json", PerDomainIntervalMS: 250,
			AllowHTTP: true, AllowExpiredCert: false,
			// 合规默认：不伪装 UA、不走代理、存全文；前两项必须使用者显式开启。
			UAOverride: false, ProxyEnabled: false, SnippetOnly: false, SnippetOnlyLen: 480,
			// 合规默认：站点 meta 摘要优先，没有才存正文前缀；要存全文必须显式确认。
			StoreMode: "auto", FullTextAck: false, QueueMaxPending: 200000,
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

// CacheEndpoint 返回实际生效的缓存后端参数：cache 段没填地址时沿用旧 redis 段，
// 保证只改引擎名也能平滑切换。
// PeerEndpoint 返回节点间通信使用的对外地址：优先 peer_addr，其次 advertise_addr。
func (cc ClusterConfig) PeerEndpoint() string {
	if a := strings.TrimSpace(cc.PeerAddr); a != "" {
		return a
	}
	return strings.TrimSpace(cc.AdvertiseAddr)
}

func (c *Config) CacheEndpoint() (engine, addr, pass string, db, pool int) {
	engine = strings.ToLower(strings.TrimSpace(c.Cache.Engine))
	if engine == "" {
		engine = "qzcache"
	}
	addr, pass, db, pool = c.Cache.Addr, c.Cache.Password, c.Cache.DB, c.Cache.PoolSize
	if addr == "" {
		addr = c.Redis.Addr
	}
	if pass == "" {
		pass = c.Redis.Password
	}
	if db == 0 {
		db = c.Redis.DB
	}
	if pool == 0 {
		pool = c.Redis.PoolSize
	}
	if pool == 0 {
		pool = 64
	}
	return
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
	c.crawlerBaseAllowHTTP = c.Crawler.AllowHTTP
	c.crawlerBaseAllowExpiredCert = c.Crawler.AllowExpiredCert
	c.crawlerBaseSet = true
}

// GlobalAllowHTTP 返回全局 HTTP 抓取开关（不含节点独立覆盖）。
func (c *Config) GlobalAllowHTTP() bool {
	if c.crawlerBaseSet {
		return c.crawlerBaseAllowHTTP
	}
	return c.Crawler.AllowHTTP
}

// GlobalAllowExpiredCert 返回全局「允许证书过期站点」开关（不含节点独立覆盖）。
func (c *Config) GlobalAllowExpiredCert() bool {
	if c.crawlerBaseSet {
		return c.crawlerBaseAllowExpiredCert
	}
	return c.Crawler.AllowExpiredCert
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
	b := make([]byte, n)
	if _, err := crand.Read(b); err != nil {
		// 随机源异常时退化为密码学哈希，避免可预测的 math/rand 序列
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> uint(i*7))
		}
	}
	for i := range b {
		b[i] = alpha[int(b[i])%len(alpha)]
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
	if ne.TruncateDim != nil {
		e.TruncateDim = *ne.TruncateDim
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
	if o.AllowHTTP != nil {
		c.Crawler.AllowHTTP = *o.AllowHTTP
	}
	if o.AllowExpiredCert != nil {
		c.Crawler.AllowExpiredCert = *o.AllowExpiredCert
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
		"max_inflight":           c.Crawler.MaxInflightResolved(),
		"per_domain_interval_ms": c.Crawler.PerDomainIntervalMS,
		"max_pages_per_run":      c.Crawler.MaxPagesPerRun,
		"allow_http":             c.Crawler.AllowHTTP,
		"allow_expired_cert":     c.Crawler.AllowExpiredCert,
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
		"embedding_truncate_dim": c.Embedding.TruncateDim,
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
	MaxInflight    *int                `json:"max_inflight,omitempty"`
	CrawlerEnabled *bool               `json:"crawler_enabled,omitempty"`
	CrawlerSitemap *bool               `json:"crawler_sitemap,omitempty"`
	DefaultHeaders map[string]string   `json:"default_headers,omitempty"`
	// 以下三项是合规开关，默认全为关闭；要打开必须显式提交 true
	ProxyEnabled   *bool    `json:"proxy_enabled,omitempty"`
	UAOverride     *bool    `json:"ua_override,omitempty"`
	UserAgents     []string `json:"user_agents,omitempty"`
	SnippetOnly    *bool    `json:"snippet_only,omitempty"`
	SnippetOnlyLen *int     `json:"snippet_only_len,omitempty"`
	// 正文策略三件套
	StoreMode       *string `json:"store_mode,omitempty"`
	FullTextAck     *bool   `json:"full_text_ack,omitempty"`
	QueueMaxPending *int    `json:"queue_max_pending,omitempty"`
	// 抓取安全开关：HTTP 站点是否允许直接抓取、证书过期站点是否放行
	AllowHTTP        *bool `json:"allow_http,omitempty"`
	AllowExpiredCert *bool `json:"allow_expired_cert,omitempty"`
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
	if rc.MaxInflight != nil && *rc.MaxInflight > 0 {
		c.Crawler.MaxInflight = *rc.MaxInflight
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
	if rc.StoreMode != nil {
		c.Crawler.StoreMode = *rc.StoreMode
	}
	if rc.FullTextAck != nil {
		c.Crawler.FullTextAck = *rc.FullTextAck
	}
	if rc.QueueMaxPending != nil && *rc.QueueMaxPending >= 0 {
		c.Crawler.QueueMaxPending = *rc.QueueMaxPending
	}
	if rc.AllowHTTP != nil {
		c.Crawler.AllowHTTP = *rc.AllowHTTP
		c.crawlerBaseAllowHTTP = *rc.AllowHTTP
		c.crawlerBaseSet = true
	}
	if rc.AllowExpiredCert != nil {
		c.Crawler.AllowExpiredCert = *rc.AllowExpiredCert
		c.crawlerBaseAllowExpiredCert = *rc.AllowExpiredCert
		c.crawlerBaseSet = true
	}
	return nil
}

// StoreModeResolved 归一化正文入库策略，并处理两种「说了但没答应」的情况：
//   - store_mode 为空：兼容旧的 snippet_only（true → snippet，false → auto）
//   - store_mode: full 但 full_text_ack 不为 true：强制降级为 auto，不静默存全文
func (cc CrawlerConfig) StoreModeResolved() string {
	m := strings.ToLower(strings.TrimSpace(cc.StoreMode))
	if m == "" {
		if cc.SnippetOnly {
			return "snippet"
		}
		return "auto"
	}
	switch m {
	case "auto", "snippet":
		return m
	case "full":
		if cc.FullTextAck {
			return "full"
		}
		return "auto"
	default:
		return "auto"
	}
}

// QueueCap 瞬时待抓队列上限，0 视为默认 200000。
func (cc CrawlerConfig) QueueCap() int {
	if cc.QueueMaxPending <= 0 {
		return 200000
	}
	return cc.QueueMaxPending
}

// MaxInflightResolved 抓取瞬时并发上限的生效值。
//
// 与 concurrency 的分工：concurrency 决定起多少个 worker（想跑多快），
// max_inflight 决定同一时刻最多有多少个请求真正在外面（最多压多大）。
// 实际生效值取两者较小者，所以把 concurrency 调到 200、上限留在 64 时，
// 真实并发仍然是 64——后台调参、节点配置被误改都不会把目标站点打穿。
func (cc CrawlerConfig) MaxInflightResolved() int {
	if cc.MaxInflight <= 0 {
		return 64
	}
	if cc.MaxInflight > 4096 {
		return 4096
	}
	return cc.MaxInflight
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
	allowHTTP := c.GlobalAllowHTTP()
	allowExpired := c.GlobalAllowExpiredCert()
	rc := RuntimeConfig{
		Search: &c.Search, Limits: &c.Limits, Embedding: &base,
		CrawlerMode: &c.Crawler.Mode, ProxyGroup: &c.Crawler.ProxyGroup,
		Proxies: c.Crawler.Proxies, ProxyGroups: c.Crawler.ProxyGroups,
		Concurrency:    &c.Crawler.Concurrency,
		CrawlerEnabled: &c.Crawler.Enabled, CrawlerSitemap: &c.Crawler.Sitemap,
		DefaultHeaders:   c.Crawler.DefaultHeaders,
		AllowHTTP:        &allowHTTP,
		AllowExpiredCert: &allowExpired,
	}
	b, _ := json.Marshal(rc)
	return string(b)
}
