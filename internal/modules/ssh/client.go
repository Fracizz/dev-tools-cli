package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
)

const (
	dialTimeout = 15 * time.Second
	// envInsecure 设为 1 时跳过主机密钥校验（仅限临时使用）。
	envInsecure = "DEVX_SSH_INSECURE"
)

// Client 包装一条 SSH 连接。它实现 DialContext，可被 mysql / redis 模块当跳板使用。
type Client struct {
	raw  *gossh.Client
	name string // 目标名
	addr string // user@host:port，仅用于错误信息

	mu   sync.Mutex
	sftp *sftp.Client

	closers []func() // 关闭 raw 之后需要一并释放的资源（agent 连接、上级跳板等）
}

// DialContext 经这条 SSH 连接建立到 addr 的连接。
// ctx 在建连完成前被取消时，会放弃等待并关掉随后才建好的连接。
func (c *Client) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		conn, err := c.raw.Dial(network, addr)
		ch <- result{conn, err}
	}()
	select {
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.conn != nil {
				_ = r.conn.Close()
			}
		}()
		return nil, ctx.Err()
	case r := <-ch:
		if r.err != nil {
			return nil, fmt.Errorf("经 SSH 目标 %s（%s）连接 %s 失败：%w", c.name, c.addr, addr, r.err)
		}
		return r.conn, nil
	}
}

// Close 关闭连接及其依赖的资源，可重复调用。
func (c *Client) Close() error {
	c.mu.Lock()
	sc := c.sftp
	c.sftp = nil
	c.mu.Unlock()
	if sc != nil {
		_ = sc.Close()
	}
	err := c.raw.Close()
	for i := len(c.closers) - 1; i >= 0; i-- {
		c.closers[i]()
	}
	c.closers = nil
	return err
}

// sftpClient 懒创建 SFTP 子系统通道。
func (c *Client) sftpClient() (*sftp.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sftp != nil {
		return c.sftp, nil
	}
	sc, err := sftp.NewClient(c.raw)
	if err != nil {
		return nil, fmt.Errorf("在 %s（%s）上打开 SFTP 失败：%w", c.name, c.addr, err)
	}
	c.sftp = sc
	return sc, nil
}

// execOutput 是 exec 的原始结果。
type execOutput struct {
	Combined  []byte // stdout+stderr 按到达顺序合并
	Stderr    []byte
	Truncated bool
	ExitCode  int
}

// lockedBuf 是并发安全且有上限的缓冲区。
type lockedBuf struct {
	mu        *sync.Mutex
	buf       *bytes.Buffer
	truncated *bool
}

func (w lockedBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if room := maxCapture - w.buf.Len(); room < len(p) {
		*w.truncated = true
		if room > 0 {
			w.buf.Write(p[:room])
		}
	} else {
		w.buf.Write(p)
	}
	return len(p), nil // 超限部分直接丢弃，不阻塞远端进程
}

// exec 在远端执行 command；ctx 取消或超时会发送 KILL 并关闭会话，保证不泄漏 goroutine。
func (c *Client) exec(ctx context.Context, command string) (*execOutput, error) {
	sess, err := c.raw.NewSession()
	if err != nil {
		return nil, fmt.Errorf("在 %s（%s）上创建会话失败：%w", c.name, c.addr, err)
	}
	defer func() { _ = sess.Close() }()

	var (
		mu        sync.Mutex
		combined  bytes.Buffer
		errBuf    bytes.Buffer
		truncated bool
		errTrunc  bool
	)
	sess.Stdout = lockedBuf{&mu, &combined, &truncated}
	sess.Stderr = io.MultiWriter(
		lockedBuf{&mu, &combined, &truncated},
		lockedBuf{&mu, &errBuf, &errTrunc},
	)

	if err := sess.Start(command); err != nil {
		return nil, fmt.Errorf("在 %s 上启动命令失败：%w", c.name, err)
	}
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()

	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		_ = sess.Signal(gossh.SIGKILL)
		_ = sess.Close()
		// Close 之后 Wait 必然返回，等它退出避免 goroutine 泄漏；
		// 此时命令是被我们主动杀掉的，Wait 的错误没有参考价值。
		if killErr := <-done; killErr != nil {
			_ = killErr
		}
		waitErr = ctx.Err()
	}

	mu.Lock()
	defer mu.Unlock()
	out := &execOutput{
		Combined:  append([]byte(nil), combined.Bytes()...),
		Stderr:    append([]byte(nil), errBuf.Bytes()...),
		Truncated: truncated,
	}
	if waitErr == nil {
		return out, nil
	}
	var ee *gossh.ExitError
	if errors.As(waitErr, &ee) && ctx.Err() == nil {
		out.ExitCode = ee.ExitStatus()
		return out, waitErr
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	return out, waitErr
}

