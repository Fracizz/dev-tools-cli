package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/mcpsrv"
)

// MCPCmd 构造 `devx mcp` 子树：把同一套能力以 MCP 工具的形式暴露给 AI agent。
func MCPCmd(a *app.App, version string) *cobra.Command {
	c := &cobra.Command{Use: "mcp", Short: "以 MCP 服务的形式暴露全部能力"}
	c.AddCommand(&cobra.Command{
		Use:   "serve",
		Short: "在 stdio 上启动 MCP 服务（给 Claude Code / Codex / Cursor 接）",
		Long: `在 stdio 上启动 MCP 服务。工具表直接来自 registry，与 CLI 能力一一对应。

客户端配置示例：
  { "mcpServers": { "devx": { "command": "devx", "args": ["mcp", "serve"] } } }`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 调用方标记成 mcp，审计记录里能区分是人还是 agent 在操作。
			a.Caller = "mcp"
			fmt.Fprintf(os.Stderr, "devx MCP 服务已启动（stdio），共 %d 个工具\n", len(a.Reg.All()))
			return mcpsrv.New(a, version).Serve(cmd.Context(), os.Stdin, os.Stdout)
		},
	})
	return c
}

// 保证 app 包被引用，便于后续在此文件扩展 HTTP 传输。
var _ = app.Call{}
