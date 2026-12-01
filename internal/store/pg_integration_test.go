//go:build pgintegration

// PostgreSQL 集成测试：需要真实 PG 实例。
//
//	go test -tags pgintegration ./internal/store -run Postgres -v
//	QZ_PG_DSN='postgres://user:pass@127.0.0.1:5432/queryza?sslmode=disable'
//
// 这里跑的是与 indexer 完全相同的语句，用来验证方言重写真的能让
// 建表 / upsert / 检索在 PG 上跑通，而不是只过单元测试。
package store

import (
	"context"
	"os"
	"testing"
	"time"
)

func openPG(t *testing.T) *DB {
	t.Helper()
	dsn := os.Getenv("QZ_PG_DSN")
	if dsn == "" {
		t.Skip("未设置 QZ_PG_DSN，跳过 PostgreSQL 集成测试")
	}
	db, err := OpenDB("pgsql", dsn, 8, 4, 60)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	return db
}

func TestPostgresSchemaAndUpsert(t *testing.T) {
	db := openPG(t)
	defer db.Close()
	ctx := context.Background()

	hash := "pg-it-" + time.Now().Format("150405.000000")
	// 与 indexer.go 一模一样的 upsert（含 LAST_INSERT_ID 技巧）
	upsert := `INSERT INTO documents
		(url,url_hash,domain,shard,title,content,content_len,http_status,fetched_at,content_hash,simhash,
		 site_weight,dynamic_weight,trust_score,spam_score,is_hot,index_status)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1)
		ON DUPLICATE KEY UPDATE
		 title=VALUES(title),content=VALUES(content),content_len=VALUES(content_len),
		 http_status=VALUES(http_status),fetched_at=VALUES(fetched_at),content_hash=VALUES(content_hash),
		 simhash=VALUES(simhash),site_weight=VALUES(site_weight),shard=VALUES(shard),index_status=1,id=LAST_INSERT_ID(id)`

	for i := 0; i < 2; i++ { // 第二次触发 ON CONFLICT 分支
		if _, err := db.ExecContext(ctx, upsert,
			"https://example.com/pg", hash, "example.com", 0, "标题"+string(rune('A'+i)),
			"正文内容", 100, 200, time.Now(), "ch-"+hash, 12345,
			1.0, 1.0, 0.5, 0.0, 0); err != nil {
			t.Fatalf("documents upsert 第 %d 次失败: %v", i+1, err)
		}
	}
	var id int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM documents WHERE url_hash=? LIMIT 1`, hash).Scan(&id); err != nil {
		t.Fatalf("回查主键失败: %v", err)
	}
	if id == 0 {
		t.Fatalf("主键不应为 0")
	}

	// postings：INSERT IGNORE → ON CONFLICT DO NOTHING
	if _, err := db.ExecContext(ctx, `INSERT IGNORE INTO postings(term,doc_id,tf) VALUES (?,?,?), (?,?,?)`,
		"词甲", id, 2, "词乙", id, 1); err != nil {
		t.Fatalf("postings 写入失败: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT IGNORE INTO postings(term,doc_id,tf) VALUES (?,?,?)`,
		"词甲", id, 1); err != nil {
		t.Fatalf("postings 冲突跳过失败: %v", err)
	}
	// terms：df=df+VALUES(df)
	if _, err := db.ExecContext(ctx, `INSERT INTO terms(term,df) VALUES (?,?) ON DUPLICATE KEY UPDATE df=df+VALUES(df)`,
		"词甲", 2); err != nil {
		t.Fatalf("terms upsert 失败: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO terms(term,df) VALUES (?,?) ON DUPLICATE KEY UPDATE df=df+VALUES(df)`,
		"词甲", 3); err != nil {
		t.Fatalf("terms 累加失败: %v", err)
	}
	var df int
	if err := db.QueryRowContext(ctx, `SELECT df FROM terms WHERE term=?`, "词甲").Scan(&df); err != nil {
		t.Fatalf("读 df 失败: %v", err)
	}
	if df != 5 {
		t.Fatalf("df 应累加到 5，实际 %d", df)
	}

	// system_config：SetConfig 走 upsert
	if err := db.SetConfig("pg_it_key", "v1"); err != nil {
		t.Fatalf("SetConfig 失败: %v", err)
	}
	if err := db.SetConfig("pg_it_key", "v2"); err != nil {
		t.Fatalf("SetConfig 覆盖失败: %v", err)
	}
	if got := db.GetConfig("pg_it_key", ""); got != "v2" {
		t.Fatalf("配置应更新为 v2，实际 %q", got)
	}

	// 内存索引加载用的时间函数
	var ts int64
	if err := db.QueryRowContext(ctx, `SELECT UNIX_TIMESTAMP(fetched_at) FROM documents WHERE id=?`, id).Scan(&ts); err != nil {
		t.Fatalf("UNIX_TIMESTAMP 重写失败: %v", err)
	}
	if ts <= 0 {
		t.Fatalf("时间戳应大于 0")
	}

	// 队列租约：FOR UPDATE SKIP LOCKED + LIMIT ?
	if _, err := db.ExecContext(ctx, `INSERT IGNORE INTO crawl_queue(url,url_hash,domain,shard,depth,priority,status,node_id)
		VALUES(?,?,?,?,?,?,?,?)`, "https://example.com/q", "q-"+hash, "example.com", 0, 0, 10, "pending", ""); err != nil {
		t.Fatalf("入队失败: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("开事务失败: %v", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,url FROM crawl_queue WHERE status='pending' AND domain > ?
		ORDER BY domain ASC, priority DESC, id ASC LIMIT ? FOR UPDATE SKIP LOCKED`, "", 5)
	if err != nil {
		tx.Rollback()
		t.Fatalf("租约查询失败: %v", err)
	}
	n := 0
	for rows.Next() {
		var qid int64
		var u string
		if err := rows.Scan(&qid, &u); err == nil {
			n++
		}
	}
	rows.Close()
	// 必须尽早释放行锁，否则后面的 DELETE 会等在这把锁上
	tx.Rollback()
	if n == 0 {
		t.Fatalf("应至少领到 1 条任务")
	}

	// 清理
	db.ExecContext(ctx, `DELETE FROM postings WHERE doc_id=?`, id)
	db.ExecContext(ctx, `DELETE FROM documents WHERE id=?`, id)
	db.ExecContext(ctx, `DELETE FROM terms WHERE term IN ('词甲','词乙')`)
	db.ExecContext(ctx, `DELETE FROM crawl_queue WHERE url_hash=?`, "q-"+hash)
}
