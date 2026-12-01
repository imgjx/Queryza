package store

// SQL 方言适配：让同一套 SQL 同时跑在 MySQL 与 PostgreSQL 上。
//
// 做法是在驱动层包一层，把语句在交给数据库之前重写：
//   - 占位符 ?  →  $1,$2…
//   - INSERT IGNORE            → INSERT … ON CONFLICT DO NOTHING
//   - ON DUPLICATE KEY UPDATE  → ON CONFLICT DO UPDATE SET，并把 VALUES(x) 换成 EXCLUDED.x
//   - DATE_SUB(NOW(), INTERVAL ? SECOND) → (NOW() - (? * INTERVAL '1 second'))
//
// 这样业务层的几百条 SQL 一句都不用改，MySQL 路径也完全不受影响
// （非 pgsql 引擎直接透传，连函数调用都不进）。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"regexp"
	"strings"
	"sync"

	pgxstdlib "github.com/jackc/pgx/v5/stdlib"
)

// Dialect 数据库方言。
type Dialect string

const (
	MySQL    Dialect = "mysql"
	Postgres Dialect = "pgsql"
)

// pgDriverName 包装后的 pgx 驱动名。
const pgDriverName = "queryza-pgx"

// NormalizeEngine 归一化引擎名，便于配置里写 postgres / pg / postgresql 都认。
func NormalizeEngine(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "mysql", "mariadb":
		return string(MySQL)
	case "pgsql", "pg", "postgres", "postgresql":
		return string(Postgres)
	default:
		return string(MySQL)
	}
}

var (
	excludedRe = regexp.MustCompile(`VALUES\(([a-zA-Z_][a-zA-Z0-9_]*)\)`)
	dateSubRe  = regexp.MustCompile(`(?i)DATE_SUB\(\s*NOW\(\)\s*,\s*INTERVAL\s+\?\s+SECOND\s*\)`)
	dateAddRe  = regexp.MustCompile(`(?i)DATE_ADD\(\s*([^,]+?)\s*,\s*INTERVAL\s+([^)]+?)\s*\)`)
	limitRe    = regexp.MustCompile(`(?i)\bLIMIT\s+\?\s*,\s*\?`)
	unixTsRe   = regexp.MustCompile(`(?i)UNIX_TIMESTAMP\(\s*([a-zA-Z_][a-zA-Z0-9_.]*)\s*\)`)
	// id=LAST_INSERT_ID(id) 在 PG 没有对应语义，要整段剔除；
	// 连同前面的逗号一起去掉，否则 ON CONFLICT DO UPDATE SET 末尾会留一个悬空逗号，
	// PG 直接报 syntax error at end of input。
	lastIDRe     = regexp.MustCompile(`(?i),\s*id\s*=\s*LAST_INSERT_ID\(\s*id\s*\)`)
	lastIDBareRe = regexp.MustCompile(`(?i)\bid\s*=\s*LAST_INSERT_ID\(\s*id\s*\)`)
	insertTblRe  = regexp.MustCompile(`(?is)\bINSERT\s+(?:IGNORE\s+)?INTO\s+([a-zA-Z_][a-zA-Z0-9_]*)`)
	// col=col+… 这种自引用，左侧裸列名在 PG 的 DO UPDATE 里有歧义
	// （可能是目标表列，也可能是 EXCLUDED 的），必须写成 表名.col。
	selfRefRe = regexp.MustCompile(`\b([a-zA-Z_][a-zA-Z0-9_]*)\s*=\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*\+`)
)

// Rewrite 把 MySQL 风格语句改写成目标方言。pgsql 之外原样返回。
func Rewrite(q string, d Dialect) string {
	if d != Postgres || q == "" {
		return q
	}
	q = rewriteInsertIgnore(q)
	q = rewriteOnDuplicate(q)
	q = lastIDRe.ReplaceAllString(q, "")
	q = lastIDBareRe.ReplaceAllString(q, "")
	q = dateSubRe.ReplaceAllString(q, `(NOW() - (? * INTERVAL '1 second'))`)
	// DATE_ADD(x, INTERVAL 24 HOUR) → (x + INTERVAL '24 HOUR')
	q = dateAddRe.ReplaceAllString(q, `($1 + INTERVAL '$2')`)
	// UNIX_TIMESTAMP(ts) → EXTRACT(EPOCH FROM ts)::bigint
	q = unixTsRe.ReplaceAllString(q, `(EXTRACT(EPOCH FROM $1))::bigint`)
	// MySQL 的 LIMIT offset,count 与 PG 的 LIMIT count OFFSET offset 相反
	q = limitRe.ReplaceAllString(q, `LIMIT ? OFFSET ?`)
	return rebind(q)
}

func rewriteInsertIgnore(q string) string {
	up := strings.ToUpper(q)
	idx := strings.Index(up, "INSERT IGNORE")
	if idx < 0 {
		return q
	}
	q = q[:idx] + "INSERT" + q[idx+len("INSERT IGNORE"):]
	// 冲突即跳过，等价于 MySQL 的 INSERT IGNORE
	return strings.TrimRight(strings.TrimRight(q, " \n\t"), ";") + " ON CONFLICT DO NOTHING"
}

