package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/render"
	"github.com/Fracizz/dev-tools-cli/internal/update"
)

type updateResult struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	Available bool   `json:"update_available"`
	Updated   bool   `json:"updated"`
	Note      string `json:"note,omitempty"`
}

// updateCmd 构造 `devx update` 子树。只挂在 CLI 上，MCP 侧的 agent 不能自行替换程序。
func updateCmd(a *app.App, g *Global, version string) *cobra.Command {
	query := func(ctx context.Context) (*update.Client, *update.Release, error) {
		c, err := update.New(a.Cfg.Update.URL)
		if err != nil {
			return nil, nil, err
		}
		r, err := c.Latest(ctx, version)
		return c, r, err
	}
	check := func(cmd *cobra.Command, _ []string) error {
		_, r, err := query(cmd.Context())
		if err != nil {
			return err
		}
		if r == nil {
			return g.updateOutput(updateResult{Current: version, Latest: version}, "已是最新版本 "+version)
		}
		res := updateResult{Current: version, Latest: r.Version, Available: true, Note: r.Note}
		if !update.IsRelease(version) {
			// 本地构建无法比较新旧，只告知平台上的版本。
			res.Available = false
			return g.updateOutput(res, fmt.Sprintf("当前是本地构建（%s），平台最新版本 %s", version, r.Version))
		}
		text := fmt.Sprintf("发现新版本 %s（当前 %s）", r.Version, version)
		if r.Note != "" {
			text += "：" + r.Note
		}
		return g.updateOutput(res, text+"\n运行 devx update 升级")
	}

	c := &cobra.Command{
		Use:   "update",
		Short: "升级到最新版本；devx update check 只查询",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if g.DryRun {
				return check(cmd, args)
			}
			if !update.IsRelease(version) {
				return errors.New("当前是本地构建，不能自动升级：请从平台「工具发版」下载发布版")
			}
			c, r, err := query(cmd.Context())
			if err != nil {
				return err
			}
			if r == nil {
				return g.updateOutput(updateResult{Current: version, Latest: version}, "已是最新版本 "+version)
			}
			fmt.Fprintf(os.Stderr, "正在下载 %s（%.1f MB）…\n", r.Version, float64(r.Size)/(1<<20))
			if err := c.Install(cmd.Context(), r); err != nil {
				return err
			}
			return g.updateOutput(updateResult{Current: r.Version, Latest: r.Version, Updated: true, Note: r.Note},
				fmt.Sprintf("已从 %s 升级到 %s；正在运行的 MCP 服务重启后生效", version, r.Version))
		},
	}
	c.AddCommand(&cobra.Command{Use: "check", Short: "查询是否有新版本，不安装", Args: cobra.NoArgs, RunE: check})
	return c
}

func (g *Global) updateOutput(res updateResult, text string) error {
	f, err := render.Parse(g.Output)
	if err != nil {
		return err
	}
	if f == render.JSON || f == render.NDJSON {
		return render.Write(os.Stdout, f, &registry.Result{Data: res})
	}
	return render.Write(os.Stdout, f, &registry.Result{Text: text + "\n"})
}

// knownUpdate 返回每日检查得到的新版本号；关闭了检查或没有升级源时返回空串。
func knownUpdate(ctx context.Context, a *app.App, version string) (latest string, fresh bool) {
	if !a.Cfg.Update.Check {
		return "", false
	}
	c, err := update.New(a.Cfg.Update.URL)
	if err != nil {
		return "", false
	}
	latest, fresh = c.Daily(ctx, profile.Home(), version, time.Now())
	if fresh {
		update.CleanUp()
	}
	return latest, fresh
}

// notifyUpdate 在命令成功后提示新版本，每天最多一次，只写 stderr。
// 机读输出时不提示：agent 常把 stderr 并进 stdout，多一行就解析不了。
func notifyUpdate(cmd *cobra.Command, a *app.App, g *Global, version string) {
	if !strings.EqualFold(g.Output, string(render.Table)) {
		return
	}
	for c := cmd; c != nil; c = c.Parent() {
		switch c.Name() {
		case "update", "mcp", "completion", "help", cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
			return
		}
	}
	if latest, fresh := knownUpdate(cmd.Context(), a, version); fresh && latest != "" {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "发现新版本 %s（当前 %s），运行 devx update 升级\n", latest, version)
	}
}
