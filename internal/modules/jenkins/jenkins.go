package jenkins

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// 轮询参数，做成变量以便测试缩短。
var (
	// pollInterval 是轮询队列与构建状态的间隔。
	pollInterval = 3 * time.Second
	// queueWait 是不等待构建（wait=false）时，等待任务离开队列、拿到构建号的最长时间。
	queueWait = 30 * time.Second
)

const timeLayout = "2006-01-02 15:04:05"

// Register 把 Jenkins 模块的动词注册进 registry，并登记 kind=jenkins 的连接解析器。
func Register(a *app.App, r *registry.Registry) {
	a.SetResolver(profile.KindJenkins, resolve)

	jobParam := registry.Param{Name: "job", Type: registry.TString, Required: true, Positional: true,
		Desc: "job 名，文件夹内的 job 用 a/b/c 形式"}
	buildParam := registry.Param{Name: "build", Type: registry.TString, Default: "lastBuild",
		Desc: "构建号，或 lastBuild / lastSuccessfulBuild / lastFailedBuild 等"}

	reg := func(name, desc string, write, danger bool, params []registry.Param, run registry.RunFunc) {
		r.Register(&registry.Action{
			Module: "jenkins", Name: name, Desc: desc, Params: params,
			NeedTarget: true, TargetKind: string(profile.KindJenkins),
			Write: write, Danger: danger, Run: run,
		})
	}

	reg("jobs", "列出 job：名称、状态、最近一次构建号与结果", false, false, []registry.Param{
		{Name: "folder", Type: registry.TString, Desc: "文件夹路径（如 team/backend），为空则列根目录"},
		{Name: "depth", Type: registry.TInt, Default: 1, Desc: "递归深度，1 表示只列当前层，2 表示再展开子文件夹"},
	}, runJobs)

	reg("build", "触发构建，可带参数并等待结束", true, false, []registry.Param{
		jobParam,
		{Name: "params", Type: registry.TStringSlice, Desc: "构建参数，形如 KEY=VALUE，可重复"},
		{Name: "wait", Type: registry.TBool, Default: false, Desc: "等待构建结束并返回最终结果"},
		{Name: "timeout", Type: registry.TInt, Default: 600, Desc: "wait 时的最长等待秒数"},
	}, runBuild)

	reg("status", "查看构建详情：结果、耗时、触发人、失败的 stage", false, false,
		[]registry.Param{jobParam, buildParam}, runStatus)

	reg("log", "读取构建控制台日志（tail>0 时终端只显示末尾 N 行，完整日志落盘）", false, false, []registry.Param{
		jobParam, buildParam,
		{Name: "tail", Type: registry.TInt, Default: 200, Desc: "只返回末尾 N 行；0 表示全部"},
	}, runLog)

	reg("stop", "停止正在运行的构建", true, true, []registry.Param{jobParam, buildParam}, runStop)

	reg("last_build", "最近一次构建的精简信息（编号/结果/时间戳），供 skill 编排", false, false,
		[]registry.Param{jobParam}, runLastBuild)

	reg("queue", "列出构建队列中的任务与阻塞原因", false, false, nil, runQueue)

	a.SetPayload("jenkins.jobs", func(q *registry.Request) string { return q.Args.String("folder") })
	for _, n := range []string{"status", "log", "stop", "last_build"} {
		a.SetPayload("jenkins."+n, func(q *registry.Request) string { return q.Args.String("job") })
	}
	a.SetPayload("jenkins.build", func(q *registry.Request) string {
		s := q.Args.String("job")
		if ps := q.Args.Strings("params"); len(ps) > 0 {
			s += " PARAMS=" + strings.Join(ps, ",")
		}
		return s
	})
	a.SetPayload("jenkins.queue", func(*registry.Request) string { return "" })
}

// resolve 是 kind=jenkins 的连接解析器：构造 Client 并验活。
func resolve(ctx context.Context, t *profile.Target, _ *profile.Config) (any, func(), error) {
	if strings.TrimSpace(t.URL) == "" {
		return nil, nil, fmt.Errorf("目标 %q 没有配置 url", t.Name)
	}
	token, err := profile.Secret(t.Token)
	if err != nil {
		return nil, nil, fmt.Errorf("目标 %q 的 token 解析失败：%w", t.Name, err)
	}
	c := NewClient(t.URL, t.User, token)
	if err := c.Ping(ctx); err != nil {
		c.Close()
		return nil, nil, fmt.Errorf("目标 %q：%w", t.Name, err)
	}
	return c, c.Close, nil
}