func rewriteOnDuplicate(q string) string {
	up := strings.ToUpper(q)
	idx := strings.Index(up, "ON DUPLICATE KEY UPDATE")
	if idx < 0 {
		return q
	}
	head := q[:idx]
	tail := q[idx+len("ON DUPLICATE KEY UPDATE"):]
	tail = excludedRe.ReplaceAllString(tail, "EXCLUDED.$1")
	tbl, target := conflictInfo(head)
	if tbl != "" {
		// df=df+EXCLUDED.df → df=terms.df+EXCLUDED.df，消除列名歧义
		tail = selfRefRe.ReplaceAllStringFunc(tail, func(m string) string {
			sub := selfRefRe.FindStringSubmatch(m)
			if len(sub) < 3 || sub[1] != sub[2] {
				return m
			}
			return sub[1] + "=" + tbl + "." + sub[2] + "+"
		})
	}
	// MySQL 靠「任何唯一键冲突」自动判定，PG 必须写明冲突列，
	// 否则报 requires inference specification or constraint name。
	if target != "" {
		return head + "ON CONFLICT (" + target + ") DO UPDATE SET" + tail
	}
	return head + "ON CONFLICT DO UPDATE SET" + tail
}

// conflictInfo 从 INSERT INTO <table> 推断表名与冲突列：优先唯一索引，其次主键。
// 表结构由 schema.go 统一维护，这里直接查同一份定义，不另开事实来源。
func conflictInfo(q string) (table, cols string) {
	m := insertTblRe.FindStringSubmatch(q)
	if m == nil {
		return "", ""
	}
	name := strings.ToLower(m[1])
	for i := range tables {
		if tables[i].Name != name {
			continue
		}
		for _, ix := range tables[i].Idx {
			if ix.Unique && len(ix.Cols) > 0 {
				return name, strings.Join(ix.Cols, ", ")
			}
		}
		if len(tables[i].PK) > 0 {
			return name, strings.Join(tables[i].PK, ", ")
		}
		return name, ""
	}
	return "", ""
}

func conflictTarget(q string) string {
	_, cols := conflictInfo(q)
	return cols
}

// rebind 把 ? 依次换成 $1,$2…，跳过单双引号内的内容。
func rebind(q string) string {
	var b strings.Builder
	b.Grow(len(q) + 16)
	n := 0
	var quote byte
	for i := 0; i < len(q); i++ {
		c := q[i]
		if quote != 0 {
			b.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			b.WriteByte(c)
		case '?':
			n++
			b.WriteByte('$')
			b.WriteString(itoa(n))
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// ── 驱动包装 ────────────────────────────────────────────────────────────

var pgOnce sync.Once

// registerPG 注册包装过的 pgx 驱动（只注册一次）。
func registerPG() {
	pgOnce.Do(func() {
		sql.Register(pgDriverName, &wrapDriver{base: pgxstdlib.GetDefaultDriver()})
	})
}

type wrapDriver struct{ base driver.Driver }

func (w *wrapDriver) Open(name string) (driver.Conn, error) {
	c, err := w.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &wrapConn{Conn: c}, nil
}

// wrapConn 对所有语句做方言重写；事务里的语句也走这里，因为
// database/sql 的 Tx 最终仍落到底层 Conn。
type wrapConn struct{ driver.Conn }

func (c *wrapConn) Prepare(query string) (driver.Stmt, error) {
	s, err := c.Conn.Prepare(Rewrite(query, Postgres))
	if err != nil {
		return nil, err
	}
	return &wrapStmt{Stmt: s}, nil
}

func (c *wrapConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		s, err := pc.PrepareContext(ctx, Rewrite(query, Postgres))
		if err != nil {
			return nil, err
		}
		return &wrapStmt{Stmt: s}, nil
	}
	return c.Prepare(query)
}

func (c *wrapConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, Rewrite(query, Postgres), args)
	}
	return execFallback(ctx, c.Conn, Rewrite(query, Postgres), args)
}

func (c *wrapConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, Rewrite(query, Postgres), args)
	}
	return queryFallback(ctx, c.Conn, Rewrite(query, Postgres), args)
}

func (c *wrapConn) CheckNamedValue(nv *driver.NamedValue) error {
	if nvc, ok := c.Conn.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (c *wrapConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *wrapConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

type wrapStmt struct{ driver.Stmt }

func (s *wrapStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.Stmt.Exec(args)
}

func (s *wrapStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.Stmt.Query(args)
}

func execFallback(ctx context.Context, c driver.Conn, q string, args []driver.NamedValue) (driver.Result, error) {
	st, err := c.Prepare(q)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return st.Exec(vals)
}

func queryFallback(ctx context.Context, c driver.Conn, q string, args []driver.NamedValue) (driver.Rows, error) {
	st, err := c.Prepare(q)
	if err != nil {
		return nil, err
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return st.Query(vals)
}
