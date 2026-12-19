package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// pollInterval 是等待流水线结束时的轮询间隔，做成变量以便测试缩短。
var pollInterval = 5 * time.Second

const (
	timeLayout   = "2006-01-02 15:04:05"
	defaultLimit = 20
	// maxLimit 是列表类动作最多返回的条数。
	maxLimit = 1000
)

// dialer 由 ssh 模块的连接对象实现。
type dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// Register 把 GitLab 模块的动词注册进 registry，并登记 kind=gitlab 的连接解析器。
func Register(a *app.App, r *registry.Registry) {
	a.SetResolver(profile.KindGitLab, newResolver(a))

	project := registry.Param{Name: "project", Type: registry.TString, Required: true, Positional: true,
		Desc: "项目路径（如 group/app）或数字 ID"}
	limit := registry.Param{Name: "limit", Type: registry.TInt, Default: defaultLimit, Desc: "最多返回的条数，上限 1000"}

	reg := func(name, desc string, write bool, params []registry.Param, run registry.RunFunc) {
		r.Register(&registry.Action{
			Module: "gitlab", Name: name, Desc: desc, Params: params,
			NeedTarget: true, TargetKind: string(profile.KindGitLab), Write: write, Run: run,
		})
	}

	reg("projects", "列出项目，按最近活动排序", false, []registry.Param{
		{Name: "search", Type: registry.TString, Desc: "按名称或路径搜索"},
		{Name: "all", Type: registry.TBool, Default: false, Desc: "包含自己不是成员的可见项目；默认只列自己参与的"},
		limit,
	}, runProjects)

	reg("mrs", "列出项目的合并请求，按更新时间排序", false, []registry.Param{
		project,
		{Name: "state", Type: registry.TString, Default: "opened", Desc: "opened | closed | merged | locked | all"},
		{Name: "author", Type: registry.TString, Desc: "按作者用户名筛选"},
		{Name: "target_branch", Type: registry.TString, Desc: "按目标分支筛选"},
		limit,
	}, runMRs)

	reg("mr", "查看一个合并请求：状态、能否合并、最新流水线", false, []registry.Param{
		project,
		{Name: "iid", Type: registry.TString, Required: true, Positional: true, Desc: "合并请求编号（页面上 ! 后面的数字）"},
	}, runMR)

	reg("pipelines", "列出项目的流水线，最新的在前", false, []registry.Param{
		project,
		{Name: "ref", Type: registry.TString, Desc: "按分支或标签筛选"},
		{Name: "status", Type: registry.TString, Desc: "按状态筛选，如 running、success、failed"},
		limit,
	}, runPipelines)

	reg("pipeline", "查看一条流水线及其全部作业（含作业 ID，供 job_log 使用）", false, []registry.Param{
		project,
		{Name: "id", Type: registry.TString, Default: "latest", Desc: "流水线 ID，latest 表示最新一条"},
		{Name: "ref", Type: registry.TString, Desc: "id 为 latest 时，只看该分支或标签"},
	}, runPipeline)

	reg("job_log", "读取作业日志（tail>0 时只显示末尾 N 行，完整日志落盘）", false, []registry.Param{
		project,
		{Name: "job", Type: registry.TString, Required: true, Positional: true, Desc: "作业 ID"},
		{Name: "tail", Type: registry.TInt, Default: 200, Desc: "只返回末尾 N 行；0 表示全部"},
	}, runJobLog)

	wait := registry.Param{Name: "wait", Type: registry.TBool, Default: false, Desc: "等待流水线结束并返回最终状态"}
	timeout := registry.Param{Name: "timeout", Type: registry.TInt, Default: 1800, Desc: "wait 时的最长等待秒数"}

	reg("run_pipeline", "在指定分支或标签上触发流水线", true, []registry.Param{
		project,
		{Name: "ref", Type: registry.TString, Required: true, Desc: "分支或标签"},
		// 变量常用来传凭据，记录里只留变量名（见下面的 payload）。
		{Name: "vars", Type: registry.TStringSlice, Desc: "流水线变量，形如 KEY=VALUE，可重复", Secret: true},
		wait, timeout,
	}, runRunPipeline)

	reg("retry_pipeline", "重试流水线里失败或被取消的作业", true, []registry.Param{
		project,
		{Name: "id", Type: registry.TString, Required: true, Positional: true, Desc: "流水线 ID"},
		wait, timeout,
	}, runRetryPipeline)

	reg("create_mr", "创建合并请求", true, []registry.Param{
		project,
		{Name: "source_branch", Type: registry.TString, Required: true, Desc: "源分支"},
		{Name: "target_branch", Type: registry.TString, Desc: "目标分支，默认为项目的默认分支"},
		{Name: "title", Type: registry.TString, Required: true, Desc: "标题；以 Draft: 开头即为草稿"},
		{Name: "description", Type: registry.TString, Desc: "描述，支持 Markdown"},
		{Name: "remove_source_branch", Type: registry.TBool, Default: false, Desc: "合并后删除源分支"},
		{Name: "squash", Type: registry.TBool, Default: false, Desc: "合并时压缩提交"},
	}, runCreateMR)

	a.SetPayload("gitlab.projects", func(q *registry.Request) string { return q.Args.String("search") })
	for name, keys := range map[string][]string{
		"mrs": {"state", "author", "target_branch"}, "mr": {"iid"}, "pipelines": {"ref", "status"},
		"pipeline": {"id", "ref"}, "job_log": {"job"}, "retry_pipeline": {"id"},
		"create_mr": {"source_branch", "target_branch", "title"},
	} {
		a.SetPayload("gitlab."+name, func(q *registry.Request) string { return payload(q, keys...) })
	}
	a.SetPayload("gitlab.run_pipeline", func(q *registry.Request) string {
		s := payload(q, "ref")
		var names []string
		for _, v := range q.Args.Strings("vars") {
			k, _, _ := strings.Cut(v, "=")
			names = append(names, k)
		}
		if len(names) > 0 {
			s += " vars=" + strings.Join(names, ",")
		}
		return s
	})
}

