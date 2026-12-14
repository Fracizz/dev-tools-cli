// Package mysql 提供 MySQL 模块：只读查询、写入、表结构、执行计划等动作，
// 并登记 kind=mysql 目标的连接解析器（支持经 ssh 跳板连接）。
package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	_ "github.com/go-sql-driver/mysql" // 注册 "mysql" 驱动

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/policy"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// defaultLimit 是 db.query 默认返回的最大行数。
const defaultLimit = 200

// explainable 限定 db.explain 只对 SELECT（含 CTE）生效。
var explainable = regexp.MustCompile(`(?i)^\s*(select|with)\b`)

// Register 把 MySQL 模块的动词注册进 registry，并登记 kind=mysql 的连接解析器。
func Register(a *app.App, r *registry.Registry) {
	a.SetResolver(profile.KindMySQL, newResolver(a))

	sqlParam := func(desc string) registry.Param {
		return registry.Param{Name: "sql", Type: registry.TString, Required: true, Positional: true, Desc: desc}
	}
	argsParam := registry.Param{Name: "args", Type: registry.TStringSlice, Desc: "SQL 占位符 ? 的参数，按顺序传入"}
	base := func(name, desc string, params ...registry.Param) *registry.Action {
		return &registry.Action{
			Module: "db", Name: name, Desc: desc, Params: params,
			NeedTarget: true, TargetKind: string(profile.KindMySQL),
		}
	}

	query := base("query", "执行只读 SQL 查询（SELECT/SHOW/DESCRIBE/EXPLAIN）",
		sqlParam("只读 SQL 语句"), argsParam,
		registry.Param{Name: "limit", Type: registry.TInt, Default: defaultLimit, Desc: "最多返回的行数，默认 200"})
	query.Run = runQuery
	r.Register(query)

	exec := base("exec", "执行写语句（INSERT/UPDATE/DELETE/DDL），返回影响行数",
		sqlParam("要执行的 SQL 语句"), argsParam)
	exec.Write = true
	exec.Run = runExec
	r.Register(exec)

	tables := base("tables", "列出当前库的表：引擎、行数估算、数据大小",
		registry.Param{Name: "pattern", Type: registry.TString, Desc: "表名 LIKE 模式，如 user%"})
	tables.Run = runTables
	r.Register(tables)

	schema := base("schema", "查看表结构：列定义与建表语句",
		registry.Param{Name: "table", Type: registry.TString, Required: true, Positional: true, Desc: "表名，可写成 库名.表名"})
	schema.Run = runSchema
	r.Register(schema)

	explain := base("explain", "对 SELECT 语句做 EXPLAIN，查看执行计划",
		sqlParam("要分析的 SELECT 语句"), argsParam)
	explain.Run = runExplain
	r.Register(explain)

	databases := base("databases", "列出实例上的全部数据库")
	databases.Run = runDatabases
	r.Register(databases)

	sqlPayload := func(req *registry.Request) string { return req.Args.String("sql") }
	a.SetPayload("db.query", sqlPayload)
	a.SetPayload("db.exec", sqlPayload)
	a.SetPayload("db.explain", sqlPayload)
	a.SetPayload("db.schema", func(req *registry.Request) string { return req.Args.String("table") })
}

// conn 取出解析后的 *sql.DB。
func conn(req *registry.Request) (*sql.DB, error) {
	db, ok := req.Resolved.(*sql.DB)
	if !ok || db == nil {
		return nil, fmt.Errorf("目标 %q 的连接对象不是 MySQL 连接", req.Target)
	}
	return db, nil
}

func runQuery(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	db, err := conn(req)
	if err != nil {
		return nil, err
	}
	stmt := req.Args.String("sql")
	if !policy.IsReadOnlySQL(stmt) {
		return nil, fmt.Errorf("db.query 只执行单条只读语句（SELECT/SHOW/DESCRIBE/EXPLAIN）：该语句不满足，写操作请改用 db.exec（需 --write）")
	}
	limit := req.Args.Int("limit")
	if limit <= 0 {
		limit = defaultLimit
	}

	// 放进只读事务里执行，作为 IsReadOnlySQL 之外的第二道防线（如 WITH ... UPDATE）。
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("目标 %q 开启只读事务失败：%w", req.Target, err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, stmt, toAnySlice(req.Args.Strings("args"))...)
	if err != nil {
		return nil, fmt.Errorf("目标 %q 执行查询失败（%s）：%w", req.Target, brief(stmt), err)
	}
	defer func() { _ = rows.Close() }()

	cols, data, truncated, err := collectRows(rows, limit)
	if err != nil {
		return nil, fmt.Errorf("目标 %q 读取查询结果失败（%s）：%w", req.Target, brief(stmt), err)
	}
	res := &registry.Result{Columns: cols, Rows: data}
	if truncated {
		res.Text = fmt.Sprintf("结果已截断：只返回前 %d 行，可用 --limit 调大，或在 SQL 里加 WHERE/LIMIT 缩小范围。", limit)
	}
	return res, nil
}

