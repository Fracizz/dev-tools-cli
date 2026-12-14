package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/Fracizz/dev-tools-cli/internal/app"
	"github.com/Fracizz/dev-tools-cli/internal/profile"
)

// Dialer 由 ssh 模块的连接对象实现，用于经跳板机建立 TCP 连接。
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// defaultParams 是追加到 DSN 的默认参数，顺序固定以保证 DSN 可预期；
// Target.Params 里已有的同名键优先，不会重复追加。
var defaultParams = [][2]string{
	{"parseTime", "true"},
	{"timeout", "10s"},
	{"readTimeout", "30s"},
	{"charset", "utf8mb4"},
}

// buildDSN 拼装 go-sql-driver 的 DSN：user:pass@net(host:port)/database?params。
// netName 为 "tcp" 或经跳板注册的自定义 net 名。
func buildDSN(t *profile.Target, pass, netName string) string {
	if netName == "" {
		netName = "tcp"
	}
	var parts []string
	seen := map[string]bool{}
	for _, kv := range strings.Split(strings.TrimPrefix(t.Params, "?"), "&") {
		if kv == "" {
			continue
		}
		key, _, _ := strings.Cut(kv, "=")
		if key == "" {
			continue
		}
		seen[key] = true
		parts = append(parts, kv)
	}
	if t.TLS && !seen["tls"] {
		seen["tls"] = true
		parts = append(parts, "tls=true")
	}
	for _, p := range defaultParams {
		if !seen[p[0]] {
			parts = append(parts, p[0]+"="+p[1])
		}
	}
	return fmt.Sprintf("%s:%s@%s(%s)/%s?%s",
		t.User, pass, netName, t.Addr(), t.Database, strings.Join(parts, "&"))
}

// tunnelNetName 返回某个目标专用的自定义 net 名，只保留 DSN 里安全的字符。
func tunnelNetName(target string) string {
	var b strings.Builder
	b.WriteString("devx-tunnel-")
	for _, r := range target {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

var (
	// tunnelDialers 保存每个 net 名当前使用的 Dialer；跳板连接每次解析都是新的，
	// 所以只注册一次驱动回调，回调里再取最新的 Dialer。
	tunnelDialers sync.Map // net 名 -> Dialer
	// tunnelRegistered 记录已向驱动注册过的 net 名，避免重复注册。
	tunnelRegistered sync.Map // net 名 -> struct{}
)

// registerTunnel 把 d 绑定到 netName，并在首次出现时向驱动注册拨号函数。
func registerTunnel(netName string, d Dialer) {
	tunnelDialers.Store(netName, d)
	if _, loaded := tunnelRegistered.LoadOrStore(netName, struct{}{}); loaded {
		return
	}
	gomysql.RegisterDialContext(netName, func(ctx context.Context, addr string) (net.Conn, error) {
		v, ok := tunnelDialers.Load(netName)
		if !ok {
			return nil, fmt.Errorf("跳板连接 %s 已不可用", netName)
		}
		return v.(Dialer).DialContext(ctx, "tcp", addr)
	})
}

// newResolver 返回 kind=mysql 的连接解析器，产出 *sql.DB。
func newResolver(a *app.App) app.Resolver {
	return func(ctx context.Context, t *profile.Target, cfg *profile.Config) (any, func(), error) {
		pass, err := profile.Secret(t.Pass)
		if err != nil {
			return nil, nil, fmt.Errorf("目标 %q 的密码解析失败：%w", t.Name, err)
		}

		netName := "tcp"
		var tunnelClose func()
		if t.Tunnel != "" {
			conn, closeFn, err := a.Resolve(ctx, t.Tunnel)
			if err != nil {
				return nil, nil, fmt.Errorf("目标 %q 解析跳板 %q 失败：%w", t.Name, t.Tunnel, err)
			}
			d, ok := conn.(Dialer)
			if !ok {
				if closeFn != nil {
					closeFn()
				}
				return nil, nil, fmt.Errorf("目标 %q 配置的跳板 %q 不是可用的跳板（需要 ssh 类型目标，其连接对象须支持 DialContext）", t.Name, t.Tunnel)
			}
			netName = tunnelNetName(t.Name)
			registerTunnel(netName, d)
			tunnelClose = closeFn
		}

		db, err := sql.Open("mysql", buildDSN(t, pass, netName))
		if err != nil {
			if tunnelClose != nil {
				tunnelClose()
			}
			return nil, nil, fmt.Errorf("目标 %q 创建 MySQL 连接失败：%w", t.Name, err)
		}
		db.SetMaxOpenConns(4)
		db.SetConnMaxLifetime(5 * time.Minute)

		closeAll := func() {
			_ = db.Close()
			if tunnelClose != nil {
				tunnelClose()
			}
		}
		if err := db.PingContext(ctx); err != nil {
			closeAll()
			via := ""
			if t.Tunnel != "" {
				via = "，经跳板 " + t.Tunnel
			}
			return nil, nil, fmt.Errorf("连接 MySQL 目标 %q（%s%s）失败：%w", t.Name, t.Addr(), via, err)
		}
		return db, closeAll, nil
	}
}
