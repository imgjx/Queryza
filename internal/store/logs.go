package store

import "context"

// RecentCrawlLogs 返回本节点最近的抓取日志，供主节点远程拉取。
func (d *DB) RecentCrawlLogs(ctx context.Context, limit int) ([]CrawlLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 120
	}
	rows, err := d.QueryContext(ctx, `SELECT id,url,domain,status,http_code,bytes,error,duration_ms,node_id,COALESCE(rule_id,''),created_at
		FROM crawl_logs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]CrawlLog, 0, limit)
	for rows.Next() {
		var l CrawlLog
		if rows.Scan(&l.ID, &l.URL, &l.Domain, &l.Status, &l.HTTPCode, &l.Bytes, &l.Error, &l.DurationMS, &l.NodeID, &l.RuleID, &l.CreatedAt) == nil {
			out = append(out, l)
		}
	}
	return out, nil
}
