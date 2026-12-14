// Package cli 把 registry 里的动作自动展开成 cobra 命令树。
// 新增模块动作时不需要碰这里 —— 注册即可见。
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/render"
)

// Global 是跨命令的全局开关。
type Global struct {
	Target string
	Output string
	Write  bool
	Yes    bool
	DryRun bool
}

// Build 构造根命令。
func Build(a *app.App, version string) *cobra.Command {
	g := &Global{Output: "table"}

	root := &cobra.Command{
		Use:   "devx",
		Short: "dev-tools-cli：给人和 AI agent 共用的运维工具箱（SSH / MySQL / Redis / Jenkins，带操作留痕）",
		Long: `dev-tools-cli (devx) 把日常运维动作收进一个二进制：
  · 连接目标统一在 ~/.dev-tools-cli/config.yaml 里声明
  · 默认只读，写操作要 --write，破坏性操作要 --yes
  · 每次调用都记进本地 SQLite，可用 devx log 查询与重放
  · 同一套能力同时暴露为 CLI 子命令和 MCP 工具（devx mcp serve）`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	pf := root.PersistentFlags()
	pf.StringVarP(&g.Target, "target", "t", "", "连接目标名（见 devx targets）")
	pf.StringVarP(&g.Output, "output", "o", "table", "输出格式：table|json|ndjson|raw")
	pf.BoolVar(&g.Write, "write", false, "允许写操作（目标还需 allow_write）")
	pf.BoolVar(&g.Yes, "yes", false, "确认执行破坏性操作")
	pf.BoolVar(&g.DryRun, "dry-run", false, "只打印将要执行的内容，不实际执行")

	for _, mod := range a.Reg.Modules() {
		root.AddCommand(moduleCmd(a, g, mod))
	}
	root.AddCommand(targetsCmd(a, g), describeCmd(a, g), LogCmd(a, g), SkillCmd(a, g), MCPCmd(a, version))
	return root
}

func moduleCmd(a *app.App, g *Global, module string) *cobra.Command {
	c := &cobra.Command{Use: module, Short: fmt.Sprintf("%s 相关操作", module)}
	for _, act := range a.Reg.All() {
		if act.Module == module {
			c.AddCommand(actionCmd(a, g, act))
		}
	}
	return c
}

func actionCmd(a *app.App, g *Global, act *registry.Action) *cobra.Command {
	vals := map[string]any{}
	var positional []registry.Param

	use := act.Name
	for _, p := range act.Params {
		if p.Positional {
			positional = append(positional, p)
			use += " <" + p.Name + ">"
		}
	}

	c := &cobra.Command{
		Use:   use,
		Short: act.Desc,
		Args:  cobra.ArbitraryArgs,
	}
	for i := range act.Params {
		p := act.Params[i]
		if p.Positional {
			continue
		}
		switch p.Type {
		case registry.TBool:
			d, _ := p.Default.(bool)
			v := c.Flags().Bool(p.Name, d, p.Desc)
			vals[p.Name] = v
		case registry.TInt:
			d, _ := p.Default.(int)
			v := c.Flags().Int(p.Name, d, p.Desc)
			vals[p.Name] = v
		case registry.TStringSlice:
			v := c.Flags().StringSlice(p.Name, nil, p.Desc)
			vals[p.Name] = v
		default:
			d, _ := p.Default.(string)
			v := c.Flags().String(p.Name, d, p.Desc)
			vals[p.Name] = v
		}
	}

	c.RunE = func(cmd *cobra.Command, args []string) error {
		in := registry.Args{}
		for name, ptr := range vals {
			if !cmd.Flags().Changed(name) {
				continue
			}
			switch v := ptr.(type) {
			case *string:
				in[name] = *v
			case *int:
				in[name] = *v
			case *bool:
				in[name] = *v
			case *[]string:
				in[name] = *v
			}
		}
		// 位置参数按声明顺序吃掉；最后一个声明的位置参数吞下剩余全部（便于 ssh exec 直接写命令）。
		for i, p := range positional {
			if i >= len(args) {
				break
			}
			if i == len(positional)-1 && len(args) > len(positional) {
				in[p.Name] = strings.Join(args[i:], " ")
			} else {
				in[p.Name] = args[i]
			}
		}

		f, err := render.Parse(g.Output)
		if err != nil {
			return err
		}
		res, err := a.Execute(cmd.Context(), app.Call{
			ActionID: act.ID(), Target: g.Target, Args: in,
			Write: g.Write, Yes: g.Yes, DryRun: g.DryRun,
		})
		if err != nil {
			return err
		}
		return render.Write(os.Stdout, f, res)
	}
	return c
}

func targetsCmd(a *app.App, g *Global) *cobra.Command {
	return &cobra.Command{
		Use:   "targets",
		Short: "列出 config.yaml 里声明的连接目标",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res := &registry.Result{Columns: []string{"NAME", "KIND", "ADDR", "WRITE", "TUNNEL", "DESC"}}
			for _, t := range a.Cfg.Targets {
				addr := t.Addr()
				if t.Kind == profile.KindJenkins {
					addr = t.URL
				}
				w := "ro"
				if t.AllowWrite {
					w = "rw"
				}
				res.Rows = append(res.Rows, []any{t.Name, string(t.Kind), addr, w, t.Tunnel, t.Desc})
			}
			if len(res.Rows) == 0 {
				fmt.Printf("还没有任何目标。编辑 %s，或跑 `devx targets --help` 看示例。\n", a.Cfg.Path())
				return nil
			}
			f, err := render.Parse(g.Output)
			if err != nil {
				return err
			}
			return render.Write(os.Stdout, f, res)
		},
	}
}

