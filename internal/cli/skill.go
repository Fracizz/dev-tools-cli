package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/render"
	"github.com/Fracizz/dev-tools-cli/internal/skill"
)

// skillDirs 返回 skill 搜索目录，CLI 与 MCP 共用，保证两边看到的任务一致。
func skillDirs(a *app.App) []string {
	return append([]string{filepath.Join(profile.Home(), "skills")}, a.Cfg.SkillDirs...)
}

// SkillCmd 构造 `devx skill` 子树。skill 包在启动时加载：
// 加载失败不会让整个 CLI 不可用，只会在使用 skill 时报错。
func SkillCmd(a *app.App, g *Global) *cobra.Command {
	packs, loadErr := skill.Load(skillDirs(a))

	c := &cobra.Command{
		Use:   "skill",
		Short: "运行用 YAML 编排的业务任务（把原子动词组合成一件事）",
	}

	c.AddCommand(&cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "列出可用 skill（agent 用 -o json 发现能力）",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if loadErr != nil {
				return loadErr
			}
			names := sortedNames(packs)
			if strings.ToLower(g.Output) != "table" {
				var docs []map[string]any
				for _, n := range names {
					p := packs[n]
					params := map[string]any{}
					for k, v := range p.Params {
						params[k] = map[string]any{"type": v.Type, "required": v.Required, "default": v.Default, "desc": v.Desc}
					}
					docs = append(docs, map[string]any{
						"name": p.Name, "description": p.Description, "params": params, "steps": len(p.Steps),
					})
				}
				out, err := render.Parse(g.Output)
				if err != nil {
					return err
				}
				return render.Write(os.Stdout, out, &registry.Result{Data: docs})
			}
			res := &registry.Result{Columns: []string{"NAME", "PARAMS", "STEPS", "DESC"}}
			for _, n := range names {
				p := packs[n]
				var ps []string
				for k, v := range p.Params {
					if v.Required {
						k += "*"
					}
					ps = append(ps, k)
				}
				sort.Strings(ps)
				res.Rows = append(res.Rows, []any{p.Name, strings.Join(ps, ","), len(p.Steps), p.Description})
			}
			if len(res.Rows) == 0 {
				fmt.Printf("还没有 skill。把 YAML 放进 %s 即可生效（示例见仓库 examples/skills/）。\n",
					filepath.Join(profile.Home(), "skills"))
				return nil
			}
			return render.Write(os.Stdout, render.Table, res)
		},
	})

	c.AddCommand(&cobra.Command{
		Use:   "show <name>",
		Short: "查看 skill 的定义与来源文件",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if loadErr != nil {
				return loadErr
			}
			p, ok := packs[args[0]]
			if !ok {
				return fmt.Errorf("没有名为 %q 的 skill（用 `devx skill list` 查看）", args[0])
			}
			b, err := os.ReadFile(p.Path)
			if err != nil {
				return err
			}
			fmt.Printf("# 来源：%s\n\n%s", p.Path, b)
			return nil
		},
	})

	run := &cobra.Command{Use: "run", Short: "运行一个 skill"}
	if loadErr != nil {
		run.RunE = func(*cobra.Command, []string) error { return loadErr }
	}
	for _, n := range sortedNames(packs) {
		run.AddCommand(skillRunCmd(a, g, packs[n]))
	}
	c.AddCommand(run)
	return c
}

// skillRunCmd 为单个 skill 生成子命令，参数按其 params 声明展开成 flag。
func skillRunCmd(a *app.App, g *Global, p *skill.Pack) *cobra.Command {
	vals := map[string]*string{}
	c := &cobra.Command{
		Use:   p.Name,
		Short: p.Description,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in := map[string]string{}
			for k, v := range vals {
				if cmd.Flags().Changed(k) {
					in[k] = *v
				}
			}
			params, err := p.Validate(in)
			if err != nil {
				return err
			}
			if g.DryRun {
				fmt.Printf("[dry-run] skill %s，共 %d 步：\n", p.Name, len(p.Steps))
				for i, s := range p.Steps {
					fmt.Printf("  %d. %s → %s（target=%s）\n", i+1, s.ID, s.Use, s.Target)
				}
				return nil
			}
			res, err := p.Run(cmd.Context(), a, params)
			if err != nil {
				return err
			}
			out, err := render.Parse(g.Output)
			if err != nil {
				return err
			}
			return render.Write(os.Stdout, out, res)
		},
	}
	for name, spec := range p.Params {
		desc := spec.Desc
		if spec.Required {
			desc += "（必填）"
		}
		vals[name] = c.Flags().String(name, spec.Default, desc)
	}
	return c
}

func sortedNames(packs map[string]*skill.Pack) []string {
	out := make([]string, 0, len(packs))
	for k := range packs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
