package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/modules/ssh"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/transfer"
)

// configCmd 构造 `devx config` 子树：把目标与 skill 迁移到另一台机器。
// 与 targets 一样只挂在 CLI 上，不暴露给 MCP。
func configCmd(a *app.App, g *Global) *cobra.Command {
	c := &cobra.Command{Use: "config", Short: "迁移配置：导出、导入、经 SSH 同步到另一台机器", Args: cobra.NoArgs}
	c.AddCommand(
		&cobra.Command{Use: "path", Short: "显示配置文件路径", Args: cobra.NoArgs,
			Run: func(*cobra.Command, []string) { fmt.Println(a.Cfg.Path()) }},
		configExportCmd(a, g), configImportCmd(a, g), configSyncCmd(a, g),
	)
	return c
}

// build 从本机配置打包。
func build(a *app.App, names []string, withSecrets, withSkills bool) (*transfer.Bundle, error) {
	doc, err := profile.LoadDoc(a.Cfg.Path())
	if err != nil {
		return nil, err
	}
	all, err := doc.Targets()
	if err != nil {
		return nil, err
	}
	o := transfer.BuildOptions{Names: names, WithSecrets: withSecrets}
	if o.Home, err = os.UserHomeDir(); err != nil {
		return nil, fmt.Errorf("无法确定用户主目录：%w", err)
	}
	if withSkills {
		o.SkillDir = filepath.Join(profile.Home(), "skills")
	}
	b, err := transfer.Build(all, o)
	if err != nil {
		return nil, err
	}
	if len(b.Targets) == 0 && len(b.Skills) == 0 {
		return nil, errors.New("本机没有可迁移的内容")
	}
	return b, nil
}

// local 让只涉及本机文件的操作也走执行管道留痕；dry-run 直接执行，不留记录。
func local(ctx context.Context, a *app.App, g *Global, verb, payload string,
	run func(context.Context) (*registry.Result, error)) (*registry.Result, error) {
	if g.DryRun {
		return run(ctx)
	}
	act := &registry.Action{Module: "config", Name: verb,
		Run: func(ctx context.Context, _ *registry.Request) (*registry.Result, error) { return run(ctx) }}
	a.SetPayload(act.ID(), func(*registry.Request) string { return payload })
	return a.ExecuteAction(ctx, act, app.Call{})
}

func targetNames(b *transfer.Bundle) string {
	names := make([]string, 0, len(b.Targets))
	for _, t := range b.Targets {
		names = append(names, t.Name)
	}
	return strings.Join(names, ",")
}

func configExportCmd(a *app.App, g *Global) *cobra.Command {
	var file, pass string
	var withSecrets, withSkills, force bool
	c := &cobra.Command{
		Use: "export [目标名...]", Short: "导出目标到文件；不指定名字则导出全部，跳板会自动带上",
		Long: `导出目标到文件。

默认不包含明文凭据，只记录哪些字段需要在新机器上补。env:NAME 引用原样保留，
但环境变量的值和 SSH 私钥文件不会导出。
--with-secrets 会把配置里的明文凭据加密后写进文件（scrypt + AES-256-GCM）。`,
		Example: `  devx config export -f devx.yaml
  devx config export prod-ro -f devx.yaml --with-secrets --passphrase env:DEVX_BUNDLE_PASS`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if pass != "" && !withSecrets {
				return errors.New("--passphrase 要和 --with-secrets 一起用")
			}
			var out []byte
			res, err := local(cmd.Context(), a, g, "export", strings.Join(args, ",")+" -> "+file, func(context.Context) (*registry.Result, error) {
				b, err := build(a, args, withSecrets, withSkills)
				if err != nil {
					return nil, err
				}
				if b.HasSecrets() {
					pw, err := bundlePassphrase(pass)
					if err != nil {
						return nil, err
					}
					if err := b.Seal(pw); err != nil {
						return nil, err
					}
				}
				if out, err = b.Marshal(); err != nil {
					return nil, err
				}
				res := exportResult(b, file)
				if file == "-" {
					return res, nil
				}
				if g.DryRun {
					res.Text = "[dry-run] 未写入文件\n" + res.Text
					return res, nil
				}
				return res, writeExport(file, out, force)
			})
			if err != nil {
				return err
			}
			if file == "-" {
				fmt.Fprintln(os.Stderr, res.Text)
				_, err = os.Stdout.Write(out)
				return err
			}
			return g.output(res)
		},
	}
	f := c.Flags()
	f.StringVarP(&file, "file", "f", "", "输出文件，- 表示 stdout")
	f.BoolVar(&withSecrets, "with-secrets", false, "连同明文凭据一起导出（加密，需要 --passphrase）")
	f.StringVar(&pass, "passphrase", "", "加密口令：env:NAME，或 - 从 stdin 读取")
	f.BoolVar(&withSkills, "skills", false, "连同配置目录 skills/ 下的 YAML 一起导出")
	f.BoolVar(&force, "force", false, "输出文件已存在时覆盖")
	_ = c.MarkFlagRequired("file")
	return c
}

func writeExport(file string, data []byte, force bool) error {
	mode := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		mode = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	w, err := os.OpenFile(file, mode, 0o600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s 已存在，要覆盖请加 --force", file)
	}
	if err != nil {
		return fmt.Errorf("创建导出文件：%w", err)
	}
	_, err = w.Write(data)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("写入导出文件：%w", err)
	}
	return nil
}

