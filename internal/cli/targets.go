package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/render"
)

const (
	// testTimeout 是 targets test 对单个目标的超时。
	testTimeout = 30 * time.Second
	// testParallel 是 targets test 的并发数。
	testParallel = 8
)

// output 按全局 --output 渲染结果。
func (g *Global) output(res *registry.Result) error {
	f, err := render.Parse(g.Output)
	if err != nil {
		return err
	}
	return render.Write(os.Stdout, f, res)
}

// targetsCmd 构造 `devx targets` 子树。
// 这些命令只挂在 CLI 上、不进 registry：MCP 侧的 agent 不应能修改目标或给自己开写权限。
func targetsCmd(a *app.App, g *Global) *cobra.Command {
	list := func(*cobra.Command, []string) error { return listTargets(a, g) }
	c := &cobra.Command{
		Use: "targets", Short: "管理连接目标：列出、查看、新增、修改、删除、测试",
		Args: cobra.NoArgs, RunE: list,
	}
	c.AddCommand(
		&cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "列出全部连接目标", Args: cobra.NoArgs, RunE: list},
		targetShowCmd(a, g), targetAddCmd(a, g), targetSetCmd(a, g), targetRmCmd(a, g), targetTestCmd(a, g),
	)
	return c
}

func listTargets(a *app.App, g *Global) error {
	res := &registry.Result{Columns: []string{"NAME", "KIND", "ADDR", "WRITE", "TUNNEL", "DESC"}}
	for _, t := range a.Cfg.Targets {
		w := "ro"
		if t.AllowWrite {
			w = "rw"
		}
		res.Rows = append(res.Rows, []any{t.Name, string(t.Kind), t.Endpoint(), w, t.Tunnel, t.Desc})
	}
	if len(res.Rows) == 0 && strings.EqualFold(g.Output, string(render.Table)) {
		fmt.Printf("还没有任何目标。用 `devx targets add --help` 看如何添加，或直接编辑 %s\n", a.Cfg.Path())
		return nil
	}
	return g.output(res)
}

func targetShowCmd(a *app.App, g *Global) *cobra.Command {
	return &cobra.Command{
		Use: "show <name>", Short: "查看一个目标的完整配置（明文凭据显示为 ******）", Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			t, err := a.Cfg.Find(args[0])
			if err != nil {
				return err
			}
			res, err := describeTarget(*t)
			if err != nil {
				return err
			}
			return g.output(res)
		},
	}
}

// describeTarget 生成脱敏后的目标详情。
func describeTarget(t profile.Target) (*registry.Result, error) {
	b, err := yaml.Marshal(t.Masked())
	if err != nil {
		return nil, err
	}
	data := map[string]any{}
	if err := yaml.Unmarshal(b, &data); err != nil {
		return nil, err
	}
	text := string(b)
	var unset []string
	for _, n := range t.EnvRefs() {
		if os.Getenv(n) == "" {
			unset = append(unset, n)
		}
	}
	if len(unset) > 0 {
		data["env_unset"] = unset
		text += "\n未设置的环境变量：" + strings.Join(unset, ", ") + "\n"
	}
	return &registry.Result{Text: text, Data: data}, nil
}

// targetFlags 是 add / set 共用的字段参数。
type targetFlags struct {
	in profile.Target
}