// clientOf 从 Request 取出已解析的 Jenkins 客户端。
func clientOf(req *registry.Request) (*Client, error) {
	c, ok := req.Resolved.(*Client)
	if !ok || c == nil {
		return nil, fmt.Errorf("目标 %q 不是可用的 Jenkins 连接", req.Target)
	}
	return c, nil
}

// jobArg 取并校验 job 参数，返回 REST 路径前缀。
func jobArg(req *registry.Request) (name, path string, err error) {
	name = req.Args.String("job")
	path = jobPath(name)
	if path == "" {
		return "", "", fmt.Errorf("job 名不能为空")
	}
	return name, path, nil
}

// normalizeBuild 校验构建引用：数字或 lastXxxBuild，空值按 lastBuild 处理。
func normalizeBuild(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "lastBuild", nil
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return s, nil
	}
	switch s {
	case "lastBuild", "lastSuccessfulBuild", "lastFailedBuild", "lastStableBuild",
		"lastUnstableBuild", "lastUnsuccessfulBuild", "lastCompletedBuild":
		return s, nil
	}
	return "", fmt.Errorf("build 参数 %q 无效：应为构建号，或 lastBuild / lastSuccessfulBuild / lastFailedBuild 等", s)
}

// buildArg 返回 job 名与构建路径（job/a/job/b/<build>）。
func buildArg(req *registry.Request) (name, bpath string, err error) {
	name, jp, err := jobArg(req)
	if err != nil {
		return "", "", err
	}
	b, err := normalizeBuild(req.Args.String("build"))
	if err != nil {
		return "", "", err
	}
	return name, "/" + jp + "/" + b, nil
}

// notFoundHint 把 404 翻译成更明确的中文，其余错误原样返回。
func notFoundHint(err error, what string) error {
	var he *HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return fmt.Errorf("%s不存在（HTTP 404）：请检查 job 名与构建号；如果该 job 从未构建过，也会出现这个错误", what)
	}
	return err
}

// ---------- jenkins.jobs ----------

type jobNode struct {
	Class     string `json:"_class"`
	Name      string `json:"name"`
	Color     string `json:"color"`
	URL       string `json:"url"`
	LastBuild *struct {
		Number    int     `json:"number"`
		Result    *string `json:"result"`
		Timestamp int64   `json:"timestamp"`
	} `json:"lastBuild"`
	Jobs []jobNode `json:"jobs"`
}

// jobsTree 生成 tree 参数，depth 层嵌套 jobs[...]。
func jobsTree(depth int) string {
	if depth < 1 {
		depth = 1
	}
	if depth > 10 {
		depth = 10
	}
	const leaf = "name,color,url,_class,lastBuild[number,result,timestamp]"
	t := "jobs[" + leaf + "]"
	for i := 1; i < depth; i++ {
		t = "jobs[" + leaf + "," + t + "]"
	}
	return t
}

func runJobs(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	folder := strings.Trim(strings.TrimSpace(req.Args.String("folder")), "/")
	path := "/api/json"
	if folder != "" {
		path = "/" + jobPath(folder) + "/api/json"
	}
	depth := req.Args.Int("depth")
	var root struct {
		Jobs []jobNode `json:"jobs"`
	}
	if err := c.getJSON(ctx, path, url.Values{"tree": {jobsTree(depth)}}, &root); err != nil {
		return nil, notFoundHint(fmt.Errorf("列出 job 失败：%w", err), "文件夹 "+folder)
	}
	res := &registry.Result{Columns: []string{"name", "status", "last_build", "result", "time"}}
	var walk func(nodes []jobNode, prefix string)
	walk = func(nodes []jobNode, prefix string) {
		for _, n := range nodes {
			var num any = ""
			result, ts := "", ""
			if n.LastBuild != nil {
				num = n.LastBuild.Number
				if n.LastBuild.Result != nil {
					result = *n.LastBuild.Result
				}
				ts = fmtMillis(n.LastBuild.Timestamp)
			}
			status := colorStatus(n.Color)
			if n.Color == "" && (strings.Contains(strings.ToLower(n.Class), "folder") || len(n.Jobs) > 0) {
				status = "folder"
			}
			res.Rows = append(res.Rows, []any{prefix + n.Name, status, num, result, ts})
			walk(n.Jobs, prefix+n.Name+"/")
		}
	}
	prefix := ""
	if folder != "" {
		prefix = folder + "/"
	}
	walk(root.Jobs, prefix)
	return res, nil
}