// payload 拼出 "group/app ref=main status=failed" 形式的内容，供策略匹配与检索。
func payload(q *registry.Request, keys ...string) string {
	s := q.Args.String("project")
	for _, k := range keys {
		if v := text(q.Args[k]); v != "" {
			s += " " + k + "=" + v
		}
	}
	return s
}

// text 把参数转成字符串：MCP 客户端常把编号类参数传成 JSON 数字。
func text(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func newResolver(a *app.App) app.Resolver {
	return func(ctx context.Context, t *profile.Target, _ *profile.Config) (any, func(), error) {
		if strings.TrimSpace(t.URL) == "" {
			return nil, nil, fmt.Errorf("目标 %q 没有配置 url", t.Name)
		}
		token, err := profile.Secret(t.Token)
		if err != nil {
			return nil, nil, fmt.Errorf("目标 %q 的 token 解析失败：%w", t.Name, err)
		}
		if token == "" {
			return nil, nil, fmt.Errorf("目标 %q 没有配置 token", t.Name)
		}
		var dial dialFunc
		var closeTunnel func()
		if t.Tunnel != "" {
			conn, closeFn, err := a.Resolve(ctx, t.Tunnel)
			if err != nil {
				return nil, nil, fmt.Errorf("目标 %q 的跳板 %q 连接失败：%w", t.Name, t.Tunnel, err)
			}
			d, ok := conn.(dialer)
			if !ok {
				if closeFn != nil {
					closeFn()
				}
				return nil, nil, fmt.Errorf("目标 %q 的跳板 %q 不是 ssh 类型", t.Name, t.Tunnel)
			}
			dial, closeTunnel = d.DialContext, closeFn
		}
		c := NewClient(t.URL, token, dial)
		closeAll := func() {
			c.Close()
			if closeTunnel != nil {
				closeTunnel()
			}
		}
		if err := c.Ping(ctx); err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("目标 %q：%w", t.Name, err)
		}
		return c, closeAll, nil
	}
}

func clientOf(req *registry.Request) (*Client, error) {
	c, ok := req.Resolved.(*Client)
	if !ok || c == nil {
		return nil, fmt.Errorf("目标 %q 不是可用的 GitLab 连接", req.Target)
	}
	return c, nil
}

