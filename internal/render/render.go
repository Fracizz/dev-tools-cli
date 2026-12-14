// Package render 把 registry.Result 输出成人读的表格或机读的 JSON。
package render

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// Format 输出格式。
type Format string

const (
	Table  Format = "table"
	JSON   Format = "json"
	NDJSON Format = "ndjson"
	Raw    Format = "raw"
)

// Parse 解析 --output 的取值。
func Parse(s string) (Format, error) {
	switch Format(strings.ToLower(s)) {
	case Table:
		return Table, nil
	case JSON:
		return JSON, nil
	case NDJSON:
		return NDJSON, nil
	case Raw:
		return Raw, nil
	}
	return "", fmt.Errorf("不支持的输出格式 %q（可选 table|json|ndjson|raw）", s)
}

// Write 按格式输出结果。
func Write(w io.Writer, f Format, r *registry.Result) error {
	if r == nil {
		return nil
	}
	switch f {
	case JSON:
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(toJSON(r))
	case NDJSON:
		enc := json.NewEncoder(w)
		if len(r.Columns) > 0 {
			for _, row := range r.Rows {
				m := map[string]any{}
				for i, c := range r.Columns {
					if i < len(row) {
						m[c] = row[i]
					}
				}
				if err := enc.Encode(m); err != nil {
					return err
				}
			}
			return nil
		}
		return enc.Encode(toJSON(r))
	case Raw:
		if r.Text != "" {
			_, err := io.WriteString(w, r.Text)
			return err
		}
		if len(r.Blob) > 0 {
			_, err := w.Write(r.Blob)
			return err
		}
		return nil
	default:
		return writeTable(w, r)
	}
}

func toJSON(r *registry.Result) any {
	if len(r.Columns) > 0 {
		rows := make([]map[string]any, 0, len(r.Rows))
		for _, row := range r.Rows {
			m := map[string]any{}
			for i, c := range r.Columns {
				if i < len(row) {
					m[c] = row[i]
				}
			}
			rows = append(rows, m)
		}
		out := map[string]any{"rows": rows, "count": len(rows)}
		// 表格之外的附加信息（截断提示、建表语句等）一并带上，别丢。
		if r.Text != "" {
			out["text"] = r.Text
		}
		if r.Data != nil {
			out["data"] = r.Data
		}
		if r.Affected != 0 {
			out["affected"] = r.Affected
		}
		return out
	}
	if r.Data != nil {
		return r.Data
	}
	out := map[string]any{}
	if r.Text != "" {
		out["text"] = r.Text
	}
	if r.Affected != 0 {
		out["affected"] = r.Affected
	}
	return out
}

func writeTable(w io.Writer, r *registry.Result) error {
	// 收集第一个写错误：终端输出里逐行判错太啰嗦，但错误也不能吞掉。
	var werr error
	pf := func(format string, a ...any) {
		if werr == nil {
			_, werr = fmt.Fprintf(w, format, a...)
		}
	}

	if len(r.Columns) > 0 {
		// tabwriter 是带缓冲的：写入阶段的错误会在 Flush 时统一返回，
		// 所以这里显式忽略各行的返回值，只检查 Flush。
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, strings.Join(r.Columns, "\t"))
		seps := make([]string, len(r.Columns))
		for i, c := range r.Columns {
			seps[i] = strings.Repeat("-", len(c))
		}
		_, _ = fmt.Fprintln(tw, strings.Join(seps, "\t"))
		for _, row := range r.Rows {
			cells := make([]string, len(r.Columns))
			for i := range r.Columns {
				if i < len(row) {
					cells[i] = cell(row[i])
				}
			}
			_, _ = fmt.Fprintln(tw, strings.Join(cells, "\t"))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		pf("\n(%d 行)\n", len(r.Rows))
		if r.Text != "" {
			pf("%s\n", strings.TrimRight(r.Text, "\n"))
		}
		return werr
	}

	// Text 是给人看的摘要，Blob 是落盘的完整输出：有摘要就不要把全量再喷一遍，
	// 完整内容通过 devx log show <id> --full 查看。
	if r.Text != "" {
		pf("%s\n", strings.TrimRight(r.Text, "\n"))
	} else if len(r.Blob) > 0 {
		if _, err := w.Write(r.Blob); err != nil {
			return err
		}
	}
	if r.Data != nil && r.Text == "" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r.Data)
	}
	if r.Affected != 0 {
		pf("影响 %d 行\n", r.Affected)
	}
	return werr
}

func cell(v any) string {
	switch t := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return string(t)
	case string:
		return strings.ReplaceAll(t, "\n", "\\n")
	default:
		return fmt.Sprint(v)
	}
}

// AsMap 把结果摊平成模板可用的 map，供 skill 引擎在步骤之间传值。
// 形如 {"rows": [...], "text": "...", "data": ..., "affected": n, "count": n}
func AsMap(r *registry.Result) map[string]any {
	out := map[string]any{}
	if r == nil {
		return out
	}
	if len(r.Columns) > 0 {
		rows := make([]map[string]any, 0, len(r.Rows))
		for _, row := range r.Rows {
			m := map[string]any{}
			for i, c := range r.Columns {
				if i < len(row) {
					m[c] = cellValue(row[i])
				}
			}
			rows = append(rows, m)
		}
		out["rows"] = rows
		out["count"] = len(rows)
		if len(rows) > 0 {
			out["first"] = rows[0]
		}
	}
	if r.Text != "" {
		out["text"] = strings.TrimRight(r.Text, "\n")
	}
	if r.Data != nil {
		out["data"] = r.Data
	}
	if r.Affected != 0 {
		out["affected"] = r.Affected
	}
	return out
}

// cellValue 把驱动返回的原始值转成模板友好的类型。
func cellValue(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}