// colorStatus 把 Jenkins 的 job 颜色翻译成状态词；带 _anime 后缀表示正在构建。
func colorStatus(color string) string {
	if color == "" {
		return "-"
	}
	base := strings.TrimSuffix(color, "_anime")
	var st string
	switch base {
	case "blue":
		st = "SUCCESS"
	case "red":
		st = "FAILURE"
	case "yellow":
		st = "UNSTABLE"
	case "aborted":
		st = "ABORTED"
	case "notbuilt":
		st = "NOT_BUILT"
	case "disabled":
		st = "DISABLED"
	case "grey":
		st = "PENDING"
	default:
		st = base
	}
	if base != color {
		return "RUNNING(" + st + ")"
	}
	return st
}

// ---------- jenkins.build ----------

// parseParams 把 KEY=VALUE 列表转成表单；按第一个 "=" 切分，VALUE 允许为空或含 "="。
func parseParams(items []string) (url.Values, error) {
	if len(items) == 0 {
		return nil, nil
	}
	form := url.Values{}
	for _, it := range items {
		k, v, ok := strings.Cut(it, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("构建参数 %q 格式不对，应为 KEY=VALUE", it)
		}
		form.Add(k, v)
	}
	return form, nil
}

// queuePathFromLocation 从触发构建返回的 Location 里取出 /queue/item/N 路径，
// 这样即使 Jenkins 配置的对外地址与 target.url 不同（反向代理等），也走我们自己的 base。
func queuePathFromLocation(loc string) (string, error) {
	i := strings.Index(loc, "/queue/item/")
	if i < 0 {
		return "", fmt.Errorf("响应头 Location %q 不是队列地址", loc)
	}
	p := loc[i:]
	if j := strings.IndexAny(p, "?#"); j >= 0 {
		p = p[:j]
	}
	return strings.TrimRight(p, "/"), nil
}

