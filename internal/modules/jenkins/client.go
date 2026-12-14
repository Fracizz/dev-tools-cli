// Package jenkins 实现 Jenkins 模块：用标准库直接调用 Jenkins REST API，
// 提供 job 列表、触发构建、状态、日志、停止、队列等动作。
package jenkins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// maxBodyBytes 是普通 JSON 响应的体积上限。
	maxBodyBytes = 8 << 20
	// maxLogBytes 是控制台日志的体积上限，超过时报错而不是撑爆内存。
	maxLogBytes = 128 << 20
	// errSnippetBytes 是错误信息里保留的响应体前缀长度。
	errSnippetBytes = 300
)

// HTTPError 表示 Jenkins 返回了非预期的状态码。
type HTTPError struct {
	Method   string
	Path     string
	Status   int
	Location string
	Body     string
}

// Error 实现 error 接口，附带状态码与响应体前若干字节。
func (e *HTTPError) Error() string {
	msg := fmt.Sprintf("Jenkins 返回 HTTP %d（%s %s）", e.Status, e.Method, e.Path)
	switch {
	case e.Status == http.StatusUnauthorized:
		msg += "：认证失败，请检查用户名或 token"
	case e.Status == http.StatusForbidden:
		msg += "：权限不足或 crumb 无效，请检查账号权限与 token"
	case e.Status == http.StatusNotFound:
		msg += "：资源不存在，请检查 job 名与构建号"
	case e.Status >= 300 && e.Status < 400 && e.Location != "":
		msg += "：被重定向到 " + e.Location
	}
	if e.Body != "" {
		msg += "；响应：" + e.Body
	}
	return msg
}

// Client 是一个最小 Jenkins REST 客户端：Basic Auth + 懒获取的 CSRF crumb。
type Client struct {
	base  string
	user  string
	token string
	hc    *http.Client

	mu         sync.Mutex
	crumbDone  bool
	crumbField string
	crumb      string
}

// NewClient 构造客户端。baseURL 为 Jenkins 根地址，尾部 "/" 会被去掉。
func NewClient(baseURL, user, token string) *Client {
	jar, _ := cookiejar.New(nil) // crumb 与 session 绑定，需要保留 cookie
	return &Client{
		base:  strings.TrimRight(baseURL, "/"),
		user:  user,
		token: token,
		hc: &http.Client{
			Timeout: 60 * time.Second,
			Jar:     jar,
			// 不自动跟随重定向：Jenkins 的 POST 成功后常返回 302，跟随只会多发一次无意义的 GET。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Close 关闭空闲连接。
func (c *Client) Close() { c.hc.CloseIdleConnections() }

// response 是一次成功请求的结果。
type response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Ping 用 /api/json?tree=mode 验证地址与凭据是否可用。
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.get(ctx, "/api/json", url.Values{"tree": {"mode"}}, maxBodyBytes)
	var he *HTTPError
	if errors.As(err, &he) && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden) {
		return fmt.Errorf("jenkins 认证失败（HTTP %d）：用户名或 token 不对，或该账号没有读取权限", he.Status)
	}
	if err != nil {
		return fmt.Errorf("连接 Jenkins %s 失败：%w", c.base, err)
	}
	return nil
}

// get 发起 GET 并返回响应体。
func (c *Client) get(ctx context.Context, path string, q url.Values, limit int64) (*response, error) {
	return c.do(ctx, http.MethodGet, path, q, nil, limit)
}

// getJSON 发起 GET 并把响应体解码到 out。
func (c *Client) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	r, err := c.get(ctx, path, q, maxBodyBytes)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(r.Body, out); err != nil {
		return fmt.Errorf("解析 Jenkins 响应 %s 失败：%w", path, err)
	}
	return nil
}

// post 发起带 crumb 的 POST；form 可为 nil。
func (c *Client) post(ctx context.Context, path string, form url.Values) (*response, error) {
	return c.do(ctx, http.MethodPost, path, nil, form, maxBodyBytes)
}