// open 取出客户端与项目 API 路径，是各项目级动作的公共开头。
func open(req *registry.Request) (*Client, string, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, "", err
	}
	p := strings.Trim(text(req.Args["project"]), "/")
	if p == "" {
		return nil, "", errors.New("project 不能为空")
	}
	return c, "/projects/" + url.PathEscape(p), nil
}

// idArg 取编号类参数，必须是正整数（也避免把任意内容拼进 URL 路径）。
func idArg(req *registry.Request, key string) (string, error) {
	s := strings.TrimLeft(text(req.Args[key]), "!#")
	if n, err := strconv.ParseInt(s, 10, 64); err != nil || n <= 0 {
		return "", fmt.Errorf("参数 %s 应为数字编号，收到 %q", key, s)
	}
	return s, nil
}

func limitArg(req *registry.Request) int {
	n := req.Args.Int("limit")
	if n <= 0 {
		n = defaultLimit
	}
	return min(n, maxLimit)
}

// query 用参数构造查询串，空值省略。
func query(req *registry.Request, pairs map[string]string) url.Values {
	q := url.Values{}
	for api, arg := range pairs {
		if v := text(req.Args[arg]); v != "" {
			q.Set(api, v)
		}
	}
	return q
}

func moreNote(more bool, n int) string {
	if !more {
		return ""
	}
	return fmt.Sprintf("仅显示前 %d 条，用 --limit 查看更多", n)
}

// ---------- 项目 ----------

type projectInfo struct {
	ID            int64  `json:"id"`
	Path          string `json:"path_with_namespace"`
	DefaultBranch string `json:"default_branch"`
	LastActivity  string `json:"last_activity_at"`
	WebURL        string `json:"web_url"`
}

func runProjects(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	q := query(req, map[string]string{"search": "search"})
	q.Set("simple", "true")
	q.Set("order_by", "last_activity_at")
	if q.Get("search") != "" {
		q.Set("search_namespaces", "true")
	}
	if !req.Args.Bool("all") {
		q.Set("membership", "true")
	}
	items, more, err := list[projectInfo](ctx, c, "/projects", q, limitArg(req))
	if err != nil {
		return nil, fmt.Errorf("列出项目失败：%w", err)
	}
	res := &registry.Result{Columns: []string{"id", "project", "default_branch", "last_activity", "url"}, Text: moreNote(more, len(items))}
	for _, p := range items {
		res.Rows = append(res.Rows, []any{p.ID, p.Path, p.DefaultBranch, fmtTime(p.LastActivity), p.WebURL})
	}
	return res, nil
}

// ---------- 合并请求 ----------

type user struct {
	Username string `json:"username"`
}

type mergeRequest struct {
	IID                 int64         `json:"iid"`
	Title               string        `json:"title"`
	Description         string        `json:"description"`
	State               string        `json:"state"`
	Draft               bool          `json:"draft"`
	SourceBranch        string        `json:"source_branch"`
	TargetBranch        string        `json:"target_branch"`
	Author              user          `json:"author"`
	Reviewers           []user        `json:"reviewers"`
	MergeStatus         string        `json:"merge_status"`
	DetailedMergeStatus string        `json:"detailed_merge_status"`
	HasConflicts        bool          `json:"has_conflicts"`
	UpdatedAt           string        `json:"updated_at"`
	WebURL              string        `json:"web_url"`
	HeadPipeline        *pipelineInfo `json:"head_pipeline"`
}

func runMRs(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, base, err := open(req)
	if err != nil {
		return nil, err
	}
	q := query(req, map[string]string{"state": "state", "author_username": "author", "target_branch": "target_branch"})
	q.Set("order_by", "updated_at")
	items, more, err := list[mergeRequest](ctx, c, base+"/merge_requests", q, limitArg(req))
	if err != nil {
		return nil, fmt.Errorf("列出合并请求失败：%w", err)
	}
	res := &registry.Result{Columns: []string{"iid", "title", "state", "draft", "author", "source", "into", "updated", "url"},
		Text: moreNote(more, len(items))}
	for _, m := range items {
		res.Rows = append(res.Rows, []any{m.IID, m.Title, m.State, m.Draft, m.Author.Username,
			m.SourceBranch, m.TargetBranch, fmtTime(m.UpdatedAt), m.WebURL})
	}
	return res, nil
}

