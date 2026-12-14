package redis

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// nilText 是 Redis 空值（nil reply）的展示文本。
const nilText = "(nil)"

// ttlText 把 TTL 命令返回的秒数翻译成可读文本：-1 永不过期，-2 键不存在。
func ttlText(sec int64) string {
	switch {
	case sec == -1:
		return "永不过期"
	case sec == -2:
		return "键不存在"
	case sec < 0:
		return strconv.FormatInt(sec, 10)
	default:
		return fmt.Sprintf("%d 秒", sec)
	}
}

// parseInfo 解析 INFO 命令的文本输出，返回 [键, 值] 行；
// 空行与 `# Section` 标题行被跳过，没有冒号的行也忽略。
func parseInfo(text string) [][]any {
	var rows [][]any
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		rows = append(rows, []any{k, v})
	}
	return rows
}

// joinPayload 把命令参数用空格连接，作为策略层匹配的 payload。
func joinPayload(args []string) string { return strings.Join(args, " ") }

// toAny 把字符串切片转成 client.Do 需要的 []any。
func toAny(args []string) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = a
	}
	return out
}

// formatValue 把任意回复元素格式化成单行文本。
func formatValue(v any) string {
	switch t := v.(type) {
	case nil:
		return nilText
	case string:
		return t
	case []byte:
		return string(t)
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			parts[i] = formatValue(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[any]any, map[string]any:
		return fmt.Sprint(normalize(t))
	default:
		return fmt.Sprint(t)
	}
}

// normalize 把回复里的 map[any]any 递归转成 map[string]any，便于 JSON 输出。
func normalize(v any) any {
	switch t := v.(type) {
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[fmt.Sprint(k)] = normalize(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = normalize(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = normalize(e)
		}
		return out
	case []byte:
		return string(t)
	default:
		return v
	}
}

// replyToResult 把 client.Do 的回复整理成 Result：
// 标量 → Text，数组 → Rows（单列「值」），map → Data。
func replyToResult(v any) *registry.Result {
	switch t := v.(type) {
	case nil:
		return &registry.Result{Text: nilText}
	case []any:
		if len(t) == 0 {
			return &registry.Result{Text: "(空列表)"}
		}
		rows := make([][]any, len(t))
		for i, e := range t {
			rows[i] = []any{formatValue(e)}
		}
		return &registry.Result{Columns: []string{"值"}, Rows: rows}
	case map[any]any:
		return &registry.Result{Data: normalize(t)}
	case map[string]any:
		return &registry.Result{Data: normalize(t)}
	default:
		return &registry.Result{Text: formatValue(t)}
	}
}

