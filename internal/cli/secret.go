package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Fracizz/dev-tools-cli/internal/profile"
)

// stdinReader 在多个凭据都从 stdin 读取时共用，每个凭据占一行。
var stdinReader = bufio.NewReader(os.Stdin)

// readSecretArg 解析凭据参数："-" 表示从 stdin 读一行，其余原样返回。
func readSecretArg(flag, v string) (string, error) {
	if v != "-" {
		return v, nil
	}
	line, err := stdinReader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("从 stdin 读取 --%s：%w", flag, err)
	}
	// Windows 管道可能带 BOM 和 CRLF。
	line = strings.TrimRight(strings.TrimPrefix(line, "\ufeff"), "\r\n")
	if line == "" {
		return "", fmt.Errorf("--%s 指定了从 stdin 读取，但没有读到内容", flag)
	}
	return line, nil
}

// bundlePassphrase 解析导出口令：只接受 env:NAME 或 "-"，明文参数会留在 shell 历史和进程列表里。
func bundlePassphrase(v string) (string, error) {
	switch {
	case v == "":
		return "", errors.New("需要口令：用 --passphrase env:NAME 或 --passphrase -（从 stdin 读取）")
	case v == "-":
		return readSecretArg("passphrase", v)
	case strings.HasPrefix(v, "env:"):
		return profile.Secret(v)
	}
	return "", errors.New("--passphrase 不接受明文，请用 env:NAME 或 -（从 stdin 读取）")
}
