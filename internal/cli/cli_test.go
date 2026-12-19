package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/modules"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/record"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// devx 在独立的 DEVX_HOME 下跑一条命令，返回 stdout；每次都重新加载配置，等同于新进程。
func devx(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cfg, err := profile.Load()
	if err != nil {
		t.Fatal(err)
	}
	st, err := record.Open(profile.Home(), cfg.Record.Enabled)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	reg := registry.New()
	a := app.New(reg, cfg, st, "cli")
	modules.RegisterAll(a, reg)

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	out := make(chan string)
	go func() { b, _ := io.ReadAll(r); out <- string(b) }()
	root := Build(a, "test")
	root.SetArgs(args)
	root.SetErr(io.Discard)
	runErr := root.ExecuteContext(context.Background())
	_ = w.Close()
	os.Stdout = old
	return <-out, runErr
}

func must(t *testing.T, args ...string) string {
	t.Helper()
	out, err := devx(t, args...)
	if err != nil {
		t.Fatalf("devx %v：%v\n%s", args, err, out)
	}
	return out
}

func mustFail(t *testing.T, want string, args ...string) {
	t.Helper()
	out, err := devx(t, args...)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("devx %v 应失败并提示 %q，实际 %v\n%s", args, want, err, out)
	}
}

func configText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(profile.Home(), "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTargetsLifecycle(t *testing.T) {
	t.Setenv("DEVX_HOME", t.TempDir())
	must(t, "targets", "add", "jump", "--kind", "ssh", "--host", "h", "--user", "u", "--dry-run")
	if strings.Contains(must(t, "targets"), "jump") {
		t.Fatal("dry-run 不应保存")
	}
	must(t, "targets", "add", "jump", "--kind", "ssh", "--host", "h", "--user", "u")
	mustFail(t, "已存在", "targets", "add", "jump", "--kind", "ssh", "--host", "h", "--user", "u")
	mustFail(t, "不存在", "targets", "add", "db", "--kind", "mysql", "--host", "h", "--tunnel", "nope")
	must(t, "targets", "add", "db", "--kind", "mysql", "--host", "h", "--tunnel", "jump", "--pass", "top-secret", "--deny", `a{1,2}`)

	for _, o := range []string{"table", "json"} {
		if out := must(t, "targets", "show", "db", "-o", o); strings.Contains(out, "top-secret") || !strings.Contains(out, "******") {
			t.Errorf("show 没有脱敏：%s", out)
		}
	}
	if out := must(t, "targets", "set", "db", "--host", "h2", "--port", "3307", "--pass", "new-secret"); strings.Contains(out, "new-secret") {
		t.Errorf("set 输出泄露凭据：%s", out)
	}
	if c := configText(t); !strings.Contains(c, "host: h2") || !strings.Contains(c, "port: 3307") || !strings.Contains(c, "a{1,2}") {
		t.Errorf("%s", c)
	}
	mustFail(t, "没有给出", "targets", "set", "db")

	mustFail(t, "--yes", "targets", "rm", "db")
	mustFail(t, "跳板", "targets", "rm", "jump", "--yes")
	must(t, "targets", "set", "db", "--tunnel", "")
	must(t, "targets", "rm", "jump", "--yes")
	if strings.Contains(configText(t), "jump") {
		t.Error("没删掉")
	}
	log := must(t, "log", "search", "--module", "targets", "-o", "json")
	if !strings.Contains(log, "host,pass,port") || strings.Contains(log, "secret") {
		t.Errorf("操作记录应有字段名、没有取值：%s", log)
	}
	mustFail(t, "unknown command", "targets", "shwo")
}

// 配置管理绝不能成为 MCP 工具，否则 agent 可以给自己开写权限。
func TestConfigCommandsNotInRegistry(t *testing.T) {
	t.Setenv("DEVX_HOME", t.TempDir())
	out := must(t, "describe", "-o", "json")
	if strings.Contains(out, `"targets.`) || strings.Contains(out, `"config.`) || !strings.Contains(out, `"gitlab.run_pipeline"`) {
		t.Error("registry 暴露的动作不对")
	}
}

func TestExportImport(t *testing.T) {
	t.Setenv("DEVX_HOME", t.TempDir())
	t.Setenv("DEVX_TEST_BUNDLE_PW", "a long enough passphrase")
	file := filepath.Join(t.TempDir(), "b.yaml")
	must(t, "targets", "add", "r", "--kind", "redis", "--host", "h", "--pass", "top-secret", "--allow-write")
	mustFail(t, "需要口令", "config", "export", "-f", file, "--with-secrets")
	mustFail(t, "不接受明文", "config", "export", "-f", file, "--with-secrets", "--passphrase", "a long enough passphrase")
	must(t, "config", "export", "-f", file, "--with-secrets", "--passphrase", "env:DEVX_TEST_BUNDLE_PW")
	mustFail(t, "--force", "config", "export", "-f", file)
	if b, _ := os.ReadFile(file); strings.Contains(string(b), "top-secret") {
		t.Fatal("导出文件泄露明文")
	}

	t.Setenv("DEVX_HOME", t.TempDir())
	must(t, "config", "import", file, "--dry-run")
	if _, err := os.Stat(filepath.Join(profile.Home(), "config.yaml")); err == nil {
		t.Fatal("dry-run 不应写文件")
	}
	must(t, "config", "import", file, "--passphrase", "env:DEVX_TEST_BUNDLE_PW")
	if c := configText(t); !strings.Contains(c, "top-secret") || strings.Contains(c, "allow_write") {
		t.Errorf("%s", c)
	}
}

