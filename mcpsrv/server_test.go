package mcpsrv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/record"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/skill"
)

// harness 是一个只有假动作的 MCP 服务，calls 记录真正执行过的动作。
type harness struct {
	srv     *Server
	store   *record.Store
	skipped []string
	calls   []string
}

func newHarness(t *testing.T, yamls ...string) *harness {
	t.Helper()
	h := &harness{}
	st, err := record.Open(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h.store = st
	reg := registry.New()
	add := func(name string, write, danger bool) {
		reg.Register(&registry.Action{
			Module: "demo", Name: name, Desc: name, Write: write, Danger: danger,
			NeedTarget: true, Params: []registry.Param{{Name: "key", Type: registry.TString}},
			Run: func(_ context.Context, req *registry.Request) (*registry.Result, error) {
				h.calls = append(h.calls, name+":"+req.Args.String("key"))
				if req.Args.String("key") == "boom" {
					return nil, errors.New("步骤出错")
				}
				return &registry.Result{Text: "ok " + req.Args.String("key")}, nil
			},
		})
	}
	add("read", false, false)
	add("write", true, false)
	add("drop", true, true)
	cfg := &profile.Config{Targets: []profile.Target{
		{Name: "ro", Kind: profile.KindRedis},
		{Name: "rw", Kind: profile.KindRedis, AllowWrite: true, AllowDanger: true},
	}}
	a := app.New(reg, cfg, st, "mcp")
	a.SetResolver(profile.KindRedis, func(context.Context, *profile.Target, *profile.Config) (any, func(), error) {
		return nil, nil, nil
	})
	packs := map[string]*skill.Pack{}
	for _, y := range yamls {
		p, err := skill.Parse([]byte(y), "test.yaml")
		if err != nil {
			t.Fatal(err)
		}
		packs[p.Name] = p
	}
	h.srv, h.skipped = New(a, "test", packs)
	return h
}

// rpc 走完整的 stdio 协议发一个请求，返回 result。
func (h *harness) rpc(t *testing.T, method, params string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	in := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`+"\n", method, params)
	if err := h.srv.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Result map[string]any `json:"result"`
		Error  *rpcError      `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是 JSON：%v\n%s", err, out.String())
	}
	if resp.Error != nil {
		t.Fatalf("协议错误：%+v", resp.Error)
	}
	return resp.Result
}

func (h *harness) call(t *testing.T, name, args string) (text string, isError bool) {
	t.Helper()
	res := h.rpc(t, "tools/call", fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args))
	text = res["content"].([]any)[0].(map[string]any)["text"].(string)
	isError, _ = res["isError"].(bool)
	return text, isError
}

func (h *harness) tools(t *testing.T) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, v := range h.rpc(t, "tools/list", `{}`)["tools"].([]any) {
		m := v.(map[string]any)
		out[m["name"].(string)] = m
	}
	return out
}

const diagnose = `
name: diagnose-release
description: 诊断发布失败
params:
  env: { type: string, default: ro, desc: 环境 }
  record_id: { type: int, required: true, desc: 任务编号 }
steps:
  - { id: first, use: demo.read, target: "{{.env}}", with: { key: "{{.record_id}}" } }
output: "任务 {{.record_id}}：{{.first.text}}"
`

const mixed = `
name: fix
description: 修复
steps:
  - { id: a, use: demo.read, target: rw, with: { key: a } }
  - { id: b, use: demo.write, target: rw, write: true, with: { key: b } }
`

func TestSkillListedAsTool(t *testing.T) {
	h := newHarness(t, diagnose)
	tools := h.tools(t)
	if len(tools) != 4 || h.srv.ToolCount() != 4 {
		t.Fatalf("应有 3 个原子工具和 1 个 skill，实际 %d / %d", len(tools), h.srv.ToolCount())
	}
	tool := tools["skill_diagnose-release"]
	if tool == nil {
		t.Fatal("skill 没有出现在工具表里")
	}
	schema := tool["inputSchema"].(map[string]any)
	props := schema["properties"].(map[string]any)
	if fmt.Sprint(schema["required"]) != "[record_id]" {
		t.Errorf("有默认值的参数不应必填：%v", schema["required"])
	}
	if props["record_id"].(map[string]any)["type"] != "integer" {
		t.Errorf("参数类型不对：%v", props["record_id"])
	}
	if props["write"] != nil || props["yes"] != nil {
		t.Error("只读 skill 不应出现 write / yes 参数")
	}
}

