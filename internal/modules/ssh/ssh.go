// Package ssh 是 SSH 模块：远程执行命令、SFTP 传文件，
// 同时把 *Client 作为跳板提供给 mysql / redis 模块（见 Client.DialContext）。
package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// defaultExecTimeout 是 ssh.exec 的默认超时（秒）。
const defaultExecTimeout = 120

// Register 把 SSH 模块的动词注册进 registry，并登记 kind=ssh 的连接解析器。
func Register(a *app.App, r *registry.Registry) {
	a.SetResolver(profile.KindSSH, resolve(a))

	r.Register(&registry.Action{
		Module: "ssh", Name: "exec",
		Desc: "在远端执行一条命令，返回 stdout+stderr；非 0 退出码视为失败。只读白名单外的命令需要 write",
		Params: []registry.Param{
			{Name: "command", Type: registry.TString, Required: true, Positional: true, Desc: "要执行的命令行"},
			{Name: "timeout", Type: registry.TInt, Default: defaultExecTimeout, Desc: "超时秒数"},
			{Name: "cwd", Type: registry.TString, Desc: "先 cd 到该目录再执行"},
		},
		NeedTarget: true, TargetKind: "ssh", MayWrite: true,
		Run: runExec,
	})
	r.Register(&registry.Action{
		Module: "ssh", Name: "push",
		Desc: "经 SFTP 上传本地文件到远端（自动创建远端父目录，保留权限位）",
		Params: []registry.Param{
			{Name: "local", Type: registry.TString, Required: true, Positional: true, Desc: "本地文件路径"},
			{Name: "remote", Type: registry.TString, Required: true, Positional: true, Desc: "远端目标路径（以 / 结尾表示目录）"},
		},
		NeedTarget: true, TargetKind: "ssh", Write: true,
		Run: runPush,
	})
	r.Register(&registry.Action{
		Module: "ssh", Name: "pull",
		Desc: "经 SFTP 下载远端文件到本地（自动创建本地父目录）",
		Params: []registry.Param{
			{Name: "remote", Type: registry.TString, Required: true, Positional: true, Desc: "远端文件路径"},
			{Name: "local", Type: registry.TString, Required: true, Positional: true, Desc: "本地目标路径"},
		},
		NeedTarget: true, TargetKind: "ssh",
		Run: runPull,
	})
	r.Register(&registry.Action{
		Module: "ssh", Name: "cat",
		Desc: "读取远端文件内容；lines>0 时只返回末尾 N 行",
		Params: []registry.Param{
			{Name: "path", Type: registry.TString, Required: true, Positional: true, Desc: "远端文件路径"},
			{Name: "lines", Type: registry.TInt, Default: 0, Desc: "只返回末尾 N 行，0 表示全部"},
		},
		NeedTarget: true, TargetKind: "ssh",
		Run: runCat,
	})
	r.Register(&registry.Action{
		Module: "ssh", Name: "ls",
		Desc: "列出远端目录：名称 / 大小 / 权限 / 修改时间",
		Params: []registry.Param{
			{Name: "path", Type: registry.TString, Default: ".", Desc: "远端目录路径"},
		},
		NeedTarget: true, TargetKind: "ssh",
		Run: runLs,
	})

	// payload 必须是真正要执行的内容：策略层靠它匹配 rm -rf 之类的危险命令。
	a.SetPayload("ssh.exec", func(req *registry.Request) string {
		return buildCommand(req.Args.String("cwd"), req.Args.String("command"))
	})
	a.SetPayload("ssh.push", func(req *registry.Request) string {
		return req.Args.String("local") + " -> " + req.Args.String("remote")
	})
	a.SetPayload("ssh.pull", func(req *registry.Request) string {
		return req.Args.String("remote") + " -> " + req.Args.String("local")
	})
	a.SetPayload("ssh.cat", func(req *registry.Request) string { return req.Args.String("path") })
	a.SetPayload("ssh.ls", func(req *registry.Request) string { return req.Args.String("path") })
}

