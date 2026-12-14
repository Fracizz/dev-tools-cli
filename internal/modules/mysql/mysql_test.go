package mysql

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Fracizz/dev-tools-cli/internal/profile"
)

func TestBuildDSNDefaults(t *testing.T) {
	tg := &profile.Target{User: "root", Host: "10.0.0.1", Port: 3306, Database: "app"}
	got := buildDSN(tg, "p@ss", "tcp")
	want := "root:p@ss@tcp(10.0.0.1:3306)/app?parseTime=true&timeout=10s&readTimeout=30s&charset=utf8mb4"
	if got != want {
		t.Fatalf("DSN 不符\n got: %s\nwant: %s", got, want)
	}
}

func TestBuildDSNParamsOverrideAndDedup(t *testing.T) {
	tg := &profile.Target{
		User: "u", Host: "h", Port: 3307,
		Params: "?timeout=3s&loc=UTC&parseTime=false",
	}
	got := buildDSN(tg, "x", "tcp")
	want := "u:x@tcp(h:3307)/?timeout=3s&loc=UTC&parseTime=false&readTimeout=30s&charset=utf8mb4"
	if got != want {
		t.Fatalf("DSN 不符\n got: %s\nwant: %s", got, want)
	}
	for _, k := range []string{"parseTime=", "timeout=", "charset="} {
		if n := strings.Count(got, k); n != 1 {
			t.Errorf("%s 出现了 %d 次，应为 1", k, n)
		}
	}
}

func TestBuildDSNTLS(t *testing.T) {
	tg := &profile.Target{User: "u", Host: "h", Port: 1, TLS: true}
	if got := buildDSN(tg, "", "tcp"); !strings.Contains(got, "tls=true") {
		t.Errorf("TLS 目标应追加 tls=true：%s", got)
	}
	tg.Params = "tls=skip-verify"
	got := buildDSN(tg, "", "tcp")
	if strings.Contains(got, "tls=true") || !strings.Contains(got, "tls=skip-verify") {
		t.Errorf("Params 里的 tls 应优先：%s", got)
	}
}

func TestBuildDSNTunnel(t *testing.T) {
	tg := &profile.Target{Name: "prod db", User: "u", Host: "10.1.1.1", Port: 3306, Database: "d"}
	name := tunnelNetName(tg.Name)
	if name != "devx-tunnel-prod_db" {
		t.Fatalf("net 名 = %q", name)
	}
	got := buildDSN(tg, "pw", name)
	if !strings.HasPrefix(got, "u:pw@devx-tunnel-prod_db(10.1.1.1:3306)/d?") {
		t.Errorf("跳板 DSN 不符：%s", got)
	}
	if strings.Contains(got, "tcp(") {
		t.Errorf("跳板 DSN 不应含 tcp(：%s", got)
	}
}

type fakeDialer struct{ addr string }

func (f *fakeDialer) DialContext(_ context.Context, _, addr string) (net.Conn, error) {
	f.addr = addr
	return nil, errors.New("fake")
}

func TestRegisterTunnelIdempotent(t *testing.T) {
	// 重复注册同名 net 不得 panic，且后注册的 Dialer 生效。
	d1, d2 := &fakeDialer{}, &fakeDialer{}
	registerTunnel("devx-tunnel-test", d1)
	registerTunnel("devx-tunnel-test", d2)
	v, ok := tunnelDialers.Load("devx-tunnel-test")
	if !ok || v.(Dialer) != Dialer(d2) {
		t.Fatalf("应使用最新的 Dialer：%v", v)
	}
}

type fakeRows struct {
	cols []string
	data [][]any
	i    int
	err  error
}

func (f *fakeRows) Columns() ([]string, error) { return f.cols, nil }
func (f *fakeRows) Next() bool {
	if f.i < len(f.data) {
		f.i++
		return true
	}
	return false
}
func (f *fakeRows) Scan(dest ...any) error {
	for i, d := range dest {
		*(d.(*any)) = f.data[f.i-1][i]
	}
	return nil
}
func (f *fakeRows) Err() error { return f.err }

func makeRows(n int) *fakeRows {
	f := &fakeRows{cols: []string{"id", "name"}}
	for i := 0; i < n; i++ {
		f.data = append(f.data, []any{int64(i), []byte("n")})
	}
	return f
}

func TestCollectRowsTruncate(t *testing.T) {
	cols, rows, trunc, err := collectRows(makeRows(5), 3)
	if err != nil || !trunc || len(rows) != 3 || len(cols) != 2 {
		t.Fatalf("cols=%v rows=%d trunc=%v err=%v", cols, len(rows), trunc, err)
	}
}

func TestCollectRowsExactLimitNotTruncated(t *testing.T) {
	_, rows, trunc, err := collectRows(makeRows(3), 3)
	if err != nil || trunc || len(rows) != 3 {
		t.Fatalf("rows=%d trunc=%v err=%v", len(rows), trunc, err)
	}
}

func TestCollectRowsUnlimited(t *testing.T) {
	_, rows, trunc, _ := collectRows(makeRows(500), 0)
	if trunc || len(rows) != 500 {
		t.Fatalf("rows=%d trunc=%v", len(rows), trunc)
	}
}

func TestCollectRowsErr(t *testing.T) {
	f := makeRows(1)
	f.err = errors.New("boom")
	if _, _, _, err := collectRows(f, 10); err == nil {
		t.Fatal("应返回迭代错误")
	}
}

func TestNormalizeValue(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct{ in, want any }{
		{[]byte("abc"), "abc"},
		{nil, nil},
		{int64(7), int64(7)},
		{"s", "s"},
		{ts, "2026-01-02 03:04:05"},
		{ts.Add(1500 * time.Microsecond), "2026-01-02 03:04:05.0015"},
	}
	for _, c := range cases {
		if got := normalizeValue(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("normalizeValue(%v) = %#v，期望 %#v", c.in, got, c.want)
		}
	}
	_, rows, _, _ := collectRows(&fakeRows{cols: []string{"a"}, data: [][]any{{nil}}}, 0)
	if rows[0][0] != nil {
		t.Errorf("NULL 应保持 nil：%#v", rows[0][0])
	}
}

func TestQuoteIdentAndSplitTable(t *testing.T) {
	if got := quoteIdent("a`b"); got != "`a``b`" {
		t.Errorf("quoteIdent = %s", got)
	}
	if s, tb := splitTable("db1.users"); s != "db1" || tb != "users" {
		t.Errorf("splitTable = %q %q", s, tb)
	}
	if s, tb := splitTable("users"); s != "" || tb != "users" {
		t.Errorf("splitTable = %q %q", s, tb)
	}
}

func TestBrief(t *testing.T) {
	if got := brief("select\n  1"); got != "select 1" {
		t.Errorf("brief = %q", got)
	}
	if got := brief(strings.Repeat("x", 200)); len([]rune(got)) != 83 {
		t.Errorf("brief 长度 = %d", len([]rune(got)))
	}
}
