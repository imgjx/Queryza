package store

import (
	"database/sql"
	"fmt"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// DB 包一层 database/sql，记住底层引擎，便于按方言分派。
// pgsql 走驱动程序包装（见 dialect.go），SQL 语句在驱动层被重写，
// 业务代码里的 ? 占位符与 MySQL 专有写法都不用改。
type DB struct {
	*sql.DB
	engine string
}

// OpenDB 按引擎打开数据库。engine 支持 mysql / pgsql（postgres、pg 都认）。
func OpenDB(engine, dsn string, maxOpen, maxIdle, lifeSec int) (*DB, error) {
	eng := NormalizeEngine(engine)
	driverName := "mysql"
	if eng == string(Postgres) {
		registerPG()
		driverName = pgDriverName
	}
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	if maxOpen <= 0 {
		maxOpen = 32
	}
	if maxIdle <= 0 {
		maxIdle = 8
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(time.Duration(lifeSec) * time.Second)
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("连接数据库失败: %w", err)
	}
	return &DB{DB: db, engine: eng}, nil
}

// Engine 当前存储引擎（mysql / pgsql）。
func (d *DB) Engine() string { return d.engine }

// IsPostgres 是否 PostgreSQL。
func (d *DB) IsPostgres() bool { return d.engine == string(Postgres) }

// Migrate 建表。DDL 由 schema.go 按引擎渲染；
// db 节点也可以先把语句下发给节点、由节点自己执行（见 DDLStatements）。
func (d *DB) Migrate() error {
	for _, s := range DDLStatements(d.engine) {
		if _, err := d.Exec(s); err != nil {
			return fmt.Errorf("建表失败: %w", err)
		}
	}
	// PostgreSQL 的增量列用 IF NOT EXISTS 直接补，语法幂等，不依赖 information_schema。
	if d.engine == string(Postgres) {
		for _, ddl := range []string{
			`ALTER TABLE documents ADD COLUMN IF NOT EXISTS content_kind VARCHAR(32) NOT NULL DEFAULT 'full'`,
			`ALTER TABLE documents ADD COLUMN IF NOT EXISTS shard INT NOT NULL DEFAULT 0`,
			`ALTER TABLE crawl_queue ADD COLUMN IF NOT EXISTS shard INT NOT NULL DEFAULT 0`,
		} {
			d.Exec(ddl)
		}
		d.Exec(`CREATE INDEX IF NOT EXISTS idx_status_len ON documents(index_status, content_len)`)
		return nil
	}
	// 下面的增量迁移依赖 information_schema 与 MySQL 专有语法，
	// 只对 MySQL 生效；PostgreSQL 用完整 schema 建库，无需补列。
	if d.engine != string(MySQL) {
		return nil
	}
	// 增量索引：按域名轮转领取任务需要 (status,domain) 索引
	d.ensureIndex("crawl_queue", "idx_status_domain", "KEY idx_status_domain (status, domain)")
	d.ensureIndex("documents", "idx_content_hash", "KEY idx_content_hash (content_hash)")
	// 分片检索按 (domain,shard) 过滤
	d.ensureIndex("documents", "idx_domain_shard", "KEY idx_domain_shard (domain, shard)")
	// BM25 每次检索都要 N 与 avgdl；老库没这条覆盖索引会全表扫，7 万行实测 8.8 秒
	d.ensureIndex("documents", "idx_status_len", "KEY idx_status_len (index_status, content_len)")

	// 增量列：老库升级时补齐
	for _, c := range []struct{ table, col, ddl string }{
		{"nodes", "secret", "secret VARCHAR(64) NOT NULL DEFAULT ''"},
		{"nodes", "enabled", "enabled TINYINT NOT NULL DEFAULT 1"},
		{"nodes", "version", "version VARCHAR(32) NOT NULL DEFAULT ''"},
		{"nodes", "last_ip", "last_ip VARCHAR(64) NOT NULL DEFAULT ''"},
		{"crawl_logs", "rule_id", "rule_id VARCHAR(32) NOT NULL DEFAULT ''"},
		{"documents", "shard", "shard INT NOT NULL DEFAULT 0"},
		{"crawl_queue", "shard", "shard INT NOT NULL DEFAULT 0"},
		{"domain_replicas", "shard", "shard INT NOT NULL DEFAULT 0"},
		{"api_keys", "scopes", "scopes VARCHAR(255) NOT NULL DEFAULT 'search'"},
		{"documents", "content_kind", "content_kind VARCHAR(32) NOT NULL DEFAULT 'full'"},
	} {
		d.ensureColumn(c.table, c.col, c.ddl)
	}
	// 倒排表主键改造：以 (term,doc_id) 聚簇，去掉自增 id 与冗余唯一索引。
	// 写入变成按词项顺序追加，表也更小；只需迁移一次。
	d.migratePostingsPK()
	// 副本表主键加入分片维度
	d.migrateReplicaPK()

	// 旧版单副本分配表迁移到多副本表（幂等）
	d.Exec(`INSERT IGNORE INTO domain_replicas(domain,node_id,role,weight)
		SELECT domain,node_id,'primary',weight FROM domain_assignments`)
	return nil
}

func (d *DB) migratePostingsPK() {
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='postings' AND COLUMN_NAME='id'`).Scan(&n); err != nil {
		return
	}
	if n == 0 {
		return
	}
	d.Exec(`ALTER TABLE postings DROP PRIMARY KEY, DROP KEY uk_term_doc, DROP COLUMN id, ADD PRIMARY KEY(term,doc_id)`)
}

func (d *DB) migrateReplicaPK() {
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='domain_replicas'
		  AND INDEX_NAME='PRIMARY' AND COLUMN_NAME='shard'`).Scan(&n); err != nil {
		return
	}
	if n > 0 {
		return
	}
	d.Exec(`ALTER TABLE domain_replicas DROP PRIMARY KEY, ADD PRIMARY KEY(domain, shard, node_id)`)
}

func (d *DB) ensureIndex(table, name, ddl string) {
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND INDEX_NAME=?`, table, name).Scan(&n); err != nil {
		return
	}
	if n == 0 {
		d.Exec("ALTER TABLE " + table + " ADD " + ddl)
	}
}

func (d *DB) ensureColumn(table, col, ddl string) {
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND COLUMN_NAME=?`, table, col).Scan(&n); err != nil {
		return
	}
	if n == 0 {
		d.Exec("ALTER TABLE " + table + " ADD COLUMN " + ddl)
	}
}

func (d *DB) SetConfig(k, v string) error {
	_, err := d.Exec(`INSERT INTO system_config(k,v) VALUES(?,?) ON DUPLICATE KEY UPDATE v=VALUES(v)`, k, v)
	return err
}

func (d *DB) GetConfig(k string, def string) string {
	var v string
	err := d.QueryRow(`SELECT v FROM system_config WHERE k=?`, k).Scan(&v)
	if err != nil {
		return def
	}
	return v
}
