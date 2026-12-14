package jenkins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

func init() {
	// 测试里把轮询压到毫秒级。
	pollInterval = 5 * time.Millisecond
	queueWait = 300 * time.Millisecond
}

func TestJobPath(t *testing.T) {
	cases := map[string]string{
		"order-service": "job/order-service",
		"a/b/c":         "job/a/job/b/job/c",
		"/a//b/":        "job/a/job/b",
		"my job/子项目":    "job/my%20job/job/%E5%AD%90%E9%A1%B9%E7%9B%AE",
		"":              "",
		"  ":            "",
	}
	for in, want := range cases {
		if got := jobPath(in); got != want {
			t.Errorf("jobPath(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestTailLines(t *testing.T) {
	log := "l1\r\nl2\nl3\nl4\n\n"
	if got := tailLines(log, 2); got != "l3\nl4\n" {
		t.Errorf("tail 2 = %q", got)
	}
	if got := tailLines(log, 100); got != "l1\nl2\nl3\nl4\n" {
		t.Errorf("tail 100 = %q", got)
	}
	if got := tailLines("", 3); got != "" {
		t.Errorf("空日志 = %q", got)
	}
}

func TestNormalizeBuildAndParams(t *testing.T) {
	for _, ok := range []string{"", "12", "lastBuild", "lastSuccessfulBuild", "lastFailedBuild"} {
		if _, err := normalizeBuild(ok); err != nil {
			t.Errorf("normalizeBuild(%q) 不应报错：%v", ok, err)
		}
	}
	for _, bad := range []string{"../x", "abc", "-1", "0"} {
		if _, err := normalizeBuild(bad); err == nil {
			t.Errorf("normalizeBuild(%q) 应报错", bad)
		}
	}
	f, err := parseParams([]string{"ENV=prod", "OPTS=a=b", "EMPTY="})
	if err != nil || f.Get("ENV") != "prod" || f.Get("OPTS") != "a=b" || !f.Has("EMPTY") {
		t.Errorf("parseParams 结果不对：%v %v", f, err)
	}
	if _, err := parseParams([]string{"noequal"}); err == nil {
		t.Error("缺少 = 应报错")
	}
	if p, err := queuePathFromLocation("https://ci.example.com/jenkins/queue/item/7/"); err != nil || p != "/queue/item/7" {
		t.Errorf("queuePathFromLocation = %q, %v", p, err)
	}
}

// fakeJenkins 是一个可配置的假 Jenkins。
type fakeJenkins struct {
	srv        *httptest.Server
	crumbOn    bool
	crumbCalls atomic.Int32
	postCalls  atomic.Int32
	queuePolls atomic.Int32
	buildPolls atomic.Int32
	lastForm   atomic.Value // string
	stopped    atomic.Bool
	logText    string
}

const (
	fakeUser  = "bob"
	fakeToken = "s3cret"
)

func newFake(t *testing.T) *fakeJenkins {
	t.Helper()
	f := &fakeJenkins{crumbOn: true, logText: "line1\nline2\nline3\nline4\nline5\n"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeJenkins) client() *Client { return NewClient(f.srv.URL+"/", fakeUser, fakeToken) }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeJenkins) handle(w http.ResponseWriter, r *http.Request) {
	if u, p, ok := r.BasicAuth(); !ok || u != fakeUser || p != fakeToken {
		http.Error(w, "<html>Unauthorized</html>", http.StatusUnauthorized)
		return
	}
	switch p := r.URL.Path; {
	case p == "/crumbIssuer/api/json":
		f.crumbCalls.Add(1)
		if !f.crumbOn {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]string{"crumbRequestField": "Jenkins-Crumb", "crumb": "abc123"})
	case p == "/api/json":
		if r.URL.Query().Get("tree") == "mode" {
			writeJSON(w, map[string]string{"mode": "NORMAL"})
			return
		}
		writeJSON(w, map[string]any{"jobs": []map[string]any{
			{"_class": "com.cloudbees.hudson.plugins.folder.Folder", "name": "team"},
			{"_class": "hudson.model.FreeStyleProject", "name": "order-service", "color": "blue_anime",
				"lastBuild": map[string]any{"number": 41, "result": "SUCCESS", "timestamp": 1700000000000}},
		}})
	case p == "/job/team/api/json":
		writeJSON(w, map[string]any{"jobs": []map[string]any{{"name": "inner", "color": "red",
			"lastBuild": map[string]any{"number": 3, "result": "FAILURE", "timestamp": 1700000000000}}}})
	case strings.HasSuffix(p, "/build") || strings.HasSuffix(p, "/buildWithParameters"):
		f.postCalls.Add(1)
		if r.Method != http.MethodPost {
			http.Error(w, "need post", http.StatusMethodNotAllowed)
			return
		}
		if f.crumbOn && r.Header.Get("Jenkins-Crumb") != "abc123" {
			http.Error(w, "No valid crumb was included in the request", http.StatusForbidden)
			return
		}
		_ = r.ParseForm()
		f.lastForm.Store(r.PostForm.Encode() + "|" + p)
		w.Header().Set("Location", f.srv.URL+"/queue/item/7/")
		w.WriteHeader(http.StatusCreated)
	case p == "/queue/item/7/api/json":
		if f.queuePolls.Add(1) < 3 {
			writeJSON(w, map[string]any{"why": "等待执行器"})
			return
		}
		writeJSON(w, map[string]any{"executable": map[string]any{"number": 42, "url": f.srv.URL + "/job/order-service/42/"}})
	case p == "/job/order-service/42/api/json":
		if f.buildPolls.Add(1) < 3 {
			writeJSON(w, map[string]any{"number": 42, "building": true, "result": nil})
			return
		}
		writeJSON(w, map[string]any{"number": 42, "building": false, "result": "FAILURE"})
	case p == "/job/order-service/lastBuild/api/json":
		writeJSON(w, map[string]any{
			"number": 42, "building": false, "result": "FAILURE", "timestamp": 1700000000000,
			"duration": 83000, "url": f.srv.URL + "/job/order-service/42/",
			"actions": []any{map[string]any{}, map[string]any{"causes": []map[string]any{{"userName": "Alice", "shortDescription": "Started by user Alice"}}}},
		})
	case p == "/job/order-service/lastBuild/wfapi/describe":
		writeJSON(w, map[string]any{"stages": []map[string]any{
			{"name": "Build", "status": "SUCCESS"},
			{"name": "Test", "status": "FAILED", "error": map[string]any{"message": "3 tests failed", "type": "hudson.AbortException"}},
		}})
	case p == "/job/plain/lastBuild/api/json":
		writeJSON(w, map[string]any{"number": 1, "building": false, "result": "SUCCESS", "duration": 1000})
	case p == "/job/plain/lastBuild/wfapi/describe":
		http.NotFound(w, r)
	case p == "/job/order-service/lastBuild/consoleText", p == "/job/order-service/42/consoleText":
		_, _ = w.Write([]byte(f.logText))
	case p == "/job/running/lastBuild/api/json" || p == "/job/running/9/api/json":
		writeJSON(w, map[string]any{"number": 9, "building": !f.stopped.Load(), "result": nil})
	case p == "/job/running/9/stop":
		f.stopped.Store(true)
		w.Header().Set("Location", f.srv.URL+"/job/running/")
		w.WriteHeader(http.StatusFound)
	case p == "/queue/api/json":
		writeJSON(w, map[string]any{"items": []map[string]any{
			{"id": 5, "why": "In the quiet period", "blocked": true, "stuck": false, "inQueueSince": 1700000000000,
				"task": map[string]any{"name": "order-service"}},
		}})
	default:
		http.Error(w, "<html><body>找不到 "+p+"</body></html>", http.StatusNotFound)
	}
}

func reqFor(c *Client, args registry.Args) *registry.Request {
	return &registry.Request{Target: "ci", Resolved: c, Args: args}
}

func TestPing(t *testing.T) {
	f := newFake(t)
	if err := f.client().Ping(context.Background()); err != nil {
		t.Fatalf("验活失败：%v", err)
	}
	bad := NewClient(f.srv.URL, fakeUser, "wrong")
	err := bad.Ping(context.Background())
	if err == nil || !strings.Contains(err.Error(), "用户名或 token 不对") {
		t.Fatalf("401 应给出可操作的中文错误，实际：%v", err)
	}
}

func TestCrumbFlow(t *testing.T) {
	f := newFake(t)
	c := f.client()
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := c.post(ctx, "/job/order-service/build", nil); err != nil {
			t.Fatalf("带 crumb 的 POST 应成功：%v", err)
		}
	}
	if n := f.crumbCalls.Load(); n != 1 {
		t.Errorf("crumb 应只获取一次，实际 %d 次", n)
	}
	// GET 不应触发 crumb 请求。
	g := f.client()
	if _, err := g.get(ctx, "/api/json", nil, maxBodyBytes); err != nil {
		t.Fatal(err)
	}
	if n := f.crumbCalls.Load(); n != 1 {
		t.Errorf("GET 不应请求 crumb，累计 %d 次", n)
	}
}

func TestCrumbDisabled(t *testing.T) {
	f := newFake(t)
	f.crumbOn = false
	c := f.client()
	if _, err := c.post(context.Background(), "/job/order-service/build", nil); err != nil {
		t.Fatalf("crumb 404 应被静默忽略：%v", err)
	}
	if _, err := c.post(context.Background(), "/job/order-service/build", nil); err != nil {
		t.Fatal(err)
	}
	if n := f.crumbCalls.Load(); n != 1 {
		t.Errorf("404 后也不应反复请求 crumb，实际 %d 次", n)
	}
}

func TestBuildQueueToNumber(t *testing.T) {
	f := newFake(t)
	res, err := runBuild(context.Background(), reqFor(f.client(), registry.Args{
		"job": "order-service", "wait": false, "timeout": 600,
	}))
	if err != nil {
		t.Fatal(err)
	}
	d := res.Data.(map[string]any)
	if d["number"] != 42 {
		t.Fatalf("应轮询队列拿到构建号 42，实际 %v", d)
	}
	if got, _ := f.lastForm.Load().(string); !strings.HasSuffix(got, "|/job/order-service/build") {
		t.Errorf("无参数应走 /build，实际 %q", got)
	}
	if f.queuePolls.Load() != 3 {
		t.Errorf("队列应轮询 3 次，实际 %d", f.queuePolls.Load())
	}
	if f.buildPolls.Load() != 0 {
		t.Error("wait=false 不应轮询构建")
	}
}

func TestBuildWithParamsAndWait(t *testing.T) {
	f := newFake(t)
	res, err := runBuild(context.Background(), reqFor(f.client(), registry.Args{
		"job": "order-service", "params": []string{"ENV=prod", "TAG=v1"}, "wait": true, "timeout": 5,
	}))
	if err != nil {
		t.Fatal(err)
	}
	d := res.Data.(map[string]any)
	if d["result"] != "FAILURE" || d["number"] != 42 {
		t.Fatalf("wait 应返回最终结果：%v", d)
	}
	got, _ := f.lastForm.Load().(string)
	if !strings.Contains(got, "ENV=prod") || !strings.Contains(got, "TAG=v1") || !strings.HasSuffix(got, "buildWithParameters") {
		t.Errorf("有参数应走 buildWithParameters 并带表单，实际 %q", got)
	}
}

func TestBuildWaitTimeout(t *testing.T) {
	f := newFake(t)
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/job/order-service/42/api/json" {
			writeJSON(w, map[string]any{"number": 42, "building": true})
			return
		}
		f.handle(w, r)
	})
	_, err := runBuild(context.Background(), reqFor(f.client(), registry.Args{
		"job": "order-service", "wait": true, "timeout": 1,
	}))
	if err == nil || !strings.Contains(err.Error(), "超时") || !strings.Contains(err.Error(), "#42") {
		t.Fatalf("应报告超时与构建号，实际：%v", err)
	}
}

