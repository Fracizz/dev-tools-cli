package mysql

import (
	"time"
)

// rowSet 是 *sql.Rows 的最小子集，便于不连库就测试截断与取值逻辑。
type rowSet interface {
	Columns() ([]string, error)
	Next() bool
	Scan(dest ...any) error
	Err() error
}

// collectRows 读取至多 limit 行（limit<=0 表示不限）。
// 还有更多行时 truncated 为 true，调用方应随后关闭 rows 以放弃剩余数据。
func collectRows(rs rowSet, limit int) (cols []string, rows [][]any, truncated bool, err error) {
	cols, err = rs.Columns()
	if err != nil {
		return nil, nil, false, err
	}
	for rs.Next() {
		if limit > 0 && len(rows) >= limit {
			return cols, rows, true, nil
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rs.Scan(ptrs...); err != nil {
			return nil, nil, false, err
		}
		for i, v := range vals {
			vals[i] = normalizeValue(v)
		}
		rows = append(rows, vals)
	}
	if err := rs.Err(); err != nil {
		return nil, nil, false, err
	}
	return cols, rows, false, nil
}

// normalizeValue 把驱动返回的值转成便于渲染的形态：
// []byte 转 string，time.Time 转可读字符串，NULL（nil）保持 nil。
func normalizeValue(v any) any {
	switch t := v.(type) {
	case []byte:
		return string(t)
	case time.Time:
		if t.Nanosecond() != 0 {
			return t.Format("2006-01-02 15:04:05.999999")
		}
		return t.Format("2006-01-02 15:04:05")
	default:
		return v
	}
}

// toAnySlice 把字符串参数按顺序转成驱动需要的 []any。
func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// quoteIdent 给标识符加反引号并转义内部反引号。
func quoteIdent(s string) string {
	out := make([]byte, 0, len(s)+2)
	out = append(out, '`')
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			out = append(out, '`')
		}
		out = append(out, s[i])
	}
	return string(append(out, '`'))
}

// splitTable 把 "db.table" 或 "table" 拆成库名与表名；无库名时 schema 为空。
func splitTable(s string) (schema, table string) {
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			return s[:i], s[i+1:]
		}
	}
	return "", s
}
