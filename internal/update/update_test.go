package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const versionEnv = "DEVX_TEST_VERSION"

// 测试程序自身充当「新版本」：带着环境变量启动时只输出版本号。
func TestMain(m *testing.M) {
	if v := os.Getenv(versionEnv); v != "" {
		fmt.Println("devx version " + v)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

var here = runtime.GOOS + "-" + runtime.GOARCH

// platform 模拟平台的公开列表、领取地址和对象存储。
type platform struct {
	*httptest.Server
	versions []map[string]any
	pkg      []byte
	queries  int
	fail     bool
}

func newPlatform(t *testing.T) (*platform, *Client) {
	t.Helper()
	p := &platform{}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, data any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "msg": "m", "data": data})
	}
	mux.HandleFunc("/api/api_utils/tool-releases/public/", func(w http.ResponseWriter, r *http.Request) {
		p.queries++
		if p.fail || r.URL.Query().Get("tool") != "devx" {
			reply(w, 400, map[string]any{"msg": "工具类型不支持"})
			return
		}
		reply(w, 200, map[string]any{"tools": []any{map[string]any{"code": "devx", "versions": p.versions}}})
	})
	mux.HandleFunc("/api/api_utils/tool-releases/download-url/abc/", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, map[string]any{"status": "ready", "url": p.URL + "/s3/pkg.zip?Signature=secret"})
	})
	mux.HandleFunc("/s3/pkg.zip", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(p.pkg) })
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	t.Setenv("DEVX_UPDATE_URL", "")
	c, err := New(p.URL + "/api/")
	if err != nil {
		t.Fatal(err)
	}
	return p, c
}

func (p *platform) release(version, status, arch string) {
	sum := sha256.Sum256(p.pkg)
	p.versions = append(p.versions, map[string]any{
		"version": version, "release_status": status, "release_note": "说明",
		"packages": []any{map[string]any{
			"arch": arch, "kind": "install", "size": len(p.pkg), "sha256": hex.EncodeToString(sum[:]),
			// 主机名故意写成别处：客户端只能用已配置的平台。
			"download_url": "http://elsewhere.invalid/api/api_utils/tool-releases/s/abc/",
		}},
	})
}

func TestLatest(t *testing.T) {
	p, c := newPlatform(t)
	p.release("1.9.0", "", here)
	p.release("1.10.0", "release", here)
	p.release("2.0.0", "deprecated", here)
	p.release("1.11.0", "", "plan9-mips")
	for current, want := range map[string]string{
		"1.2.0": "1.10.0", "1.10.0-dev": "1.10.0", "1.10.0": "", "3.0.0": "", "dev": "1.10.0",
	} {
		r, err := c.Latest(context.Background(), current)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if r != nil {
			got = r.Version
		}
		if got != want {
			t.Errorf("当前 %s：得到 %q，应为 %q", current, got, want)
		}
	}
}

func TestLatestReportsPlatformError(t *testing.T) {
	p, c := newPlatform(t)
	p.fail = true
	if _, err := c.Latest(context.Background(), "1.0.0"); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("应报告平台错误，得到 %v", err)
	}
}

func TestNewSourcePriority(t *testing.T) {
	old := DefaultURL
	defer func() { DefaultURL = old }()
	t.Setenv("DEVX_UPDATE_URL", "")
	DefaultURL = ""
	if _, err := New(""); err != ErrNotConfigured {
		t.Fatalf("公开构建不应有默认升级源，得到 %v", err)
	}
	if _, err := New("example.com/api"); err == nil {
		t.Fatal("缺少协议的地址应报错")
	}
	DefaultURL = "http://built-in/api"
	expect := func(configured, want string) {
		t.Helper()
		if c, err := New(configured); err != nil || c.base != want {
			t.Fatalf("得到 %v %v，应为 %s", c, err, want)
		}
	}
	expect("", "http://built-in/api")
	expect("http://conf/api", "http://conf/api")
	t.Setenv("DEVX_UPDATE_URL", "http://env/api/")
	expect("http://conf/api", "http://env/api")
}