func TestBuildWaitCancelled(t *testing.T) {
	f := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runBuild(ctx, reqFor(f.client(), registry.Args{"job": "order-service", "wait": true, "timeout": 5}))
	if err == nil {
		t.Fatal("ctx 已取消应报错")
	}
}

func TestBuildCrumbExpiredRetry(t *testing.T) {
	f := newFake(t)
	c := f.client()
	// 预置一个过期的 crumb，服务端返回 403(crumb)，客户端应刷新后重试成功。
	c.crumbDone, c.crumbField, c.crumb = true, "Jenkins-Crumb", "stale"
	if _, err := c.post(context.Background(), "/job/order-service/build", nil); err != nil {
		t.Fatalf("crumb 失效应自动刷新重试：%v", err)
	}
	if f.crumbCalls.Load() != 1 {
		t.Errorf("应刷新 crumb 一次，实际 %d", f.crumbCalls.Load())
	}
}

func TestStatus(t *testing.T) {
	f := newFake(t)
	res, err := runStatus(context.Background(), reqFor(f.client(), registry.Args{"job": "order-service", "build": "lastBuild"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"order-service #42", "FAILURE", "1m23s", "Alice", "失败 stage：Test", "3 tests failed"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("status 文本缺少 %q：\n%s", want, res.Text)
		}
	}
	// 没有 wfapi 的 job 应跳过 stage 信息而不是报错。
	res, err = runStatus(context.Background(), reqFor(f.client(), registry.Args{"job": "plain", "build": "lastBuild"}))
	if err != nil {
		t.Fatalf("无 wfapi 不应报错：%v", err)
	}
	if strings.Contains(res.Text, "stage") {
		t.Errorf("不应出现 stage 信息：%s", res.Text)
	}
	if _, err := runStatus(context.Background(), reqFor(f.client(), registry.Args{"job": "order-service", "build": "bogus"})); err == nil {
		t.Error("非法 build 应报错")
	}
}

func TestLastBuild(t *testing.T) {
	f := newFake(t)
	res, err := runLastBuild(context.Background(), reqFor(f.client(), registry.Args{"job": "order-service"}))
	if err != nil {
		t.Fatal(err)
	}
	d := res.Data.(map[string]any)
	if d["number"] != 42 || d["result"] != "FAILURE" || d["timestamp"] != int64(1700000000000) {
		t.Errorf("last_build 数据不对：%v", d)
	}
}

func TestLogTail(t *testing.T) {
	f := newFake(t)
	res, err := runLog(context.Background(), reqFor(f.client(), registry.Args{"job": "order-service", "build": "lastBuild", "tail": 2}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "line4\nline5\n" {
		t.Errorf("tail 文本 = %q", res.Text)
	}
	if string(res.Blob) != f.logText {
		t.Errorf("Blob 应是完整日志，实际 %q", res.Blob)
	}
	res, err = runLog(context.Background(), reqFor(f.client(), registry.Args{"job": "order-service", "build": "42", "tail": 0}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "" || string(res.Blob) != f.logText {
		t.Errorf("tail=0 应只有完整 Blob：%q / %q", res.Text, res.Blob)
	}
}

func TestStop(t *testing.T) {
	f := newFake(t)
	res, err := runStop(context.Background(), reqFor(f.client(), registry.Args{"job": "running", "build": "lastBuild"}))
	if err != nil {
		t.Fatal(err)
	}
	if !f.stopped.Load() || !strings.Contains(res.Text, "#9") {
		t.Errorf("应对 #9 发出 stop：stopped=%v text=%q", f.stopped.Load(), res.Text)
	}
	// 已结束的构建不再发 stop。
	res, err = runStop(context.Background(), reqFor(f.client(), registry.Args{"job": "running", "build": "9"}))
	if err != nil || !strings.Contains(res.Text, "无需停止") {
		t.Errorf("已结束应提示无需停止：%v %v", res, err)
	}
}

func TestJobsAndQueue(t *testing.T) {
	f := newFake(t)
	res, err := runJobs(context.Background(), reqFor(f.client(), registry.Args{"depth": 1}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 2 || res.Rows[0][1] != "folder" || res.Rows[1][1] != "RUNNING(SUCCESS)" || res.Rows[1][2] != 41 {
		t.Errorf("jobs 行不对：%v", res.Rows)
	}
	res, err = runJobs(context.Background(), reqFor(f.client(), registry.Args{"folder": "team", "depth": 1}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0][0] != "team/inner" || res.Rows[0][3] != "FAILURE" {
		t.Errorf("folder 列表不对：%v", res.Rows)
	}
	q, err := runQueue(context.Background(), reqFor(f.client(), registry.Args{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Rows) != 1 || q.Rows[0][1] != "order-service" || q.Rows[0][2] != true {
		t.Errorf("queue 行不对：%v", q.Rows)
	}
	if got := jobsTree(2); !strings.HasPrefix(got, "jobs[name,color,url,_class,lastBuild[number,result,timestamp],jobs[") {
		t.Errorf("jobsTree(2) = %s", got)
	}
}

func TestErrorResponses(t *testing.T) {
	f := newFake(t)
	// 404：带状态码与响应体前缀。
	_, err := runStatus(context.Background(), reqFor(f.client(), registry.Args{"job": "nope", "build": "lastBuild"}))
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("应包含状态码 404：%v", err)
	}
	// 响应体很长时要截断。
	long := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, strings.Repeat("错", 5000), http.StatusInternalServerError)
	}))
	defer long.Close()
	_, err = NewClient(long.URL, "u", "t").get(context.Background(), "/api/json", nil, maxBodyBytes)
	if err == nil || !strings.Contains(err.Error(), "500") || len(err.Error()) > 1000 {
		t.Fatalf("500 错误应带状态码且截断响应体（长度 %d）：%v", len(fmt.Sprint(err)), err)
	}
	// 非法 UTF-8 截断不应产生乱码。
	if s := snippet([]byte(strings.Repeat("错", 500))); !strings.HasSuffix(s, "…") || strings.ContainsRune(s, '�') {
		t.Errorf("snippet 截断不在 rune 边界：%q", s)
	}
}

// TestRegisterEndToEnd 走完整管道：Register -> Execute -> Resolver 验活 -> 动作。
func TestRegisterEndToEnd(t *testing.T) {
	f := newFake(t)
	t.Setenv("FAKE_JENKINS_TOKEN", fakeToken)
	cfg := &profile.Config{Targets: []profile.Target{{
		Name: "ci", Kind: profile.KindJenkins, URL: f.srv.URL + "/", User: fakeUser,
		Token: "env:FAKE_JENKINS_TOKEN", AllowWrite: true, AllowDanger: true,
	}}}
	reg := registry.New()
	a := app.New(reg, cfg, nil, "test")
	Register(a, reg)

	want := []string{"build", "jobs", "last_build", "log", "queue", "status", "stop"}
	for _, n := range want {
		act, ok := reg.Lookup("jenkins." + n)
		if !ok || !act.NeedTarget || act.TargetKind != "jenkins" {
			t.Errorf("动作 jenkins.%s 未正确注册", n)
		}
	}
	if act, _ := reg.Lookup("jenkins.stop"); !act.Write || !act.Danger {
		t.Error("jenkins.stop 应为 Write+Danger")
	}

	res, err := a.Execute(context.Background(), app.Call{
		ActionID: "jenkins.log", Target: "ci", Args: registry.Args{"job": "order-service", "tail": 1},
	})
	if err != nil || res.Text != "line5\n" {
		t.Fatalf("端到端 log 失败：%v %v", res, err)
	}
	res, err = a.Execute(context.Background(), app.Call{
		ActionID: "jenkins.build", Target: "ci", Write: true, Args: registry.Args{"job": "order-service"},
	})
	if err != nil || res.Data.(map[string]any)["number"] != 42 {
		t.Fatalf("端到端 build 失败：%v %v", res, err)
	}

	// 错误 token：解析器应在验活阶段给出中文错误。
	t.Setenv("FAKE_JENKINS_TOKEN", "wrong")
	if _, err := a.Execute(context.Background(), app.Call{ActionID: "jenkins.queue", Target: "ci"}); err == nil ||
		!strings.Contains(err.Error(), "用户名或 token 不对") {
		t.Fatalf("错误 token 应提示可操作信息：%v", err)
	}

	// payload：dry-run 会把 payload 打进文本。
	dry := func(id string, args registry.Args) string {
		r, err := a.Execute(context.Background(), app.Call{ActionID: id, Target: "ci", Write: true, DryRun: true, Args: args})
		if err != nil {
			t.Fatal(err)
		}
		return r.Text
	}
	if got := dry("jenkins.build", registry.Args{"job": "order-service", "params": []string{"A=1", "B=2"}}); !strings.HasSuffix(got, "order-service PARAMS=A=1,B=2") {
		t.Errorf("build payload = %q", got)
	}
	if got := dry("jenkins.status", registry.Args{"job": "a/b"}); !strings.HasSuffix(got, "\na/b") {
		t.Errorf("status payload = %q", got)
	}
	if got := dry("jenkins.queue", registry.Args{}); !strings.HasSuffix(got, "\n") {
		t.Errorf("queue payload 应为空：%q", got)
	}
}
