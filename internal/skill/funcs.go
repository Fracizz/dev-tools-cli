package skill

import (
	"fmt"
	"regexp"
	"strings"
	"text/template"
)

// funcs 是模板里可用的文本函数，用来把长日志压缩成有用的几十行。
// 文本放在最后一个参数，方便写成 {{.log.text | errors 40}}。
var funcs = template.FuncMap{
	"errors": errorLines,
	"tail":   tailText,
	"grep":   grepText,
}

const (
	// 每处命中保留的前后文行数；后文多留一些，堆栈和编译器提示通常在错误行之后。
	errBefore, errAfter = 1, 4
	// maxLineRunes 是单行上限，超长行（压缩过的 JS、长命令）只留开头。
	maxLineRunes = 300
)

var (
	errLine = regexp.MustCompile(`(?i)\berrors?\b|\bERR!|\bfatal\b|exception|\bfail(ed|ure|ures)?\b|\bpanic\b|traceback|` +
		`cannot |could not|not found|no such file|denied|timed? ?out|错误|失败|异常|超时`)
	// 「0 errors」「Failures: 0」这类汇总行不是错误。
	zeroErr = regexp.MustCompile(`(?i)\b0 (errors?|fail(ed|ures?)?)\b|\b(errors?|fail(ed|ures?)): ?0\b`)
)

// errorLines 从日志里挑出错误行及其前后文，最多约 n 行；没有命中时退回末尾若干行。
// 超出时首尾各留一半：根因多在最前，汇总多在最后。
func errorLines(n int, s string) string {
	lines := splitLines(s)
	keep := make([]bool, len(lines))
	hit := false
	for i, l := range lines {
		if !errLine.MatchString(zeroErr.ReplaceAllString(l, "")) {
			continue
		}
		hit = true
		for j := max(0, i-errBefore); j <= min(len(lines)-1, i+errAfter); j++ {
			keep[j] = true
		}
	}
	if !hit {
		return tailText(min(n, 30), s)
	}
	var out []string
	last := -1
	for i, l := range lines {
		if !keep[i] {
			continue
		}
		if last >= 0 && i > last+1 {
			out = append(out, "…")
		}
		out = append(out, l)
		last = i
	}
	if n > 1 && len(out) > n {
		head := n / 2
		tail := n - head
		note := fmt.Sprintf("…（省略 %d 行）", len(out)-n)
		out = append(append(append([]string{}, out[:head]...), note), out[len(out)-tail:]...)
	}
	return strings.Join(out, "\n")
}

// tailText 返回末尾 n 行。
func tailText(n int, s string) string {
	lines := splitLines(s)
	return strings.Join(lines[max(0, len(lines)-max(n, 0)):], "\n")
}

// grepText 返回匹配正则的行。
func grepText(pattern, s string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	var out []string
	for _, l := range splitLines(s) {
		if re.MatchString(l) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n"), nil
}

// splitLines 切行，同时去掉空行与连续重复行，并截断超长行。
func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		l = strings.TrimRight(l, " \t\r")
		if r := []rune(l); len(r) > maxLineRunes {
			l = string(r[:maxLineRunes]) + "…"
		}
		if l == "" || (len(out) > 0 && out[len(out)-1] == l) {
			continue
		}
		out = append(out, l)
	}
	return out
}
