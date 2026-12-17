// Package redis 实现 Redis 模块：连接解析（含 SSH 跳板）与 redis.* 系列动作。
package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

const moduleName = "redis"

// Dialer 由 ssh 模块的连接对象实现，用于经跳板机建立 TCP 连接。
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// Register 把 Redis 模块的动词注册进 registry，并登记 kind=redis 的连接解析器。
func Register(a *app.App, r *registry.Registry) {
	a.SetResolver(profile.KindRedis, func(ctx context.Context, t *profile.Target, cfg *profile.Config) (any, func(), error) {
		return resolve(ctx, a, t)
	})

	reg := func(act *registry.Action, payload app.PayloadFn) {
		act.Module = moduleName
		act.NeedTarget = true
		act.TargetKind = string(profile.KindRedis)
		r.Register(act)
		a.SetPayload(act.ID(), payload)
	}

	reg(&registry.Action{
		Name: "cmd", Desc: "透传任意 Redis 命令；非只读命令需要 write，危险命令受黑名单约束", MayWrite: true,
		Params: []registry.Param{
			{Name: "args", Type: registry.TStringSlice, Required: true, Desc: "命令及参数，如 HGETALL user:1"},
		},
		Run: runCmd,
	}, func(req *registry.Request) string { return joinPayload(req.Args.Strings("args")) })

	reg(&registry.Action{
		Name: "get", Desc: "读取字符串键（顺带返回类型与 TTL）",
		Params: []registry.Param{
			{Name: "key", Type: registry.TString, Required: true, Positional: true, Desc: "键名"},
		},
		Run: runGet,
	}, func(req *registry.Request) string { return "GET " + req.Args.String("key") })

	reg(&registry.Action{
		Name: "set", Desc: "写入字符串键，可带过期时间与 NX",
		Params: []registry.Param{
			{Name: "key", Type: registry.TString, Required: true, Positional: true, Desc: "键名"},
			{Name: "value", Type: registry.TString, Required: true, Positional: true, Desc: "值"},
			{Name: "ttl", Type: registry.TString, Desc: "过期时间，如 60s、10m；留空表示不过期"},
			{Name: "nx", Type: registry.TBool, Desc: "仅当键不存在时才写入"},
		},
		Write: true,
		Run:   runSet,
	}, func(req *registry.Request) string { return "SET " + req.Args.String("key") })

	reg(&registry.Action{
		Name: "del", Desc: "删除一个或多个键",
		Params: []registry.Param{
			{Name: "keys", Type: registry.TStringSlice, Required: true, Desc: "要删除的键"},
		},
		Write: true, Danger: true,
		Run: runDel,
	}, func(req *registry.Request) string { return "DEL " + joinPayload(req.Args.Strings("keys")) })

	reg(&registry.Action{
		Name: "keys", Desc: "用 SCAN 迭代列出匹配的键（不使用会阻塞的 KEYS），附带类型与 TTL",
		Params: []registry.Param{
			{Name: "pattern", Type: registry.TString, Default: "*", Desc: "glob 匹配模式"},
			{Name: "limit", Type: registry.TInt, Default: 200, Desc: "最多返回的键数"},
		},
		Run: runKeys,
	}, func(req *registry.Request) string { return "SCAN " + req.Args.String("pattern") })

	reg(&registry.Action{
		Name: "ttl", Desc: "查看键的剩余存活时间",
		Params: []registry.Param{
			{Name: "key", Type: registry.TString, Required: true, Positional: true, Desc: "键名"},
		},
		Run: runTTL,
	}, func(req *registry.Request) string { return "TTL " + req.Args.String("key") })

	reg(&registry.Action{
		Name: "info", Desc: "查看服务器信息（INFO），解析成 键/值 表格",
		Params: []registry.Param{
			{Name: "section", Type: registry.TString, Desc: "只看某一段，如 memory、clients、replication"},
		},
		Run: runInfo,
	}, func(req *registry.Request) string {
		return strings.TrimSpace("INFO " + req.Args.String("section"))
	})

	reg(&registry.Action{
		Name: "dbsize", Desc: "当前库的键数量",
		Run: runDBSize,
	}, func(req *registry.Request) string { return "DBSIZE" })
}