func (tf *targetFlags) bind(f *pflag.FlagSet) {
	t := &tf.in
	f.StringVar(&t.Desc, "desc", "", "说明")
	f.StringVar(&t.Host, "host", "", "主机（mysql / redis / ssh）")
	f.IntVar(&t.Port, "port", 0, "端口，0 表示用该类型的默认端口")
	f.StringVar(&t.User, "user", "", "用户名")
	f.StringVar(&t.Pass, "pass", "", "密码：env:NAME 引用环境变量，- 从 stdin 读取")
	f.StringVar(&t.Database, "database", "", "MySQL 默认库")
	f.IntVar(&t.DB, "db", 0, "Redis 库号")
	f.StringVar(&t.Params, "params", "", "追加到 MySQL DSN 的参数，如 timeout=5s")
	f.BoolVar(&t.TLS, "tls", false, "MySQL / Redis 使用 TLS")
	f.StringVar(&t.KeyFile, "key-file", "", "SSH 私钥路径，支持 ~")
	f.StringVar(&t.Passphrase, "passphrase", "", "SSH 私钥口令：env:NAME，或 - 从 stdin 读取")
	f.StringVar(&t.URL, "url", "", "Jenkins / GitLab 地址")
	f.StringVar(&t.Token, "token", "", "Jenkins / GitLab 的 API token：env:NAME，或 - 从 stdin 读取")
	f.StringVar(&t.Tunnel, "tunnel", "", "经哪个 ssh 目标跳转")
	f.BoolVar(&t.AllowWrite, "allow-write", false, "允许写操作（执行时仍需 --write）")
	f.BoolVar(&t.AllowDanger, "allow-danger", false, "允许破坏性操作（执行时仍需 --yes）")
	// 正则里可能有逗号，不能用会按逗号拆分的 StringSlice。
	f.StringArrayVar(&t.Deny, "deny", nil, "拒绝规则（正则），可重复")
	f.StringArrayVar(&t.Allow, "allow", nil, "白名单规则（正则），可重复")
}

// apply 把用户显式给出的参数写进 t，返回改动的参数名。
func (tf *targetFlags) apply(f *pflag.FlagSet, t *profile.Target) ([]string, error) {
	in := &tf.in
	set := map[string]func(){
		"desc": func() { t.Desc = in.Desc }, "host": func() { t.Host = in.Host },
		"port": func() { t.Port = in.Port }, "user": func() { t.User = in.User },
		"pass": func() { t.Pass = in.Pass }, "database": func() { t.Database = in.Database },
		"db": func() { t.DB = in.DB }, "params": func() { t.Params = in.Params },
		"tls": func() { t.TLS = in.TLS }, "key-file": func() { t.KeyFile = in.KeyFile },
		"passphrase": func() { t.Passphrase = in.Passphrase }, "url": func() { t.URL = in.URL },
		"token": func() { t.Token = in.Token }, "tunnel": func() { t.Tunnel = in.Tunnel },
		"allow-write":  func() { t.AllowWrite = in.AllowWrite },
		"allow-danger": func() { t.AllowDanger = in.AllowDanger },
		"deny":         func() { t.Deny = nonEmpty(in.Deny) },
		"allow":        func() { t.Allow = nonEmpty(in.Allow) },
	}
	for _, s := range in.SecretFields() {
		raw := *s.Value
		v, err := readSecretArg(s.Key, raw)
		if err != nil {
			return nil, err
		}
		*s.Value = v
		if v == "" || profile.IsRef(v) {
			continue
		}
		msg := fmt.Sprintf("警告：%s 会以明文写入配置文件，建议改用 env:NAME", s.Key)
		if raw != "-" {
			msg += "；明文参数还会留在 shell 历史里"
		}
		fmt.Fprintln(os.Stderr, msg)
	}
	var changed []string
	f.VisitAll(func(fl *pflag.Flag) {
		if fn, ok := set[fl.Name]; ok && fl.Changed {
			fn()
			changed = append(changed, fl.Name)
		}
	})
	return changed, nil
}

func nonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func targetAddCmd(a *app.App, g *Global) *cobra.Command {
	var tf targetFlags
	var kind string
	c := &cobra.Command{
		Use: "add <name>", Short: "新增一个目标", Args: cobra.ExactArgs(1),
		Example: `  devx targets add bastion --kind ssh --host 10.0.0.9 --user ops --key-file ~/.ssh/id_ed25519
  devx targets add prod-ro --kind mysql --host 10.0.0.12 --user reader --pass env:PROD_MYSQL_PASS --tunnel bastion
  devx targets add git --kind gitlab --url https://gitlab.example.com --token env:GITLAB_TOKEN`,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n") {
				return fmt.Errorf("目标名 %q 不合法：不能为空、不能含空白、不能以 - 开头", name)
			}
			t := profile.Target{Name: name, Kind: profile.Kind(strings.ToLower(kind))}
			fields, err := tf.apply(cmd.Flags(), &t)
			if err != nil {
				return err
			}
			return editConfig(cmd.Context(), a, g, "add", name, fields, func(d *profile.Doc) (*profile.Target, error) {
				_, exists, err := d.Find(name)
				if err != nil {
					return nil, err
				}
				if exists {
					return nil, fmt.Errorf("目标 %q 已存在，修改请用 `devx targets set`", name)
				}
				return &t, putChecked(d, t)
			})
		},
	}
	tf.bind(c.Flags())
	c.Flags().StringVar(&kind, "kind", "", "目标类型：mysql | redis | ssh | jenkins | gitlab")
	_ = c.MarkFlagRequired("kind")
	return c
}

func targetSetCmd(a *app.App, g *Global) *cobra.Command {
	var tf targetFlags
	c := &cobra.Command{
		Use: "set <name>", Short: "修改一个目标，只改给出的字段；传空值表示清除", Args: cobra.ExactArgs(1),
		Example: `  devx targets set prod-ro --host 10.0.0.13
  devx targets set prod-ro --tunnel ""        # 清除跳板
  devx targets set ci --allow-write=false`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return editConfig(cmd.Context(), a, g, "set", args[0], changedFlags(cmd.Flags()), func(d *profile.Doc) (*profile.Target, error) {
				t, exists, err := d.Find(args[0])
				if err != nil {
					return nil, err
				}
				if !exists {
					return nil, fmt.Errorf("未找到目标 %q", args[0])
				}
				fields, err := tf.apply(cmd.Flags(), &t)
				if err != nil {
					return nil, err
				}
				if len(fields) == 0 {
					return nil, errors.New("没有给出要修改的字段，见 `devx targets set --help`")
				}
				return &t, putChecked(d, t)
			})
		},
	}
	tf.bind(c.Flags())
	return c
}

func changedFlags(f *pflag.FlagSet) []string {
	var out []string
	f.Visit(func(fl *pflag.Flag) { out = append(out, fl.Name) })
	return out
}

// putChecked 校验后写入文档。
func putChecked(d *profile.Doc, t profile.Target) error {
	if err := t.Validate(); err != nil {
		return err
	}
	if err := d.Put(t); err != nil {
		return err
	}
	all, err := d.Targets()
	if err != nil {
		return err
	}
	return profile.CheckTunnel(all, t.Name)
}

func targetRmCmd(a *app.App, g *Global) *cobra.Command {
	return &cobra.Command{
		Use: "rm <name>", Aliases: []string{"remove"}, Short: "删除一个目标（需要 --yes）", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !g.Yes && !g.DryRun {
				return fmt.Errorf("将从配置里删除目标 %q：确认请加 --yes", name)
			}
			return editConfig(cmd.Context(), a, g, "rm", name, nil, func(d *profile.Doc) (*profile.Target, error) {
				all, err := d.Targets()
				if err != nil {
					return nil, err
				}
				var users []string
				for _, t := range all {
					if t.Tunnel == name && t.Name != name {
						users = append(users, t.Name)
					}
				}
				if len(users) > 0 {
					return nil, fmt.Errorf("目标 %q 正被 %s 用作跳板，请先修改它们", name, strings.Join(users, ", "))
				}
				ok, err := d.Remove(name)
				if err == nil && !ok {
					err = fmt.Errorf("未找到目标 %q", name)
				}
				return nil, err
			})
		},
	}
}

