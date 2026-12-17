package ssh

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("无主目录")
	}
	cases := map[string]string{
		"~":                  home,
		"~/.ssh/id_rsa":      filepath.Join(home, ".ssh", "id_rsa"),
		"/etc/hosts":         "/etc/hosts",
		"relative/key":       "relative/key",
		"~user/x":            "~user/x", // 不支持 ~user 形式，原样保留
		"":                   "",
		`C:\keys\id_ed25519`: `C:\keys\id_ed25519`,
	}
	for in, want := range cases {
		got, err := expandHome(in)
		if err != nil || got != want {
			t.Errorf("expandHome(%q) = %q, %v；期望 %q", in, got, err, want)
		}
	}
}

func TestRemotePath(t *testing.T) {
	cases := map[string]string{
		"":          ".",
		"~":         ".",
		"~/":        ".",
		"~/a/b":     "a/b",
		"/var/log":  "/var/log",
		`a\b`:       "a/b",
		"relative/": "relative/",
	}
	for in, want := range cases {
		if got := remotePath(in); got != want {
			t.Errorf("remotePath(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestRemoteDest(t *testing.T) {
	cases := []struct{ remote, name, want string }{
		{"/tmp/", "a.txt", "/tmp/a.txt"},
		{"/tmp/b.txt", "a.txt", "/tmp/b.txt"},
		{"~/", "a.txt", "a.txt"},
		{".", "a.txt", "a.txt"},
	}
	for _, c := range cases {
		if got := remoteDest(c.remote, c.name); got != c.want {
			t.Errorf("remoteDest(%q,%q) = %q，期望 %q", c.remote, c.name, got, c.want)
		}
	}
}

func TestBuildCommand(t *testing.T) {
	cases := []struct{ cwd, cmd, want string }{
		{"", "ls -l", "ls -l"},
		{"/var/log", "tail -n 5 syslog", "cd /var/log && tail -n 5 syslog"},
		{"~/app", "make", "cd ~/app && make"},
		{"/tmp/my dir", "ls", "cd '/tmp/my dir' && ls"},
		{"/tmp/it's", "ls", `cd '/tmp/it'\''s' && ls`},
		{"/tmp;rm -rf /", "ls", "cd '/tmp;rm -rf /' && ls"},
	}
	for _, c := range cases {
		if got := buildCommand(c.cwd, c.cmd); got != c.want {
			t.Errorf("buildCommand(%q,%q) = %q，期望 %q", c.cwd, c.cmd, got, c.want)
		}
	}
}

func TestTailLines(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"a\nb\nc\n", 2, "b\nc\n"},
		{"a\nb\nc", 2, "b\nc"},
		{"a\nb\nc\n", 10, "a\nb\nc\n"},
		{"a\nb\nc\n", 1, "c\n"},
		{"a\nb\nc\n", 3, "a\nb\nc\n"},
		{"a\nb\nc\n", 0, "a\nb\nc\n"},
		{"", 3, ""},
		{"only", 1, "only"},
		{"a\n\n\n", 2, "\n\n"},
	}
	for _, c := range cases {
		if got := string(tailLines([]byte(c.in), c.n)); got != c.want {
			t.Errorf("tailLines(%q,%d) = %q，期望 %q", c.in, c.n, got, c.want)
		}
	}
}

func TestOutputResultSmall(t *testing.T) {
	data := bytes.Repeat([]byte("x"), inlineLimit)
	res := outputResult(data, false)
	if res.Blob != nil || res.Text != string(data) {
		t.Fatalf("恰好 8KB 应放 Text：blob=%d text=%d", len(res.Blob), len(res.Text))
	}
	if res := outputResult(nil, false); res.Text != "" || res.Blob != nil {
		t.Fatalf("空输出应为空 Text")
	}
}

func TestOutputResultLarge(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 1000; i++ {
		sb.WriteString("line-")
		sb.WriteString(strings.Repeat("y", 20))
		sb.WriteString("\n")
	}
	data := []byte(sb.String())
	res := outputResult(data, false)
	if !bytes.Equal(res.Blob, data) {
		t.Fatalf("大输出应完整放进 Blob")
	}
	if got := strings.Count(res.Text, "line-"); got != summaryLines {
		t.Errorf("摘要应含 %d 行，实际 %d", summaryLines, got)
	}
	if !strings.Contains(res.Text, "完整输出见 devx log show <id> --full") {
		t.Errorf("摘要缺少完整输出提示：%q", res.Text)
	}
	if len(res.Text) > inlineLimit {
		t.Errorf("摘要不应超过 %d 字节", inlineLimit)
	}
}

func TestOutputResultLongLines(t *testing.T) {
	// 少量超长行（总量大）：摘要仍需限长。
	data := bytes.Repeat([]byte("z"), 100*1024)
	res := outputResult(data, false)
	if len(res.Blob) != len(data) || len(res.Text) > inlineLimit+200 {
		t.Errorf("超长单行摘要未限长：text=%d blob=%d", len(res.Text), len(res.Blob))
	}
}

func TestLastLines(t *testing.T) {
	if got := lastLines("a\nb\nc\n\n", 2); got != "b\nc" {
		t.Errorf("lastLines = %q", got)
	}
	if got := lastLines("  \n", 3); got != "" {
		t.Errorf("空白应得空串，实际 %q", got)
	}
}

func TestPayloads(t *testing.T) {
	reg := registry.New()
	a := app.New(reg, &profile.Config{}, nil, "test")
	Register(a, reg)

	for _, id := range []string{"ssh.exec", "ssh.push", "ssh.pull", "ssh.cat", "ssh.ls"} {
		act, ok := reg.Lookup(id)
		if !ok {
			t.Fatalf("未注册 %s", id)
		}
		if !act.NeedTarget || act.TargetKind != "ssh" || act.Module != "ssh" {
			t.Errorf("%s 的 Module/NeedTarget/TargetKind 不符合规格", id)
		}
		if act.Write != (id == "ssh.push") {
			t.Errorf("%s 的 Write 标记错误", id)
		}
	}

	// 经 DryRun 管道取到 payload（输出形如 "[dry-run] ...\n<payload>"）。
	cfg := &profile.Config{Targets: []profile.Target{{Name: "box", Kind: profile.KindSSH, Host: "h", Port: 22, User: "u", AllowWrite: true}}}
	cases := []struct {
		id   string
		args registry.Args
		want string
	}{
		{"ssh.exec", registry.Args{"command": "ls -l"}, "ls -l"},
		{"ssh.exec", registry.Args{"command": "make", "cwd": "/srv/app"}, "cd /srv/app && make"},
		{"ssh.push", registry.Args{"local": "a.txt", "remote": "/tmp/a.txt"}, "a.txt -> /tmp/a.txt"},
		{"ssh.pull", registry.Args{"remote": "/tmp/a.txt", "local": "a.txt"}, "/tmp/a.txt -> a.txt"},
		{"ssh.cat", registry.Args{"path": "/etc/hosts"}, "/etc/hosts"},
		{"ssh.ls", registry.Args{"path": "/var"}, "/var"},
	}
	// payload 表属于 App 实例，换成带目标的新 App 再注册一次。
	reg2 := registry.New()
	a = app.New(reg2, cfg, nil, "test")
	Register(a, reg2)
	for _, c := range cases {
		res, err := a.Execute(t.Context(), app.Call{ActionID: c.id, Target: "box", Args: c.args, Write: true, DryRun: true})
		if err != nil {
			t.Fatalf("%s dry-run：%v", c.id, err)
		}
		if !strings.HasSuffix(res.Text, "\n"+c.want) {
			t.Errorf("%s payload = %q，期望以 %q 结尾", c.id, res.Text, c.want)
		}
	}
}

func TestExecPayloadBlocksDanger(t *testing.T) {
	reg := registry.New()
	cfg := &profile.Config{Targets: []profile.Target{{Name: "box", Kind: profile.KindSSH, Host: "h", Port: 22, User: "u", AllowWrite: true}}}
	a := app.New(reg, cfg, nil, "test")
	Register(a, reg)
	// rm -rf 藏在 cwd 前缀之后也必须被内置黑名单拦住。
	_, err := a.Execute(t.Context(), app.Call{ActionID: "ssh.exec", Target: "box",
		Args: registry.Args{"command": "rm -rf build", "cwd": "/srv"}, Write: true, DryRun: true})
	if err == nil {
		t.Fatal("rm -rf 应被策略层拦截")
	}
}
