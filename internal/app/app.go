// Package app 串起执行管道：解析目标 → 策略校验 → 执行 → 记录 → 返回结果。
// 任何入口（CLI、MCP、skill 引擎）都只调用 App.Execute，保证三条路径行为一致。
package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Fracizz/dev-tools-cli/internal/policy"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/record"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// PayloadFn 让模块声明「这次调用的核心内容是什么」——SQL 文本、redis 命令、shell 命令行。
// 策略匹配与记录检索都基于它。注册时没给的话，按参数里的常见字段兜底。
type PayloadFn func(req *registry.Request) string

// App 是运行期上下文。
type App struct {
	Reg    *registry.Registry
	Cfg    *profile.Config
	Store  *record.Store
	Caller string // "cli" | "mcp" | "skill:<name>"

	payloads map[string]PayloadFn
	resolver map[profile.Kind]Resolver
}

// Resolver 把 profile.Target 解析成模块自己的连接对象（如 *sql.DB、*redis.Client）。
// 模块在 Register 时注册自己的 Resolver，App 不关心其内部类型。
type Resolver func(ctx context.Context, t *profile.Target, cfg *profile.Config) (any, func(), error)

// New 构造 App。
func New(reg *registry.Registry, cfg *profile.Config, st *record.Store, caller string) *App {
	return &App{
		Reg: reg, Cfg: cfg, Store: st, Caller: caller,
		payloads: map[string]PayloadFn{},
		resolver: map[profile.Kind]Resolver{},
	}
}

// SetPayload 为某个动作声明 payload 提取函数。
func (a *App) SetPayload(actionID string, fn PayloadFn) { a.payloads[actionID] = fn }

// SetResolver 为某种目标类型注册连接解析器。
func (a *App) SetResolver(k profile.Kind, r Resolver) { a.resolver[k] = r }

// Resolve 供模块互相借用连接（例如 mysql 经 ssh 跳板）。
func (a *App) Resolve(ctx context.Context, name string) (any, func(), error) {
	t, err := a.Cfg.Find(name)
	if err != nil {
		return nil, nil, err
	}
	r, ok := a.resolver[t.Kind]
	if !ok {
		return nil, nil, fmt.Errorf("没有注册 %s 类型的连接解析器", t.Kind)
	}
	return r(ctx, t, a.Cfg)
}

// Call 是一次调用的描述。
type Call struct {
	ActionID string
	Target   string
	Args     registry.Args
	Write    bool
	Yes      bool
	DryRun   bool
	Skill    string
}

// Execute 执行一次调用，无论成败都会落一条记录（DryRun 除外）。
func (a *App) Execute(ctx context.Context, c Call) (*registry.Result, error) {
	act, ok := a.Reg.Lookup(c.ActionID)
	if !ok {
		return nil, fmt.Errorf("未知动作 %q，用 `devx describe` 看全部", c.ActionID)
	}
	return a.ExecuteAction(ctx, act, c)
}

// ExecuteAction 让未注册的动作走同一条管道。配置管理与同步用它：
// 既要策略校验和留痕，又不能出现在 MCP 工具表里（否则 agent 可以给自己开写权限）。
func (a *App) ExecuteAction(ctx context.Context, act *registry.Action, c Call) (*registry.Result, error) {
	args, err := act.Validate(c.Args)
	if err != nil {
		return nil, err
	}

	req := &registry.Request{Target: c.Target, Args: args, Write: c.Write, Yes: c.Yes}

	var target *profile.Target
	if act.NeedTarget {
		if c.Target == "" {
			return nil, fmt.Errorf("%s 需要指定 --target（可用 `devx targets` 查看）", act.ID())
		}
		target, err = a.Cfg.Find(c.Target)
		if err != nil {
			return nil, err
		}
		if act.TargetKind != "" && string(target.Kind) != act.TargetKind {
			return nil, fmt.Errorf("目标 %q 是 %s 类型，而 %s 需要 %s 类型",
				target.Name, target.Kind, act.ID(), act.TargetKind)
		}
	}

	payload := a.payload(act, req)

	if err := policy.Check(act, target, req, payload); err != nil {
		a.record(ctx, act, c, payload, args, 0, nil, fmt.Errorf("策略拒绝：%w", err))
		return nil, err
	}

	if c.DryRun {
		return &registry.Result{Text: fmt.Sprintf("[dry-run] %s target=%s\n%s", act.ID(), c.Target, payload)}, nil
	}

	if act.NeedTarget {
		conn, closeFn, err := a.Resolve(ctx, c.Target)
		if err != nil {
			a.record(ctx, act, c, payload, args, 0, nil, err)
			return nil, err
		}
		if closeFn != nil {
			defer closeFn()
		}
		req.Resolved = conn
	}

	start := time.Now()
	res, runErr := act.Run(ctx, req)
	dur := time.Since(start)

	a.record(ctx, act, c, payload, args, dur, res, runErr)
	if runErr != nil {
		return nil, runErr
	}
	return res, nil
}

func (a *App) payload(act *registry.Action, req *registry.Request) string {
	if fn, ok := a.payloads[act.ID()]; ok {
		return fn(req)
	}
	for _, k := range []string{"sql", "command", "cmd", "script", "job", "key"} {
		if v := req.Args.String(k); v != "" {
			return v
		}
		if v := req.Args.Strings(k); len(v) > 0 {
			return strings.Join(v, " ")
		}
	}
	return ""
}

func (a *App) record(ctx context.Context, act *registry.Action, c Call, payload string,
	args registry.Args, dur time.Duration, res *registry.Result, runErr error) {
	if a.Store == nil {
		return
	}
	secret := map[string]bool{}
	for _, p := range act.Params {
		if p.Secret {
			secret[p.Name] = true
		}
	}
	op := &record.Op{
		ID:       a.Store.Begin(),
		TS:       time.Now(),
		Module:   act.Module,
		Action:   act.Name,
		Target:   c.Target,
		Payload:  payload,
		Args:     record.Redact(args, secret),
		Status:   "ok",
		Duration: dur.Milliseconds(),
		Caller:   a.Caller,
		Skill:    c.Skill,
	}
	if runErr != nil {
		op.Status = "error"
		op.Err = runErr.Error()
	}
	var blob []byte
	if res != nil {
		op.Rows = int64(len(res.Rows))
		op.Affected = res.Affected
		blob = res.Blob
	}
	if err := a.Store.Finish(ctx, op, blob); err != nil && !errors.Is(err, context.Canceled) {
		_, _ = fmt.Fprintf(stderr, "警告：操作记录写入失败：%v\n", err)
	}
}