// clientOf 从 Request 取出 *Client。
func clientOf(req *registry.Request) (*Client, error) {
	c, ok := req.Resolved.(*Client)
	if !ok || c == nil {
		return nil, fmt.Errorf("目标 %q 的连接不是 SSH 连接", req.Target)
	}
	return c, nil
}

func runExec(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	secs := req.Args.Int("timeout")
	if secs <= 0 {
		secs = defaultExecTimeout
	}
	cmd := buildCommand(req.Args.String("cwd"), req.Args.String("command"))

	tctx, cancel := context.WithTimeout(ctx, time.Duration(secs)*time.Second)
	defer cancel()
	out, err := c.exec(tctx, cmd)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("命令在 %s 上执行超过 %d 秒，已终止：%s%s", c.name, secs, cmd, tailNote(out))
		}
		if errors.Is(err, context.Canceled) {
			return nil, fmt.Errorf("命令在 %s 上被取消：%s", c.name, cmd)
		}
		var ee *gossh.ExitError
		if errors.As(err, &ee) {
			tail := lastLines(string(out.Stderr), 20)
			if tail == "" {
				tail = lastLines(string(out.Combined), 20)
			}
			msg := fmt.Sprintf("命令退出码 %d（%s）", out.ExitCode, c.name)
			if tail != "" {
				msg += "，输出末尾：\n" + tail
			}
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("在 %s 上执行命令失败：%w", c.name, err)
	}
	return outputResult(out.Combined, out.Truncated), nil
}

// tailNote 在超时错误里附上已收到的输出末尾，便于判断卡在哪。
func tailNote(out *execOutput) string {
	if out == nil {
		return ""
	}
	if t := lastLines(string(out.Combined), 10); t != "" {
		return "\n已收到的输出末尾：\n" + t
	}
	return ""
}

// ctxReader 让 io.Copy 在 ctx 取消后尽快退出。
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func runPush(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	local, err := expandHome(req.Args.String("local"))
	if err != nil {
		return nil, err
	}
	src, err := os.Open(local)
	if err != nil {
		return nil, fmt.Errorf("打开本地文件 %s：%w", local, err)
	}
	defer func() { _ = src.Close() }()
	st, err := src.Stat()
	if err != nil {
		return nil, fmt.Errorf("读取本地文件信息 %s：%w", local, err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s 是目录，ssh.push 只支持单个文件", local)
	}

	sc, err := c.sftpClient()
	if err != nil {
		return nil, err
	}
	rawRemote := req.Args.String("remote")
	dst := remoteDest(rawRemote, filepath.Base(local))
	// 远端已存在同名目录时，把文件放进该目录。
	if rst, err := sc.Stat(dst); err == nil && rst.IsDir() {
		dst = path.Join(dst, filepath.Base(local))
	}
	if dir := path.Dir(dst); dir != "." && dir != "/" {
		if err := sc.MkdirAll(dir); err != nil {
			return nil, fmt.Errorf("创建远端目录 %s：%w", dir, err)
		}
	}

	start := time.Now()
	f, err := sc.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return nil, fmt.Errorf("打开远端文件 %s：%w", dst, err)
	}
	n, err := io.Copy(f, ctxReader{ctx, src})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("上传 %s -> %s 中断（已写 %d 字节）：%w", local, dst, n, err)
	}
	if err := sc.Chmod(dst, st.Mode().Perm()); err != nil {
		return nil, fmt.Errorf("设置远端权限 %s：%w", dst, err)
	}
	return transferResult("上传", local, dst, n, time.Since(start)), nil
}

