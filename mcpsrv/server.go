// Package mcpsrv 把 registry 直接映射成 MCP 工具表，通过 stdio 提供服务。
// 为了保持「单二进制、零运行时依赖」，这里手写最小 JSON-RPC 实现，不引入 SDK。
package mcpsrv

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/render"
	"github.com/Fracizz/dev-tools-cli/internal/skill"
)

// protocolVersion 是本服务声明支持的 MCP 协议版本。
const protocolVersion = "2025-06-18"

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Server 是一个 MCP stdio 服务。
type Server struct {
	app     *app.App
	version string
	skills  []skillTool

	// NewVersion 非空时，在 initialize 的说明里请 agent 提醒用户升级。
	NewVersion string
}

// New 构造服务。packs 里的 skill 以 skill_<名称> 的形式与原子动词一起暴露；
// 无法暴露的 skill 会被跳过，原因见返回的 skipped，由调用方提示用户。
func New(a *app.App, version string, packs map[string]*skill.Pack) (s *Server, skipped []string) {
	s = &Server{app: a, version: version}
	s.skills, skipped = skillTools(packs, a.Reg)
	return s, skipped
}

// ToolCount 返回暴露的工具总数。
func (s *Server) ToolCount() int { return len(s.app.Reg.All()) + len(s.skills) }

// Serve 读 stdin 的 JSON-RPC 请求，写 stdout 的响应，直到 EOF 或 ctx 取消。
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(out)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req request
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(response{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "JSON 解析失败：" + err.Error()}})
			continue
		}
		// 通知（没有 id）不需要回包。
		if len(req.ID) == 0 {
			continue
		}
		res, rerr := s.dispatch(ctx, &req)
		resp := response{JSONRPC: "2.0", ID: req.ID}
		if rerr != nil {
			resp.Error = rerr
		} else {
			resp.Result = res
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return sc.Err()
}

func (s *Server) dispatch(ctx context.Context, req *request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		instructions := "运维工具箱：SSH / MySQL / Redis / Jenkins / GitLab。所有调用默认只读，" +
			"写操作需要参数 write=true 且目标开启 allow_write；每次调用都会记入本地审计库。" +
			"skill_ 开头的工具是编排好的业务任务，有合适的就优先用它，不必自己逐步拼装。"
		if s.NewVersion != "" {
			instructions += fmt.Sprintf("devx 有新版本 %s（当前 %s），请告诉用户可运行 devx update 升级。", s.NewVersion, s.version)
		}
		return map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "dev-tools-cli", "version": s.version},
			"instructions":    instructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": s.tools()}, nil
	case "tools/call":
		return s.call(ctx, req.Params)
	default:
		return nil, &rpcError{Code: -32601, Message: "不支持的方法：" + req.Method}
	}
}

// toolName 把 "db.query" 转成 MCP 允许的 "db_query"。
func toolName(id string) string { return strings.ReplaceAll(id, ".", "_") }

func (s *Server) tools() []map[string]any {
	var out []map[string]any
	for _, act := range s.app.Reg.All() {
		props := map[string]any{}
		var required []string

		if act.NeedTarget {
			desc := "连接目标名"
			if act.TargetKind != "" {
				desc += fmt.Sprintf("（类型必须是 %s）", act.TargetKind)
			}
			props["target"] = map[string]any{"type": "string", "description": desc}
			required = append(required, "target")
		}
		for _, p := range act.Params {
			props[p.Name] = schemaFor(p)
			if p.Required {
				required = append(required, p.Name)
			}
		}
		if act.Write || act.MayWrite {
			props["write"] = map[string]any{"type": "boolean", "default": false,
				"description": "确认执行写操作；目标还需配置 allow_write: true"}
		}
		if act.Danger {
			props["yes"] = map[string]any{"type": "boolean", "default": false,
				"description": "确认执行破坏性操作；目标还需配置 allow_danger: true"}
		}

		desc := act.Desc
		if act.Write {
			desc += "（写操作）"
		}
		if act.Danger {
			desc += "（破坏性，需二次确认）"
		}
		schema := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			schema["required"] = required
		}
		out = append(out, map[string]any{
			"name": toolName(act.ID()), "description": desc, "inputSchema": schema,
		})
	}
	for _, t := range s.skills {
		out = append(out, t.schema())
	}
	return out
}

func schemaFor(p registry.Param) map[string]any {
	m := map[string]any{"description": p.Desc}
	switch p.Type {
	case registry.TInt:
		m["type"] = "integer"
	case registry.TBool:
		m["type"] = "boolean"
	case registry.TStringSlice:
		m["type"] = "array"
		m["items"] = map[string]any{"type": "string"}
	default:
		m["type"] = "string"
	}
	if p.Default != nil {
		m["default"] = p.Default
	}
	return m
}

func (s *Server) call(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var in struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, &rpcError{Code: -32602, Message: "参数解析失败：" + err.Error()}
	}
	for _, t := range s.skills {
		if t.name == in.Name {
			res, err := t.call(ctx, s.app, raw)
			return toolResult(res, err), nil
		}
	}

	var act *registry.Action
	for _, a := range s.app.Reg.All() {
		if toolName(a.ID()) == in.Name {
			act = a
			break
		}
	}
	if act == nil {
		return nil, &rpcError{Code: -32602, Message: "未知工具：" + in.Name}
	}

	call := app.Call{ActionID: act.ID(), Args: registry.Args{}}
	for k, v := range in.Arguments {
		switch k {
		case "target":
			call.Target = fmt.Sprint(v)
		case "write":
			call.Write = truthy(v)
		case "yes":
			call.Yes = truthy(v)
		default:
			call.Args[k] = v
		}
	}
	// JSON 数字统一是 float64，按声明类型回正。
	for _, p := range act.Params {
		if v, ok := call.Args[p.Name]; ok && p.Type == registry.TInt {
			if f, isF := v.(float64); isF {
				call.Args[p.Name] = int(f)
			}
		}
	}

	return toolResult(s.app.Execute(ctx, call)), nil
}

// toolResult 把执行结果包装成 MCP 工具结果。
func toolResult(res *registry.Result, err error) map[string]any {
	if err != nil {
		// 工具级错误按 MCP 约定放进结果里，让模型能读到并自行纠正。
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": "错误：" + err.Error()}},
			"isError": true,
		}
	}
	m := render.AsMap(res)
	if text, ok := m["text"].(string); ok && len(m) == 1 {
		// 只有文本时原样返回：包成 JSON 会把换行全部转义，白占 agent 的上下文。
		return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
	}
	payload, _ := json.Marshal(m)
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(payload)}},
		"structuredContent": m,
	}
}

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true" || t == "1"
	}
	return false
}
