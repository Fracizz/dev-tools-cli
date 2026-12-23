package update

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// dailyTimeout 限制自动检查的耗时：平台连不上时，每天最多拖慢一条命令这么久。
const dailyTimeout = 2 * time.Second

// state 是上次自动检查的结果，存在配置目录的 update.json。
type state struct {
	Checked string `json:"checked"`          // 检查日期
	Latest  string `json:"latest,omitempty"` // 当时的新版本，空表示已是最新
}

// Daily 每天最多联网检查一次，返回已知的新版本号，没有则返回空串。
// fresh 表示结果来自本次联网。所有失败都静默，不影响正在执行的命令。
func (c *Client) Daily(ctx context.Context, home, current string, now time.Time) (latest string, fresh bool) {
	if !IsRelease(current) {
		return "", false
	}
	file := filepath.Join(home, "update.json")
	var st state
	if b, err := os.ReadFile(file); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	if today := now.Format(time.DateOnly); st.Checked != today {
		// 先登记再联网，失败当天也不重试；登记不了就不检查，免得每条命令都联网。
		st.Checked = today
		if st.save(file) == nil {
			ctx, cancel := context.WithTimeout(ctx, dailyTimeout)
			defer cancel()
			if r, err := c.Latest(ctx, current); err == nil {
				fresh = true
				st.Latest = ""
				if r != nil {
					st.Latest = r.Version
				}
				_ = st.save(file)
			}
		}
	}
	// 缓存可能写于升级之前，也可能被改过，用之前再比一次。
	if !Newer(st.Latest, current) {
		return "", fresh
	}
	return st.Latest, fresh
}

func (st state) save(file string) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, append(b, '\n'), 0o600)
}
