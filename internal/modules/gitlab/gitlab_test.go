package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/record"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

func init() { pollInterval = 2 * time.Millisecond }

const token = "glpat-test"

// fake 启动假的 GitLab，routes 的键是 "METHOD 转义后的路径"。
func fake(t *testing.T, routes map[string]http.HandlerFunc) (*app.App, *record.Store) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != token {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"401 Unauthorized"}`))
			return
		}
		p := strings.TrimPrefix(r.URL.EscapedPath(), "/git/api/v4")
		if p == "/version" {
			_, _ = w.Write([]byte(`{"version":"17.0.0"}`))
			return
		}
		h, ok := routes[r.Method+" "+p]
		if !ok {
			t.Logf("未知请求 %s %s", r.Method, p)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"404 Not Found"}`))
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	st, err := record.Open(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &profile.Config{Targets: []profile.Target{
		{Name: "rw", Kind: profile.KindGitLab, URL: srv.URL + "/git/", Token: token, AllowWrite: true},
		{Name: "ro", Kind: profile.KindGitLab, URL: srv.URL + "/git/api/v4", Token: token},
		{Name: "bad", Kind: profile.KindGitLab, URL: srv.URL + "/git", Token: "nope"},
	}}
	reg := registry.New()
	a := app.New(reg, cfg, st, "test")
	Register(a, reg)
	return a, st
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(s)) }
}

func run(a *app.App, target, action string, write bool, args registry.Args) (*registry.Result, error) {
	return a.Execute(context.Background(), app.Call{ActionID: "gitlab." + action, Target: target, Args: args, Write: write})
}

func TestProjectsPagination(t *testing.T) {
	a, _ := fake(t, map[string]http.HandlerFunc{"GET /projects": func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("membership") != "true" || q.Get("per_page") != "100" {
			t.Errorf("查询参数不对：%s", r.URL.RawQuery)
		}
		page := q.Get("page")
		if page == "1" {
			w.Header().Set("X-Next-Page", "2")
		}
		var items []projectInfo
		for i := 0; i < 100; i++ {
			items = append(items, projectInfo{Path: fmt.Sprintf("g/p%s-%d", page, i)})
		}
		_ = json.NewEncoder(w).Encode(items)
	}})
	res, err := run(a, "ro", "projects", false, registry.Args{"limit": 150})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 150 || res.Rows[149][1] != "g/p2-49" || !strings.Contains(res.Text, "前 150 条") {
		t.Errorf("行数 %d，提示 %q", len(res.Rows), res.Text)
	}
	res, err = run(a, "ro", "projects", false, registry.Args{"limit": 1000})
	if err != nil || len(res.Rows) != 200 || res.Text != "" {
		t.Errorf("取完全部时不应提示截断：%v %v", res, err)
	}
}

