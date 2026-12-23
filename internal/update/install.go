package update

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	stagePrefix = ".devx-update-"
	// staleAfter 之前的临时目录才清理，避免碰到同时进行的另一次更新。
	staleAfter    = time.Hour
	maxBinarySize = 512 << 20
)

// BinaryName 返回安装包里主程序的文件名。
func BinaryName(goos string) string {
	if goos == "windows" {
		return "devx.exe"
	}
	return "devx"
}

// Install 下载 r，确认新程序能在本机运行后替换当前程序。
func (c *Client) Install(ctx context.Context, r *Release) error {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return fmt.Errorf("定位当前程序失败：%w", err)
	}
	return c.install(ctx, r, exe)
}

func (c *Client) install(ctx context.Context, r *Release, exe string) error {
	dir := filepath.Dir(exe)
	cleanStale(dir)
	// 临时目录与程序同盘，最后一步只是改名。
	stage, err := os.MkdirTemp(dir, stagePrefix)
	if err != nil {
		return fmt.Errorf("程序目录 %s 不可写：%w", dir, err)
	}
	// Windows 上旧程序还在运行，这里删不掉，留给下次更新清理。
	defer func() { _ = os.RemoveAll(stage) }()

	archive := filepath.Join(stage, "package.zip")
	if err := c.download(ctx, r, archive); err != nil {
		return err
	}
	next := filepath.Join(stage, BinaryName(runtime.GOOS))
	if err := extract(archive, BinaryName(runtime.GOOS), next); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, next, "--version").Output()
	if err != nil || !slices.Contains(strings.Fields(string(out)), r.Version) {
		return errors.New("新版本无法在本机运行，已保留当前版本")
	}
	if err := replace(exe, next, filepath.Join(stage, "old-"+filepath.Base(exe))); err != nil {
		return fmt.Errorf("替换当前程序失败：%w", err)
	}
	return nil
}

// extract 从安装包里取出名为 name 的主程序，忽略其他文件。
func extract(archive, name, dest string) (err error) {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("安装包无法打开：%w", err)
	}
	defer func() { _ = z.Close() }()
	for _, f := range z.File {
		if path.Base(f.Name) != name || !f.Mode().IsRegular() {
			continue
		}
		if f.UncompressedSize64 > maxBinarySize {
			return errors.New("安装包里的程序大小异常")
		}
		src, err := f.Open()
		if err != nil {
			return err
		}
		defer func() { _ = src.Close() }()
		dst, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
		if err != nil {
			return err
		}
		_, err = io.Copy(dst, io.LimitReader(src, maxBinarySize))
		return errors.Join(err, dst.Close())
	}
	return fmt.Errorf("安装包里没有 %s", name)
}

// replace 用 next 替换 exe。Windows 不能覆盖运行中的程序，但可以改名，所以先移走旧程序，失败时移回。
func replace(exe, next, old string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(next, exe)
	}
	if err := rename(exe, old); err != nil {
		return err
	}
	err := rename(next, exe)
	if err == nil {
		return nil
	}
	if rename(old, exe) != nil {
		// 移回也失败时把旧程序挪出临时目录，免得随目录一起被清掉。
		kept := exe + ".old"
		if rename(old, kept) == nil {
			return fmt.Errorf("%w；旧程序保留在 %s，请手动改回原名", err, kept)
		}
	}
	return err
}

// rename 重试几次，应对杀毒软件扫描新文件时的短暂占用。
func rename(from, to string) error {
	var err error
	for range 10 {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

// CleanUp 清理以往升级留在程序目录里的旧程序：Windows 上升级当时删不掉正在运行的旧程序。
func CleanUp() {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err == nil {
		cleanStale(filepath.Dir(exe))
	}
}

func cleanStale(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), stagePrefix) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > staleAfter {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}