func runMR(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, base, err := open(req)
	if err != nil {
		return nil, err
	}
	iid, err := idArg(req, "iid")
	if err != nil {
		return nil, err
	}
	var m mergeRequest
	if err := c.getJSON(ctx, base+"/merge_requests/"+iid, nil, &m); err != nil {
		return nil, fmt.Errorf("读取合并请求 !%s 失败：%w", iid, err)
	}
	// detailed_merge_status 自 GitLab 15.6 起提供，旧版本退回 merge_status。
	status := m.DetailedMergeStatus
	if status == "" {
		status = m.MergeStatus
	}
	var reviewers []string
	for _, u := range m.Reviewers {
		reviewers = append(reviewers, u.Username)
	}
	data := map[string]any{
		"iid": m.IID, "title": m.Title, "description": m.Description, "state": m.State, "draft": m.Draft,
		"author": m.Author.Username, "reviewers": reviewers, "source_branch": m.SourceBranch,
		"target_branch": m.TargetBranch, "merge_status": status, "has_conflicts": m.HasConflicts,
		"updated_at": m.UpdatedAt, "url": m.WebURL,
	}
	pipe := "-"
	if p := m.HeadPipeline; p != nil {
		pipe = fmt.Sprintf("#%d %s", p.ID, p.Status)
		data["pipeline"] = p.data()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "!%d %s\n状态：%s", m.IID, m.Title, m.State)
	if m.Draft {
		b.WriteString("（草稿）")
	}
	fmt.Fprintf(&b, "\n分支：%s -> %s\n作者：%s\n评审：%s\n合并检查：%s\n流水线：%s\n更新：%s\n地址：%s\n",
		m.SourceBranch, m.TargetBranch, m.Author.Username, orDash(strings.Join(reviewers, "、")),
		orDash(status), pipe, fmtTime(m.UpdatedAt), m.WebURL)
	if m.HasConflicts {
		b.WriteString("存在合并冲突\n")
	}
	if d := strings.TrimSpace(m.Description); d != "" {
		b.WriteString("\n" + d + "\n")
	}
	return &registry.Result{Text: b.String(), Data: data}, nil
}

func runCreateMR(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, base, err := open(req)
	if err != nil {
		return nil, err
	}
	into := req.Args.String("target_branch")
	if into == "" {
		var p projectInfo
		if err := c.getJSON(ctx, base, nil, &p); err != nil {
			return nil, fmt.Errorf("读取项目默认分支失败：%w", err)
		}
		if into = p.DefaultBranch; into == "" {
			return nil, errors.New("项目没有默认分支，请指定 target_branch")
		}
	}
	body := map[string]any{
		"source_branch": req.Args.String("source_branch"), "target_branch": into, "title": req.Args.String("title"),
	}
	if d := req.Args.String("description"); d != "" {
		body["description"] = d
	}
	// 只在用户要求时才发送，否则会盖掉项目自己的默认设置。
	for _, k := range []string{"remove_source_branch", "squash"} {
		if req.Args.Bool(k) {
			body[k] = true
		}
	}
	var m mergeRequest
	if err := c.postJSON(ctx, base+"/merge_requests", body, &m); err != nil {
		return nil, fmt.Errorf("创建合并请求失败：%w", err)
	}
	return &registry.Result{
		Text: fmt.Sprintf("已创建 !%d %s（%s -> %s）\n%s", m.IID, m.Title, m.SourceBranch, m.TargetBranch, m.WebURL),
		Data: map[string]any{"iid": m.IID, "title": m.Title, "state": m.State, "draft": m.Draft,
			"source_branch": m.SourceBranch, "target_branch": m.TargetBranch, "url": m.WebURL},
	}, nil
}

// ---------- 流水线 ----------

type pipelineInfo struct {
	ID        int64   `json:"id"`
	Status    string  `json:"status"`
	Source    string  `json:"source"`
	Ref       string  `json:"ref"`
	SHA       string  `json:"sha"`
	Duration  float64 `json:"duration"`
	CreatedAt string  `json:"created_at"`
	WebURL    string  `json:"web_url"`
}

