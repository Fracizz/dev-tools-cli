// Package gitlab 实现 GitLab 模块：用标准库直接调用 REST API v4，
// 提供项目、合并请求、流水线、作业日志的查询，以及触发/重试流水线和创建合并请求。
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// maxBodyBytes 是普通 JSON 响应的体积上限。
	maxBodyBytes = 16 << 20
	// maxLogBytes 是作业日志的体积上限。
	maxLogBytes = 128 << 20
	// errSnippetBytes 是错误信息里保留的响应体前缀长度。
	errSnippetBytes = 300
	// maxPerPage 是 GitLab 允许的单页最大条数。
	maxPerPage = 100
)

// HTTPError 表示 GitLab 返回了非 2xx 状态码。
type HTTPError struct {
	Method   string
	Path     string
	Status   int
	Location string
	Message  string
}

// Error 实现 error 接口。
func (e *HTTPError) Error() string {
	msg := fmt.Sprintf("GitLab 返回 HTTP %d（%s %s）", e.Status, e.Method, e.Path)
	switch {
	case e.Status == http.StatusUnauthorized:
		msg += "：认证失败，请检查 token 是否正确或已过期"
	case e.Status == http.StatusForbidden:
		msg += "：权限不足，请检查 token 的 scope 与账号在该项目里的角色"
	case e.Status == http.StatusNotFound:
		msg += "：资源不存在，或当前 token 无权查看"
	case e.Status >= 300 && e.Status < 400:
		msg += "：被重定向到 " + e.Location + "，请检查目标 url 的协议与域名"
	}
	if e.Message != "" {
		msg += "；响应：" + e.Message
	}
	return msg
}

// Client 是最小 GitLab REST 客户端。
type Client struct {
	base  string
	token string
	hc    *http.Client
}

// dialFunc 是自定义拨号函数，经 SSH 跳板连接时使用。
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// NewClient 构造客户端。baseURL 为 GitLab 根地址，允许带子路径或 /api/v4 后缀；dial 可为 nil。
func NewClient(baseURL, token string, dial dialFunc) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if dial != nil {
		tr.DialContext = dial
		tr.Proxy = nil // 已指定跳板，不再走环境变量里的代理
	}
	base := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/api/v4")
	return &Client{
		base:  base + "/api/v4",
		token: token,
		hc: &http.Client{
			Timeout:   60 * time.Second,
			Transport: tr,
			// 只对 GET 跟随同源重定向（项目改名后的 301）。
			// 跨域会把 token 头发给别人；POST 被 301 会悄悄变成 GET，看起来成功其实什么都没做。
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				first := via[0]
				if len(via) > 5 || first.Method != http.MethodGet ||
					req.URL.Scheme != first.URL.Scheme || req.URL.Host != first.URL.Host {
					return http.ErrUseLastResponse
				}
				return nil
			},
		},
	}
}

// Close 关闭空闲连接。
func (c *Client) Close() { c.hc.CloseIdleConnections() }

// Ping 验证地址与凭据。
func (c *Client) Ping(ctx context.Context) error {
	var v struct {
		Version string `json:"version"`
	}
	err := c.getJSON(ctx, "/version", nil, &v)
	var he *HTTPError
	if errors.As(err, &he) && he.Status == http.StatusForbidden {
		// token 有效，只是 scope 不含 /version；具体动作自会报出准确的权限错误。
		return nil
	}
	if err != nil {
		return fmt.Errorf("连接 GitLab 失败：%w", err)
	}
	if v.Version == "" {
		return fmt.Errorf("%s 返回的不是 GitLab 版本信息，请检查 url", c.base)
	}
	return nil
}

// do 发起请求并返回响应体与响应头；body 非 nil 时以 JSON 发送。
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body any, limit int64) ([]byte, http.Header, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, fmt.Errorf("序列化请求体：%w", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, nil, fmt.Errorf("构造请求 %s %s 失败：%w", method, path, err)
	}
	req.Header.Set("PRIVATE-TOKEN", c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("请求 %s %s 失败：%w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("读取响应 %s %s 失败：%w", method, path, err)
	}
	if int64(len(data)) > limit {
		return nil, nil, fmt.Errorf("响应 %s %s 超过 %d MiB 上限", method, path, limit>>20)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, &HTTPError{Method: method, Path: path, Status: resp.StatusCode,
			Location: resp.Header.Get("Location"), Message: errorMessage(data)}
	}
	return data, resp.Header, nil
}

func (c *Client) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	data, _, err := c.do(ctx, http.MethodGet, path, q, nil, maxBodyBytes)
	if err != nil {
		return err
	}
	return decode(path, data, out)
}

func (c *Client) postJSON(ctx context.Context, path string, body, out any) error {
	data, _, err := c.do(ctx, http.MethodPost, path, nil, body, maxBodyBytes)
	if err != nil {
		return err
	}
	return decode(path, data, out)
}

func decode(path string, data []byte, out any) error {
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("解析 GitLab 响应 %s 失败（url 是否指向 GitLab？）：%w", path, err)
	}
	return nil
}

// list 按页读取列表，最多 limit 条；more 表示后面还有没取回的数据。
func list[T any](ctx context.Context, c *Client, path string, q url.Values, limit int) (items []T, more bool, err error) {
	if q == nil {
		q = url.Values{}
	}
	// 页大小在翻页过程中不能变，否则会漏数据或重复。
	q.Set("per_page", strconv.Itoa(min(limit, maxPerPage)))
	for page := "1"; page != ""; {
		q.Set("page", page)
		data, hdr, err := c.do(ctx, http.MethodGet, path, q, nil, maxBodyBytes)
		if err != nil {
			return nil, false, err
		}
		var batch []T
		if err := decode(path, data, &batch); err != nil {
			return nil, false, err
		}
		items = append(items, batch...)
		page = hdr.Get("X-Next-Page")
		if len(items) >= limit {
			return items[:limit], page != "" || len(items) > limit, nil
		}
		if len(batch) == 0 {
			break
		}
	}
	return items, false, nil
}

// errorMessage 从响应体取出 message / error 字段；不是 JSON 时取前缀。
// message 可能是字符串、数组或「字段 -> 错误列表」，后两者原样转成 JSON。
func errorMessage(data []byte) string {
	var e struct {
		Message any    `json:"message"`
		Error   string `json:"error"`
		Desc    string `json:"error_description"`
	}
	if json.Unmarshal(data, &e) == nil {
		switch m := e.Message.(type) {
		case string:
			return m
		case nil:
			if e.Error != "" {
				return strings.TrimSpace(e.Error + " " + e.Desc)
			}
		default:
			b, _ := json.Marshal(m)
			return string(b)
		}
	}
	s := strings.Join(strings.Fields(string(data)), " ")
	if len(s) <= errSnippetBytes {
		return s
	}
	return strings.ToValidUTF8(s[:errSnippetBytes], "") + "…"
}
