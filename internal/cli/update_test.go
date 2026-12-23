package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/record"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// TestUpdateNotice 检查新版本提示：每天一次、只在表格输出时出现、可关闭、不影响命令本身。
func TestUpdateNotice(t *testing.T) {
	queries := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		queries++
		_, _ = fmt.Fprintf(w, `{"code":200,"data":{"tools":[{"code":"devx","versions":[{"version":"1.2.0",
			"packages":[{"arch":"%s-%s","kind":"install"}]}]}]}}`, runtime.GOOS, runtime.GOARCH)
	}))
	defer srv.Close()
	t.Setenv("DEVX_UPDATE_URL", srv.URL)

	run := func(home string, args ...string) string {
		t.Helper()
		t.Setenv("DEVX_HOME", home)
		cfg, err := profile.Load()
		if err != nil {
			t.Fatal(err)
		}
		st, err := record.Open(home, false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		var stderr bytes.Buffer
		root := Build(app.New(registry.New(), cfg, st, "cli"), "1.0.0")
		root.SetArgs(args)
		root.SetErr(&stderr)
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		return stderr.String()
	}

	home := t.TempDir()
	if got := run(home, "targets", "-o", "json"); got != "" || queries != 0 {
		t.Fatalf("机读输出不应检查或提示：%q，查询 %d 次", got, queries)
	}
	if got := run(home, "targets"); !strings.Contains(got, "1.2.0") || !strings.Contains(got, "devx update") {
		t.Fatalf("当天第一条命令应提示新版本，得到 %q", got)
	}
	if got := run(home, "targets"); got != "" || queries != 1 {
		t.Fatalf("当天不应重复提示：%q，查询 %d 次", got, queries)
	}

	off := t.TempDir()
	if err := os.WriteFile(filepath.Join(off, "config.yaml"), []byte("update: { check: false }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run(off, "targets"); got != "" || queries != 1 {
		t.Fatalf("关闭检查后仍联网或提示：%q，查询 %d 次", got, queries)
	}
}
