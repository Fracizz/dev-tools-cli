package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sample = `# 顶部说明
record:
  enabled: true
targets:
  # 生产库
  - name: prod
    kind: mysql
    host: 10.0.0.1 # 主库
    user: reader
    pass: env:PROD_PASS
    custom_field: keep-me
  - name: jump
    kind: ssh
    host: 1.2.3.4
    user: ops
    allow_write: true
`

func mustDoc(t *testing.T, s string) *Doc {
	t.Helper()
	d, err := ParseDoc([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func mustBytes(t *testing.T, d *Doc) string {
	t.Helper()
	b, err := d.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDocPutKeepsCommentsAndUnknownFields(t *testing.T) {
	d := mustDoc(t, sample)
	p, ok, err := d.Find("prod")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	p.Host, p.Tunnel, p.Pass = "10.0.0.2", "jump", ""
	if err := d.Put(p); err != nil {
		t.Fatal(err)
	}
	out := mustBytes(t, d)
	for _, want := range []string{"# 顶部说明", "# 生产库", "host: 10.0.0.2 # 主库", "custom_field: keep-me", "tunnel: jump", "enabled: true"} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q：\n%s", want, out)
		}
	}
	if strings.Contains(out, "PROD_PASS") {
		t.Errorf("清空的字段应被删除：\n%s", out)
	}
	// 没动过的目标逐字不变。
	if i := strings.Index(sample, "  - name: jump"); !strings.HasSuffix(out, sample[i:]) {
		t.Errorf("jump 不应变化：\n%s", out)
	}
}

func TestDocAddToVariousFiles(t *testing.T) {
	for name, in := range map[string]string{
		"空文件": "", "只有注释": "# 以后再配\n", "targets 为空": "targets:\n", "空数组": "targets: []\n", "没有 targets": "record:\n  enabled: false\n",
	} {
		d := mustDoc(t, in)
		if err := d.Put(Target{Name: "r", Kind: KindRedis, Host: "h", Deny: []string{`a,b\s`}}); err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		out := mustBytes(t, d)
		got, ok, err := mustDoc(t, out).Find("r")
		if err != nil || !ok || got.Host != "h" || len(got.Deny) != 1 || got.Deny[0] != `a,b\s` {
			t.Errorf("%s：往返后不一致 %+v %v\n%s", name, got, err, out)
		}
		if strings.Contains(in, "#") && !strings.Contains(out, "# 以后再配") {
			t.Errorf("%s：注释丢了\n%s", name, out)
		}
	}
}

func TestDocRemove(t *testing.T) {
	d := mustDoc(t, sample)
	if ok, err := d.Remove("nope"); ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := d.Remove("prod"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	ts, _ := d.Targets()
	if len(ts) != 1 || ts[0].Name != "jump" {
		t.Fatalf("%+v", ts)
	}
}

func TestDocRejectsAnchorInheritedClear(t *testing.T) {
	d := mustDoc(t, "base: &b\n  host: h1\ntargets:\n  - <<: *b\n    name: r\n    kind: redis\n    tls: true\n")
	p, _, _ := d.Find("r")
	if p.Host != "h1" {
		t.Skip("YAML 库未展开合并键")
	}
	p.Host = ""
	if err := d.Put(p); err == nil {
		t.Error("继承来的键清不掉，应报错而不是假装成功")
	}
}

func TestSaveBackupAndConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.yaml")
	d, err := LoadDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Put(Target{Name: "a", Kind: KindRedis, Host: "h"})
	if err := d.Save(path); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(path)

	d1, _ := LoadDoc(path)
	d2, _ := LoadDoc(path)
	_ = d1.Put(Target{Name: "b", Kind: KindRedis, Host: "h"})
	_ = d2.Put(Target{Name: "c", Kind: KindRedis, Host: "h"})
	if err := d1.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := d2.Save(path); err == nil {
		t.Error("文件已被改过，第二次保存应被拒绝")
	}
	if bak, _ := os.ReadFile(path + ".bak"); string(bak) != string(first) {
		t.Errorf("备份内容不对：%s", bak)
	}
	if left, _ := filepath.Glob(path + "*.tmp-*"); len(left) > 0 {
		t.Errorf("残留临时文件 %v", left)
	}
}

func TestValidateAndTunnel(t *testing.T) {
	bad := []Target{
		{Name: "x"}, {Name: "x", Kind: "oracle"}, {Name: "x", Kind: KindMySQL}, {Name: "x", Kind: KindSSH, Host: "h"},
		{Name: "x", Kind: KindGitLab, URL: "gitlab.example.com"}, {Name: "x", Kind: KindGitLab, URL: "https://u:p@h"},
		{Name: "x", Kind: KindRedis, Host: "h", Deny: []string{"("}}, {Name: "x", Kind: KindRedis, Host: "h", Port: 70000},
	}
	for _, b := range bad {
		if b.Validate() == nil {
			t.Errorf("应被拒绝：%+v", b)
		}
	}
	ts := []Target{
		{Name: "a", Kind: KindSSH, Tunnel: "b"}, {Name: "b", Kind: KindSSH, Tunnel: "a"},
		{Name: "r", Kind: KindRedis}, {Name: "m", Kind: KindMySQL, Tunnel: "r"}, {Name: "n", Kind: KindMySQL, Tunnel: "gone"},
	}
	for _, n := range []string{"a", "m", "n"} {
		if CheckTunnel(ts, n) == nil {
			t.Errorf("%s 的跳板应报错", n)
		}
	}
	if err := CheckTunnel(ts, "r"); err != nil {
		t.Error(err)
	}
}

func TestMaskedDoesNotTouchOriginal(t *testing.T) {
	o := Target{Pass: "p1", Token: "env:T", Passphrase: "p2", URL: "https://u:pw@h/"}
	m := o.Masked()
	if m.Pass != "******" || m.Passphrase != "******" || m.Token != "env:T" || strings.Contains(m.URL, "pw") {
		t.Errorf("%+v", m)
	}
	if o.Pass != "p1" {
		t.Error("原目标被改了")
	}
}
