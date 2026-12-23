// Package skill 实现 YAML 编排引擎：把内核的原子动词组合成有业务语义的任务。
// skill 同样走 app.Execute，因此每一步都受策略约束、都会留痕。
package skill

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/render"
)

// ParamSpec 一个 skill 参数的声明。
type ParamSpec struct {
	Type     string `yaml:"type"`
	Required bool   `yaml:"required"`
	Default  string `yaml:"default,omitempty"`
	Desc     string `yaml:"desc,omitempty"`
}

// Step 一个编排步骤。
type Step struct {
	ID     string         `yaml:"id"`
	Use    string         `yaml:"use"`    // 动作 ID，如 mysql.query
	Target string         `yaml:"target"` // 连接目标名，支持模板
	With   map[string]any `yaml:"with"`   // 传给动作的参数，值支持模板
	// When 是条件模板：渲染结果为空或 false 时跳过这一步。
	When string `yaml:"when,omitempty"`
	// Write / Yes 让 skill 显式声明自己需要的权限，仍受目标 allow_write 约束。
	Write bool `yaml:"write,omitempty"`
	Yes   bool `yaml:"yes,omitempty"`
	// ContinueOnError 为真时，这一步失败不中断整个 skill，错误进上下文供后续判断。
	ContinueOnError bool `yaml:"continue_on_error,omitempty"`
}

// Pack 一个 skill 包。
type Pack struct {
	Name        string               `yaml:"name"`
	Description string               `yaml:"description"`
	Params      map[string]ParamSpec `yaml:"params"`
	Steps       []Step               `yaml:"steps"`
	Output      string               `yaml:"output"`

	// Path 是来源文件，便于报错时指位置。
	Path string `yaml:"-"`
}

// Load 从若干目录加载 *.yaml / *.yml，后加载的同名包覆盖先前的。
func Load(dirs []string) (map[string]*Pack, error) {
	packs := map[string]*Pack{}
	for _, d := range dirs {
		d = expand(d)
		entries, err := os.ReadDir(d)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("读取 skill 目录 %s：%w", d, err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(e.Name()))
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
			p := filepath.Join(d, e.Name())
			pack, err := loadFile(p)
			if err != nil {
				return nil, err
			}
			packs[pack.Name] = pack
		}
	}
	return packs, nil
}

func loadFile(path string) (*Pack, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 skill %s：%w", path, err)
	}
	return Parse(b, path)
}

// Parse 解析并校验一个 skill 包；path 只用于报错与推导默认名字。
func Parse(b []byte, path string) (*Pack, error) {
	var p Pack
	if err := yaml.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("解析 skill %s：%w", path, err)
	}
	p.Path = path
	if p.Name == "" {
		p.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if len(p.Steps) == 0 {
		return nil, fmt.Errorf("skill %s 没有任何 steps", path)
	}
	seen := map[string]bool{}
	for i, s := range p.Steps {
		if s.Use == "" {
			return nil, fmt.Errorf("skill %s 第 %d 步缺少 use（动作 ID）", path, i+1)
		}
		if s.ID == "" {
			return nil, fmt.Errorf("skill %s 第 %d 步缺少 id", path, i+1)
		}
		if seen[s.ID] {
			return nil, fmt.Errorf("skill %s 的步骤 id %q 重复", path, s.ID)
		}
		seen[s.ID] = true
	}
	return &p, nil
}

// Validate 校验入参并补默认值。
func (p *Pack) Validate(in map[string]string) (map[string]any, error) {
	out := map[string]any{}
	for name, spec := range p.Params {
		v, ok := in[name]
		if !ok || v == "" {
			if spec.Default != "" {
				out[name] = spec.Default
				continue
			}
			if spec.Required {
				return nil, fmt.Errorf("skill %s 缺少必填参数 --%s", p.Name, name)
			}
			// 可选参数未传时置空，模板里才不会渲染成 <no value>。
			out[name] = ""
			continue
		}
		out[name] = v
	}
	for k := range in {
		if _, ok := p.Params[k]; !ok {
			return nil, fmt.Errorf("skill %s 不接受参数 --%s", p.Name, k)
		}
	}
	return out, nil
}