func zipOf(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for n, d := range map[string][]byte{"README.md": []byte("x"), name: data} {
		w, err := z.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestInstall(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, reports, wantErr string
		pkg                    []byte
		tamper                 bool
	}{
		{name: "成功", reports: "1.2.0", pkg: zipOf(t, BinaryName(runtime.GOOS), program)},
		{name: "版本不符", reports: "9.9.9", pkg: zipOf(t, BinaryName(runtime.GOOS), program), wantErr: "无法在本机运行"},
		{name: "包里没有程序", reports: "1.2.0", pkg: zipOf(t, "other", program), wantErr: "安装包里没有"},
		{name: "内容被改", reports: "1.2.0", pkg: zipOf(t, BinaryName(runtime.GOOS), program), tamper: true, wantErr: "校验失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := newPlatform(t)
			p.pkg = tc.pkg
			p.release("1.2.0", "", here)
			if tc.tamper {
				p.pkg = bytes.Clone(p.pkg)
				p.pkg[len(p.pkg)/2] ^= 1
			}
			r, err := c.Latest(context.Background(), "1.0.0")
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			exe := filepath.Join(dir, "my-devx.exe")
			if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv(versionEnv, tc.reports)
			err = c.install(context.Background(), r, exe)
			got, readErr := os.ReadFile(exe)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.wantErr == "" {
				if err != nil || !bytes.Equal(got, program) {
					t.Fatalf("未替换成新程序：%v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) || string(got) != "old" {
				t.Fatalf("应以 %q 失败并保留旧程序，得到 %v", tc.wantErr, err)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 1 {
				t.Errorf("程序目录留下了临时文件：%v", entries)
			}
		})
	}
}

func TestDownloadErrorHidesSignedURL(t *testing.T) {
	p, c := newPlatform(t)
	p.pkg = []byte("x")
	p.release("1.2.0", "", here)
	r, err := c.Latest(context.Background(), "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	c.hc.Transport = failS3{}
	err = c.download(context.Background(), r, filepath.Join(t.TempDir(), "p.zip"))
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("报错不应带签名地址：%v", err)
	}
}

type failS3 struct{}

func (failS3) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasPrefix(r.URL.Path, "/s3/") {
		return nil, fmt.Errorf("连接被拒绝")
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestDaily(t *testing.T) {
	p, c := newPlatform(t)
	p.release("1.2.0", "", here)
	home := filepath.Join(t.TempDir(), "not-created-yet")
	day := time.Date(2026, 1, 2, 9, 0, 0, 0, time.Local)
	step := func(current string, now time.Time, wantLatest string, wantFresh bool, wantQueries int) {
		t.Helper()
		latest, fresh := c.Daily(context.Background(), home, current, now)
		if latest != wantLatest || fresh != wantFresh || p.queries != wantQueries {
			t.Fatalf("得到 %q %v，查询 %d 次；应为 %q %v %d", latest, fresh, p.queries, wantLatest, wantFresh, wantQueries)
		}
	}
	step("dev", day, "", false, 0)
	step("1.0.0", day, "1.2.0", true, 1)
	step("1.0.0", day.Add(time.Hour), "1.2.0", false, 1) // 当天只联网一次
	step("1.2.0", day.Add(time.Hour), "", false, 1)      // 升级后不再提示
	p.fail = true
	step("1.0.0", day.AddDate(0, 0, 1), "1.2.0", false, 2) // 查询失败沿用上次结果
	step("1.0.0", day.AddDate(0, 0, 1), "1.2.0", false, 2) // 且当天不重试
}

func TestCleanStaleKeepsRecentAndUnrelated(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * staleAfter)
	for _, name := range []string{stagePrefix + "old", stagePrefix + "new", "data"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if name != stagePrefix+"new" {
			if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	cleanStale(dir)
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 || entries[0].Name() != stagePrefix+"new" || entries[1].Name() != "data" {
		t.Errorf("清理结果不对：%v", entries)
	}
}
