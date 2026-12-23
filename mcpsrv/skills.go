package mcpsrv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/skill"
)

// validToolName 是各家客户端都接受的工具名；一个非法名字会让客户端拒绝整张工具表。
var validToolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// skillTool 是一个以 MCP 工具形式暴露的 skill。
type skillTool struct {
	name string
	pack *skill.Pack
	// write / danger 表示编排里声明了写步骤或破坏性步骤。
	// YAML 里的 write: true 是作者的声明，不等于调用方同意，MCP 调用必须自己再确认一次。
	write, danger bool
}

// skillTools 把 skill 包转成工具，按名称排序；skipped 说明哪些没能暴露以及原因。
func skillTools(packs map[string]*skill.Pack, reg *registry.Registry) (tools []skillTool, skipped []string) {
	taken := map[string]bool{}
	for _, a := range reg.All() {
		taken[toolName(a.ID())] = true
	}
	for _, p := range packs {
		t := skillTool{name: "skill_" + p.Name, pack: p}
		for _, s := range p.Steps {
			act, ok := reg.Lookup(s.Use)
			t.write = t.write || s.Write
			t.danger = t.danger || s.Yes || (ok && act.Danger)
		}
		_, hasWrite := p.Params["write"]
		_, hasYes := p.Params["yes"]
		switch {
		case !validToolName.MatchString(t.name):
			skipped = append(skipped, fmt.Sprintf("skill %q：名称只能含字母、数字、下划线和连字符，且不超过 58 个字符", p.Name))
		case taken[t.name]:
			skipped = append(skipped, fmt.Sprintf("skill %q：工具名 %s 已被占用", p.Name, t.name))
		case hasWrite || hasYes:
			skipped = append(skipped, fmt.Sprintf("skill %q：参数名 write / yes 是保留字，请改名", p.Name))
		default:
			tools = append(tools, t)
		}
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].name < tools[j].name })
	sort.Strings(skipped)
	return tools, skipped
}

// schema 生成 tools/list 里的一项。
func (t skillTool) schema() map[string]any {
	props := map[string]any{}
	required := []string{}
	for name, p := range t.pack.Params {
		prop := map[string]any{"type": jsonType(p.Type), "description": p.Desc}
		if p.Default != "" {
			// 默认值在 YAML 里统一是字符串，写进说明而不是 default，避免与声明类型不符。
			prop["description"] = fmt.Sprintf("%s（默认 %s）", p.Desc, p.Default)
		} else if p.Required {
			required = append(required, name)
		}
		props[name] = prop
	}
	sort.Strings(required)
	desc := t.pack.Description
	if t.write {
		desc += "（含写操作）"
		props["write"] = map[string]any{"type": "boolean", "default": false,
			"description": "确认执行其中的写操作；目标还需配置 allow_write: true"}
	}
	if t.danger {
		desc += "（含破坏性操作，需二次确认）"
		props["yes"] = map[string]any{"type": "boolean", "default": false,
			"description": "确认执行其中的破坏性操作；目标还需配置 allow_danger: true"}
	}
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	return map[string]any{"name": t.name, "description": desc, "inputSchema": schema}
}

func jsonType(t string) string {
	switch t {
	case "int", "integer":
		return "integer"
	case "bool", "boolean":
		return "boolean"
	}
	return "string"
}

// call 校验参数与写确认后运行 skill。确认不通过时一步都不执行，避免做到一半才停。
func (t skillTool) call(ctx context.Context, a *app.App, raw json.RawMessage) (*registry.Result, error) {
	var in struct {
		Arguments map[string]any `json:"arguments"`
	}
	// 保留数字原文：雪花 ID 之类的长整数转成 float64 会丢精度。
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("参数解析失败：%w", err)
	}
	write, yes := truthy(in.Arguments["write"]), truthy(in.Arguments["yes"])
	args := map[string]string{}
	for k, v := range in.Arguments {
		if (k == "write" && t.write) || (k == "yes" && t.danger) || v == nil {
			continue
		}
		switch v.(type) {
		case string, bool, json.Number:
			args[k] = fmt.Sprint(v)
		default:
			return nil, fmt.Errorf("参数 %q 只接受字符串、数字或布尔值", k)
		}
	}
	params, err := t.pack.Validate(args)
	if err != nil {
		return nil, err
	}
	if t.write && !write {
		return nil, errors.New("这个 skill 含写操作：确认执行请传 write=true")
	}
	if t.danger && !yes {
		return nil, errors.New("这个 skill 含破坏性操作：确认无误请传 yes=true")
	}
	return t.pack.Run(ctx, a, params)
}