// Run 顺序执行所有步骤，并按 output 模板汇总。
// 步骤结果以 step.ID 为键进入模板上下文，参数在顶层，例如 {{.order_id}}、{{.row.first.status}}。
func (p *Pack) Run(ctx context.Context, a *app.App, params map[string]any) (*registry.Result, error) {
	tctx := map[string]any{}
	for k, v := range params {
		tctx[k] = v
	}

	for _, s := range p.Steps {
		if s.When != "" {
			cond, err := renderString(s.When, tctx)
			if err != nil {
				return nil, fmt.Errorf("skill %s 步骤 %s 的 when 模板有误：%w", p.Name, s.ID, err)
			}
			if cond = strings.TrimSpace(cond); cond == "" || cond == "false" {
				tctx[s.ID] = map[string]any{"skipped": true, "text": ""}
				continue
			}
		}
		target, err := renderInput(s.Target, tctx)
		if err != nil {
			return nil, fmt.Errorf("skill %s 步骤 %s 的 target 模板有误：%w", p.Name, s.ID, err)
		}
		args, err := renderArgs(s.With, tctx)
		if err != nil {
			return nil, fmt.Errorf("skill %s 步骤 %s 的参数模板有误：%w", p.Name, s.ID, err)
		}

		res, err := a.Execute(ctx, app.Call{
			ActionID: s.Use, Target: target, Args: args,
			Write: s.Write, Yes: s.Yes, Skill: p.Name,
		})
		if err != nil {
			if !s.ContinueOnError {
				return nil, fmt.Errorf("skill %s 在步骤 %s（%s）失败：%w", p.Name, s.ID, s.Use, err)
			}
			// text 也写上原因，output 直接引用时能看到失败而不是 <no value>。
			tctx[s.ID] = map[string]any{"error": err.Error(), "text": "失败：" + err.Error()}
			continue
		}
		tctx[s.ID] = render.AsMap(res)
	}

	if strings.TrimSpace(p.Output) == "" {
		return &registry.Result{Data: tctx}, nil
	}
	text, err := renderString(p.Output, tctx)
	if err != nil {
		return nil, fmt.Errorf("skill %s 的 output 模板有误：%w", p.Name, err)
	}
	// 有 output 就只返回它：中间结果可能是几千行日志，明细可用 devx log search 查到。
	return &registry.Result{Text: text}, nil
}

func renderArgs(with map[string]any, tctx map[string]any) (registry.Args, error) {
	out := registry.Args{}
	for k, v := range with {
		rv, err := renderValue(v, tctx)
		if err != nil {
			return nil, fmt.Errorf("参数 %s：%w", k, err)
		}
		out[k] = rv
	}
	return out, nil
}

func renderValue(v any, tctx map[string]any) (any, error) {
	switch t := v.(type) {
	case string:
		return renderInput(t, tctx)
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			s, err := renderInput(fmt.Sprint(e), tctx)
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return v, nil
	}
}

// renderInput 渲染要传给动作的值。引用了不存在的键时报错，
// 不能把 <no value> 当成真实内容拿去执行。
func renderInput(s string, tctx map[string]any) (string, error) {
	out, err := renderString(s, tctx)
	if err == nil && strings.Contains(out, "<no value>") && !strings.Contains(s, "<no value>") {
		return "", fmt.Errorf("%q 引用了不存在的值", s)
	}
	return out, err
}

// renderString 渲染单个模板字符串；不含 {{ 时原样返回，省去解析开销。
func renderString(s string, tctx map[string]any) (string, error) {
	if !strings.Contains(s, "{{") {
		return s, nil
	}
	tpl, err := template.New("s").Funcs(funcs).Option("missingkey=zero").Parse(s)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := tpl.Execute(&buf, tctx); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// expand 展开路径里的 ~。
func expand(p string) string {
	if !strings.HasPrefix(p, "~") {
		return p
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(h, strings.TrimPrefix(p, "~"))
}
