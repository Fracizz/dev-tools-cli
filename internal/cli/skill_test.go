package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/modules"
	"github.com/Fracizz/dev-tools-cli/internal/policy"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
	"github.com/Fracizz/dev-tools-cli/internal/skill"
)

const examplesDir = "../../examples/skills"

// useExamples 准备一个装有仓库示例编排的 DEVX_HOME，targets 指向假服务。
func useExamples(t *testing.T, routes map[string]string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := routes[r.URL.EscapedPath()]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	home := t.TempDir()
	t.Setenv("DEVX_HOME", home)
	if err := os.CopyFS(filepath.Join(home, "skills"), os.DirFS(examplesDir)); err != nil {
		t.Fatal(err)
	}
	cfg := "targets:\n" +
		"  - { name: ci, kind: jenkins, url: " + srv.URL + ", token: t }\n" +
		"  - { name: gitlab, kind: gitlab, url: " + srv.URL + ", token: t }\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

// 示例里引用的动作与参数必须真实存在，否则改动词时会悄悄坏掉。
func TestExampleSkillsReferToRealActions(t *testing.T) {
	reg := registry.New()
	modules.RegisterAll(app.New(reg, &profile.Config{}, nil, "test"), reg)
	packs, err := skill.Load([]string{examplesDir})
	if err != nil || len(packs) == 0 {
		t.Fatalf("加载示例失败：%d 个，%v", len(packs), err)
	}
	for _, p := range packs {
		for _, s := range p.Steps {
			act, ok := reg.Lookup(s.Use)
			if !ok {
				t.Errorf("%s 的步骤 %s 引用了不存在的动作 %s", p.Name, s.ID, s.Use)
				continue
			}
			declared := map[string]bool{}
			for _, d := range act.Params {
				declared[d.Name] = true
				if _, given := s.With[d.Name]; d.Required && !given {
					t.Errorf("%s 的步骤 %s 缺少参数 %s", p.Name, s.ID, d.Name)
				}
			}
			for k := range s.With {
				if !declared[k] {
					t.Errorf("%s 的步骤 %s 有多余参数 %s", p.Name, s.ID, k)
				}
			}
		}
	}
}

// host-check 必须能在只读目标上跑，不能要求用户打开写权限。
func TestHostCheckIsReadOnly(t *testing.T) {
	reg := registry.New()
	modules.RegisterAll(app.New(reg, &profile.Config{}, nil, "test"), reg)
	packs, err := skill.Load([]string{examplesDir})
	if err != nil {
		t.Fatal(err)
	}
	act, _ := reg.Lookup("ssh.exec")
	cmd := packs["host-check"].Steps[0].With["command"].(string)
	// 去掉用来输出字面花括号的模板包装。
	cmd = strings.NewReplacer(`{{"`, "", `"}}`, "").Replace(cmd)
	if err := policy.Check(act, &profile.Target{Name: "ro", Kind: profile.KindSSH}, &registry.Request{}, cmd); err != nil {
		t.Errorf("应判定为只读：%v\n%s", err, cmd)
	}
}

func TestJenkinsDiagnose(t *testing.T) {
	noise := strings.Repeat("downloading\nunpacking\n", 500)
	routes := map[string]string{
		"/api/json":                    `{}`,
		"/job/app/lastBuild/api/json":  `{"number":42,"result":"FAILURE","building":false,"url":"http://ci/42"}`,
		"/job/app/42/consoleText":      noise + "src/a.ts(3,1): error TS2304: Cannot find name 'x'.\n" + noise + "Finished: FAILURE\n",
		"/job/good/lastBuild/api/json": `{"number":7,"result":"SUCCESS","building":false}`,
	}
	useExamples(t, routes)
	out := must(t, "skill", "run", "jenkins-diagnose", "--target", "ci", "--job", "app")
	for _, want := range []string{"app #42", "FAILURE", "error TS2304"} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q：\n%s", want, out)
		}
	}
	if n := strings.Count(out, "\n"); n > 25 {
		t.Errorf("输出应精简，实际 %d 行", n)
	}
	if out := must(t, "skill", "run", "jenkins-diagnose", "--target", "ci", "--job", "good"); strings.Contains(out, "日志") {
		t.Errorf("成功的构建不应读日志：\n%s", out)
	}
}

func TestGitLabDiagnose(t *testing.T) {
	const p = "/api/v4/projects/g%2Fapp"
	useExamples(t, map[string]string{
		"/api/v4/version":       `{"version":"17.0.0"}`,
		p + "/pipelines":        `[{"id":9}]`,
		p + "/pipelines/9":      `{"id":9,"status":"failed","ref":"main"}`,
		p + "/pipelines/8":      `{"id":8,"status":"success","ref":"main"}`,
		p + "/pipelines/8/jobs": `[{"id":80,"name":"build","stage":"build","status":"success"}]`,
		p + "/pipelines/9/jobs": `[{"id":90,"name":"build","stage":"build","status":"success"},
			{"id":91,"name":"lint","stage":"test","status":"failed","allow_failure":true},
			{"id":92,"name":"unit","stage":"test","status":"failed","failure_reason":"script_failure"}]`,
		p + "/jobs/92/trace": "ok\n--- FAIL: TestX\n",
	})
	out := must(t, "skill", "run", "gitlab-diagnose", "--project", "g/app")
	for _, want := range []string{"#9 failed", "92 test/unit failed script_failure", "91 test/lint", "FAIL: TestX"} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q：\n%s", want, out)
		}
	}
	if strings.Contains(out, "build/build") {
		t.Errorf("成功的作业不应列出：\n%s", out)
	}
	if out := must(t, "skill", "run", "gitlab-diagnose", "--project", "g/app", "--id", "8"); strings.Contains(out, "日志") || strings.Contains(out, "作业") {
		t.Errorf("成功的流水线只应有一段状态：\n%s", out)
	}
}

func TestDescribeShowsParams(t *testing.T) {
	useExamples(t, nil)
	if out := must(t, "describe", "gitlab.pipeline"); !strings.Contains(out, "<project>") || !strings.Contains(out, "--ref") || strings.Contains(out, "job_log -t") {
		t.Errorf("应只列出该动作及其参数：\n%s", out)
	}
	if out := must(t, "describe", "gitlab"); !strings.Contains(out, "devx gitlab job_log") || strings.Contains(out, "devx ssh") {
		t.Errorf("应列出该模块全部动作：\n%s", out)
	}
}
