// Package record 把每一次操作落进本地 SQLite：谁、在哪、执行了什么、多久、结果如何。
// 这是本项目区别于一般连接器的地方 —— 操作可查、可审计、可重放。
package record

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS ops (
  id         TEXT PRIMARY KEY,
  ts         INTEGER NOT NULL,
  module     TEXT NOT NULL,
  action     TEXT NOT NULL,
  target     TEXT,
  payload    TEXT,
  args       TEXT,
  status     TEXT NOT NULL,
  err        TEXT,
  duration   INTEGER NOT NULL,
  rows       INTEGER,
  affected   INTEGER,
  blob_path  TEXT,
  caller     TEXT,
  skill      TEXT
);
CREATE INDEX IF NOT EXISTS idx_ops_ts ON ops(ts DESC);
CREATE INDEX IF NOT EXISTS idx_ops_target ON ops(target, ts DESC);
CREATE INDEX IF NOT EXISTS idx_ops_module ON ops(module, ts DESC);
`

// Store 是记录层句柄。
type Store struct {
	db      *sql.DB
	dir     string
	fts     bool
	enabled bool
}

// Op 一条操作记录。
type Op struct {
	ID       string    `json:"id"`
	TS       time.Time `json:"ts"`
	Module   string    `json:"module"`
	Action   string    `json:"action"`
	Target   string    `json:"target,omitempty"`
	Payload  string    `json:"payload,omitempty"`
	Args     string    `json:"args,omitempty"`
	Status   string    `json:"status"`
	Err      string    `json:"err,omitempty"`
	Duration int64     `json:"duration_ms"`
	Rows     int64     `json:"rows,omitempty"`
	Affected int64     `json:"affected,omitempty"`
	BlobPath string    `json:"blob_path,omitempty"`
	Caller   string    `json:"caller,omitempty"`
	Skill    string    `json:"skill,omitempty"`
}

// Open 打开（必要时创建）记录库。enabled 为 false 时返回一个空实现，
// 所有写入变成 no-op，但读接口照常可用。
func Open(home string, enabled bool) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(home, "blobs"), 0o700); err != nil {
		return nil, fmt.Errorf("创建记录目录：%w", err)
	}
	dsn := filepath.Join(home, "ops.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开 ops.db：%w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("建表：%w", err)
	}
	s := &Store{db: db, dir: home, enabled: enabled}
	// FTS5 用于 payload 全文检索；不可用时降级为 LIKE。
	if _, err := db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS ops_fts USING fts5(id UNINDEXED, payload, content='')`); err == nil {
		s.fts = true
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Begin 在动作执行前生成记录 ID。
func (s *Store) Begin() string {
	b := make([]byte, 8)
	now := time.Now().UnixNano()
	for i := range b {
		b[i] = byte(now >> (8 * i))
	}
	sum := sha256.Sum256(append(b, []byte(fmt.Sprint(os.Getpid()))...))
	return hex.EncodeToString(sum[:6])
}

// Finish 写入一条记录。blob 非空时落盘到 blobs/<id>。
func (s *Store) Finish(ctx context.Context, op *Op, blob []byte) error {
	if !s.enabled {
		return nil
	}
	if len(blob) > 0 {
		p := filepath.Join(s.dir, "blobs", op.ID)
		if err := os.WriteFile(p, blob, 0o600); err != nil {
			return fmt.Errorf("写 blob：%w", err)
		}
		op.BlobPath = p
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO ops (id,ts,module,action,target,payload,args,status,err,duration,rows,affected,blob_path,caller,skill)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		op.ID, op.TS.UnixMilli(), op.Module, op.Action, op.Target, op.Payload, op.Args,
		op.Status, op.Err, op.Duration, op.Rows, op.Affected, op.BlobPath, op.Caller, op.Skill)
	if err != nil {
		return fmt.Errorf("写记录：%w", err)
	}
	if s.fts && op.Payload != "" {
		// 全文索引是检索加速手段，写失败不影响主记录，忽略即可。
		_, _ = s.db.ExecContext(ctx, `INSERT INTO ops_fts (id,payload) VALUES (?,?)`, op.ID, op.Payload)
	}
	return nil
}

// Filter 查询条件。
type Filter struct {
	Module string
	Action string
	Target string
	Grep   string
	Since  time.Time
	Failed bool
	Limit  int
}

// Search 按条件查记录，按时间倒序。
func (s *Store) Search(ctx context.Context, f Filter) ([]Op, error) {
	var where []string
	var args []any
	if f.Module != "" {
		where = append(where, "module = ?")
		args = append(args, f.Module)
	}
	if f.Action != "" {
		where = append(where, "action = ?")
		args = append(args, f.Action)
	}
	if f.Target != "" {
		where = append(where, "target = ?")
		args = append(args, f.Target)
	}
	if f.Failed {
		where = append(where, "status != 'ok'")
	}
	if !f.Since.IsZero() {
		where = append(where, "ts >= ?")
		args = append(args, f.Since.UnixMilli())
	}
	if f.Grep != "" {
		where = append(where, "(payload LIKE ? OR args LIKE ?)")
		args = append(args, "%"+f.Grep+"%", "%"+f.Grep+"%")
	}
	q := `SELECT id,ts,module,action,COALESCE(target,''),COALESCE(payload,''),COALESCE(args,''),
	       status,COALESCE(err,''),duration,COALESCE(rows,0),COALESCE(affected,0),
	       COALESCE(blob_path,''),COALESCE(caller,''),COALESCE(skill,'') FROM ops`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 30
	}
	q += fmt.Sprintf(" ORDER BY ts DESC LIMIT %d", limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("查询记录：%w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Op
	for rows.Next() {
		var o Op
		var ms int64
		if err := rows.Scan(&o.ID, &ms, &o.Module, &o.Action, &o.Target, &o.Payload, &o.Args,
			&o.Status, &o.Err, &o.Duration, &o.Rows, &o.Affected, &o.BlobPath, &o.Caller, &o.Skill); err != nil {
			return nil, err
		}
		o.TS = time.UnixMilli(ms)
		out = append(out, o)
	}
	return out, rows.Err()
}

// Get 按 ID 前缀取一条记录，前缀不唯一时报错。
func (s *Store) Get(ctx context.Context, idPrefix string) (*Op, error) {
	ops, err := s.Search(ctx, Filter{Limit: 2000})
	if err != nil {
		return nil, err
	}
	var hit []Op
	for _, o := range ops {
		if strings.HasPrefix(o.ID, idPrefix) {
			hit = append(hit, o)
		}
	}
	switch len(hit) {
	case 0:
		return nil, fmt.Errorf("没有 ID 以 %q 开头的记录", idPrefix)
	case 1:
		return &hit[0], nil
	default:
		return nil, fmt.Errorf("ID 前缀 %q 匹配到 %d 条，请写长一点", idPrefix, len(hit))
	}
}

// Prune 删除早于 before 的记录及其 blob。
func (s *Store) Prune(ctx context.Context, before time.Time) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT blob_path FROM ops WHERE ts < ? AND blob_path != ''`, before.UnixMilli())
	if err == nil {
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil && p != "" {
				_ = os.Remove(p)
			}
		}
		_ = rows.Close()
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM ops WHERE ts < ?`, before.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("清理记录：%w", err)
	}
	return res.RowsAffected()
}

