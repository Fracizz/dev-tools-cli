// Command publish 构建 devx 的安装包并发布到研发测试平台的「工具发版」（工具编码 devx）。
//
//	go run ./tools/publish -version 1.2.0 -check
//	go run ./tools/publish -version 1.2.0 -note "一句话更新说明"
//
// 平台读取桶里的 releases/index.json 展示版本，devx update 再从平台查询和下载。
// 配置取自环境变量，或 Git 忽略的 .release.env（KEY=VALUE）：
//
//	DEVX_UPDATE_URL      平台 API 根地址，写进安装包作为默认升级源
//	DEVX_S3_ENDPOINT     对象存储地址
//	DEVX_S3_ACCESS_KEY / DEVX_S3_SECRET_KEY / DEVX_S3_REGION
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Fracizz/dev-tools-cli/internal/update"
)

const (
	bucket    = "devx-artifacts"
	indexKey  = "releases/index.json"
	noteLimit = 120 // 与平台「更新说明」上限一致
	module    = "github.com/Fracizz/dev-tools-cli"
)

var (
	platforms      = []string{"windows-amd64", "linux-amd64"}
	versionPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
	// extraFiles 随主程序一起打包，路径相对仓库根目录。
	extraFiles = []string{"README.md", "LICENSE", "docs/config.example.yaml"}
)

type artifact struct {
	arch, filename string
	data           []byte
}

func (a artifact) key(version string) string {
	return path.Join("releases", version, a.arch, a.filename)
}

func (a artifact) sha256() string {
	sum := sha256.Sum256(a.data)
	return hex.EncodeToString(sum[:])
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "发布失败："+err.Error())
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	version := fs.String("version", "", "发布版本号 X.Y.Z")
	note := fs.String("note", "", "一句话更新说明，不超过 120 字")
	envFile := fs.String("env-file", ".release.env", "配置文件")
	check := fs.Bool("check", false, "只检查配置和版本能否发布，不构建、不写入")
	dirty := fs.Bool("allow-dirty", false, "允许带着未提交的改动发布")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !versionPattern.MatchString(*version) {
		return fmt.Errorf("版本号 %q 不合法，应为 X.Y.Z", *version)
	}
	if utf8.RuneCountInString(*note) > noteLimit {
		return fmt.Errorf("更新说明超过 %d 字", noteLimit)
	}
	conf, err := loadConfig(*envFile)
	if err != nil {
		return err
	}
	store := newS3(conf)
	if err := checkPublishable(store, *version); err != nil {
		return err
	}
	if !*dirty {
		st, err := exec.Command("git", "status", "--porcelain").Output()
		if err != nil {
			return fmt.Errorf("读取 Git 状态失败：%w", err)
		}
		if len(st) > 0 {
			return errors.New("工作区有未提交的改动，会被打进安装包；提交后再发布，或加 -allow-dirty")
		}
	}
	if *check {
		_, err := fmt.Fprintf(out, "检查通过：版本 %s 可以发布\n", *version)
		return err
	}

	var arts []artifact
	for _, p := range platforms {
		a, err := build(*version, p, conf["DEVX_UPDATE_URL"])
		if err != nil {
			return err
		}
		arts = append(arts, a)
	}
	return publish(store, *version, strings.TrimSpace(*note), arts, out)
}

func checkPublishable(store *s3, version string) error {
	idx, err := readIndex(store)
	if err != nil {
		return err
	}
	return idx.checkPublishable(version)
}

// publish 先传完全部安装包再写索引，中途失败时平台不会出现缺包的版本。
func publish(store *s3, version, note string, arts []artifact, out io.Writer) error {
	if err := store.ensureBucket(); err != nil {
		return err
	}
	for _, a := range arts {
		if _, err := fmt.Fprintf(out, "上传 %s（%.1f MB）\n", a.filename, float64(len(a.data))/(1<<20)); err != nil {
			return err
		}
		if err := store.put(a.key(version), a.data, "application/zip"); err != nil {
			return err
		}
	}
	// 上传期间平台可能改了标记或说明，写之前重新读取。
	idx, err := readIndex(store)
	if err != nil {
		return err
	}
	if err := idx.checkPublishable(version); err != nil {
		return err
	}
	data, err := idx.add(version, note, arts, time.Now())
	if err != nil {
		return err
	}
	if err := store.put(indexKey, data, "application/json; charset=utf-8"); err != nil {
		return err
	}
	if idx, err = readIndex(store); err != nil {
		return err
	}
	if idx.find(version) == nil {
		return fmt.Errorf("写入后没有在索引里找到版本 %s，可能被其他发布覆盖，请重试", version)
	}
	_, err = fmt.Fprintf(out, "发布完成：devx %s\n", version)
	return err
}

func build(version, platform, updateURL string) (artifact, error) {
	goos, goarch, _ := strings.Cut(platform, "-")
	dir, err := os.MkdirTemp("", "devx-publish-")
	if err != nil {
		return artifact{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	bin := filepath.Join(dir, update.BinaryName(goos))
	cmd := exec.Command("go", "build", "-trimpath", "-o", bin,
		"-ldflags", fmt.Sprintf("-s -w -X main.version=%s -X %s/internal/update.DefaultURL=%s", version, module, updateURL),
		"./cmd/devx")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
	if msg, err := cmd.CombinedOutput(); err != nil {
		return artifact{}, fmt.Errorf("构建 %s 失败：%w\n%s", platform, err, msg)
	}

	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for i, name := range append([]string{bin}, extraFiles...) {
		data, err := os.ReadFile(name)
		if err != nil {
			return artifact{}, err
		}
		h := &zip.FileHeader{Name: filepath.Base(name), Method: zip.Deflate, Modified: time.Now()}
		h.SetMode(0o644)
		if i == 0 {
			h.SetMode(0o755) // Linux 解压后可直接运行
		}
		w, err := z.CreateHeader(h)
		if err != nil {
			return artifact{}, err
		}
		if _, err := w.Write(data); err != nil {
			return artifact{}, err
		}
	}
	if err := z.Close(); err != nil {
		return artifact{}, err
	}
	return artifact{arch: platform, filename: fmt.Sprintf("devx-%s-%s.zip", version, platform), data: buf.Bytes()}, nil
}

// loadConfig 读取配置，环境变量优先于文件。
func loadConfig(file string) (map[string]string, error) {
	conf := map[string]string{"DEVX_S3_REGION": "us-east-1"}
	b, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			conf[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	var missing []string
	for _, k := range []string{"DEVX_UPDATE_URL", "DEVX_S3_ENDPOINT", "DEVX_S3_ACCESS_KEY", "DEVX_S3_SECRET_KEY", "DEVX_S3_REGION"} {
		if v := os.Getenv(k); v != "" {
			conf[k] = v
		}
		if conf[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("缺少配置 %s（环境变量或 %s）", strings.Join(missing, "、"), file)
	}
	return conf, nil
}
