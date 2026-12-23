// Package profile 管理连接目标清单（~/.dev-tools-cli/config.yaml）。
// 目标即「可连的东西」：一个 MySQL 实例、一个 Redis、一台机器、一个 Jenkins、一个 GitLab。
package profile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Kind 目标类型。
type Kind string

const (
	KindMySQL   Kind = "mysql"
	KindRedis   Kind = "redis"
	KindSSH     Kind = "ssh"
	KindJenkins Kind = "jenkins"
	KindGitLab  Kind = "gitlab"
)

// Target 一个连接目标。密码类字段支持 "env:NAME" 与 "keyring:SERVICE/USER" 前缀，
// 解析见 Secret()；明文也允许，但会在 doctor 里告警。
type Target struct {
	Name string `yaml:"name"`
	Kind Kind   `yaml:"kind"`
	Desc string `yaml:"desc,omitempty"`

	Host string `yaml:"host,omitempty"`
	Port int    `yaml:"port,omitempty"`
	User string `yaml:"user,omitempty"`
	Pass string `yaml:"pass,omitempty"`

	// MySQL / Redis
	Database string `yaml:"database,omitempty"`
	DB       int    `yaml:"db,omitempty"`
	Params   string `yaml:"params,omitempty"` // 追加到 DSN 的查询串
	TLS      bool   `yaml:"tls,omitempty"`

	// SSH
	KeyFile    string `yaml:"key_file,omitempty"`
	Passphrase string `yaml:"passphrase,omitempty"`

	// Jenkins / GitLab
	URL   string `yaml:"url,omitempty"`
	Token string `yaml:"token,omitempty"`

	// Tunnel 指向另一个 kind=ssh 的目标名；非空时该目标经此跳板连接。
	Tunnel string `yaml:"tunnel,omitempty"`

	// AllowWrite 为 false（默认）时，所有 Write 动作被策略层拒绝。
	AllowWrite bool `yaml:"allow_write,omitempty"`
	// AllowDanger 为 true 时才允许 Danger 动作（仍需 --yes）。
	AllowDanger bool `yaml:"allow_danger,omitempty"`
	// Deny 是命令/语句的拒绝正则，叠加在内置黑名单之上。
	Deny []string `yaml:"deny,omitempty"`
	// Allow 非空时作为白名单，只有匹配的命令可执行。
	Allow []string `yaml:"allow,omitempty"`
}

// Config 配置文件根结构。
type Config struct {
	Targets []Target `yaml:"targets"`
	// SkillDirs 额外的 skill 包搜索目录。
	SkillDirs []string `yaml:"skill_dirs,omitempty"`
	// Record 记录层设置。
	Record struct {
		Enabled bool `yaml:"enabled"`
		// KeepDays 超过天数的记录由 `devx log prune` 清理；0 表示不限。
		KeepDays int `yaml:"keep_days,omitempty"`
	} `yaml:"record"`
	// Update 升级检查设置。
	Update struct {
		// URL 是研发测试平台的 API 根地址；留空用构建时内置的地址。
		URL string `yaml:"url,omitempty"`
		// Check 控制每天一次的新版本提示，默认开启；关闭后仍可手动执行 devx update。
		Check bool `yaml:"check"`
	} `yaml:"update,omitempty"`

	path string
}

// Home 返回配置根目录，可用 DEVX_HOME 覆盖。
func Home() string {
	if v := os.Getenv("DEVX_HOME"); v != "" {
		return v
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ".dev-tools-cli"
	}
	return filepath.Join(h, ".dev-tools-cli")
}

// Load 读取配置；文件不存在时返回空配置而非报错，保证首次运行可用。
func Load() (*Config, error) {
	p := filepath.Join(Home(), "config.yaml")
	cfg := &Config{path: p}
	cfg.Record.Enabled = true
	cfg.Update.Check = true
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取配置 %s：%w", p, err)
	}
	if err := yaml.Unmarshal(b, cfg); err != nil {
		return nil, fmt.Errorf("解析配置 %s：%w", p, err)
	}
	cfg.path = p
	for i := range cfg.Targets {
		cfg.Targets[i].applyDefaults()
	}
	return cfg, nil
}

// Path 返回配置文件路径。
func (c *Config) Path() string { return c.path }

// Find 按名字查目标。
func (c *Config) Find(name string) (*Target, error) {
	for i := range c.Targets {
		if c.Targets[i].Name == name {
			return &c.Targets[i], nil
		}
	}
	var names []string
	for _, t := range c.Targets {
		names = append(names, t.Name)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("未找到目标 %q，且配置里还没有任何目标：用 `devx targets add` 添加，或编辑 %s", name, c.path)
	}
	return nil, fmt.Errorf("未找到目标 %q，已知目标：%s", name, strings.Join(names, ", "))
}

// ByKind 返回指定类型的全部目标。
func (c *Config) ByKind(k Kind) []Target {
	var out []Target
	for _, t := range c.Targets {
		if t.Kind == k {
			out = append(out, t)
		}
	}
	return out
}

func (t *Target) applyDefaults() {
	if t.Port != 0 {
		return
	}
	switch t.Kind {
	case KindMySQL:
		t.Port = 3306
	case KindRedis:
		t.Port = 6379
	case KindSSH:
		t.Port = 22
	}
}

// Addr 返回 host:port。
func (t *Target) Addr() string { return fmt.Sprintf("%s:%d", t.Host, t.Port) }

// Endpoint 返回给人看的连接地址：按 URL 连接的类型返回 URL，其余返回 host:port。
func (t *Target) Endpoint() string {
	if t.usesURL() {
		return RedactURL(t.URL)
	}
	return t.Addr()
}

// Secret 解析一个凭据字段：支持 env: 与明文，keyring: 留给后续实现。
func Secret(v string) (string, error) {
	switch {
	case strings.HasPrefix(v, "env:"):
		name := strings.TrimPrefix(v, "env:")
		got := os.Getenv(name)
		if got == "" {
			return "", fmt.Errorf("环境变量 %s 未设置（设置后需重启终端或 agent 才生效，重试无用）", name)
		}
		return got, nil
	case strings.HasPrefix(v, "keyring:"):
		return "", fmt.Errorf("keyring 凭据暂未实现：%s", v)
	default:
		return v, nil
	}
}