// sshServer 启动只认密码的 SSH 服务：SFTP 以 home 为登录目录；有 sh 时支持 exec。
func sshServer(t *testing.T, home, password string) (host, port string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	conf := &gossh.ServerConfig{PasswordCallback: func(_ gossh.ConnMetadata, p []byte) (*gossh.Permissions, error) {
		if string(p) != password {
			return nil, errors.New("密码不对")
		}
		return nil, nil
	}}
	conf.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveConn(c, conf, home)
		}
	}()
	host, port, _ = net.SplitHostPort(ln.Addr().String())
	return host, port
}

func serveConn(c net.Conn, conf *gossh.ServerConfig, home string) {
	_, chans, reqs, err := gossh.NewServerConn(c, conf)
	if err != nil {
		return
	}
	go gossh.DiscardRequests(reqs)
	for nc := range chans {
		ch, rs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range rs {
				switch r.Type {
				case "subsystem":
					_ = r.Reply(true, nil)
					s, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(home))
					if err == nil {
						_ = s.Serve()
					}
					_ = ch.Close()
				case "exec":
					var p struct{ Cmd string }
					_ = gossh.Unmarshal(r.Payload, &p)
					if runtime.GOOS == "windows" {
						_ = r.Reply(false, nil)
						continue
					}
					_ = r.Reply(true, nil)
					cmd := exec.Command("sh", "-c", p.Cmd)
					cmd.Stdout, cmd.Stderr = ch, ch.Stderr()
					_ = cmd.Run()
					_, _ = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Code uint32 }{0}))
					_ = ch.Close()
				default:
					_ = r.Reply(false, nil)
				}
			}
		}()
	}
}

func TestConfigSync(t *testing.T) {
	t.Setenv("DEVX_HOME", t.TempDir())
	t.Setenv("DEVX_SSH_INSECURE", "1")
	t.Setenv("DEVX_TEST_SSH_PW", "pw")
	t.Setenv("DEVX_TEST_ABSENT", "")
	home := t.TempDir()
	host, port := sshServer(t, home, "pw")
	remote := filepath.Join(home, ".dev-tools-cli", "config.yaml")

	must(t, "targets", "add", "box", "--kind", "ssh", "--host", host, "--port", port, "--user", "u", "--pass", "env:DEVX_TEST_SSH_PW")
	must(t, "targets", "add", "db", "--kind", "mysql", "--host", "10.0.0.1", "--pass", "plain-pass", "--allow-write")
	must(t, "targets", "add", "git", "--kind", "gitlab", "--url", "https://g.example.com", "--token", "env:DEVX_TEST_ABSENT")
	if out := must(t, "targets", "test", "box"); !strings.Contains(out, "ok") {
		t.Errorf("%s", out)
	}

	out := must(t, "config", "sync", "-t", "box", "--dry-run")
	if !strings.Contains(out, "[dry-run]") || !strings.Contains(out, "DEVX_TEST_ABSENT") {
		t.Errorf("%s", out)
	}
	if runtime.GOOS != "windows" && (!strings.Contains(out, "未设置的环境变量：DEVX_TEST_ABSENT\n") || strings.Contains(out, "无法核实")) {
		t.Errorf("应准确查出对方未设置的变量：%s", out)
	}
	if _, err := os.Stat(remote); err == nil {
		t.Fatal("dry-run 不应写对方文件")
	}
	mustFail(t, "--write", "config", "sync", "-t", "box")
	mustFail(t, "allow_write", "config", "sync", "-t", "box", "--write")
	must(t, "targets", "set", "box", "--allow-write")
	mustFail(t, "需要 ssh", "config", "sync", "-t", "db", "--write")

	// 对方已有配置和注释，应合并而不是覆盖。
	if err := os.MkdirAll(filepath.Dir(remote), 0o700); err != nil {
		t.Fatal(err)
	}
	orig := "# 对方的注释\ntargets:\n  - name: git\n    kind: gitlab\n    url: https://mine.example.com\n"
	if err := os.WriteFile(remote, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	must(t, "config", "sync", "-t", "box", "db", "git", "--write")
	b, _ := os.ReadFile(remote)
	got := string(b)
	if !strings.HasPrefix(got, orig) || !strings.Contains(got, "name: db") ||
		strings.Contains(got, "plain-pass") || strings.Contains(got, "allow_write") || strings.Contains(got, "name: box") {
		t.Errorf("对方配置不对：\n%s", got)
	}
	if bak, _ := os.ReadFile(remote + ".bak"); string(bak) != orig {
		t.Errorf("备份不对：%s", bak)
	}
	if st, _ := os.Stat(remote); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("权限 %v", st.Mode())
	}

	must(t, "config", "sync", "-t", "box", "db", "--write", "--with-secrets", "--overwrite")
	if b, _ := os.ReadFile(remote); !strings.Contains(string(b), "plain-pass") {
		t.Errorf("--with-secrets 应带上凭据：\n%s", b)
	}
	if left, _ := filepath.Glob(remote + "*.tmp-*"); len(left) > 0 {
		t.Errorf("残留临时文件 %v", left)
	}
	if log := must(t, "log", "search", "--module", "config", "-o", "json"); strings.Contains(log, "plain-pass") || !strings.Contains(log, "策略拒绝") {
		t.Errorf("操作记录不对：%s", log)
	}
}