func (p *pipelineInfo) data() map[string]any {
	return map[string]any{"id": p.ID, "status": p.Status, "source": p.Source, "ref": p.Ref, "sha": p.SHA,
		"duration_s": p.Duration, "created_at": p.CreatedAt, "url": p.WebURL}
}

type jobInfo struct {
	ID            int64   `json:"id"`
	Name          string  `json:"name"`
	Stage         string  `json:"stage"`
	Status        string  `json:"status"`
	AllowFailure  bool    `json:"allow_failure"`
	Duration      float64 `json:"duration"`
	FailureReason string  `json:"failure_reason"`
}

func runPipelines(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, base, err := open(req)
	if err != nil {
		return nil, err
	}
	items, more, err := list[pipelineInfo](ctx, c, base+"/pipelines",
		query(req, map[string]string{"ref": "ref", "status": "status"}), limitArg(req))
	if err != nil {
		return nil, fmt.Errorf("列出流水线失败：%w", err)
	}
	res := &registry.Result{Columns: []string{"id", "status", "source", "ref", "sha", "created", "url"}, Text: moreNote(more, len(items))}
	for _, p := range items {
		res.Rows = append(res.Rows, []any{p.ID, p.Status, p.Source, p.Ref, shortSHA(p.SHA), fmtTime(p.CreatedAt), p.WebURL})
	}
	return res, nil
}

func runPipeline(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, base, err := open(req)
	if err != nil {
		return nil, err
	}
	var id string
	ref := req.Args.String("ref")
	if text(req.Args["id"]) == "latest" {
		items, _, err := list[pipelineInfo](ctx, c, base+"/pipelines", query(req, map[string]string{"ref": "ref"}), 1)
		if err != nil {
			return nil, fmt.Errorf("查询最新流水线失败：%w", err)
		}
		if len(items) == 0 {
			return nil, errors.New("没有符合条件的流水线")
		}
		id = strconv.FormatInt(items[0].ID, 10)
	} else {
		if ref != "" {
			return nil, errors.New("ref 只在 id 为 latest 时有效")
		}
		if id, err = idArg(req, "id"); err != nil {
			return nil, err
		}
	}
	var p pipelineInfo
	if err := c.getJSON(ctx, base+"/pipelines/"+id, nil, &p); err != nil {
		return nil, fmt.Errorf("读取流水线 %s 失败：%w", id, err)
	}
	jobs, more, err := list[jobInfo](ctx, c, base+"/pipelines/"+id+"/jobs", nil, maxLimit)
	if err != nil {
		return nil, fmt.Errorf("读取流水线 %s 的作业失败：%w", id, err)
	}
	res := &registry.Result{Columns: []string{"job", "name", "stage", "status", "duration", "reason"}, Data: p.data()}
	for _, j := range jobs {
		st := j.Status
		if st == "failed" && j.AllowFailure {
			st = "failed(允许失败)"
		}
		res.Rows = append(res.Rows, []any{j.ID, j.Name, j.Stage, st, fmtSeconds(j.Duration), j.FailureReason})
	}
	res.Text = fmt.Sprintf("流水线 #%d %s，%s@%s，来源 %s，耗时 %s，创建于 %s\n%s",
		p.ID, p.Status, p.Ref, shortSHA(p.SHA), p.Source, fmtSeconds(p.Duration), fmtTime(p.CreatedAt), p.WebURL)
	if more {
		res.Text += fmt.Sprintf("\n作业过多，仅显示前 %d 个", len(jobs))
	}
	return res, nil
}

func runRunPipeline(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, base, err := open(req)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"ref": req.Args.String("ref")}
	var vars []map[string]string
	for i, kv := range req.Args.Strings("vars") {
		k, v, ok := strings.Cut(kv, "=")
		if k = strings.TrimSpace(k); !ok || k == "" {
			// 不回显内容：这一项可能是误拆的凭据。
			return nil, fmt.Errorf("第 %d 个流水线变量格式不对，应为 KEY=VALUE", i+1)
		}
		vars = append(vars, map[string]string{"key": k, "value": v})
	}
	if len(vars) > 0 {
		body["variables"] = vars
	}
	var p pipelineInfo
	if err := c.postJSON(ctx, base+"/pipeline", body, &p); err != nil {
		return nil, fmt.Errorf("触发流水线失败：%w", err)
	}
	return finish(ctx, c, base, &p, "已触发", req)
}