// editConfig 读取配置、应用修改并保存。走执行管道留痕，记录里只有字段名、没有取值。
func editConfig(ctx context.Context, a *app.App, g *Global, verb, name string, fields []string,
	edit func(*profile.Doc) (*profile.Target, error)) error {
	path := a.Cfg.Path()
	run := func(context.Context, *registry.Request) (*registry.Result, error) {
		d, err := profile.LoadDoc(path)
		if err != nil {
			return nil, err
		}
		t, err := edit(d)
		if err != nil {
			return nil, err
		}
		res := &registry.Result{Data: map[string]any{"name": name, "path": path}}
		if t != nil {
			if res, err = describeTarget(*t); err != nil {
				return nil, err
			}
		}
		if g.DryRun {
			if _, err := d.Bytes(); err != nil {
				return nil, err
			}
			res.Text = strings.TrimRight(fmt.Sprintf("[dry-run] targets %s %s，未写入 %s\n%s", verb, name, path, res.Text), "\n")
			return res, nil
		}
		if err := d.Save(path); err != nil {
			return nil, err
		}
		res.Text = strings.TrimRight(fmt.Sprintf("已保存 targets %s %s -> %s\n%s", verb, name, path, res.Text), "\n")
		return res, nil
	}
	if g.DryRun {
		res, err := run(ctx, nil)
		if err != nil {
			return err
		}
		return g.output(res)
	}
	act := &registry.Action{
		Module: "targets", Name: verb, Run: run,
		Params: []registry.Param{{Name: "fields", Type: registry.TStringSlice}},
	}
	a.SetPayload(act.ID(), func(q *registry.Request) string {
		return strings.TrimSpace(name + " " + strings.Join(q.Args.Strings("fields"), ","))
	})
	res, err := a.ExecuteAction(ctx, act, app.Call{Target: name, Args: registry.Args{"fields": fields}})
	if err != nil {
		return err
	}
	return g.output(res)
}

func targetTestCmd(a *app.App, g *Global) *cobra.Command {
	return &cobra.Command{
		Use: "test [name...]", Short: "测试目标能否连通并通过认证；不指定名字则测试全部",
		RunE: func(cmd *cobra.Command, args []string) error {
			if g.DryRun {
				return errors.New("targets test 只建立连接、不改数据，不支持 --dry-run")
			}
			names := args
			if len(names) == 0 {
				for _, t := range a.Cfg.Targets {
					names = append(names, t.Name)
				}
			}
			if len(names) == 0 {
				return errors.New("还没有任何目标，用 `devx targets add` 添加")
			}
			res, failed := testTargets(cmd.Context(), a, names)
			if err := g.output(res); err != nil {
				return err
			}
			if failed > 0 {
				return fmt.Errorf("%d 个目标不可用", failed)
			}
			return nil
		},
	}
}

func testTargets(ctx context.Context, a *app.App, names []string) (*registry.Result, int) {
	rows := make([][]any, len(names))
	var failed int
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, testParallel)
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			kind := ""
			if t, err := a.Cfg.Find(name); err == nil {
				kind = string(t.Kind)
			}
			tctx, cancel := context.WithTimeout(ctx, testTimeout)
			defer cancel()
			start := time.Now()
			// 各类型的连接解析器都会验活（ping / 握手 / 认证）。
			act := &registry.Action{Module: "targets", Name: "test", NeedTarget: true,
				Run: func(context.Context, *registry.Request) (*registry.Result, error) { return &registry.Result{}, nil }}
			_, err := a.ExecuteAction(tctx, act, app.Call{Target: name})
			status, msg := "ok", ""
			if err != nil {
				status, msg = "fail", err.Error()
				mu.Lock()
				failed++
				mu.Unlock()
			}
			rows[i] = []any{name, kind, status, time.Since(start).Milliseconds(), msg}
		}()
	}
	wg.Wait()
	return &registry.Result{Columns: []string{"NAME", "KIND", "STATUS", "MS", "ERROR"}, Rows: rows}, failed
}