// do 执行请求。2xx 视为成功；POST 额外接受非登录页的 3xx（Jenkins 常以 302 回应写操作）。
// POST 遇到 crumb 失效的 403 时，刷新 crumb 后重试一次。
func (c *Client) do(ctx context.Context, method, path string, q, form url.Values, limit int64) (*response, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	for attempt := 0; ; attempt++ {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequestWithContext(ctx, method, u, body)
		if err != nil {
			return nil, fmt.Errorf("构造请求 %s %s 失败：%w", method, path, err)
		}
		if c.user != "" || c.token != "" {
			req.SetBasicAuth(c.user, c.token)
		}
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		usedCrumb := false
		if method == http.MethodPost {
			field, crumb, err := c.getCrumb(ctx)
			if err != nil {
				return nil, err
			}
			if crumb != "" {
				req.Header.Set(field, crumb)
				usedCrumb = true
			}
		}

		resp, err := c.hc.Do(req)
		if err != nil {
			return nil, fmt.Errorf("请求 %s %s 失败：%w", method, path, err)
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, fmt.Errorf("读取响应 %s %s 失败：%w", method, path, rerr)
		}
		if int64(len(data)) > limit {
			return nil, fmt.Errorf("响应 %s %s 超过 %d MiB 上限", method, path, limit>>20)
		}

		loc := resp.Header.Get("Location")
		ok := resp.StatusCode >= 200 && resp.StatusCode < 300
		if method == http.MethodPost && resp.StatusCode >= 300 && resp.StatusCode < 400 && !strings.Contains(loc, "/login") {
			ok = true
		}
		if ok {
			return &response{Status: resp.StatusCode, Header: resp.Header, Body: data}, nil
		}
		if usedCrumb && attempt == 0 && resp.StatusCode == http.StatusForbidden &&
			strings.Contains(strings.ToLower(string(data)), "crumb") {
			c.resetCrumb()
			continue
		}
		return nil, &HTTPError{Method: method, Path: path, Status: resp.StatusCode, Location: loc, Body: snippet(data)}
	}
}

// getCrumb 懒获取 CSRF crumb：首次 POST 前请求一次；404 表示 Jenkins 关闭了 crumb，静默忽略。
func (c *Client) getCrumb(ctx context.Context) (field, crumb string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.crumbDone {
		return c.crumbField, c.crumb, nil
	}
	var out struct {
		Field string `json:"crumbRequestField"`
		Crumb string `json:"crumb"`
	}
	r, err := c.get(ctx, "/crumbIssuer/api/json", nil, maxBodyBytes)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			c.crumbDone = true
			return "", "", nil
		}
		return "", "", fmt.Errorf("获取 CSRF crumb 失败：%w", err)
	}
	if err := json.Unmarshal(r.Body, &out); err != nil {
		return "", "", fmt.Errorf("解析 crumb 响应失败：%w", err)
	}
	c.crumbDone = true
	c.crumbField, c.crumb = out.Field, out.Crumb
	return c.crumbField, c.crumb, nil
}

func (c *Client) resetCrumb() {
	c.mu.Lock()
	c.crumbDone = false
	c.mu.Unlock()
}

// snippet 把响应体压成单行并截取前 errSnippetBytes 字节（按 rune 边界）。
func snippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) <= errSnippetBytes {
		return s
	}
	cut := errSnippetBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

// jobPath 把 job 名转成 REST 路径：a/b/c -> job/a/job/b/job/c。
// 各段会做 URL 转义；空名返回空串。前后及重复的 "/" 会被忽略。
func jobPath(name string) string {
	var parts []string
	for _, seg := range strings.Split(name, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		parts = append(parts, "job/"+url.PathEscape(seg))
	}
	return strings.Join(parts, "/")
}

// sleepCtx 睡眠 d，ctx 取消时提前返回其错误。
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
