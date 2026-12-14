package ssh

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

const (
	// inlineLimit 是直接放进 Result.Text 的输出上限；超过后走 Result.Blob。
	inlineLimit = 8 * 1024
	// summaryLines 是大输出摘要里保留的头部行数。
	summaryLines = 20
	// maxCapture 是单次命令/读文件在内存里最多保留的字节数。
	maxCapture = 64 << 20
)

// expandHome 把路径开头的 ~ 展开成用户主目录；其它路径原样返回。
func expandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `~\`) {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法确定用户主目录：%w", err)
	}
	if p == "~" {
		return home, nil
	}
	return filepath.Join(home, p[2:]), nil
}

// remotePath 规整远端路径：统一成正斜杠；开头的 ~ 在 SFTP 里等价于相对登录目录。
func remotePath(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	switch {
	case p == "" || p == "~":
		return "."
	case strings.HasPrefix(p, "~/"):
		p = p[2:]
		if p == "" {
			return "."
		}
	}
	return p
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./~-]+$`)

// shellQuote 在必要时给 s 加单引号；只含安全字符时原样返回，保持命令行可读。
func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildCommand 拼出真正要在远端执行的命令行；cwd 非空时前面加 `cd <cwd> && `。
func buildCommand(cwd, command string) string {
	if cwd == "" {
		return command
	}
	return "cd " + shellQuote(cwd) + " && " + command
}

// tailLines 返回 data 的末尾 n 行（含各行换行符），n<=0 时返回全部。
// 末尾缺少换行符的最后一行同样算一行。
func tailLines(data []byte, n int) []byte {
	if n <= 0 || len(data) == 0 {
		return data
	}
	end := len(data)
	if data[end-1] == '\n' {
		end--
	}
	// 从 end 往前数 n 个换行符，第 n 个换行符之后就是起点。
	pos := end
	for i := 0; i < n; i++ {
		idx := bytes.LastIndexByte(data[:pos], '\n')
		if idx < 0 {
			return data
		}
		pos = idx
	}
	return data[pos+1:]
}

// headLines 返回 data 的前 n 行（含换行符）以及是否还有剩余内容。
func headLines(data []byte, n int) ([]byte, bool) {
	pos := 0
	for i := 0; i < n; i++ {
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			return data, false
		}
		pos += idx + 1
	}
	return data[:pos], pos < len(data)
}

// outputResult 按大小分流：≤8KB 直接放 Text；更大时完整内容放 Blob，Text 只写摘要。
func outputResult(out []byte, truncated bool) *registry.Result {
	if len(out) <= inlineLimit && !truncated {
		return &registry.Result{Text: string(out)}
	}
	head, _ := headLines(out, summaryLines)
	if len(head) > inlineLimit {
		head = head[:inlineLimit]
	}
	var sb strings.Builder
	sb.Write(head)
	if len(head) > 0 && head[len(head)-1] != '\n' {
		sb.WriteByte('\n')
	}
	fmt.Fprintf(&sb, "…（输出共 %d 字节，仅显示前 %d 行）\n", len(out), summaryLines)
	if truncated {
		fmt.Fprintf(&sb, "（输出超过 %d MB 上限，已截断）\n", maxCapture>>20)
	}
	sb.WriteString("完整输出见 devx log show <id> --full")
	return &registry.Result{Text: sb.String(), Blob: out}
}

// lastLines 取 s 的末尾 n 行（去掉首尾空白），用于错误信息。
func lastLines(s string, n int) string {
	s = strings.TrimRight(s, "\r\n \t")
	return strings.TrimRight(string(tailLines([]byte(s), n)), "\r\n")
}

// remoteDest 在远端目标是目录（以 / 结尾或为 .）时，把源文件名拼到目标后面。
func remoteDest(remote, srcName string) string {
	if strings.HasSuffix(remote, "/") || remote == "." {
		return path.Join(remotePath(remote), srcName)
	}
	return remotePath(remote)
}