// resolve 是 kind=ssh 的连接解析器。
func resolve(a *app.App) app.Resolver {
	return func(ctx context.Context, t *profile.Target, cfg *profile.Config) (any, func(), error) {
		c, err := dial(ctx, a, t)
		if err != nil {
			return nil, nil, err
		}
		return c, func() { _ = c.Close() }, nil
	}
}

func dial(ctx context.Context, a *app.App, t *profile.Target) (*Client, error) {
	if t.Host == "" {
		return nil, fmt.Errorf("SSH 目标 %q 未配置 host", t.Name)
	}
	if t.User == "" {
		return nil, fmt.Errorf("SSH 目标 %q 未配置 user", t.Name)
	}
	port := t.Port
	if port == 0 {
		port = 22
	}
	hostport := net.JoinHostPort(t.Host, strconv.Itoa(port))
	label := fmt.Sprintf("%s@%s", t.User, hostport)
	fail := func(err error) (*Client, error) {
		return nil, fmt.Errorf("连接 SSH 目标 %q（%s）失败：%w", t.Name, label, err)
	}

	var closers []func()
	cleanup := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}

	auth, agentClose, err := authMethods(t)
	if err != nil {
		return fail(err)
	}
	if agentClose != nil {
		closers = append(closers, agentClose)
	}
	hostKey, err := hostKeyCallback()
	if err != nil {
		return fail(err)
	}
	cc := &gossh.ClientConfig{
		User:            t.User,
		Auth:            auth,
		HostKeyCallback: hostKey,
		Timeout:         dialTimeout,
	}

	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	var conn net.Conn
	if t.Tunnel != "" {
		v, closeJump, err := a.Resolve(dctx, t.Tunnel)
		if err != nil {
			cleanup()
			return fail(fmt.Errorf("建立跳板 %q 失败：%w", t.Tunnel, err))
		}
		jump, ok := v.(*Client)
		if !ok {
			if closeJump != nil {
				closeJump()
			}
			cleanup()
			return fail(fmt.Errorf("跳板 %q 不是 ssh 类型", t.Tunnel))
		}
		if closeJump != nil {
			closers = append(closers, closeJump)
		}
		conn, err = jump.DialContext(dctx, "tcp", hostport)
		if err != nil {
			cleanup()
			return fail(err)
		}
	} else {
		var d net.Dialer
		conn, err = d.DialContext(dctx, "tcp", hostport)
		if err != nil {
			cleanup()
			return fail(err)
		}
	}

	// 握手阶段设截止时间，防止对端不回应时一直挂着；握手完成后恢复。
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))
	sc, chans, reqs, err := gossh.NewClientConn(conn, hostport, cc)
	if err != nil {
		_ = conn.Close()
		cleanup()
		return fail(err)
	}
	_ = conn.SetDeadline(time.Time{})

	return &Client{
		raw:     gossh.NewClient(sc, chans, reqs),
		name:    t.Name,
		addr:    label,
		closers: closers,
	}, nil
}

