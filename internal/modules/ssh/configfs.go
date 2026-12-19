package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/pkg/sftp"
)

// envProbeTimeout 是探测远端环境变量的超时。
const envProbeTimeout = 15 * time.Second

// ConfigFS 把远端的 devx 配置目录包装成 transfer.FS，供 `devx config sync` 使用。
// 只依赖 SFTP，远端不需要安装 devx。
type ConfigFS struct {
	c    *Client
	sc   *sftp.Client
	root string
}

// NewConfigFS 打开远端配置目录；root 支持 ~ 开头，不存在时在首次写入时创建。
func NewConfigFS(c *Client, root string) (*ConfigFS, error) {
	sc, err := c.sftpClient()
	if err != nil {
		return nil, err
	}
	return &ConfigFS{c: c, sc: sc, root: remotePath(root)}, nil
}

func (f *ConfigFS) path(rel string) string { return path.Join(f.root, rel) }

// Where 返回 "目标名:路径"。
func (f *ConfigFS) Where() string { return f.c.name + ":" + f.path("config.yaml") }

// ReadFile 读取远端文件，不存在时返回 os.ErrNotExist。
func (f *ConfigFS) ReadFile(rel string) ([]byte, error) {
	r, err := f.sc.Open(f.path(rel))
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	data, err := io.ReadAll(io.LimitReader(r, maxCapture+1))
	if err == nil && len(data) > maxCapture {
		return nil, fmt.Errorf("远端文件 %s 过大", f.path(rel))
	}
	return data, err
}

// Exists 检查远端路径是否存在。
func (f *ConfigFS) Exists(p string) (bool, error) {
	_, err := f.sc.Stat(remotePath(p))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// WriteFile 原子写入远端文件：权限 0600，已有内容先备份成 .bak。
func (f *ConfigFS) WriteFile(rel string, data []byte) error {
	dst := f.path(rel)
	// 符号链接要写到它指向的文件，直接改名会把链接本身替换掉。
	if st, err := f.sc.Lstat(dst); err == nil && st.Mode()&os.ModeSymlink != 0 {
		real, err := f.sc.RealPath(dst)
		if err != nil {
			return fmt.Errorf("解析远端链接 %s：%w", dst, err)
		}
		dst = real
	}
	dir := path.Dir(dst)
	if _, err := f.sc.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := f.sc.MkdirAll(dir); err != nil {
			return fmt.Errorf("创建远端目录 %s：%w", dir, err)
		}
		if err := f.sc.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("设置远端目录权限 %s：%w", dir, err)
		}
	}

	old, err := f.ReadFile(rel)
	switch {
	case err == nil:
		if err := f.replace(dst+".bak", old); err != nil {
			return fmt.Errorf("备份远端文件 %s：%w", dst, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("读取远端文件 %s：%w", dst, err)
	}
	if err := f.replace(dst, data); err != nil {
		return fmt.Errorf("写入远端文件 %s：%w", dst, err)
	}
	return nil
}

func (f *ConfigFS) replace(dst string, data []byte) (err error) {
	tmp := fmt.Sprintf("%s.tmp-%d", dst, time.Now().UnixNano())
	w, err := f.sc.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.sc.Remove(tmp)
		}
	}()
	// 先收紧权限再写内容，凭据不会有片刻处于可被他人读取的状态。
	err = f.sc.Chmod(tmp, 0o600)
	if err == nil {
		_, err = w.Write(data)
	}
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if _, ok := f.sc.HasExtension("posix-rename@openssh.com"); ok {
		return f.sc.PosixRename(tmp, dst)
	}
	// 没有该扩展的服务器不允许改名覆盖，只能先删；此时 .bak 已经写好。
	if rerr := f.sc.Remove(dst); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return rerr
	}
	return f.sc.Rename(tmp, dst)
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// MissingEnv 在远端检查哪些环境变量没有设置，只取回变量名，不取回值。
// 远端不是 POSIX shell（如 Windows）时返回 known=false。
func (f *ConfigFS) MissingEnv(ctx context.Context, names []string) ([]string, bool) {
	for _, n := range names {
		if !envName.MatchString(n) {
			return nil, false
		}
	}
	ctx, cancel := context.WithTimeout(ctx, envProbeTimeout)
	defer cancel()
	out, err := f.c.exec(ctx, `for n in `+strings.Join(names, " ")+
		`; do [ -n "$(printenv "$n")" ] || echo "devx-unset:$n"; done; echo devx-probe-done`)
	if err != nil {
		return nil, false
	}
	var missing []string
	done := false
	for _, line := range strings.Split(string(out.Combined), "\n") {
		line = strings.TrimSpace(line)
		if n, ok := strings.CutPrefix(line, "devx-unset:"); ok {
			missing = append(missing, n)
		}
		done = done || line == "devx-probe-done"
	}
	return missing, done
}
