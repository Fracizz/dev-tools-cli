// Package registry 是 dev-tools-cli 的核心：所有能力以「数据」形式注册在这里，
// CLI 子命令、MCP 工具表、describe --json 三个出口都由它派生，绝不手写两遍。
package registry

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// ParamType 参数类型，映射到 CLI flag 与 MCP JSON Schema。
type ParamType string

const (
	TString      ParamType = "string"
	TInt         ParamType = "int"
	TBool        ParamType = "bool"
	TStringSlice ParamType = "stringSlice"
)

// Param 单个参数的声明。
type Param struct {
	Name     string
	Type     ParamType
	Required bool
	Default  any
	Desc     string
	// Positional 为 true 时，该参数在 CLI 里作为位置参数而非 --flag。
	Positional bool
	// Secret 为 true 时，记录层会把值替换成 ***。
	Secret bool
}

// Action 一个可执行动词，例如 mysql.query。
type Action struct {
	Module string // 模块名，如 "mysql"
	Name   string // 动作名，如 "query"
	Desc   string // 一句话说明，会出现在 CLI help 与 MCP 工具描述里
	Params []Param

	// NeedTarget 表示该动作必须指定 --target（连接目标）。
	NeedTarget bool
	// TargetKind 限定目标类型，如 "mysql"；为空表示不限。
	TargetKind string

	// Write 表示会改数据，受 profile 的 readonly 约束，需要 --write。
	Write bool
	// MayWrite 表示是否写数据取决于内容（透传动词），由策略层按 payload 判定。
	MayWrite bool
	// Danger 表示破坏性操作，额外需要 --yes。
	Danger bool

	Run RunFunc
}

// RunFunc 动作实现。实现方只需读 req，返回 Result；
// 连接解析、策略校验、记录与渲染都由管道处理，模块不要自己打日志或退出进程。
type RunFunc func(ctx context.Context, req *Request) (*Result, error)

// ID 返回 "module.name"。
func (a *Action) ID() string { return a.Module + "." + a.Name }

// Request 传给动作的输入。
type Request struct {
	// Target 是 profile 名（已校验存在、类型匹配）。
	Target string
	// Resolved 是解析后的连接目标，模块按自己的类型断言取字段。
	Resolved any
	// Args 已按 Params 校验并填好默认值。
	Args Args
	// Write/Yes 透传用户意图，模块一般不用关心（策略层已拦）。
	Write bool
	Yes   bool
}

// Args 是类型安全的参数读取器。
type Args map[string]any

func (a Args) String(k string) string {
	if v, ok := a[k].(string); ok {
		return v
	}
	return ""
}

func (a Args) Int(k string) int {
	switch v := a[k].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}

func (a Args) Bool(k string) bool {
	v, _ := a[k].(bool)
	return v
}

func (a Args) Strings(k string) []string {
	switch v := a[k].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			out = append(out, fmt.Sprint(e))
		}
		return out
	}
	return nil
}

// Result 动作输出。表格类结果填 Columns/Rows，标量或结构化结果填 Text/Data。
type Result struct {
	Columns  []string `json:"columns,omitempty"`
	Rows     [][]any  `json:"rows,omitempty"`
	Text     string   `json:"text,omitempty"`
	Data     any      `json:"data,omitempty"`
	Affected int64    `json:"affected,omitempty"`
	// Blob 用于超大输出（构建日志等），渲染层会落盘并只在终端显示摘要。
	Blob []byte `json:"-"`
}

// Registry 保存所有已注册动作。
type Registry struct {
	mu      sync.RWMutex
	actions map[string]*Action
}

func New() *Registry { return &Registry{actions: map[string]*Action{}} }

// Register 注册动作，重复 ID 直接 panic（属于编码错误，应在启动期暴露）。
func (r *Registry) Register(a *Action) {
	if a.Run == nil {
		panic("registry: action " + a.ID() + " has nil Run")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.actions[a.ID()]; dup {
		panic("registry: duplicate action " + a.ID())
	}
	r.actions[a.ID()] = a
}

// Lookup 按 "module.name" 查找。
func (r *Registry) Lookup(id string) (*Action, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.actions[id]
	return a, ok
}

// All 返回全部动作，按 ID 排序，保证 CLI 与 MCP 输出稳定。
func (r *Registry) All() []*Action {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Action, 0, len(r.actions))
	for _, a := range r.actions {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}

// Modules 返回去重后的模块名列表。
func (r *Registry) Modules() []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range r.All() {
		if !seen[a.Module] {
			seen[a.Module] = true
			out = append(out, a.Module)
		}
	}
	sort.Strings(out)
	return out
}

// Validate 校验并归一化入参：检查必填、填默认值、剔除未声明的键。
func (a *Action) Validate(in Args) (Args, error) {
	out := Args{}
	declared := map[string]Param{}
	for _, p := range a.Params {
		declared[p.Name] = p
	}
	for k := range in {
		if _, ok := declared[k]; !ok {
			return nil, fmt.Errorf("未知参数 %q（%s 接受：%s）", k, a.ID(), strings.Join(a.paramNames(), ", "))
		}
	}
	for _, p := range a.Params {
		v, present := in[p.Name]
		if present && !isEmpty(v) {
			v, err := coerce(p, v)
			if err != nil {
				return nil, fmt.Errorf("参数 %q（%s）：%w", p.Name, a.ID(), err)
			}
			out[p.Name] = v
			continue
		}
		if p.Default != nil {
			out[p.Name] = p.Default
			continue
		}
		if p.Required {
			return nil, fmt.Errorf("缺少必填参数 %q（%s）", p.Name, a.ID())
		}
	}
	return out, nil
}

// coerce 把字符串形式的数字与布尔值转成声明的类型。YAML 编排里的模板渲染结果都是字符串，
// 不转的话 Int / Bool 会静默读成零值（例如 wait: "true" 变成不等待）。
func coerce(p Param, v any) (any, error) {
	s, ok := v.(string)
	if !ok {
		return v, nil
	}
	switch p.Type {
	case TInt:
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return nil, fmt.Errorf("应为整数，收到 %q", s)
		}
		return n, nil
	case TBool:
		b, err := strconv.ParseBool(strings.TrimSpace(s))
		if err != nil {
			return nil, fmt.Errorf("应为 true 或 false，收到 %q", s)
		}
		return b, nil
	}
	return v, nil
}

func (a *Action) paramNames() []string {
	out := make([]string, 0, len(a.Params))
	for _, p := range a.Params {
		out = append(out, p.Name)
	}
	return out
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case string:
		return t == ""
	case []string:
		return len(t) == 0
	case nil:
		return true
	}
	return false
}