type queueItem struct {
	Cancelled  bool   `json:"cancelled"`
	Why        string `json:"why"`
	Executable *struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"executable"`
}

// waitQueue 轮询队列项，直到它变成构建（返回构建号与 URL）。
func waitQueue(ctx context.Context, c *Client, queuePath string) (int, string, error) {
	for {
		var qi queueItem
		if err := c.getJSON(ctx, queuePath+"/api/json", nil, &qi); err != nil {
			return 0, "", fmt.Errorf("查询队列项失败：%w", err)
		}
		if qi.Cancelled {
			return 0, "", fmt.Errorf("队列项已被取消")
		}
		if qi.Executable != nil && qi.Executable.Number > 0 {
			return qi.Executable.Number, qi.Executable.URL, nil
		}
		if err := sleepCtx(ctx, pollInterval); err != nil {
			return 0, "", err
		}
	}
}

type buildInfo struct {
	Number            int     `json:"number"`
	URL               string  `json:"url"`
	Result            *string `json:"result"`
	Building          bool    `json:"building"`
	Duration          int64   `json:"duration"`
	EstimatedDuration int64   `json:"estimatedDuration"`
	Timestamp         int64   `json:"timestamp"`
	DisplayName       string  `json:"displayName"`
	Actions           []struct {
		Causes []struct {
			UserID           string `json:"userId"`
			UserName         string `json:"userName"`
			ShortDescription string `json:"shortDescription"`
		} `json:"causes"`
	} `json:"actions"`
}

const buildTree = "number,url,result,building,duration,estimatedDuration,timestamp,displayName,actions[causes[userId,userName,shortDescription]]"

func (b *buildInfo) result() string {
	if b.Result != nil {
		return *b.Result
	}
	if b.Building {
		return "BUILDING"
	}
	return ""
}

// waitBuild 轮询构建，直到结束（building=false 且 result 非空）。
func waitBuild(ctx context.Context, c *Client, bpath string) (*buildInfo, error) {
	for {
		var bi buildInfo
		if err := c.getJSON(ctx, bpath+"/api/json", url.Values{"tree": {"number,url,result,building"}}, &bi); err != nil {
			return nil, fmt.Errorf("查询构建状态失败：%w", err)
		}
		if !bi.Building && bi.Result != nil {
			return &bi, nil
		}
		if err := sleepCtx(ctx, pollInterval); err != nil {
			return nil, err
		}
	}
}

func runBuild(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	name, jp, err := jobArg(req)
	if err != nil {
		return nil, err
	}
	form, err := parseParams(req.Args.Strings("params"))
	if err != nil {
		return nil, err
	}
	wait := req.Args.Bool("wait")
	timeout := req.Args.Int("timeout")
	if timeout <= 0 {
		timeout = 600
	}

	endpoint := "/" + jp + "/build"
	if form != nil {
		endpoint = "/" + jp + "/buildWithParameters"
	}
	resp, err := c.post(ctx, endpoint, form)
	if err != nil {
		return nil, notFoundHint(fmt.Errorf("触发构建 %s 失败：%w", name, err), "job "+name)
	}

	data := map[string]any{"job": name}
	loc := resp.Header.Get("Location")
	if loc == "" {
		data["note"] = "已触发，但 Jenkins 没有返回队列地址，无法得知构建号"
		return &registry.Result{Text: fmt.Sprintf("已触发 %s（未返回队列地址，无法得知构建号）", name), Data: data}, nil
	}
	queuePath, err := queuePathFromLocation(loc)
	if err != nil {
		return nil, fmt.Errorf("触发构建 %s 后无法解析队列地址：%w", name, err)
	}
	data["queue_url"] = c.base + queuePath

	// wait=true 时整个流程（排队+构建）受 timeout 约束；否则只给排队一个较短的窗口。
	limit := queueWait
	if wait {
		limit = time.Duration(timeout) * time.Second
	}
	wctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	number, burl, err := waitQueue(wctx, c, queuePath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			if wait {
				return nil, fmt.Errorf("等待 %s 超时（%d 秒）：任务仍在队列中，队列地址 %s", name, timeout, data["queue_url"])
			}
			data["note"] = "任务仍在排队，尚未分配构建号"
			return &registry.Result{Text: fmt.Sprintf("已触发 %s，仍在排队，队列地址 %s", name, data["queue_url"]), Data: data}, nil
		}
		return nil, fmt.Errorf("构建 %s 已触发，但获取构建号失败：%w", name, err)
	}
	data["number"] = number
	data["url"] = burl
	text := fmt.Sprintf("已触发 %s #%d", name, number)

	if wait {
		bi, err := waitBuild(wctx, c, "/"+jp+"/"+strconv.Itoa(number))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("等待 %s #%d 超时（%d 秒）：构建仍在运行，可用 jenkins.status 继续查看", name, number, timeout)
			}
			return nil, fmt.Errorf("构建 %s #%d 已触发，但等待结果失败：%w", name, number, err)
		}
		data["result"] = bi.result()
		data["building"] = false
		text = fmt.Sprintf("%s #%d 已结束：%s", name, number, bi.result())
	}
	if burl != "" {
		text += "\n" + burl
	}
	return &registry.Result{Text: text, Data: data}, nil
}

// ---------- jenkins.status / last_build ----------

type wfStage struct {
	Name           string `json:"name"`
	Status         string `json:"status"`
	DurationMillis int64  `json:"durationMillis"`
	Error          *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

func runStatus(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	name, bpath, err := buildArg(req)
	if err != nil {
		return nil, err
	}
	var bi buildInfo
	if err := c.getJSON(ctx, bpath+"/api/json", url.Values{"tree": {buildTree}}, &bi); err != nil {
		return nil, notFoundHint(fmt.Errorf("读取构建详情失败：%w", err), "构建 "+name+"/"+req.Args.String("build"))
	}

	dur := bi.Duration
	if bi.Building && bi.Timestamp > 0 {
		dur = time.Now().UnixMilli() - bi.Timestamp
	}
	var starters []string
	seen := map[string]bool{}
	for _, a := range bi.Actions {
		for _, cs := range a.Causes {
			s := cs.UserName
			if s == "" {
				s = cs.UserID
			}
			if s == "" {
				s = cs.ShortDescription
			}
			if s != "" && !seen[s] {
				seen[s] = true
				starters = append(starters, s)
			}
		}
	}
	data := map[string]any{
		"job": name, "number": bi.Number, "result": bi.result(), "building": bi.Building,
		"duration_ms": dur, "timestamp": bi.Timestamp, "started_by": starters, "url": bi.URL,
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s #%d\n结果：%s", name, bi.Number, bi.result())
	if bi.Building {
		b.WriteString("（正在运行）")
	}
	fmt.Fprintf(&b, "\n开始：%s\n耗时：%s\n触发：%s\n地址：%s\n",
		fmtMillis(bi.Timestamp), fmtDur(dur), orDash(strings.Join(starters, "、")), bi.URL)

	// pipeline 才有 wfapi；没有（404 等）就跳过，不当作错误。
	var wf struct {
		Stages []wfStage `json:"stages"`
	}
	if err := c.getJSON(ctx, bpath+"/wfapi/describe", nil, &wf); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	} else {
		var failed []map[string]any
		for _, s := range wf.Stages {
			st := strings.ToUpper(s.Status)
			if st != "FAILED" && st != "UNSTABLE" && st != "ABORTED" && s.Error == nil {
				continue
			}
			msg := ""
			if s.Error != nil {
				msg = s.Error.Message
			}
			failed = append(failed, map[string]any{"name": s.Name, "status": s.Status, "error": msg})
			fmt.Fprintf(&b, "失败 stage：%s [%s]", s.Name, s.Status)
			if msg != "" {
				fmt.Fprintf(&b, " %s", msg)
			}
			b.WriteString("\n")
		}
		data["stages_total"] = len(wf.Stages)
		data["failed_stages"] = failed
	}
	return &registry.Result{Text: b.String(), Data: data}, nil
}

func runLastBuild(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	name, jp, err := jobArg(req)
	if err != nil {
		return nil, err
	}
	var bi buildInfo
	if err := c.getJSON(ctx, "/"+jp+"/lastBuild/api/json",
		url.Values{"tree": {"number,result,building,timestamp,url"}}, &bi); err != nil {
		return nil, notFoundHint(fmt.Errorf("读取最近构建失败：%w", err), "job "+name+" 的构建记录")
	}
	return &registry.Result{Data: map[string]any{
		"job": name, "number": bi.Number, "result": bi.result(), "building": bi.Building,
		"timestamp": bi.Timestamp, "time": fmtMillis(bi.Timestamp), "url": bi.URL,
	}}, nil
}

// ---------- jenkins.log ----------

func runLog(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	name, bpath, err := buildArg(req)
	if err != nil {
		return nil, err
	}
	r, err := c.get(ctx, bpath+"/consoleText", nil, maxLogBytes)
	if err != nil {
		return nil, notFoundHint(fmt.Errorf("读取 %s 日志失败：%w", name, err), "构建 "+name+"/"+req.Args.String("build"))
	}
	res := &registry.Result{Blob: r.Body}
	if n := req.Args.Int("tail"); n > 0 {
		res.Text = tailLines(string(r.Body), n)
	}
	return res, nil
}

// tailLines 返回 s 的最后 n 行（换行统一成 \n，结尾补一个换行）。
func tailLines(s string, n int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimRight(s, "\n")
	if s == "" || n <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n") + "\n"
}

// ---------- jenkins.stop ----------

func runStop(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	name, bpath, err := buildArg(req)
	if err != nil {
		return nil, err
	}
	var bi buildInfo
	if err := c.getJSON(ctx, bpath+"/api/json", url.Values{"tree": {"number,building,result"}}, &bi); err != nil {
		return nil, notFoundHint(fmt.Errorf("读取构建状态失败：%w", err), "构建 "+name+"/"+req.Args.String("build"))
	}
	data := map[string]any{"job": name, "number": bi.Number}
	if !bi.Building {
		data["stopped"] = false
		data["result"] = bi.result()
		return &registry.Result{Text: fmt.Sprintf("%s #%d 已经结束（%s），无需停止", name, bi.Number, bi.result()), Data: data}, nil
	}
	// 用确切构建号停止，避免 lastBuild 在两次请求之间指向别的构建。
	jp := strings.TrimSuffix(bpath, "/"+req.Args.String("build"))
	if _, err := c.post(ctx, jp+"/"+strconv.Itoa(bi.Number)+"/stop", nil); err != nil {
		return nil, fmt.Errorf("停止 %s #%d 失败：%w", name, bi.Number, err)
	}
	data["stopped"] = true
	return &registry.Result{Text: fmt.Sprintf("已请求停止 %s #%d", name, bi.Number), Data: data}, nil
}

// ---------- jenkins.queue ----------

func runQueue(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	var q struct {
		Items []struct {
			ID           int    `json:"id"`
			Why          string `json:"why"`
			Blocked      bool   `json:"blocked"`
			Stuck        bool   `json:"stuck"`
			InQueueSince int64  `json:"inQueueSince"`
			Task         struct {
				Name string `json:"name"`
			} `json:"task"`
		} `json:"items"`
	}
	if err := c.getJSON(ctx, "/queue/api/json",
		url.Values{"tree": {"items[id,why,blocked,stuck,inQueueSince,task[name,url]]"}}, &q); err != nil {
		return nil, fmt.Errorf("读取构建队列失败：%w", err)
	}
	res := &registry.Result{Columns: []string{"id", "task", "blocked", "stuck", "queued_since", "why"}}
	for _, it := range q.Items {
		res.Rows = append(res.Rows, []any{it.ID, it.Task.Name, it.Blocked, it.Stuck, fmtMillis(it.InQueueSince), it.Why})
	}
	return res, nil
}

// ---------- 格式化小工具 ----------

func fmtMillis(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).Format(timeLayout)
}

func fmtDur(ms int64) string {
	if ms <= 0 {
		return "0s"
	}
	return (time.Duration(ms) * time.Millisecond).Round(time.Second).String()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