func runPull(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	sc, err := c.sftpClient()
	if err != nil {
		return nil, err
	}
	remote := remotePath(req.Args.String("remote"))
	rst, err := sc.Stat(remote)
	if err != nil {
		return nil, fmt.Errorf("读取远端文件信息 %s：%w", remote, err)
	}
	if rst.IsDir() {
		return nil, fmt.Errorf("%s 是目录，ssh.pull 只支持单个文件", remote)
	}

	rawLocal := req.Args.String("local")
	local, err := expandHome(rawLocal)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(rawLocal, "/") || strings.HasSuffix(rawLocal, `\`) {
		local = filepath.Join(local, path.Base(remote))
	} else if lst, err := os.Stat(local); err == nil && lst.IsDir() {
		local = filepath.Join(local, path.Base(remote))
	}
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return nil, fmt.Errorf("创建本地目录 %s：%w", filepath.Dir(local), err)
	}

	start := time.Now()
	src, err := sc.Open(remote)
	if err != nil {
		return nil, fmt.Errorf("打开远端文件 %s：%w", remote, err)
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("创建本地文件 %s：%w", local, err)
	}
	n, err := io.Copy(dst, ctxReader{ctx, src})
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("下载 %s -> %s 中断（已写 %d 字节）：%w", remote, local, n, err)
	}
	return transferResult("下载", remote, local, n, time.Since(start)), nil
}

func transferResult(verb, from, to string, n int64, d time.Duration) *registry.Result {
	return &registry.Result{
		Text: fmt.Sprintf("已%s %s -> %s（%d 字节，耗时 %s）", verb, from, to, n, d.Round(time.Millisecond)),
		Data: map[string]any{"bytes": n, "elapsed_ms": d.Milliseconds(), "from": from, "to": to},
	}
}

func runCat(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	sc, err := c.sftpClient()
	if err != nil {
		return nil, err
	}
	p := remotePath(req.Args.String("path"))
	f, err := sc.Open(p)
	if err != nil {
		return nil, fmt.Errorf("打开远端文件 %s：%w", p, err)
	}
	defer func() { _ = f.Close() }()

	lines := req.Args.Int("lines")
	var data []byte
	if lines > 0 {
		data, err = readTail(f, lines)
	} else {
		data, err = io.ReadAll(io.LimitReader(ctxReader{ctx, f}, maxCapture+1))
		if err == nil && len(data) > maxCapture {
			return nil, fmt.Errorf("远端文件 %s 超过 %d MB，请改用 ssh.pull 下载，或用 lines 只看末尾", p, maxCapture>>20)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("读取远端文件 %s：%w", p, err)
	}
	return outputResult(data, false), nil
}

// readTail 从文件末尾往前分块读，直到凑够 n 行，避免为了看末尾几行而下载整个大文件。
func readTail(f *sftp.File, n int) ([]byte, error) {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	const chunk = 64 * 1024
	var buf []byte
	off := size
	for off > 0 && len(buf) < maxCapture {
		step := int64(chunk)
		if off < step {
			step = off
		}
		off -= step
		piece := make([]byte, step)
		if _, err := f.ReadAt(piece, off); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		buf = append(piece, buf...)
		// 需要 n 行就至少要有 n+1 个换行符（末尾那个换行符不算行首）。
		if countNewlines(buf) > n {
			break
		}
	}
	return tailLines(buf, n), nil
}

func countNewlines(b []byte) int {
	n := 0
	for _, c := range b {
		if c == '\n' {
			n++
		}
	}
	return n
}

func runLs(ctx context.Context, req *registry.Request) (*registry.Result, error) {
	c, err := clientOf(req)
	if err != nil {
		return nil, err
	}
	sc, err := c.sftpClient()
	if err != nil {
		return nil, err
	}
	p := remotePath(req.Args.String("path"))
	infos, err := sc.ReadDir(p)
	if err != nil {
		return nil, fmt.Errorf("列出远端目录 %s：%w", p, err)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name() < infos[j].Name() })
	res := &registry.Result{Columns: []string{"名称", "大小", "权限", "修改时间"}}
	for _, fi := range infos {
		name := fi.Name()
		if fi.IsDir() {
			name += "/"
		}
		res.Rows = append(res.Rows, []any{name, fi.Size(), fi.Mode().String(), fi.ModTime().Format("2006-01-02 15:04:05")})
	}
	return res, nil
}