// authMethods 按优先级构造认证方式：私钥 → 密码 → SSH agent。
func authMethods(t *profile.Target) ([]gossh.AuthMethod, func(), error) {
	if t.KeyFile != "" {
		kf, err := expandHome(t.KeyFile)
		if err != nil {
			return nil, nil, err
		}
		pem, err := os.ReadFile(kf)
		if err != nil {
			return nil, nil, fmt.Errorf("读取私钥 %s：%w", kf, err)
		}
		var signer gossh.Signer
		if t.Passphrase != "" {
			pp, err := profile.Secret(t.Passphrase)
			if err != nil {
				return nil, nil, fmt.Errorf("解析私钥口令：%w", err)
			}
			signer, err = gossh.ParsePrivateKeyWithPassphrase(pem, []byte(pp))
			if err != nil {
				return nil, nil, fmt.Errorf("解析私钥 %s（带口令）：%w", kf, err)
			}
		} else {
			signer, err = gossh.ParsePrivateKey(pem)
			if err != nil {
				var pme *gossh.PassphraseMissingError
				if errors.As(err, &pme) {
					return nil, nil, fmt.Errorf("私钥 %s 有口令保护，请在目标里配置 passphrase", kf)
				}
				return nil, nil, fmt.Errorf("解析私钥 %s：%w", kf, err)
			}
		}
		return []gossh.AuthMethod{gossh.PublicKeys(signer)}, nil, nil
	}

	if t.Pass != "" {
		pw, err := profile.Secret(t.Pass)
		if err != nil {
			return nil, nil, fmt.Errorf("解析密码：%w", err)
		}
		return []gossh.AuthMethod{
			gossh.Password(pw),
			// 部分服务器只开 keyboard-interactive，用同一个密码应答。
			gossh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
				ans := make([]string, len(qs))
				for i := range ans {
					ans[i] = pw
				}
				return ans, nil
			}),
		}, nil, nil
	}

	// 都没配时尝试 SSH agent；拿不到就报清楚的错误（Windows 上通常没有）。
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock != "" {
		if ac, err := net.Dial("unix", sock); err == nil {
			return []gossh.AuthMethod{gossh.PublicKeysCallback(agent.NewClient(ac).Signers)},
				func() { _ = ac.Close() }, nil
		}
	}
	return nil, nil, errors.New("未配置 key_file 或 pass，且没有可用的 SSH agent")
}

// hostKeyCallback 返回主机密钥校验回调：默认读 ~/.ssh/known_hosts，
// DEVX_SSH_INSECURE=1 时跳过校验并往 stderr 打一行告警。
func hostKeyCallback() (gossh.HostKeyCallback, error) {
	if os.Getenv(envInsecure) == "1" {
		fmt.Fprintln(os.Stderr, "警告：已设置 DEVX_SSH_INSECURE=1，跳过 SSH 主机密钥校验，存在中间人风险，仅限临时使用")
		return gossh.InsecureIgnoreHostKey(), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("无法确定用户主目录：%w", err)
	}
	kh := filepath.Join(home, ".ssh", "known_hosts")
	cb, err := knownhosts.New(kh)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("找不到 known_hosts 文件 %s，无法校验主机密钥：先用 ssh 手动连一次该主机，或临时设置 %s=1 跳过校验", kh, envInsecure)
		}
		return nil, fmt.Errorf("读取 %s：%w", kh, err)
	}
	return func(hostname string, remote net.Addr, key gossh.PublicKey) error {
		err := cb(hostname, remote, key)
		var ke *knownhosts.KeyError
		if errors.As(err, &ke) {
			if len(ke.Want) == 0 {
				return fmt.Errorf("主机 %s 不在 %s 中：先用 ssh 手动连一次确认指纹，或临时设置 %s=1 跳过校验", hostname, kh, envInsecure)
			}
			return fmt.Errorf("主机 %s 的密钥与 %s 记录不一致，可能遭遇中间人攻击或服务器重装：%w", hostname, kh, err)
		}
		return err
	}, nil
}