func TestSkillCallKeepsLongIntegerAndIsRecorded(t *testing.T) {
	h := newHarness(t, diagnose)
	const id = "1934567890123456789"
	text, isError := h.call(t, "skill_diagnose-release", `{"record_id":`+id+`}`)
	if isError || !strings.Contains(text, "任务 "+id+"：ok "+id) {
		t.Fatalf("结果不对（长整数不能丢精度）：%s", text)
	}
	ops, err := h.store.Search(context.Background(), record.Filter{Limit: 5})
	if err != nil || len(ops) != 1 {
		t.Fatalf("应留下一条记录，实际 %d，%v", len(ops), err)
	}
	if ops[0].Caller != "mcp" || ops[0].Skill != "diagnose-release" {
		t.Errorf("记录没有标明来源：%+v", ops[0])
	}
}

func TestSkillArgumentErrorsAreToolErrors(t *testing.T) {
	h := newHarness(t, diagnose)
	for args, want := range map[string]string{
		`{}`:                             "缺少必填参数",
		`{"record_id":1,"other":1}`:      "不接受参数",
		`{"record_id":[1]}`:              "只接受字符串、数字或布尔值",
		`{"record_id":1,"write":true}`:   "不接受参数",
		`{"record_id":1,"env":"nobody"}`: "未找到目标",
		`{"record_id":"boom"}`:           "步骤出错",
	} {
		if text, isError := h.call(t, "skill_diagnose-release", args); !isError || !strings.Contains(text, want) {
			t.Errorf("%s 应提示 %q，实际 %s", args, want, text)
		}
	}
}

func TestWriteSkillNeedsCallerConfirmation(t *testing.T) {
	h := newHarness(t, mixed)
	props := h.tools(t)["skill_fix"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	if props["write"] == nil || props["yes"] != nil {
		t.Errorf("写 skill 应只多出 write 参数：%v", props)
	}
	if text, isError := h.call(t, "skill_fix", `{}`); !isError || !strings.Contains(text, "write=true") {
		t.Errorf("未确认时应拒绝：%s", text)
	}
	if len(h.calls) != 0 {
		t.Errorf("拒绝时不能执行任何步骤，实际执行了 %v", h.calls)
	}
	if text, isError := h.call(t, "skill_fix", `{"write":true}`); isError {
		t.Errorf("确认后应执行：%s", text)
	}
	if fmt.Sprint(h.calls) != "[read:a write:b]" {
		t.Errorf("执行步骤不对：%v", h.calls)
	}
}

func TestDangerSkillNeedsBothConfirmations(t *testing.T) {
	h := newHarness(t, `
name: purge
steps: [{ id: a, use: demo.drop, target: rw, write: true, yes: true, with: { key: a } }]
`)
	if text, isError := h.call(t, "skill_purge", `{"write":true}`); !isError || !strings.Contains(text, "yes=true") {
		t.Errorf("应要求 yes：%s", text)
	}
	if text, isError := h.call(t, "skill_purge", `{"write":true,"yes":true}`); isError {
		t.Errorf("两项都确认后应执行：%s", text)
	}
}

func TestConfirmationCannotBypassReadOnlyTarget(t *testing.T) {
	h := newHarness(t, `
name: fix-ro
steps: [{ id: a, use: demo.write, target: ro, write: true, with: { key: a } }]
`)
	if text, isError := h.call(t, "skill_fix-ro", `{"write":true}`); !isError || !strings.Contains(text, "allow_write") {
		t.Errorf("只读目标仍应拒绝：%s", text)
	}
	if len(h.calls) != 0 {
		t.Errorf("不应执行：%v", h.calls)
	}
}

func TestUnexposableSkillsAreSkippedWithReason(t *testing.T) {
	step := "\nsteps: [{ id: a, use: demo.read, target: ro }]\n"
	h := newHarness(t, diagnose, "name: 中文名"+step, "name: "+strings.Repeat("x", 59)+step,
		"name: reserved\nparams: { write: { type: string } }"+step)
	if len(h.skipped) != 3 {
		t.Fatalf("应跳过 3 个，实际 %v", h.skipped)
	}
	for name := range h.tools(t) {
		if !validToolName.MatchString(name) {
			t.Errorf("工具名不合法：%s", name)
		}
	}
	if h.srv.ToolCount() != 4 {
		t.Errorf("合法的 skill 不应受影响，共 %d 个工具", h.srv.ToolCount())
	}
}

func TestInitializeMentionsNewVersion(t *testing.T) {
	h := newHarness(t)
	text := func() string {
		res, rerr := h.srv.dispatch(context.Background(), &request{Method: "initialize"})
		if rerr != nil {
			t.Fatal(rerr.Message)
		}
		return res.(map[string]any)["instructions"].(string)
	}
	if strings.Contains(text(), "devx update") {
		t.Error("没有新版本时不应提示升级")
	}
	h.srv.NewVersion = "1.2.0"
	if got := text(); !strings.Contains(got, "1.2.0") || !strings.Contains(got, "devx update") {
		t.Errorf("应提示升级：%s", got)
	}
}
