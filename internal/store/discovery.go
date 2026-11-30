package store

import (
	"context"
	"database/sql"
)

// UpsertDiscoveredDomain 登记一个抓取中发现的新域名（幂等）。
// sourceDomain 记录是从哪个站点跳到它的，nodeID 记录首次发现的节点。
func (d *DB) UpsertDiscoveredDomain(ctx context.Context, domain, sourceDomain, nodeID string) error {
	if domain == "" {
		return nil
	}
	_, err := d.ExecContext(ctx, `INSERT INTO discovered_domains(domain,source_domain,node_id,status)
		VALUES(?,?,?,'new')
		ON DUPLICATE KEY UPDATE last_seen=NOW(),
			source_domain=IF(source_domain='',VALUES(source_domain),source_domain),
			node_id=IF(node_id='',VALUES(node_id),node_id)`,
		domain, sourceDomain, nodeID)
	return err
}

// ListDiscoveredDomains 按节点（nodeID 为空表示全部）列出发现域名，按最近发现时间倒序。
func (d *DB) ListDiscoveredDomains(ctx context.Context, nodeID string, limit int) ([]DiscoveredDomain, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	const cols = `SELECT domain,source_domain,node_id,status,docs,pages,first_seen,last_seen FROM discovered_domains`
	var (
		rows *sql.Rows
		err  error
	)
	if nodeID == "" {
		rows, err = d.QueryContext(ctx, cols+` ORDER BY last_seen DESC LIMIT ?`, limit)
	} else {
		rows, err = d.QueryContext(ctx, cols+` WHERE node_id=? ORDER BY last_seen DESC LIMIT ?`, nodeID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DiscoveredDomain, 0, 64)
	for rows.Next() {
		var x DiscoveredDomain
		if rows.Scan(&x.Domain, &x.SourceDomain, &x.NodeID, &x.Status, &x.Docs, &x.Pages, &x.FirstSeen, &x.LastSeen) == nil {
			out = append(out, x)
		}
	}
	return out, nil
}

// PendingDiscoveredDomains 返回仍待抓取的发现域名，供启动/补种时继续爬。
func (d *DB) PendingDiscoveredDomains(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 || limit > 20000 {
		limit = 2000
	}
	rows, err := d.QueryContext(ctx, `SELECT domain FROM discovered_domains
		WHERE status IN ('new','active') ORDER BY last_seen DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0, 64)
	for rows.Next() {
		var dom string
		if rows.Scan(&dom) == nil && dom != "" {
			out = append(out, dom)
		}
	}
	return out, nil
}

// MarkDiscoveredStatus 更新发现域名的状态（new / active / seed / blocked）。
func (d *DB) MarkDiscoveredStatus(ctx context.Context, domain, status string) error {
	_, err := d.ExecContext(ctx, `UPDATE discovered_domains SET status=? WHERE domain=?`, status, domain)
	return err
}

// BumpDiscoveredDocs 累加发现域名已入库的文档数。
func (d *DB) BumpDiscoveredDocs(ctx context.Context, domain string, delta int) error {
	if domain == "" || delta == 0 {
		return nil
	}
	_, err := d.ExecContext(ctx, `UPDATE discovered_domains SET docs=docs+? WHERE domain=?`, delta, domain)
	return err
}

// CountDiscoveredDomains 统计发现域名池条数。
func (d *DB) CountDiscoveredDomains(ctx context.Context) (int64, error) {
	var n int64
	err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM discovered_domains`).Scan(&n)
	return n, err
}
