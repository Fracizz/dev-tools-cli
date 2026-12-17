package policy

import (
	"context"
	"testing"

	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

func TestIsReadOnlySQL(t *testing.T) {
	cases := map[string]bool{
		"SELECT 1":                             true,
		"  select * from t where id=1":         true,
		"SHOW TABLES":                          true,
		"EXPLAIN SELECT 1":                     true,
		"WITH a AS (SELECT 1) SELECT * FROM a": true,
		"UPDATE t SET a=1":                     false,
		"DELETE FROM t":                        false,
		"SELECT 1; DROP TABLE t":               false, // 多语句一律视为非只读
		"select 1;":                            true,  // 尾分号不算多语句
		"INSERT INTO t VALUES (1)":             false,
	}
	for sql, want := range cases {
		if got := IsReadOnlySQL(sql); got != want {
			t.Errorf("IsReadOnlySQL(%q) = %v，期望 %v", sql, got, want)
		}
	}
}

func TestCheckWriteGate(t *testing.T) {
	act := &registry.Action{Module: "db", Name: "exec", Write: true, Run: noop}
	ro := &profile.Target{Name: "prod-ro", Kind: profile.KindMySQL}
	rw := &profile.Target{Name: "stage", Kind: profile.KindMySQL, AllowWrite: true}

	// 没加 --write
	if err := Check(act, ro, &registry.Request{}, "UPDATE t SET a=1"); err == nil {
		t.Fatal("缺少 --write 时应当拒绝")
	}
	// 加了 --write 但目标只读
	if err := Check(act, ro, &registry.Request{Write: true}, "UPDATE t SET a=1"); err == nil {
		t.Fatal("目标只读时应当拒绝")
	}
	// 目标可写
	if err := Check(act, rw, &registry.Request{Write: true}, "UPDATE t SET a=1 WHERE id=1"); err != nil {
		t.Fatalf("可写目标上应当放行，却得到：%v", err)
	}
}

func TestCheckDangerNeedsBoth(t *testing.T) {
	act := &registry.Action{Module: "db", Name: "exec", Write: true, Run: noop}
	// 无 WHERE 的 UPDATE 命中内置黑名单
	tgt := &profile.Target{Name: "stage", Kind: profile.KindMySQL, AllowWrite: true}
	if err := Check(act, tgt, &registry.Request{Write: true, Yes: true}, "UPDATE t SET a=1"); err == nil {
		t.Fatal("未开 allow_danger 时应当拒绝危险语句")
	}
	tgt.AllowDanger = true
	if err := Check(act, tgt, &registry.Request{Write: true}, "UPDATE t SET a=1"); err == nil {
		t.Fatal("缺少 --yes 时应当拒绝危险语句")
	}
	if err := Check(act, tgt, &registry.Request{Write: true, Yes: true}, "UPDATE t SET a=1"); err != nil {
		t.Fatalf("两个开关都给齐后应当放行，却得到：%v", err)
	}
}

func TestCheckSSHDangerAndDeny(t *testing.T) {
	act := &registry.Action{Module: "ssh", Name: "exec", Run: noop}
	tgt := &profile.Target{Name: "box", Kind: profile.KindSSH}

	if err := Check(act, tgt, &registry.Request{}, "rm -rf /var/log/app"); err == nil {
		t.Fatal("rm -rf 应当被内置黑名单拦住")
	}
	if err := Check(act, tgt, &registry.Request{}, "systemctl is-active nginx"); err != nil {
		t.Fatalf("普通只读命令应当放行，却得到：%v", err)
	}

	tgt.AllowWrite = true
	tgt.Deny = []string{`\bsystemctl\s+stop\b`}
	if err := Check(act, tgt, &registry.Request{Write: true}, "systemctl stop nginx"); err == nil {
		t.Fatal("目标级 deny 规则应当生效")
	}

	tgt.Deny = nil
	tgt.Allow = []string{`^systemctl is-active`}
	if err := Check(act, tgt, &registry.Request{}, "cat /etc/passwd"); err == nil {
		t.Fatal("配了 allow 白名单后，名单外的命令应当被拒")
	}
	if err := Check(act, tgt, &registry.Request{}, "systemctl is-active nginx"); err != nil {
		t.Fatalf("名单内的命令应当放行，却得到：%v", err)
	}
}

func TestCheckRedisFlushBlocked(t *testing.T) {
	act := &registry.Action{Module: "redis", Name: "cmd", Run: noop}
	tgt := &profile.Target{Name: "cache", Kind: profile.KindRedis, AllowWrite: true}
	if err := Check(act, tgt, &registry.Request{Write: true, Yes: true}, "FLUSHALL"); err == nil {
		t.Fatal("FLUSHALL 应当被内置黑名单拦住")
	}
}

func TestReadOnlyShell(t *testing.T) {
	ok := []string{
		"ls -l /var/log", "cd /srv/app && cat VERSION", "systemctl is-active nginx",
		"ps aux | grep -E \"java|nginx\" | wc -l", "tail -n 100 /var/log/app/*.log",
		"journalctl -u nginx --since today --no-pager", "docker ps -a", "ip -br addr show",
		"find /srv -name '*.jar' -mtime -1", "du -sh /srv | sort -rh | head", "grep 'a;b' f; df -h;",
	}
	for _, c := range ok {
		if !isReadOnlyShell(c) {
			t.Errorf("应判为只读：%q", c)
		}
	}
	bad := []string{
		"systemctl stop nginx", "systemctl --now disable nginx", "kill 1", "echo x > /etc/passwd",
		"cat a >> b", "ls; reboot", "ls && touch x", "ls & touch x", "ls\ntouch x", "echo $(touch x)",
		"echo `touch x`", "echo \"$(touch x)\"", "find . -delete", "find . \"-exec\" rm ;", "find . -'delete'",
		"find . *", "sort -uo /etc/passwd f", "sort --outp=x f", "uniq in out", "date -s 2020-01-01",
		"hostname evil", "journalctl --vacuum-size=1M", "journalctl --rot", "ss -K dst 1.1.1.1",
		"ip link set eth0 down", "docker rm x", "nginx -s reload", "sed -i s/a/b/ f", "FOO=1 ls", "/bin/ls",
		"echo 'a & del x'", "echo \"a\\\"&calc\"", "echo ‘x’", "cat 'unterminated",
	}
	for _, c := range bad {
		if isReadOnlyShell(c) {
			t.Errorf("不应判为只读：%q", c)
		}
	}
}

func TestReadOnlyRedis(t *testing.T) {
	for _, c := range []string{"TTL k", "hgetall user:1", "CLIENT LIST", "memory usage k", "config get maxmemory"} {
		if !isReadOnlyRedis(c) {
			t.Errorf("应判为只读：%q", c)
		}
	}
	for _, c := range []string{"MSET a 1", "HMSET h a 1", "GEOADD g 1 2 m", "EVAL x 0", "CLIENT KILL x", "CONFIG SET a b", "GETEX k", "client"} {
		if isReadOnlyRedis(c) {
			t.Errorf("不应判为只读：%q", c)
		}
	}
}

func TestCheckPassthroughNeedsWrite(t *testing.T) {
	for _, c := range []struct {
		module, payload string
		kind            profile.Kind
	}{
		{"ssh", "touch /tmp/x", profile.KindSSH},
		{"redis", "MSET a 1", profile.KindRedis},
	} {
		name := map[string]string{"ssh": "exec", "redis": "cmd"}[c.module]
		act := &registry.Action{Module: c.module, Name: name, Run: noop}
		tgt := &profile.Target{Name: "ro", Kind: c.kind}
		for _, req := range []*registry.Request{{}, {Write: true}} {
			if err := Check(act, tgt, req, c.payload); err == nil {
				t.Errorf("只读目标应拒绝 %q（write=%v）", c.payload, req.Write)
			}
		}
		tgt.AllowWrite = true
		if err := Check(act, tgt, &registry.Request{Write: true}, c.payload); err != nil {
			t.Errorf("可写目标 + --write 应放行 %q：%v", c.payload, err)
		}
	}
}

func noop(_ context.Context, _ *registry.Request) (*registry.Result, error) { return nil, nil }
