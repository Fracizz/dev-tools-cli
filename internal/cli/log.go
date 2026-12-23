package cli

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/record"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/render"
)

// LogCmd 构造 `devx log` 子树：操作记录的查询、查看、统计与清理。
func LogCmd(a *app.App, g *Global) *cobra.Command {
	c := &cobra.Command{Use: "log", Short: "查询本地操作记录（谁在哪执行了什么）"}
	c.AddCommand(logSearchCmd(a, g), logShowCmd(a, g), logStatsCmd(a, g), logPruneCmd(a))
	return c
}

func logSearchCmd(a *app.App, g *Global) *cobra.Command {
	var f record.Filter
	var since string
	c := &cobra.Command{
		Use:     "search",
		Aliases: []string{"ls"},
		Short:   "按模块/目标/关键字/时间筛选操作记录",
		Example: `  devx log search --module db --target prod-ro --since 7d
  devx log search --failed --limit 50
  devx log search --grep "DELETE FROM"`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if since != "" {
				d, err := parseSince(since)
				if err != nil {
					return err
				}
				f.Since = time.Now().Add(-d)
			}
			ops, err := a.Store.Search(cmd.Context(), f)
			if err != nil {
				return err
			}
			res := &registry.Result{Columns: []string{"ID", "TIME", "ACTION", "TARGET", "STATUS", "MS", "PAYLOAD"}}
			for _, o := range ops {
				res.Rows = append(res.Rows, []any{o.ID, o.TS.Format("01-02 15:04:05"),
					o.Module + "." + o.Action, o.Target, o.Status, o.Duration, truncate(o.Payload, 60)})
			}
			out, err := render.Parse(g.Output)
			if err != nil {
				return err
			}
			if out == render.JSON || out == render.NDJSON {
				return render.Write(os.Stdout, out, &registry.Result{Data: ops})
			}
			return render.Write(os.Stdout, out, res)
		},
	}
	c.Flags().StringVar(&f.Module, "module", "", "按模块过滤：db|redis|ssh|jenkins|gitlab|targets|config")
	c.Flags().StringVar(&f.Action, "action", "", "按动作名过滤，如 query")
	c.Flags().StringVar(&f.Target, "to", "", "按目标名过滤")
	c.Flags().StringVar(&f.Grep, "grep", "", "在 payload / 参数里搜关键字")
	c.Flags().BoolVar(&f.Failed, "failed", false, "只看失败的")
	c.Flags().IntVar(&f.Limit, "limit", 30, "返回条数")
	c.Flags().StringVar(&since, "since", "", "时间范围，如 30m / 12h / 7d")
	return c
}

func logShowCmd(a *app.App, g *Global) *cobra.Command {
	var full bool
	c := &cobra.Command{
		Use:   "show <id>",
		Short: "查看单条记录详情（ID 可只写前几位）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := a.Store.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if strings.ToLower(g.Output) != "table" {
				out, _ := render.Parse(g.Output)
				return render.Write(os.Stdout, out, &registry.Result{Data: o})
			}
			fmt.Printf("ID       %s\n时间     %s\n动作     %s.%s\n目标     %s\n状态     %s（%d ms）\n",
				o.ID, o.TS.Format(time.RFC3339), o.Module, o.Action, o.Target, o.Status, o.Duration)
			if o.Caller != "" {
				fmt.Printf("调用方   %s\n", o.Caller)
			}
			if o.Skill != "" {
				fmt.Printf("skill    %s\n", o.Skill)
			}
			if o.Err != "" {
				fmt.Printf("错误     %s\n", o.Err)
			}
			if o.Args != "" {
				fmt.Printf("参数     %s\n", o.Args)
			}
			if o.Payload != "" {
				fmt.Printf("\n--- payload ---\n%s\n", o.Payload)
			}
			if o.BlobPath != "" {
				fmt.Printf("\n--- 输出 %s ---\n", o.BlobPath)
				if full {
					b, err := os.ReadFile(o.BlobPath)
					if err != nil {
						return err
					}
					if _, err := os.Stdout.Write(b); err != nil {
						return err
					}
				} else {
					fmt.Println("（加 --full 查看完整输出）")
				}
			}
			return nil
		},
	}
	c.Flags().BoolVar(&full, "full", false, "连同落盘的完整输出一起打印")
	return c
}

func logStatsCmd(a *app.App, g *Global) *cobra.Command {
	var by string
	c := &cobra.Command{
		Use:   "stats",
		Short: "按目标/模块/动作聚合统计",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rows, err := a.Store.Stats(cmd.Context(), by)
			if err != nil {
				return err
			}
			res := &registry.Result{Columns: []string{strings.ToUpper(by), "COUNT", "FAILED", "AVG_MS"}}
			for _, r := range rows {
				res.Rows = append(res.Rows, []any{r[by], r["count"], r["failed"], r["avg_ms"]})
			}
			out, err := render.Parse(g.Output)
			if err != nil {
				return err
			}
			return render.Write(os.Stdout, out, res)
		},
	}
	c.Flags().StringVar(&by, "by", "target", "聚合维度：target|module|action|status")
	return c
}

func logPruneCmd(a *app.App) *cobra.Command {
	var keep string
	c := &cobra.Command{
		Use:   "prune",
		Short: "删除过期记录及其输出文件",
		RunE: func(cmd *cobra.Command, _ []string) error {
			d, err := parseSince(keep)
			if err != nil {
				return err
			}
			n, err := a.Store.Prune(cmd.Context(), time.Now().Add(-d))
			if err != nil {
				return err
			}
			fmt.Printf("已删除 %d 条早于 %s 的记录\n", n, keep)
			return nil
		},
	}
	c.Flags().StringVar(&keep, "keep", "90d", "保留时长，如 30d")
	return c
}

// parseSince 解析 30m / 12h / 7d 这类相对时长。
func parseSince(s string) (time.Duration, error) {
	if s == "" {
		return 0, fmt.Errorf("时长不能为空")
	}
	unit := s[len(s)-1]
	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil {
		if d, derr := time.ParseDuration(s); derr == nil {
			return d, nil
		}
		return 0, fmt.Errorf("无法解析时长 %q（示例：30m、12h、7d）", s)
	}
	switch unit {
	case 'm':
		return time.Duration(n) * time.Minute, nil
	case 'h':
		return time.Duration(n) * time.Hour, nil
	case 'd':
		return time.Duration(n) * 24 * time.Hour, nil
	case 'w':
		return time.Duration(n) * 7 * 24 * time.Hour, nil
	}
	return 0, fmt.Errorf("不认识的时间单位 %q（可用 m/h/d/w）", string(unit))
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}
