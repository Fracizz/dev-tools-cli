// Package transfer 负责把连接目标与 skill 从一台机器搬到另一台：
// 打包（Build）、加密凭据（Seal / Unseal）、合并进对方配置（Apply）。
package transfer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/skill"
)

const bundleVersion = 1

// Bundle 是导出文件的内容。明文凭据永远不会出现在 Targets 里。
type Bundle struct {
	Version   int              `yaml:"devx_bundle"`
	CreatedAt string           `yaml:"created_at,omitempty"`
	Targets   []profile.Target `yaml:"targets"`
	// SecretFields 记录哪些字段原本是明文凭据（目标名 -> 字段名），值已从 Targets 移除。
	SecretFields map[string][]string `yaml:"secret_fields,omitempty"`
	// Skills 是 skill 文件名 -> 内容。
	Skills map[string]string `yaml:"skills,omitempty"`
	// Secrets 是加密后的凭据，仅在显式要求时存在。
	Secrets *Sealed `yaml:"secrets,omitempty"`

	// plain 是凭据明文，只存在于内存：目标名 -> 字段名 -> 值。
	plain map[string]map[string]string
}

// BuildOptions 控制打包内容。
type BuildOptions struct {
	// Names 为空表示全部；指定时会自动带上它们依赖的跳板。
	Names []string
	// WithSecrets 为真时在内存里保留明文凭据，供 Seal 加密或经 SSH 直接写入对方配置。
	WithSecrets bool
	// SkillDir 非空时打包该目录下的 skill。
	SkillDir string
	// Home 用于把主目录下的私钥路径改写成 ~/...，换机器后仍然有效。
	Home string
}

// Build 从目标清单构造 Bundle。
func Build(all []profile.Target, o BuildOptions) (*Bundle, error) {
	picked, err := pick(all, o.Names)
	if err != nil {
		return nil, err
	}
	b := &Bundle{
		Version: bundleVersion, CreatedAt: time.Now().Format(time.RFC3339),
		SecretFields: map[string][]string{}, plain: map[string]map[string]string{},
	}
	for _, t := range picked {
		// URL 里的账号密码也是凭据，且导入端不接受，直接要求改写。
		if err := t.Validate(); err != nil {
			return nil, err
		}
		for _, f := range t.SecretFields() {
			if *f.Value == "" || profile.IsRef(*f.Value) {
				continue
			}
			b.SecretFields[t.Name] = append(b.SecretFields[t.Name], f.Key)
			if o.WithSecrets {
				if b.plain[t.Name] == nil {
					b.plain[t.Name] = map[string]string{}
				}
				b.plain[t.Name][f.Key] = *f.Value
			}
			*f.Value = ""
		}
		t.KeyFile = portablePath(t.KeyFile, o.Home)
		b.Targets = append(b.Targets, t)
	}
	if o.SkillDir != "" {
		if b.Skills, err = readSkills(o.SkillDir); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// pick 选出指定目标及其跳板链，保持配置文件里的顺序。
func pick(all []profile.Target, names []string) ([]profile.Target, error) {
	byName := map[string]profile.Target{}
	for _, t := range all {
		if _, dup := byName[t.Name]; dup {
			return nil, fmt.Errorf("配置里有重名目标 %q，请先改名", t.Name)
		}
		byName[t.Name] = t
	}
	want := map[string]bool{}
	if len(names) == 0 {
		for n := range byName {
			names = append(names, n)
		}
	}
	for _, n := range names {
		if _, ok := byName[n]; !ok {
			return nil, fmt.Errorf("未找到目标 %q", n)
		}
		if err := profile.CheckTunnel(all, n); err != nil {
			return nil, err
		}
		for ; n != ""; n = byName[n].Tunnel {
			want[n] = true
		}
	}
	var out []profile.Target
	for _, t := range all {
		if want[t.Name] {
			out = append(out, t)
		}
	}
	return out, nil
}

// portablePath 把主目录下的路径改写成 ~/ 加正斜杠；主目录以外的路径原样返回。
func portablePath(p, home string) string {
	if strings.HasPrefix(p, `~\`) {
		return strings.ReplaceAll(p, `\`, "/")
	}
	if p == "" || home == "" || !filepath.IsAbs(p) {
		return p
	}
	rel, err := filepath.Rel(home, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return p
	}
	return "~/" + filepath.ToSlash(rel)
}

func readSkills(dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 skill 目录：%w", err)
	}
	out := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || checkSkillName(e.Name()) != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("读取 skill %s：%w", e.Name(), err)
		}
		if _, err := skill.Parse(raw, e.Name()); err != nil {
			return nil, err
		}
		out[e.Name()] = string(raw)
	}
	return out, nil
}

// checkSkillName 只接受单纯的 *.yaml / *.yml 文件名，防止导入文件借路径写到别处。
func checkSkillName(name string) error {
	ext := strings.ToLower(filepath.Ext(name))
	if strings.HasPrefix(name, ".") || strings.ContainsAny(name, "/\\:\x00") || (ext != ".yaml" && ext != ".yml") {
		return fmt.Errorf("skill 文件名 %q 不合法", name)
	}
	return nil
}

// Marshal 序列化导出文件。持有明文凭据却没有加密时拒绝输出。
func (b *Bundle) Marshal() ([]byte, error) {
	if len(b.plain) > 0 && b.Secrets == nil {
		return nil, errors.New("凭据尚未加密，拒绝写出")
	}
	out, err := yaml.Marshal(b)
	if err != nil {
		return nil, fmt.Errorf("序列化导出文件：%w", err)
	}
	return append([]byte("# devx 配置导出文件，用 `devx config import` 导入\n"), out...), nil
}

// Parse 解析并校验导出文件。
func Parse(raw []byte) (*Bundle, error) {
	var b Bundle
	if err := yaml.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("解析导出文件：%w", err)
	}
	switch {
	case b.Version == 0:
		return nil, errors.New("这不是 devx config export 导出的文件")
	case b.Version > bundleVersion:
		return nil, fmt.Errorf("导出文件版本 %d 比当前 devx 支持的 %d 新，请先升级 devx", b.Version, bundleVersion)
	}
	seen := map[string]bool{}
	for i := range b.Targets {
		t := &b.Targets[i]
		if err := t.Validate(); err != nil {
			return nil, err
		}
		if seen[t.Name] {
			return nil, fmt.Errorf("导出文件里有重名目标 %q", t.Name)
		}
		seen[t.Name] = true
	}
	for name, body := range b.Skills {
		if err := checkSkillName(name); err != nil {
			return nil, err
		}
		if _, err := skill.Parse([]byte(body), name); err != nil {
			return nil, err
		}
	}
	return &b, nil
}

// HasSecrets 报告是否持有可用的凭据明文。
func (b *Bundle) HasSecrets() bool { return len(b.plain) > 0 }

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