func exportResult(b *transfer.Bundle, file string) *registry.Result {
	res := &registry.Result{Columns: []string{"NAME", "KIND", "DETAIL"}}
	for _, t := range b.Targets {
		var notes []string
		if fs := b.SecretFields[t.Name]; len(fs) > 0 {
			state := "未包含明文凭据"
			if b.Secrets != nil {
				state = "已加密凭据"
			}
			notes = append(notes, state+"："+strings.Join(fs, ", "))
		}
		if env := t.EnvRefs(); len(env) > 0 {
			notes = append(notes, "环境变量："+strings.Join(env, ", "))
		}
		if t.KeyFile != "" {
			notes = append(notes, "私钥："+t.KeyFile)
		}
		res.Rows = append(res.Rows, []any{t.Name, string(t.Kind), strings.Join(notes, "；")})
	}
	res.Text = fmt.Sprintf("已导出 %d 个目标、%d 个 skill 到 %s；环境变量的值和私钥文件不在其中", len(b.Targets), len(b.Skills), file)
	return res
}

func bindMerge(c *cobra.Command, o *transfer.Options) {
	c.Flags().BoolVar(&o.Overwrite, "overwrite", false, "覆盖内容不同的同名目标与 skill（默认跳过）")
	c.Flags().BoolVar(&o.KeepPermissions, "keep-permissions", false, "沿用导出方的 allow_write / allow_danger（默认关闭）")
}

func configImportCmd(a *app.App, g *Global) *cobra.Command {
	var o transfer.Options
	var pass string
	c := &cobra.Command{
		Use: "import <文件|->", Short: "导入目标；同名默认跳过，写权限默认关闭，可先加 --dry-run 看差异", Args: cobra.ExactArgs(1),
		Example: `  devx config import devx.yaml --dry-run
  devx config import devx.yaml --passphrase env:DEVX_BUNDLE_PASS`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] == "-" && pass == "-" {
				return errors.New("导出文件和口令不能同时从 stdin 读取，口令请用 env:NAME")
			}
			o.DryRun = g.DryRun
			res, err := local(cmd.Context(), a, g, "import", args[0], func(ctx context.Context) (*registry.Result, error) {
				raw, err := readInput(args[0])
				if err != nil {
					return nil, err
				}
				b, err := transfer.Parse(raw)
				if err != nil {
					return nil, err
				}
				if pass != "" {
					pw, err := bundlePassphrase(pass)
					if err != nil {
						return nil, err
					}
					if err := b.Unseal(pw); err != nil {
						return nil, err
					}
				}
				rep, err := transfer.Apply(ctx, transfer.LocalFS{Root: profile.Home()}, b, o)
				if err != nil {
					return nil, err
				}
				res := rep.Result()
				if b.Secrets != nil && pass == "" {
					res.Text += "文件里有加密凭据但没有导入，要导入请加 --passphrase\n"
				}
				return res, nil
			})
			if err != nil {
				return err
			}
			return g.output(res)
		},
	}
	bindMerge(c, &o)
	c.Flags().StringVar(&pass, "passphrase", "", "解密口令：env:NAME，或 - 从 stdin 读取")
	return c
}

func readInput(file string) ([]byte, error) {
	if file == "-" {
		return io.ReadAll(stdinReader)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("读取导出文件：%w", err)
	}
	return b, nil
}

func configSyncCmd(a *app.App, g *Global) *cobra.Command {
	var o transfer.Options
	var withSecrets, withSkills bool
	var root string
	c := &cobra.Command{
		Use: "sync [目标名...]", Short: "经 SSH 目标把本机配置合并进另一台机器（需要 --write）",
		Long: `经 -t 指定的 ssh 目标，把本机的目标合并进那台机器的 devx 配置。对方只需开启 SFTP，不需要装 devx。

要写入对方机器，因此该 ssh 目标必须 allow_write，并显式加 --write；先用 --dry-run 看差异。
同名目标默认跳过，写权限默认关闭。明文凭据默认不带，--with-secrets 会经 SSH 加密通道传过去，
并以明文保存在对方的配置文件里（权限 0600）。私钥文件和环境变量的值不会同步，缺少的会列出来。`,
		Example: `  devx config sync -t bastion --dry-run
  devx config sync -t bastion prod-ro --write`,
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := build(a, args, withSecrets, withSkills)
			if err != nil {
				return err
			}
			o.DryRun = g.DryRun
			act := &registry.Action{
				// 预览只读取对方配置，不需要写权限；真正写入时才过写闸门。
				Module: "config", Name: "sync", NeedTarget: true, TargetKind: string(profile.KindSSH), Write: !g.DryRun,
				Run: func(ctx context.Context, req *registry.Request) (*registry.Result, error) {
					client, ok := req.Resolved.(*ssh.Client)
					if !ok {
						return nil, fmt.Errorf("目标 %q 的连接不是 SSH 连接", req.Target)
					}
					fs, err := ssh.NewConfigFS(client, root)
					if err != nil {
						return nil, err
					}
					rep, err := transfer.Apply(ctx, fs, b, o)
					if err != nil {
						return nil, err
					}
					return rep.Result(), nil
				},
			}
			if g.DryRun {
				act.Name = "sync_preview"
			}
			a.SetPayload(act.ID(), func(*registry.Request) string { return targetNames(b) + " -> " + root })
			// 预览也要连上对方才能比较，所以不走管道自带的 dry-run。
			res, err := a.ExecuteAction(cmd.Context(), act, app.Call{Target: g.Target, Write: g.Write, Yes: g.Yes})
			if err != nil {
				return err
			}
			return g.output(res)
		},
	}
	bindMerge(c, &o)
	f := c.Flags()
	f.BoolVar(&withSecrets, "with-secrets", false, "连同明文凭据一起同步")
	f.BoolVar(&withSkills, "skills", false, "连同配置目录 skills/ 下的 YAML 一起同步")
	f.StringVar(&root, "remote-home", "~/.dev-tools-cli", "对方的 devx 配置目录")
	return c
}
