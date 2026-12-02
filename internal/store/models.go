package store

import "time"

type Document struct {
	ID      int64  `json:"id"`
	URL     string `json:"url"`
	URLHash string `json:"url_hash"`
	Domain  string `json:"domain"`
	Shard   int    `json:"shard"`
	Title   string `json:"title"`
	Content string `json:"content"`
	// ContentKind 说明 Content 里到底是什么：full 全文 / snippet 正文前缀 /
	// meta:description 站点自己声明的摘要。入库策略可审计，不再靠猜。
	ContentKind   string    `json:"content_kind"`
	ContentLen    int       `json:"content_len"`
	HTTPStatus    int       `json:"http_status"`
	FetchedAt     time.Time `json:"fetched_at"`
	ContentHash   string    `json:"content_hash"`
	SimHash       int64     `json:"simhash"`
	Embedding     []float32 `json:"-"`
	EmbeddingDim  int       `json:"embedding_dim"`
	SiteWeight    float64   `json:"site_weight"`
	DynamicWeight float64   `json:"dynamic_weight"`
	TrustScore    float64   `json:"trust_score"`
	SpamScore     float64   `json:"spam_score"`
	IsHot         bool      `json:"is_hot"`
	IndexStatus   int       `json:"index_status"`
	CreatedAt     time.Time `json:"created_at"`
}

type Seed struct {
	ID       int64   `json:"id"`
	URL      string  `json:"url"`
	Domain   string  `json:"domain"`
	Name     string  `json:"name"`
	Category string  `json:"category"`
	Weight   float64 `json:"weight"`
	Enabled  bool    `json:"enabled"`
	Depth    int     `json:"depth"`
	// NodeID 该种子域名当前的主副本节点，仅用于后台按节点分组展示，不落库
	NodeID string `json:"node_id,omitempty"`
}

// DiscoveredDomain 抓取过程中自动发现并登记的站点。
type DiscoveredDomain struct {
	Domain       string    `json:"domain"`
	SourceDomain string    `json:"source_domain"`
	NodeID       string    `json:"node_id"`
	Status       string    `json:"status"`
	Docs         int       `json:"docs"`
	Pages        int       `json:"pages"`
	FirstSeen    time.Time `json:"first_seen"`
	LastSeen     time.Time `json:"last_seen"`
}

type Node struct {
	ID            int64     `json:"-"`
	NodeID        string    `json:"node_id"`
	Name          string    `json:"name"`
	Addr          string    `json:"addr"`
	Role          string    `json:"role"`
	Status        string    `json:"status"`
	Weight        float64   `json:"weight"`
	DocCount      int64     `json:"doc_count"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
	IsSelf        bool      `json:"is_self"`
	Config        string    `json:"config"`
	Secret        string    `json:"-"`
	Enabled       bool      `json:"enabled"`
	Version       string    `json:"version"`
	LastIP        string    `json:"last_ip"`
}

type DomainReplica struct {
	Domain string  `json:"domain"`
	NodeID string  `json:"node_id"`
	Role   string  `json:"role"`
	Weight float64 `json:"weight"`
}

type DomainAssignment struct {
	Domain string  `json:"domain"`
	Shard  int     `json:"shard"`
	NodeID string  `json:"node_id"`
	Role   string  `json:"role"`
	Weight float64 `json:"weight"`
}

type APIKey struct {
	ID         int64      `json:"id"`
	KeyPrefix  string     `json:"key_prefix"`
	Name       string     `json:"name"`
	QPSLimit   int        `json:"qps_limit"`
	DailyQuota int        `json:"daily_quota"`
	DailyUsed  int        `json:"daily_used"`
	ResultMax  int        `json:"result_max"`
	Scopes     string     `json:"scopes"`
	Enabled    bool       `json:"enabled"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

type CrawlTask struct {
	ID        int64     `json:"id"`
	URL       string    `json:"url"`
	URLHash   string    `json:"url_hash"`
	Domain    string    `json:"domain"`
	Depth     int       `json:"depth"`
	Priority  int       `json:"priority"`
	Status    string    `json:"status"`
	Retries   int       `json:"retries"`
	NodeID    string    `json:"node_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type CrawlLog struct {
	ID         int64     `json:"id"`
	URL        string    `json:"url"`
	Domain     string    `json:"domain"`
	Status     string    `json:"status"`
	HTTPCode   int       `json:"http_code"`
	Bytes      int       `json:"bytes"`
	Error      string    `json:"error"`
	DurationMS int       `json:"duration_ms"`
	NodeID     string    `json:"node_id"`
	RuleID     string    `json:"rule_id"`
	CreatedAt  time.Time `json:"created_at"`
}

type SearchHit struct {
	DocID      int64   `json:"doc_id"`
	URL        string  `json:"url"`
	Title      string  `json:"title"`
	Domain     string  `json:"domain"`
	Snippet    string  `json:"snippet"`
	Score      float64 `json:"score"`
	BM25       float64 `json:"bm25"`
	Vector     float64 `json:"vector"`
	SiteWeight float64 `json:"site_weight"`
	FetchedAt  string  `json:"fetched_at"`
	Source     string  `json:"source"` // keyword|vector|hybrid
}

// ContentKindOrDefault 未设置时按 full 处理（老调用方与历史数据都是全文）。
func (d *Document) ContentKindOrDefault() string {
	if d.ContentKind == "" {
		return "full"
	}
	return d.ContentKind
}
