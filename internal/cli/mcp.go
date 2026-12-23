package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/skill"
	"github.com/Fracizz/dev-tools-cli/mcpsrv"
)

// MCPCmd 构造 `devx mcp` 子树：把同一套能力以 MCP 工具的形式暴露给 AI agent。
func MCPCmd(a *app.App, version string) *cobra.Command {
	c := &cobra.Command{Use: "mcp", Short: "以 MCP 服务的形式暴露全部能力"}
	c.AddCommand(&cobra.Command{
		Use:   "serve",
		Short: "在 stdio 上启动 MCP 服务（给 Claude Code / Codex / Cursor 接）",
		Long: `在 stdio 上启动 MCP 服务。工具表直接来自 registry，与 CLI 能力一一对应；
skills 目录里的 YAML 编排以 skill_<名称> 的形式一并暴露，增改后需重启服务。

客户端配置示例：
  { "mcpServers": { "devx": { "command": "devx", "args": ["mcp", "serve"] } } }`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 调用方标记成 mcp，审计记录里能区分是人还是 agent 在操作。
			a.Caller = "mcp"
			packs, err := skill.Load(skillDirs(a))
			if err != nil {
				// 一个写坏的 YAML 不能让原子工具也用不了。
				fmt.Fprintf(os.Stderr, "警告：skill 加载失败，本次只提供原子工具：%v\n", err)
			}
			srv, skipped := mcpsrv.New(a, version, packs)
			for _, reason := range skipped {
				fmt.Fprintf(os.Stderr, "警告：未暴露 %s\n", reason)
			}
			srv.NewVersion, _ = knownUpdate(cmd.Context(), a, version)
			fmt.Fprintf(os.Stderr, "devx MCP 服务已启动（stdio），共 %d 个工具\n", srv.ToolCount())
			return srv.Serve(cmd.Context(), os.Stdin, os.Stdout)
		},
	})
	return c
}

// 保证 app 包被引用，便于后续在此文件扩展 HTTP 传输。
var _ = app.Call{}
