package skill

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// run 用一个回显参数的假动作执行编排，返回文本、实际执行过的 key 与错误。
func run(t *testing.T, yaml string, in map[string]string) (string, []string, error) {
	t.Helper()
	var calls []string
	reg := registry.New()
	reg.Register(&registry.Action{
		Module: "demo", Name: "echo",
		Params: []registry.Param{
			{Name: "key", Type: registry.TString},
			{Name: "n", Type: registry.TInt, Default: 7},
			{Name: "wait", Type: registry.TBool},
		},
		Run: func(_ context.Context, req *registry.Request) (*registry.Result, error) {
			k := req.Args.String("key")
			calls = append(calls, k)
			if k == "boom" {
				return nil, errors.New("连不上")
			}
			return &registry.Result{Text: fmt.Sprintf("%s/%d/%v", k, req.Args.Int("n"), req.Args.Bool("wait")), Data: "明细"}, nil
		},
	})
	p, err := Parse([]byte(yaml), "t.yaml")
	if err != nil {
		t.Fatal(err)
	}
	params, err := p.Validate(in)
	if err != nil {
		return "", calls, err
	}
	res, err := p.Run(context.Background(), app.New(reg, &profile.Config{}, nil, "test"), params)
	if err != nil {
		return "", calls, err
	}
	if p.Output != "" && res.Data != nil {
		t.Error("有 output 时不应再带中间结果")
	}
	return res.Text, calls, nil
}

func TestWhenSkipsStep(t *testing.T) {
	const y = `
params: { go: { type: string } }
steps:
  - { id: a, use: demo.echo, when: "{{.go}}", with: { key: a } }
  - { id: b, use: demo.echo, with: { key: b } }
output: "[{{.a.text}}][{{.b.text}}]"
`
	for in, want := range map[string]string{"": "[][b/7/false]", "false": "[][b/7/false]", "true": "[a/7/false][b/7/false]"} {
		if got, _, err := run(t, y, map[string]string{"go": in}); err != nil || got != want {
			t.Errorf("go=%q：%q，%v；应为 %q", in, got, err, want)
		}
	}
}

func TestTemplatedValuesKeepTheirType(t *testing.T) {
	const y = `
params: { n: { type: int } }
steps: [{ id: a, use: demo.echo, with: { key: a, n: "{{.n}}", wait: "true" } }]
output: "{{.a.text}}"
`
	if got, _, err := run(t, y, map[string]string{"n": "42"}); err != nil || got != "a/42/true" {
		t.Errorf("字符串应转成声明的类型：%q，%v", got, err)
	}
	if got, _, err := run(t, y, nil); err != nil || got != "a/7/true" {
		t.Errorf("未传的可选参数应使用动作默认值：%q，%v", got, err)
	}
	if _, calls, err := run(t, y, map[string]string{"n": "x"}); err == nil || !strings.Contains(err.Error(), "应为整数") || len(calls) != 0 {
		t.Errorf("非法数字应报错且不执行：%v，%v", err, calls)
	}
}

func TestFailedStepIsVisibleInOutput(t *testing.T) {
	got, _, err := run(t, `
steps: [{ id: a, use: demo.echo, continue_on_error: true, with: { key: boom } }]
output: "锁 {{.a.text}}"
`, nil)
	if err != nil || got != "锁 失败：连不上" {
		t.Errorf("%q，%v", got, err)
	}
}

func TestMissingReferenceIsNotExecuted(t *testing.T) {
	_, calls, err := run(t, `steps: [{ id: a, use: demo.echo, with: { key: "x{{.typo}}" } }]`, nil)
	if err == nil || !strings.Contains(err.Error(), "不存在的值") || len(calls) != 0 {
		t.Errorf("引用不存在的值应报错且不执行：%v，%v", err, calls)
	}
}

func TestErrorLines(t *testing.T) {
	var b strings.Builder
	for i := range 500 {
		fmt.Fprintf(&b, "step %d\n", i)
		if i == 100 {
			b.WriteString("main.go:3: error: undefined x\n")
		}
	}
	b.WriteString("Tests: 0 failed, Errors: 0\n")
	got := errorLines(40, b.String())
	if want := "step 100\nmain.go:3: error: undefined x\nstep 101\nstep 102\nstep 103\nstep 104"; got != want {
		t.Errorf("应只留错误及前后文：\n%s", got)
	}
	if got := errorLines(40, "a\n\nb\nb\r\nc\n"); got != "a\nb\nc" {
		t.Errorf("没有错误时应退回末尾，并去掉空行与重复行：%q", got)
	}
	var many strings.Builder
	for i := range 200 {
		fmt.Fprintf(&many, "error %d\n", i)
	}
	got = errorLines(10, many.String())
	if !strings.HasPrefix(got, "error 0\n") || !strings.HasSuffix(got, "error 199") || !strings.Contains(got, "省略 190 行") {
		t.Errorf("超长时应保留首尾并注明省略：\n%s", got)
	}
	if got := errorLines(5, strings.Repeat("错", 1000)); len([]rune(got)) != maxLineRunes+1 {
		t.Errorf("超长行应截断，实际 %d 字", len([]rune(got)))
	}
}
