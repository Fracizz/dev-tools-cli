package redis

import (
	"reflect"
	"testing"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

func TestTTLText(t *testing.T) {
	cases := map[int64]string{-1: "永不过期", -2: "键不存在", 0: "0 秒", 60: "60 秒"}
	for in, want := range cases {
		if got := ttlText(in); got != want {
			t.Errorf("ttlText(%d)=%q，期望 %q", in, got, want)
		}
	}
}

func TestParseInfo(t *testing.T) {
	text := "# Server\r\nredis_version:7.2.4\r\nredis_mode:standalone\r\n\r\n# Clients\r\nconnected_clients:3\r\nbad line\r\nconfig_file:C:\\a:b\r\n"
	got := parseInfo(text)
	want := [][]any{
		{"redis_version", "7.2.4"},
		{"redis_mode", "standalone"},
		{"connected_clients", "3"},
		{"config_file", "C:\\a:b"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseInfo=%v，期望 %v", got, want)
	}
	if rows := parseInfo(""); len(rows) != 0 {
		t.Fatalf("空输入应无行，得到 %v", rows)
	}
}

func TestReplyToResult(t *testing.T) {
	// 标量
	if r := replyToResult(int64(3)); r.Text != "3" {
		t.Errorf("整数应转 Text，得到 %+v", r)
	}
	if r := replyToResult("PONG"); r.Text != "PONG" {
		t.Errorf("字符串应转 Text，得到 %+v", r)
	}
	if r := replyToResult(nil); r.Text != nilText {
		t.Errorf("nil 应为 %s，得到 %+v", nilText, r)
	}
	// 数组 → 单列 Rows
	r := replyToResult([]any{"a", int64(2), nil})
	if !reflect.DeepEqual(r.Columns, []string{"值"}) || len(r.Rows) != 3 {
		t.Fatalf("数组应转单列 Rows，得到 %+v", r)
	}
	if r.Rows[1][0] != "2" || r.Rows[2][0] != nilText {
		t.Errorf("数组元素格式化错误：%v", r.Rows)
	}
	if r := replyToResult([]any{}); r.Text == "" || len(r.Rows) != 0 {
		t.Errorf("空数组应给出提示文本，得到 %+v", r)
	}
	// map → Data（键转字符串，递归）
	m := replyToResult(map[any]any{"name": "x", "tags": []any{"a"}, "sub": map[any]any{1: "y"}})
	d, ok := m.Data.(map[string]any)
	if !ok {
		t.Fatalf("map 应转 Data，得到 %+v", m)
	}
	if d["name"] != "x" {
		t.Errorf("Data[name]=%v", d["name"])
	}
	sub, ok := d["sub"].(map[string]any)
	if !ok || sub["1"] != "y" {
		t.Errorf("嵌套 map 键应转字符串：%v", d["sub"])
	}
}

func TestToAny(t *testing.T) {
	got := toAny([]string{"GET", "k"})
	if len(got) != 2 || got[0] != "GET" || got[1] != "k" {
		t.Fatalf("toAny=%v", got)
	}
}

// newTestApp 注册模块并返回 App，不需要真实 Redis。
func newTestApp() (*app.App, *registry.Registry) {
	reg := registry.New()
	a := app.New(reg, &profile.Config{}, nil, "test")
	Register(a, reg)
	return a, reg
}

func TestRegisterActions(t *testing.T) {
	_, reg := newTestApp()
	want := []string{"redis.cmd", "redis.dbsize", "redis.del", "redis.get", "redis.info", "redis.keys", "redis.set", "redis.ttl"}
	var got []string
	for _, act := range reg.All() {
		got = append(got, act.ID())
		if !act.NeedTarget || act.TargetKind != "redis" || act.Module != "redis" {
			t.Errorf("%s 的 NeedTarget/TargetKind/Module 不对", act.ID())
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("已注册动作 %v，期望 %v", got, want)
	}
	set, _ := reg.Lookup("redis.set")
	if !set.Write || set.Danger {
		t.Errorf("redis.set 应为 Write 且非 Danger")
	}
	del, _ := reg.Lookup("redis.del")
	if !del.Write || !del.Danger {
		t.Errorf("redis.del 应为 Write 且 Danger")
	}
}

// payloadOf 通过 policy 之外的路径取 payload：借助 dry-run 的输出。
func TestPayloadsViaDryRun(t *testing.T) {
	cfg := &profile.Config{Targets: []profile.Target{{Name: "r", Kind: profile.KindRedis, Host: "h", Port: 6379}}}
	reg := registry.New()
	a := app.New(reg, cfg, nil, "test")
	Register(a, reg)

	cases := []struct {
		id   string
		args registry.Args
		want string
	}{
		{"redis.cmd", registry.Args{"args": []string{"HGETALL", "user:1"}}, "HGETALL user:1"},
		{"redis.del", registry.Args{"keys": []string{"a", "b"}}, "DEL a b"},
		{"redis.set", registry.Args{"key": "k", "value": "v"}, "SET k"},
		{"redis.get", registry.Args{"key": "k"}, "GET k"},
		{"redis.ttl", registry.Args{"key": "k"}, "TTL k"},
		{"redis.keys", registry.Args{}, "SCAN *"},
		{"redis.info", registry.Args{"section": "memory"}, "INFO memory"},
		{"redis.info", registry.Args{}, "INFO"},
		{"redis.dbsize", registry.Args{}, "DBSIZE"},
	}
	for _, c := range cases {
		res, err := a.Execute(t.Context(), app.Call{ActionID: c.id, Target: "r", Args: c.args, Write: true, Yes: true, DryRun: true})
		if err != nil {
			// del 需要 allow_danger；dry-run 之前策略已拦，属预期
			if c.id == "redis.del" || c.id == "redis.set" {
				continue
			}
			t.Errorf("%s：%v", c.id, err)
			continue
		}
		wantText := "[dry-run] " + c.id + " target=r\n" + c.want
		if res.Text != wantText {
			t.Errorf("%s payload=%q，期望 %q", c.id, res.Text, wantText)
		}
	}
}

// TestDangerGate 验证 FLUSHALL 经 payload 被内置黑名单拦截（目标未开 allow_danger）。
func TestDangerGate(t *testing.T) {
	cfg := &profile.Config{Targets: []profile.Target{{Name: "r", Kind: profile.KindRedis, Host: "h", Port: 6379}}}
	reg := registry.New()
	a := app.New(reg, cfg, nil, "test")
	Register(a, reg)

	_, err := a.Execute(t.Context(), app.Call{ActionID: "redis.cmd", Target: "r",
		Args: registry.Args{"args": []string{"FLUSHALL"}}, DryRun: true})
	if err == nil {
		t.Fatal("FLUSHALL 应被策略层拦截")
	}

	// FLUSHALL 同时是写命令：策略层按 payload 判定，所以还要过写闸门
	cfg.Targets[0].AllowDanger = true
	if _, err := a.Execute(t.Context(), app.Call{ActionID: "redis.cmd", Target: "r",
		Args: registry.Args{"args": []string{"FLUSHALL"}}, Yes: true, DryRun: true}); err == nil {
		t.Fatal("redis.cmd 透传写命令时，缺少 --write 应被拦截")
	}

	// 开齐 allow_write + allow_danger + --write + --yes 后放行
	cfg.Targets[0].AllowWrite = true
	if _, err := a.Execute(t.Context(), app.Call{ActionID: "redis.cmd", Target: "r",
		Args: registry.Args{"args": []string{"FLUSHALL"}}, Write: true, Yes: true, DryRun: true}); err != nil {
		t.Fatalf("四个条件齐备后应放行：%v", err)
	}

	// 带参数的 FLUSHALL ASYNC 同样要被黑名单命中（锚点不能用 $）
	cfg.Targets[0].AllowDanger = false
	if _, err := a.Execute(t.Context(), app.Call{ActionID: "redis.cmd", Target: "r",
		Args: registry.Args{"args": []string{"FLUSHALL", "ASYNC"}}, Write: true, Yes: true, DryRun: true}); err == nil {
		t.Fatal("FLUSHALL ASYNC 也应被内置黑名单拦住")
	}
	cfg.Targets[0].AllowDanger = true

	// redis.del 本身是 Danger 动作
	cfg.Targets[0].AllowDanger = false
	_, err = a.Execute(t.Context(), app.Call{ActionID: "redis.del", Target: "r",
		Args: registry.Args{"keys": []string{"a"}}, Write: true, Yes: true, DryRun: true})
	if err == nil {
		t.Fatal("redis.del 在未开 allow_danger 时应被拦截")
	}
}

func TestClientOfWrongType(t *testing.T) {
	if _, err := clientOf(&registry.Request{Target: "r", Resolved: "oops"}); err == nil {
		t.Fatal("类型不对应报错")
	}
}