func TestPipelineLatestAndLog(t *testing.T) {
	a, _ := fake(t, map[string]http.HandlerFunc{
		"GET /projects/grp%2Fapp/pipelines": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ref") != "main" {
				t.Errorf("ref 未传递：%s", r.URL.RawQuery)
			}
			w.Header().Set("X-Next-Page", "2")
			_, _ = w.Write([]byte(`[{"id":7}]`))
		},
		"GET /projects/grp%2Fapp/pipelines/7":      body(`{"id":7,"status":"failed","ref":"main","sha":"0123456789","duration":65}`),
		"GET /projects/grp%2Fapp/pipelines/7/jobs": body(`[{"id":9,"name":"test","status":"failed","duration":3.5,"failure_reason":"script_failure"}]`),
		"GET /projects/grp%2Fapp/jobs/9/trace":     body("section_start:1:prep\r\x1b[0K\x1b[32;1mprep\x1b[0;m\r\nline1\nsection_end:2:prep\r\x1b[0Kline2\nERROR\n"),
	})
	res, err := run(a, "ro", "pipeline", false, registry.Args{"project": "/grp/app/", "ref": "main"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != int64(9) || !strings.Contains(res.Text, "#7 failed，main@01234567") {
		t.Errorf("%+v", res)
	}
	// MCP 会把编号传成 JSON 数字。
	res, err = run(a, "ro", "job_log", false, registry.Args{"project": "grp/app", "job": float64(9), "tail": 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "line2\nERROR\n" || string(res.Blob) != "prep\nline1\nline2\nERROR\n" {
		t.Errorf("%q / %q", res.Text, res.Blob)
	}
	if _, err := run(a, "ro", "job_log", false, registry.Args{"project": "grp/app", "job": "9/../../x"}); err == nil {
		t.Error("非数字编号应被拒绝")
	}
}

func TestRunPipelineGateWaitAndAudit(t *testing.T) {
	polls, posts := 0, 0
	a, st := fake(t, map[string]http.HandlerFunc{
		"POST /projects/1/pipeline": func(w http.ResponseWriter, r *http.Request) {
			posts++
			var in struct {
				Ref       string
				Variables []struct{ Key, Value string }
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Ref != "main" || len(in.Variables) != 1 || in.Variables[0].Key != "TOKEN" || in.Variables[0].Value != "hunter2=x" {
				t.Errorf("请求体不对：%+v", in)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":5,"status":"created","ref":"main"}`))
		},
		"GET /projects/1/pipelines/5": func(w http.ResponseWriter, _ *http.Request) {
			polls++
			st := "running"
			if polls > 2 {
				st = "success"
			}
			_, _ = fmt.Fprintf(w, `{"id":5,"status":%q}`, st)
		},
	})
	args := registry.Args{"project": "1", "ref": "main", "vars": []string{"TOKEN=hunter2=x"}, "wait": true}
	if _, err := run(a, "rw", "run_pipeline", false, args); err == nil {
		t.Error("没有 --write 应被拒绝")
	}
	if _, err := run(a, "ro", "run_pipeline", true, args); err == nil {
		t.Error("只读目标应被拒绝")
	}
	if posts != 0 {
		t.Fatal("被拒绝的调用不应发出请求")
	}
	res, err := run(a, "rw", "run_pipeline", true, args)
	if err != nil || !strings.Contains(res.Text, "success") || polls != 3 {
		t.Fatalf("%+v %v polls=%d", res, err, polls)
	}
	ops, err := st.Search(context.Background(), record.Filter{})
	if err != nil || len(ops) != 3 {
		t.Fatal(len(ops), err)
	}
	for _, o := range ops {
		if strings.Contains(o.Payload+o.Args+o.Err, "hunter2") {
			t.Errorf("变量值进了操作记录：%+v", o)
		}
		if o.Payload != "1 ref=main vars=TOKEN" {
			t.Errorf("payload = %q", o.Payload)
		}
	}
}

func TestRetryAndWaitTimeout(t *testing.T) {
	a, _ := fake(t, map[string]http.HandlerFunc{
		"POST /projects/1/pipelines/5/retry": body(`{"id":5,"status":"running"}`),
		"GET /projects/1/pipelines/5":        body(`{"id":5,"status":"running"}`),
	})
	if res, err := run(a, "rw", "retry_pipeline", true, registry.Args{"project": "1", "id": "5"}); err != nil || !strings.Contains(res.Text, "已重试 #5") {
		t.Errorf("%+v %v", res, err)
	}
	_, err := run(a, "rw", "retry_pipeline", true, registry.Args{"project": "1", "id": "5", "wait": true, "timeout": 1})
	if err == nil || !strings.Contains(err.Error(), "超过 1 秒") {
		t.Errorf("err = %v", err)
	}
}

func TestMergeRequests(t *testing.T) {
	a, _ := fake(t, map[string]http.HandlerFunc{
		"GET /projects/1": body(`{"default_branch":"trunk"}`),
		"GET /projects/1/merge_requests": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("state") != "opened" {
				t.Error("默认应只列 opened")
			}
			_, _ = w.Write([]byte(`[{"iid":3,"title":"t","author":{"username":"bob"}}]`))
		},
		"GET /projects/1/merge_requests/3": body(`{"iid":3,"merge_status":"can_be_merged","head_pipeline":{"id":8,"status":"success"}}`),
		"POST /projects/1/merge_requests": func(w http.ResponseWriter, r *http.Request) {
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			if _, sent := in["squash"]; in["target_branch"] != "trunk" || sent {
				t.Errorf("请求体不对：%v", in)
			}
			if in["source_branch"] == "dup" {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":["Another open merge request already exists"]}`))
				return
			}
			_, _ = w.Write([]byte(`{"iid":4,"title":"T","source_branch":"f","target_branch":"trunk"}`))
		},
	})
	if res, err := run(a, "ro", "mrs", false, registry.Args{"project": "1"}); err != nil || res.Rows[0][4] != "bob" {
		t.Errorf("%+v %v", res, err)
	}
	if res, err := run(a, "ro", "mr", false, registry.Args{"project": "1", "iid": "!3"}); err != nil || !strings.Contains(res.Text, "#8 success") || !strings.Contains(res.Text, "can_be_merged") {
		t.Errorf("%+v %v", res, err)
	}
	if res, err := run(a, "rw", "create_mr", true, registry.Args{"project": "1", "source_branch": "f", "title": "T"}); err != nil || !strings.Contains(res.Text, "!4") {
		t.Errorf("%+v %v", res, err)
	}
	_, err := run(a, "rw", "create_mr", true, registry.Args{"project": "1", "source_branch": "dup", "title": "T"})
	if err == nil || !strings.Contains(err.Error(), "Another open merge request") {
		t.Errorf("err = %v", err)
	}
}

func TestAuthFailure(t *testing.T) {
	a, _ := fake(t, nil)
	_, err := run(a, "bad", "projects", false, nil)
	if err == nil || !strings.Contains(err.Error(), "认证失败") || strings.Contains(err.Error(), "nope") {
		t.Errorf("err = %v", err)
	}
}

func TestRedirects(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		leaked = leaked || r.Header.Get("PRIVATE-TOKEN") != ""
	}))
	defer other.Close()
	a, _ := fake(t, map[string]http.HandlerFunc{
		// 同源：项目改名，应跟随。
		"GET /projects/old": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/git/api/v4/projects/2", http.StatusMovedPermanently)
		},
		"GET /projects/2": body(`{"default_branch":"main"}`),
		"GET /projects/9/pipelines": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL, http.StatusFound)
		},
		"POST /projects/old/pipeline": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/git/api/v4/projects/2", http.StatusMovedPermanently)
		},
	})
	conn, done, err := a.Resolve(context.Background(), "ro")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var p projectInfo
	if err := conn.(*Client).getJSON(context.Background(), "/projects/old", nil, &p); err != nil || p.DefaultBranch != "main" {
		t.Errorf("同源重定向应跟随：%+v %v", p, err)
	}
	if _, err := run(a, "ro", "pipelines", false, registry.Args{"project": "9"}); err == nil || leaked {
		t.Errorf("跨域重定向不应跟随：err=%v leaked=%v", err, leaked)
	}
	if _, err := run(a, "rw", "run_pipeline", true, registry.Args{"project": "old", "ref": "main"}); err == nil {
		t.Error("POST 被重定向应报错，不能当作成功")
	}
}