func runRetryPipeline(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, base, err := open(req)
	if err != nil {
		return nil, err
	}
	id, err := idArg(req, "id")
	if err != nil {
		return nil, err
	}
	var p pipelineInfo
	if err := c.postJSON(ctx, base+"/pipelines/"+id+"/retry", nil, &p); err != nil {
		return nil, fmt.Errorf("重试流水线 %s 失败：%w", id, err)
	}
	return finish(ctx, c, base, &p, "已重试", req)
}

// finished 判断流水线是否不会再自行推进；manual 表示在等人点击，等下去没有意义。
func finished(status string) bool {
	switch status {
	case "success", "failed", "canceled", "skipped", "manual":
		return true
	}
	return false
}

// finish 生成触发/重试的结果，wait 时轮询到流水线结束。
func finish(ctx context.Context, c *Client, base string, p *pipelineInfo, verb string, req *registry.Request) (*registry.Result, error) {
	if !req.Args.Bool("wait") {
		return &registry.Result{Text: fmt.Sprintf("%s #%d（%s，%s）\n%s", verb, p.ID, p.Ref, p.Status, p.WebURL), Data: p.data()}, nil
	}
	secs := req.Args.Int("timeout")
	if secs <= 0 {
		secs = 1800
	}
	wctx, cancel := context.WithTimeout(ctx, time.Duration(secs)*time.Second)
	defer cancel()
	path := base + "/pipelines/" + strconv.FormatInt(p.ID, 10)
	for {
		// 先等一轮再查：刚重试时返回的可能还是上一次的失败状态。
		select {
		case <-wctx.Done():
		case <-time.After(pollInterval):
		}
		var cur pipelineInfo
		err := wctx.Err()
		if err == nil {
			err = c.getJSON(wctx, path, nil, &cur)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if wctx.Err() != nil {
				return nil, fmt.Errorf("%s #%d，但等待超过 %d 秒仍未结束，可用 gitlab.pipeline 继续查看", verb, p.ID, secs)
			}
			return nil, fmt.Errorf("%s #%d，但查询状态失败：%w", verb, p.ID, err)
		}
		if finished(cur.Status) {
			return &registry.Result{Text: fmt.Sprintf("流水线 #%d 已结束：%s\n%s", cur.ID, cur.Status, cur.WebURL), Data: cur.data()}, nil
		}
	}
}

// ---------- 作业日志 ----------

func runJobLog(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, base, err := open(req)
	if err != nil {
		return nil, err
	}
	id, err := idArg(req, "job")
	if err != nil {
		return nil, err
	}
	data, _, err := c.do(ctx, http.MethodGet, base+"/jobs/"+id+"/trace", nil, nil, maxLogBytes)
	if err != nil {
		return nil, fmt.Errorf("读取作业 %s 的日志失败：%w", id, err)
	}
	if len(data) == 0 {
		return &registry.Result{Text: "作业还没有日志"}, nil
	}
	clean := cleanLog(string(data))
	res := &registry.Result{Blob: []byte(clean)}
	if n := req.Args.Int("tail"); n > 0 {
		res.Text = tailLines(clean, n)
	}
	return res, nil
}

var (
	logSection = regexp.MustCompile(`section_(?:start|end):\d+:[^\r\n]*\r?`)
	logANSI    = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
)

// cleanLog 去掉 GitLab 的折叠标记与终端颜色码，换行统一成 \n。
func cleanLog(s string) string {
	s = logSection.ReplaceAllString(s, "")
	s = logANSI.ReplaceAllString(s, "")
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// tailLines 返回 s 的最后 n 行，结尾补一个换行。
func tailLines(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n") + "\n"
}

// ---------- 格式化 ----------

func fmtTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format(timeLayout)
}

func fmtSeconds(s float64) string {
	if s <= 0 {
		return "-"
	}
	return (time.Duration(s) * time.Second).String()
}

func shortSHA(s string) string {
	return s[:min(len(s), 8)]
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
