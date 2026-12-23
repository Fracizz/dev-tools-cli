// Package update 从研发测试平台的「工具发版」查询、下载并安装 devx 的新版本。
// 平台接口公开，无需登录；平台地址由内部构建注入或在配置里指定，公开构建默认不联网。
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// DefaultURL 是平台 API 根地址（形如 https://host/api），由 tools/publish 经 ldflags 注入。
var DefaultURL string

const (
	// ToolCode 是 devx 在平台工具发版里的编码。
	ToolCode = "devx"
	// PackageKind 是发版索引里主程序包的类型。
	PackageKind = "install"

	apiPath         = "/api_utils/tool-releases"
	queryTimeout    = 15 * time.Second
	downloadTimeout = 30 * time.Minute
	maxListSize     = 16 << 20
)

// ErrNotConfigured 表示没有可用的平台地址。
var ErrNotConfigured = errors.New("未配置升级源：在 config.yaml 里设置 update.url，或设置环境变量 DEVX_UPDATE_URL")

var sharePath = regexp.MustCompile(`/api_utils/tool-releases/s/([A-Za-z0-9_-]+)/?$`)

// Release 是一个适用于本机平台的新版本。
type Release struct {
	Version string `json:"version"`
	Note    string `json:"note,omitempty"`
	Size    int64  `json:"size"`

	sha256 string
	code   string
}

// Client 访问平台的工具发版接口。
type Client struct {
	base string
	hc   *http.Client
}

// New 构造客户端。地址优先级：环境变量 DEVX_UPDATE_URL > configured（配置文件）> 构建时注入的默认值。
func New(configured string) (*Client, error) {
	base := DefaultURL
	if configured != "" {
		base = configured
	}
	if v := os.Getenv("DEVX_UPDATE_URL"); v != "" {
		base = v
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil, ErrNotConfigured
	}
	if u, err := url.Parse(base); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("升级源地址无效，应为完整的 API 根地址，例如 https://example.com/api")
	}
	return &Client{base: base, hc: &http.Client{}}, nil
}

// IsRelease 判断 version 是否为发布版本号；本地构建（dev）无法比较新旧。
func IsRelease(version string) bool { return semver.IsValid("v" + version) }

// Newer 判断 candidate 是否高于 current。
func Newer(candidate, current string) bool {
	return IsRelease(candidate) && semver.Compare("v"+candidate, "v"+current) > 0
}

// Latest 返回平台上高于 current 的最新版本，没有则返回 nil。
// current 不是发布版本号时，返回平台上的最新版本。
func (c *Client) Latest(ctx context.Context, current string) (*Release, error) {
	return c.latest(ctx, current, runtime.GOOS+"-"+runtime.GOARCH)
}

func (c *Client) latest(ctx context.Context, current, platform string) (*Release, error) {
	var list struct {
		Tools []struct {
			Code     string `json:"code"`
			Error    string `json:"error"`
			Versions []struct {
				Version  string `json:"version"`
				Status   string `json:"release_status"`
				Note     string `json:"release_note"`
				Packages []struct {
					Arch        string `json:"arch"`
					Kind        string `json:"kind"`
					Size        int64  `json:"size"`
					SHA256      string `json:"sha256"`
					DownloadURL string `json:"download_url"`
				} `json:"packages"`
			} `json:"versions"`
		} `json:"tools"`
	}
	if err := c.get(ctx, "/public/?tool="+ToolCode, &list); err != nil {
		return nil, fmt.Errorf("查询新版本失败：%w", err)
	}
	var best *Release
	found := false
	for _, tool := range list.Tools {
		if tool.Code != ToolCode {
			continue
		}
		if tool.Error != "" {
			return nil, errors.New("查询新版本失败：平台暂时读不到 devx 的发版记录")
		}
		found = true
		for _, v := range tool.Versions {
			// 「已废弃」的版本不再推荐给用户。
			if v.Status == "deprecated" || !Newer(v.Version, current) || (best != nil && !Newer(v.Version, best.Version)) {
				continue
			}
			for _, p := range v.Packages {
				if p.Arch != platform || p.Kind != PackageKind {
					continue
				}
				best = &Release{Version: v.Version, Note: strings.TrimSpace(v.Note), Size: p.Size, sha256: p.SHA256}
				// 只取短链编码，领取地址始终请求已配置的平台，不跟随列表里的主机名。
				if u, err := url.Parse(p.DownloadURL); err == nil {
					if m := sharePath.FindStringSubmatch(u.Path); m != nil {
						best.code = m[1]
					}
				}
				break
			}
		}
	}
	if !found {
		return nil, errors.New("查询新版本失败：平台没有 devx 的发版记录")
	}
	return best, nil
}

// download 把安装包写入 dest，并核对发版索引里的大小与 SHA256。
func (c *Client) download(ctx context.Context, r *Release, dest string) (err error) {
	sum, decodeErr := hex.DecodeString(r.sha256)
	if r.code == "" || r.Size <= 0 || decodeErr != nil || len(sum) != sha256.Size {
		return errors.New("平台上的安装包缺少下载信息，请联系发版人员")
	}
	var link struct {
		Status string `json:"status"`
		URL    string `json:"url"`
	}
	// download=1 让平台计入下载次数。
	if err := c.get(ctx, "/download-url/"+r.code+"/?download=1", &link); err != nil {
		return fmt.Errorf("获取下载地址失败：%w", err)
	}
	if link.Status != "ready" || link.URL == "" {
		return errors.New("安装包还没准备好，请稍后重试")
	}
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
	if err != nil {
		return errors.New("平台返回的下载地址无效")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("下载失败：%w", plainErr(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	h := sha256.New()
	// 多读一个字节，才能发现文件比索引记录的大。
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, r.Size+1))
	if err != nil {
		return fmt.Errorf("下载中断：%w", plainErr(err))
	}
	if n != r.Size || hex.EncodeToString(h.Sum(nil)) != strings.ToLower(r.sha256) {
		return errors.New("安装包校验失败，已放弃更新，请稍后重试")
	}
	return nil
}

// get 请求平台接口并解开 {code,msg,data} 包装。
func (c *Client) get(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+apiPath+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return plainErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxListSize)).Decode(&env); err != nil {
		return fmt.Errorf("平台返回了无法识别的内容（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || env.Code != http.StatusOK {
		return fmt.Errorf("平台返回错误（HTTP %d）：%s", resp.StatusCode, env.Msg)
	}
	return json.Unmarshal(env.Data, out)
}

// plainErr 去掉 url.Error 里的完整地址：下载地址带签名，不能出现在报错和日志里。
func plainErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