func runExec(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	db, err := conn(req)
	if err != nil {
		return nil, err
	}
	stmt := req.Args.String("sql")
	r, err := db.ExecContext(ctx, stmt, toAnySlice(req.Args.Strings("args"))...)
	if err != nil {
		return nil, fmt.Errorf("目标 %q 执行语句失败（%s）：%w", req.Target, brief(stmt), err)
	}
	affected, err := r.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("目标 %q 读取影响行数失败（%s）：%w", req.Target, brief(stmt), err)
	}
	res := &registry.Result{Affected: affected, Text: fmt.Sprintf("影响 %d 行", affected)}
	if id, err := r.LastInsertId(); err == nil && id > 0 {
		res.Text += fmt.Sprintf("，LastInsertId=%d", id)
		res.Data = map[string]any{"affected": affected, "last_insert_id": id}
	}
	return res, nil
}

func runTables(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	db, err := conn(req)
	if err != nil {
		return nil, err
	}
	if err := requireDatabase(ctx, db, req.Target); err != nil {
		return nil, err
	}
	pattern := req.Args.String("pattern")
	if pattern == "" {
		pattern = "%"
	}
	const q = `SELECT TABLE_NAME AS name, ENGINE AS engine, TABLE_ROWS AS rows_estimate, DATA_LENGTH AS data_bytes
FROM information_schema.TABLES
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME LIKE ?
ORDER BY TABLE_NAME`
	return queryTable(ctx, db, req.Target, q, pattern)
}

func runSchema(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	db, err := conn(req)
	if err != nil {
		return nil, err
	}
	schema, table := splitTable(req.Args.String("table"))
	if table == "" {
		return nil, fmt.Errorf("表名不能为空：%q", req.Args.String("table"))
	}
	if schema == "" {
		if err := requireDatabase(ctx, db, req.Target); err != nil {
			return nil, err
		}
	}

	var schemaArg any // nil 时由 SQL 退回当前库
	if schema != "" {
		schemaArg = schema
	}
	const q = `SELECT COLUMN_NAME AS field, COLUMN_TYPE AS type, IS_NULLABLE AS nullable,
COLUMN_DEFAULT AS default_value, COLUMN_KEY AS key_type, EXTRA AS extra, COLUMN_COMMENT AS comment
FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = IFNULL(?, DATABASE()) AND TABLE_NAME = ?
ORDER BY ORDINAL_POSITION`
	res, err := queryTable(ctx, db, req.Target, q, schemaArg, table)
	if err != nil {
		return nil, err
	}
	if len(res.Rows) == 0 {
		return nil, fmt.Errorf("目标 %q 上找不到表 %q", req.Target, req.Args.String("table"))
	}

	full := quoteIdent(table)
	if schema != "" {
		full = quoteIdent(schema) + "." + full
	}
	create, err := showCreate(ctx, db, req.Target, "SHOW CREATE TABLE "+full)
	if err != nil {
		return nil, err
	}
	res.Data = map[string]any{"create": create}
	return res, nil
}

func runExplain(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	db, err := conn(req)
	if err != nil {
		return nil, err
	}
	stmt := req.Args.String("sql")
	if !policy.IsReadOnlySQL(stmt) || !explainable.MatchString(stmt) {
		return nil, fmt.Errorf("db.explain 只支持单条 SELECT 语句")
	}
	return queryTable(ctx, db, req.Target, "EXPLAIN "+stmt, toAnySlice(req.Args.Strings("args"))...)
}

func runDatabases(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	db, err := conn(req)
	if err != nil {
		return nil, err
	}
	return queryTable(ctx, db, req.Target, "SHOW DATABASES")
}

// queryTable 执行查询并把全部结果放进表格（不截断，用于元数据类动作）。
func queryTable(ctx context.Context, db *sql.DB, target, stmt string, args ...any) (*registry.Result, error) {
	rows, err := db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("目标 %q 执行查询失败（%s）：%w", target, brief(stmt), err)
	}
	defer func() { _ = rows.Close() }()
	cols, data, _, err := collectRows(rows, 0)
	if err != nil {
		return nil, fmt.Errorf("目标 %q 读取查询结果失败（%s）：%w", target, brief(stmt), err)
	}
	return &registry.Result{Columns: cols, Rows: data}, nil
}

// showCreate 执行 SHOW CREATE xxx，返回第二列（建表/建视图语句）。
func showCreate(ctx context.Context, db *sql.DB, target, stmt string) (string, error) {
	rows, err := db.QueryContext(ctx, stmt)
	if err != nil {
		return "", fmt.Errorf("目标 %q 执行失败（%s）：%w", target, brief(stmt), err)
	}
	defer func() { _ = rows.Close() }()
	_, data, _, err := collectRows(rows, 1)
	if err != nil {
		return "", fmt.Errorf("目标 %q 读取失败（%s）：%w", target, brief(stmt), err)
	}
	if len(data) == 0 || len(data[0]) < 2 {
		return "", fmt.Errorf("目标 %q 的 %s 没有返回结果", target, brief(stmt))
	}
	return fmt.Sprint(data[0][1]), nil
}

// requireDatabase 确认连接已选中某个库，否则给出明确提示。
func requireDatabase(ctx context.Context, db *sql.DB, target string) error {
	var cur sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&cur); err != nil {
		return fmt.Errorf("目标 %q 查询当前库失败：%w", target, err)
	}
	if !cur.Valid || cur.String == "" {
		return fmt.Errorf("目标 %q 没有指定 database：请在 config.yaml 里配置 database，或在表名前加库名", target)
	}
	return nil
}

// brief 把语句压成单行并截短，用于错误信息。
func brief(stmt string) string {
	s := strings.Join(strings.Fields(stmt), " ")
	if r := []rune(s); len(r) > 80 {
		return string(r[:80]) + "..."
	}
	return s
}
