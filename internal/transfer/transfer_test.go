package transfer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Fracizz/dev-tools-cli/internal/profile"
)

const pw = "correct horse battery"

func source() []profile.Target {
	return []profile.Target{
		{Name: "jump", Kind: profile.KindSSH, Host: "1.1.1.1", User: "ops", KeyFile: "~/.ssh/devx-test-no-such-key", AllowWrite: true},
		{Name: "db", Kind: profile.KindMySQL, Host: "10.0.0.1", User: "u", Pass: "s3cret-plain", Tunnel: "jump", AllowDanger: true},
		{Name: "git", Kind: profile.KindGitLab, URL: "https://git.example.com", Token: "env:DEVX_TEST_UNSET_TOKEN"},
	}
}

func roundTrip(t *testing.T, o BuildOptions, pass string) *Bundle {
	t.Helper()
	b, err := Build(source(), o)
	if err != nil {
		t.Fatal(err)
	}
	if pass != "" {
		if err := b.Seal(pass); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := b.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "s3cret-plain") {
		t.Fatalf("导出文件泄露明文：\n%s", raw)
	}
	out, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func apply(t *testing.T, root string, b *Bundle, o Options) *Report {
	t.Helper()
	r, err := Apply(context.Background(), LocalFS{Root: root}, b, o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func load(t *testing.T, root, name string) profile.Target {
	t.Helper()
	d, err := profile.LoadDoc(filepath.Join(root, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := d.Find(name)
	if err != nil || !ok {
		t.Fatalf("没有目标 %s：%v", name, err)
	}
	return got
}

func actions(r *Report) string {
	var s []string
	for _, it := range r.Items {
		s = append(s, it.Name+"="+it.Action)
	}
	return strings.Join(s, " ")
}

func TestImportDefaultsAreSafe(t *testing.T) {
	root := t.TempDir()
	b := roundTrip(t, BuildOptions{}, "")

	dry := apply(t, root, b, Options{DryRun: true})
	if _, err := os.Stat(filepath.Join(root, "config.yaml")); !os.IsNotExist(err) {
		t.Fatal("dry-run 不应写文件")
	}
	if dry.Written || actions(dry) != "jump=新增 db=新增 git=新增" {
		t.Fatalf("%+v", dry)
	}

	r := apply(t, root, b, Options{})
	if !slices.Equal(r.Items[1].MissingSecrets, []string{"pass"}) || !r.Items[0].PermissionsReset {
		t.Errorf("%+v", r.Items)
	}
	if !slices.Equal(r.EnvUnset, []string{"DEVX_TEST_UNSET_TOKEN"}) || len(r.KeysMissing) != 1 {
		t.Errorf("依赖检查不对：%+v", r)
	}
	if j, d := load(t, root, "jump"), load(t, root, "db"); j.AllowWrite || d.AllowDanger {
		t.Error("写权限应默认关闭")
	}
	// 再导一次应全部相同、不写文件。
	if r := apply(t, root, b, Options{}); r.Written || actions(r) != "jump=相同 db=相同 git=相同" {
		t.Errorf("%+v", r)
	}
}

func TestSealedSecrets(t *testing.T) {
	b := roundTrip(t, BuildOptions{WithSecrets: true}, pw)
	if b.Unseal("wrong passphrase") == nil {
		t.Fatal("错误口令应失败")
	}
	if err := b.Unseal(pw); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	apply(t, root, b, Options{})
	if got := load(t, root, "db").Pass; got != "s3cret-plain" {
		t.Errorf("pass = %q", got)
	}

	// 改掉 host 再导入会把密码送到别处，必须解不开。
	evil := roundTrip(t, BuildOptions{WithSecrets: true}, pw)
	evil.Targets[1].Host = "6.6.6.6"
	if evil.Unseal(pw) == nil {
		t.Error("内容被篡改后不应解密成功")
	}

	plain, err := Build(source(), BuildOptions{WithSecrets: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plain.Marshal(); err == nil {
		t.Error("未加密的凭据不应允许写出")
	}
	if plain.Seal("short") == nil {
		t.Error("过短的口令应被拒绝")
	}
}

func TestConflictHandling(t *testing.T) {
	root := t.TempDir()
	local := `targets:
  - name: db
    kind: mysql
    host: 10.0.0.1
    user: u
    pass: local-pass
    tunnel: jump
    allow_write: true
  - name: git
    kind: gitlab
    url: https://old.example.com
    token: local-token
    allow_write: true
`
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, []byte(local), 0o600); err != nil {
		t.Fatal(err)
	}
	src := source()
	src[1].Desc = "新说明"
	src[2].Token = "plain-token"
	b, err := Build(src, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}

	r := apply(t, root, b, Options{})
	if actions(r) != "jump=新增 db=跳过 git=跳过" {
		t.Fatalf("%s", actions(r))
	}
	if load(t, root, "db").Desc != "" {
		t.Error("跳过的目标不应变化")
	}

	r = apply(t, root, b, Options{Overwrite: true})
	if actions(r) != "jump=相同 db=覆盖 git=覆盖" {
		t.Fatalf("%s", actions(r))
	}
	// 地址没变：沿用本机凭据与写权限。
	if d := load(t, root, "db"); d.Desc != "新说明" || d.Pass != "local-pass" || !d.AllowWrite {
		t.Errorf("%+v", d)
	}
	// 地址变了：不能把本机凭据发给新地址，写权限也要收回。
	if g := load(t, root, "git"); g.URL != "https://git.example.com" || g.Token != "" || g.AllowWrite {
		t.Errorf("%+v", g)
	}
}

func TestKeepPermissions(t *testing.T) {
	root := t.TempDir()
	apply(t, root, roundTrip(t, BuildOptions{}, ""), Options{KeepPermissions: true})
	if !load(t, root, "jump").AllowWrite || !load(t, root, "db").AllowDanger {
		t.Error("应沿用导出方的权限")
	}
}

func TestBuildSelectsTunnelAndPortablePath(t *testing.T) {
	home := t.TempDir()
	src := source()
	src[0].KeyFile = filepath.Join(home, ".ssh", "id")
	b, err := Build(src, BuildOptions{Names: []string{"db"}, Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Targets) != 2 || b.Targets[0].Name != "jump" || b.Targets[0].KeyFile != "~/.ssh/id" {
		t.Errorf("%+v", b.Targets)
	}
	if src[1].Pass == "" {
		t.Error("打包不应改动来源")
	}
	if _, err := Build(src, BuildOptions{Names: []string{"nope"}}); err == nil {
		t.Error("不存在的目标应报错")
	}
}

func TestSkills(t *testing.T) {
	dir := t.TempDir()
	body := "name: s\nsteps:\n  - {id: a, use: db.query}\n"
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	b := roundTrip(t, BuildOptions{SkillDir: dir, WithSecrets: true}, pw)
	if err := b.Unseal(pw); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	apply(t, root, b, Options{})
	if got, _ := os.ReadFile(filepath.Join(root, "skills", "s.yaml")); string(got) != body {
		t.Errorf("%q", got)
	}
	for _, name := range []string{"../x.yaml", `..\x.yaml`, "C:x.yaml", ".hidden.yaml", "x.sh"} {
		if checkSkillName(name) == nil {
			t.Errorf("%q 应被拒绝", name)
		}
	}
}

func TestParseRejects(t *testing.T) {
	for _, s := range []string{
		"", "targets: []", "devx_bundle: 99",
		"devx_bundle: 1\ntargets: [{name: a, kind: redis, host: h}, {name: a, kind: redis, host: h}]",
		"devx_bundle: 1\nskills: {'../a.yaml': 'steps: [{id: a, use: b}]'}",
		"devx_bundle: 1\nskills: {'a.yaml': 'steps: []'}",
	} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("应被拒绝：%s", s)
		}
	}
}
