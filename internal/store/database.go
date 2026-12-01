package store

import (
	"context"
	"database/sql"
	"time"
)

// Database 一条数据库归属记录：哪个库由哪台 db 节点承载、算法在哪台节点上跑。
//
// 一个 Queryza 集群可以挂多个库（例如 MySQL 热库 + PostgreSQL 归档库），
// 每个库指定一个 owner 节点：数据落在那儿，建表、索引、检索这些算法也在那儿跑。
type Database struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Engine      string    `json:"engine"`
	OwnerNodeID string    `json:"owner_node_id"`
	Role        string    `json:"role"`
	Status      string    `json:"status"`
	Algo        bool      `json:"algo"`
	NodeCount   int       `json:"node_count"`
	DocCount    int64     `json:"doc_count"`
	DSNMasked   string    `json:"dsn_masked"`
	CreatedAt   time.Time `json:"created_at"`
}

// ListDatabases 列出全部库归属。
func (d *DB) ListDatabases(ctx context.Context) ([]Database, error) {
	rows, err := d.QueryContext(ctx, `SELECT id,name,engine,owner_node_id,role,status,algo,node_count,doc_count,dsn_masked,created_at
		FROM db_registry ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Database
	for rows.Next() {
		var x Database
		var algo int
		if err := rows.Scan(&x.ID, &x.Name, &x.Engine, &x.OwnerNodeID, &x.Role, &x.Status,
			&algo, &x.NodeCount, &x.DocCount, &x.DSNMasked, &x.CreatedAt); err != nil {
			return nil, err
		}
		x.Algo = algo != 0
		out = append(out, x)
	}
	return out, rows.Err()
}

// UpsertDatabase 登记/更新一个库的归属。
func (d *DB) UpsertDatabase(ctx context.Context, x Database) error {
	algo := 0
	if x.Algo {
		algo = 1
	}
	if x.Role == "" {
		x.Role = "primary"
	}
	if x.Status == "" {
		x.Status = "online"
	}
	_, err := d.ExecContext(ctx, `INSERT INTO db_registry(name,engine,owner_node_id,role,status,algo,node_count,doc_count,dsn_masked)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE engine=VALUES(engine),owner_node_id=VALUES(owner_node_id),
		 role=VALUES(role),status=VALUES(status),algo=VALUES(algo),
			node_count=VALUES(node_count),doc_count=VALUES(doc_count),dsn_masked=VALUES(dsn_masked)`,
		x.Name, NormalizeEngine(x.Engine), x.OwnerNodeID, x.Role, x.Status, algo, x.NodeCount, x.DocCount, x.DSNMasked)
	return err
}

// DeleteDatabase 移除库归属记录（不删数据，仅解除调度关系）。
func (d *DB) DeleteDatabase(ctx context.Context, name string) error {
	_, err := d.ExecContext(ctx, `DELETE FROM db_registry WHERE name=?`, name)
	return err
}

// OwnerOfDatabase 返回某库的归属节点；库不存在或未指定返回空。
func (d *DB) OwnerOfDatabase(ctx context.Context, name string) string {
	var owner string
	err := d.QueryRowContext(ctx, `SELECT owner_node_id FROM db_registry WHERE name=? LIMIT 1`, name).Scan(&owner)
	if err != nil && err != sql.ErrNoRows {
		return ""
	}
	return owner
}

// PrimaryOwner 返回主库（role=primary）的归属节点，供调度器限定算法落点。
// 没配库归属时返回空，表示不限制。
func (d *DB) PrimaryOwner(ctx context.Context) string {
	var owner string
	err := d.QueryRowContext(ctx, `SELECT owner_node_id FROM db_registry WHERE role='primary' AND owner_node_id<>'' LIMIT 1`).Scan(&owner)
	if err != nil {
		return ""
	}
	return owner
}