func describeCmd(a *app.App, g *Global) *cobra.Command {
	return &cobra.Command{
		Use:   "describe [action-id]",
		Short: "导出全部动作及其参数（给 AI agent 自学用，配 -o json）",
		RunE: func(cmd *cobra.Command, args []string) error {
			type paramDoc struct {
				Name     string `json:"name"`
				Type     string `json:"type"`
				Required bool   `json:"required"`
				Default  any    `json:"default,omitempty"`
				Desc     string `json:"desc,omitempty"`
			}
			type actionDoc struct {
				ID         string     `json:"id"`
				Desc       string     `json:"desc"`
				NeedTarget bool       `json:"need_target"`
				TargetKind string     `json:"target_kind,omitempty"`
				Write      bool       `json:"write"`
				Danger     bool       `json:"danger"`
				Params     []paramDoc `json:"params"`
			}
			var docs []actionDoc
			for _, act := range a.Reg.All() {
				if len(args) > 0 && act.ID() != args[0] {
					continue
				}
				d := actionDoc{ID: act.ID(), Desc: act.Desc, NeedTarget: act.NeedTarget,
					TargetKind: act.TargetKind, Write: act.Write, Danger: act.Danger}
				for _, p := range act.Params {
					d.Params = append(d.Params, paramDoc{p.Name, string(p.Type), p.Required, p.Default, p.Desc})
				}
				docs = append(docs, d)
			}
			if len(docs) == 0 {
				return fmt.Errorf("没有匹配的动作")
			}
			if strings.ToLower(g.Output) == "table" {
				res := &registry.Result{Columns: []string{"ACTION", "W", "D", "TARGET", "DESC"}}
				for _, d := range docs {
					mark := func(b bool, s string) string {
						if b {
							return s
						}
						return ""
					}
					res.Rows = append(res.Rows, []any{d.ID, mark(d.Write, "w"), mark(d.Danger, "!"), d.TargetKind, d.Desc})
				}
				return render.Write(os.Stdout, render.Table, res)
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(docs)
		},
	}
}

// Run 执行根命令并返回退出码。
func Run(ctx context.Context, root *cobra.Command) int {
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "错误：%v\n", err)
		return 1
	}
	return 0
}