// resolve 构造并验活 Redis 客户端；target 配了 tunnel 时经 SSH 跳板拨号。
func resolve(ctx context.Context, a *app.App, t *profile.Target) (any, func(), error) {
	pass, err := profile.Secret(t.Pass)
	if err != nil {
		return nil, nil, fmt.Errorf("目标 %q 的密码解析失败：%w", t.Name, err)
	}

	opts := &goredis.Options{
		Addr:        t.Addr(),
		Username:    t.User,
		Password:    pass,
		DB:          t.DB,
		DialTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second,
		PoolSize:    4,
	}
	if t.TLS {
		opts.TLSConfig = &tls.Config{ServerName: t.Host, MinVersion: tls.VersionTLS12}
	}

	var closeTunnel func()
	if t.Tunnel != "" {
		conn, closeFn, err := a.Resolve(ctx, t.Tunnel)
		if err != nil {
			return nil, nil, fmt.Errorf("目标 %q 的跳板 %q 连接失败：%w", t.Name, t.Tunnel, err)
		}
		d, ok := conn.(Dialer)
		if !ok {
			if closeFn != nil {
				closeFn()
			}
			return nil, nil, fmt.Errorf("目标 %q 的跳板 %q 不是 SSH 目标（连接对象 %T 不支持拨号）", t.Name, t.Tunnel, conn)
		}
		opts.Dialer = d.DialContext
		closeTunnel = closeFn
	}

	client := goredis.NewClient(opts)
	closeAll := func() {
		_ = client.Close()
		if closeTunnel != nil {
			closeTunnel()
		}
	}
	if err := client.Ping(ctx).Err(); err != nil {
		closeAll()
		return nil, nil, fmt.Errorf("连接 Redis 目标 %q（%s）失败：%w", t.Name, t.Addr(), err)
	}
	return client, closeAll, nil
}

// clientOf 从 Request 里取出 resolver 构造的客户端。
func clientOf(req *registry.Request) (*goredis.Client, error) {
	c, ok := req.Resolved.(*goredis.Client)
	if !ok || c == nil {
		return nil, fmt.Errorf("目标 %q 的连接对象类型不对（%T），应为 Redis 客户端", req.Target, req.Resolved)
	}
	return c, nil
}

func runCmd(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	args := req.Args.Strings("args")
	if len(args) == 0 {
		return nil, errors.New("redis.cmd 需要至少一个命令参数")
	}
	v, err := c.Do(ctx, toAny(args)...).Result()
	if errors.Is(err, goredis.Nil) {
		return &registry.Result{Text: nilText}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("执行 %s 失败：%w", strings.ToUpper(args[0]), err)
	}
	return replyToResult(v), nil
}

func runGet(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	key := req.Args.String("key")
	pipe := c.Pipeline()
	getCmd := pipe.Get(ctx, key)
	typeCmd := pipe.Type(ctx, key)
	ttlCmd := pipe.Do(ctx, "TTL", key)
	_, _ = pipe.Exec(ctx) // 各命令的错误逐个检查，避免 redis.Nil 掩盖真正的错误

	if err := typeCmd.Err(); err != nil {
		return nil, fmt.Errorf("读取键 %q 类型失败：%w", key, err)
	}
	ttl, err := ttlCmd.Int64()
	if err != nil {
		return nil, fmt.Errorf("读取键 %q 的 TTL 失败：%w", key, err)
	}
	data := map[string]any{"type": typeCmd.Val(), "ttl": ttlText(ttl), "ttl_seconds": ttl}

	val, err := getCmd.Result()
	switch {
	case errors.Is(err, goredis.Nil):
		return &registry.Result{Text: nilText, Data: data}, nil
	case err != nil:
		// 非字符串类型会得到 WRONGTYPE，这里给出更友好的提示
		if typeCmd.Val() != "string" && typeCmd.Val() != "none" {
			return nil, fmt.Errorf("键 %q 是 %s 类型，GET 只能读字符串；请用 redis.cmd 选择对应命令：%w", key, typeCmd.Val(), err)
		}
		return nil, fmt.Errorf("GET %q 失败：%w", key, err)
	}
	return &registry.Result{Text: val, Data: data}, nil
}

