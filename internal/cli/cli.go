// Package cli 把 registry 里的动作自动展开成 cobra 命令树。
// 新增模块动作时不需要碰这里 —— 注册即可见。
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Fracizz/dev-tools-cli/internal/app"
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
		Short: "dev-tools-cli：给人和 AI agent 共用的运维工具箱（SSH / MySQL / Redis / Jenkins / GitLab，带操作留痕）",
		Long: `dev-tools-cli (devx) 把日常运维动作收进一个二进制：
  · 连接目标统一在 ~/.dev-tools-cli/config.yaml 里声明，用 devx targets 增删改查
  · devx config export / import / sync 把配置迁移到另一台机器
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
	root.AddCommand(targetsCmd(a, g), configCmd(a, g), describeCmd(a, g), LogCmd(a, g), SkillCmd(a, g), MCPCmd(a, version), updateCmd(a, g, version))
	root.PersistentPostRun = func(cmd *cobra.Command, _ []string) { notifyUpdate(cmd, a, g, version) }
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

func describeCmd(a *app.App, g *Global) *cobra.Command {
	return &cobra.Command{
		Use:   "describe [模块|动作ID]",
		Short: "列出动作；给出模块或动作 ID（如 gitlab、db.query）时附带参数",
		Args:  cobra.MaximumNArgs(1),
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
				if len(args) > 0 && act.ID() != args[0] && act.Module != args[0] {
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
			if strings.ToLower(g.Output) == "table" && len(args) > 0 {
				for _, d := range docs {
					act, _ := a.Reg.Lookup(d.ID)
					if _, err := io.WriteString(os.Stdout, usage(act)); err != nil {
						return err
					}
				}
				return nil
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

// usage 生成一个动作的紧凑用法：一行命令，加上每个参数一行说明。
func usage(act *registry.Action) string {
	var b, params strings.Builder
	fmt.Fprintf(&b, "devx %s %s", act.Module, act.Name)
	if act.NeedTarget {
		fmt.Fprintf(&b, " -t <%s>", act.TargetKind)
	}
	for _, p := range act.Params {
		name := "--" + p.Name
		if p.Positional {
			name = "<" + p.Name + ">"
			b.WriteString(" " + name)
		}
		fmt.Fprintf(&params, "  %s %s", name, p.Type)
		if p.Required {
			params.WriteString(" 必填")
		}
		if d := fmt.Sprint(p.Default); p.Default != nil && d != "" && d != "false" {
			params.WriteString(" 默认 " + d)
		}
		params.WriteString("：" + p.Desc + "\n")
	}
	switch {
	case act.Write:
		b.WriteString(" --write")
	case act.MayWrite:
		b.WriteString(" [--write]")
	}
	if act.Danger {
		b.WriteString(" --yes")
	}
	return b.String() + "  # " + act.Desc + "\n" + params.String()
}

// Run 执行根命令并返回退出码。
func Run(ctx context.Context, root *cobra.Command) int {
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "错误：%v\n", err)
		return 1
	}
	return 0
}