// Stats 按维度聚合，by 取 target|module|action|status。
func (s *Store) Stats(ctx context.Context, by string) ([]map[string]any, error) {
	switch by {
	case "target", "module", "action", "status":
	default:
		return nil, fmt.Errorf("不支持按 %q 聚合（可选 target|module|action|status）", by)
	}
	q := fmt.Sprintf(`SELECT COALESCE(%s,'') k, COUNT(*) n, SUM(status!='ok') bad, AVG(duration) avg_ms
	                  FROM ops GROUP BY k ORDER BY n DESC`, by)
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]any
	for rows.Next() {
		var k string
		var n, bad int64
		var avg float64
		if err := rows.Scan(&k, &n, &bad, &avg); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{by: k, "count": n, "failed": bad, "avg_ms": int64(avg)})
	}
	return out, rows.Err()
}

// Redact 在写入前对参数做脱敏。
func Redact(args map[string]any, secretKeys map[string]bool) string {
	clean := map[string]any{}
	for k, v := range args {
		lk := strings.ToLower(k)
		if secretKeys[k] || strings.Contains(lk, "pass") || strings.Contains(lk, "token") ||
			strings.Contains(lk, "secret") || strings.Contains(lk, "key") {
			clean[k] = "***"
			continue
		}
		clean[k] = v
	}
	b, _ := json.Marshal(clean)
	return string(b)
}