func runSet(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	key, value := req.Args.String("key"), req.Args.String("value")
	var ttl time.Duration
	if s := req.Args.String("ttl"); s != "" {
		ttl, err = time.ParseDuration(s)
		if err != nil {
			return nil, fmt.Errorf("ttl %q 格式不对（示例：60s、10m、2h）：%w", s, err)
		}
		if ttl <= 0 {
			return nil, fmt.Errorf("ttl %q 必须大于 0", s)
		}
	}
	if req.Args.Bool("nx") {
		ok, err := c.SetNX(ctx, key, value, ttl).Result()
		if err != nil {
			return nil, fmt.Errorf("SET %q NX 失败：%w", key, err)
		}
		if !ok {
			return &registry.Result{Text: "未写入：键已存在（NX）"}, nil
		}
		return &registry.Result{Text: "OK", Affected: 1}, nil
	}
	if err := c.Set(ctx, key, value, ttl).Err(); err != nil {
		return nil, fmt.Errorf("SET %q 失败：%w", key, err)
	}
	return &registry.Result{Text: "OK", Affected: 1}, nil
}

func runDel(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	keys := req.Args.Strings("keys")
	n, err := c.Del(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("DEL 失败：%w", err)
	}
	return &registry.Result{Text: fmt.Sprintf("已删除 %d 个键", n), Affected: n}, nil
}

// scanBatch 是 SCAN 每轮向服务端提示的 COUNT。
const scanBatch = 100

func runKeys(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	pattern := req.Args.String("pattern")
	if pattern == "" {
		pattern = "*"
	}
	limit := req.Args.Int("limit")
	if limit <= 0 {
		limit = 200
	}

	keys, more, err := scanKeys(ctx, c, pattern, limit)
	if err != nil {
		return nil, err
	}

	res := &registry.Result{Columns: []string{"键", "类型", "TTL"}}
	// 分批用 pipeline 取类型与 TTL，避免一次塞太多命令
	const chunk = 500
	for i := 0; i < len(keys); i += chunk {
		part := keys[i:min(i+chunk, len(keys))]
		pipe := c.Pipeline()
		types := make([]*goredis.StatusCmd, len(part))
		ttls := make([]*goredis.Cmd, len(part))
		for j, k := range part {
			types[j] = pipe.Type(ctx, k)
			ttls[j] = pipe.Do(ctx, "TTL", k)
		}
		_, _ = pipe.Exec(ctx)
		for j, k := range part {
			typ, terr := types[j].Result()
			if terr != nil {
				typ = "?"
			}
			ttl := "?"
			if n, lerr := ttls[j].Int64(); lerr == nil {
				ttl = ttlText(n)
			}
			res.Rows = append(res.Rows, []any{k, typ, ttl})
		}
	}
	if len(keys) == 0 {
		res.Text = "没有匹配的键"
	} else if more {
		res.Text = fmt.Sprintf("已达到 limit=%d，可能还有更多键（调大 --limit 或收窄 --pattern）", limit)
	}
	return res, nil
}

// scanKeys 用 SCAN 迭代收集匹配的键（去重），收满 limit 个即停；
// more 表示因 limit 提前停止、游标尚未走完。
func scanKeys(ctx context.Context, c *goredis.Client, pattern string, limit int) (keys []string, more bool, err error) {
	seen := map[string]struct{}{}
	var cursor uint64
	for {
		batch, next, serr := c.Scan(ctx, cursor, pattern, scanBatch).Result()
		if serr != nil {
			return nil, false, fmt.Errorf("SCAN %q 失败：%w", pattern, serr)
		}
		for _, k := range batch {
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			keys = append(keys, k)
			if len(keys) >= limit {
				// 恰好收满且游标已走完时，不算「可能还有更多」
				return keys, next != 0 || k != batch[len(batch)-1], nil
			}
		}
		cursor = next
		if cursor == 0 {
			return keys, false, nil
		}
	}
}

func runTTL(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	key := req.Args.String("key")
	n, err := c.Do(ctx, "TTL", key).Int64()
	if err != nil {
		return nil, fmt.Errorf("TTL %q 失败：%w", key, err)
	}
	return &registry.Result{Text: ttlText(n), Data: map[string]any{"seconds": n}}, nil
}

func runInfo(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	var sections []string
	if s := req.Args.String("section"); s != "" {
		sections = append(sections, s)
	}
	text, err := c.Info(ctx, sections...).Result()
	if err != nil {
		return nil, fmt.Errorf("INFO 失败：%w", err)
	}
	return &registry.Result{Columns: []string{"键", "值"}, Rows: parseInfo(text)}, nil
}

func runDBSize(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	n, err := c.DBSize(ctx).Result()
	if err != nil {
		return nil, fmt.Errorf("DBSIZE 失败：%w", err)
	}
	return &registry.Result{Text: strconv.FormatInt(n, 10), Data: map[string]any{"dbsize": n}}, nil
}
