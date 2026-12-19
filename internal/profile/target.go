package profile

import (
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Kinds 返回全部受支持的目标类型。
func Kinds() []Kind {
	return []Kind{KindMySQL, KindRedis, KindSSH, KindJenkins, KindGitLab}
}

func (t *Target) usesURL() bool { return t.Kind == KindJenkins || t.Kind == KindGitLab }

// RedactURL 去掉 URL 里 userinfo 的密码部分；解析不了时原样返回。
func RedactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return s
	}
	return u.Redacted()
}

// IsRef 判断凭据字段是不是引用（env: / keyring:）而非明文。
func IsRef(v string) bool {
	return strings.HasPrefix(v, "env:") || strings.HasPrefix(v, "keyring:")
}

// SecretField 是目标里的一个凭据字段，Value 指向原结构，可直接改写。
type SecretField struct {
	Key   string
	Value *string
}

// SecretFields 列出全部凭据字段。新增凭据类字段时必须同步加到这里，脱敏与导出都依赖它。
func (t *Target) SecretFields() []SecretField {
	return []SecretField{{"pass", &t.Pass}, {"passphrase", &t.Passphrase}, {"token", &t.Token}}
}

// Masked 返回明文凭据被替换成 ****** 的副本；env: / keyring: 引用不含秘密，原样保留。
func (t Target) Masked() Target {
	for _, f := range t.SecretFields() {
		if *f.Value != "" && !IsRef(*f.Value) {
			*f.Value = "******"
		}
	}
	t.URL = RedactURL(t.URL)
	return t
}

// EnvRefs 返回凭据引用的环境变量名。
func (t *Target) EnvRefs() []string {
	var out []string
	for _, f := range t.SecretFields() {
		if name, ok := strings.CutPrefix(*f.Value, "env:"); ok {
			out = append(out, name)
		}
	}
	return out
}

// SameEndpoint 判断两个目标是否指向同一个地址与账号。
// 导入覆盖时据此决定能否沿用本机已有的凭据：地址变了还沿用，等于把密码发给新地址。
func (t Target) SameEndpoint(o Target) bool {
	t.applyDefaults()
	o.applyDefaults()
	return t.Kind == o.Kind && t.Host == o.Host && t.Port == o.Port && t.User == o.User &&
		t.URL == o.URL && t.Tunnel == o.Tunnel && t.TLS == o.TLS && t.Params == o.Params
}

// Validate 校验单个目标自身的字段；跨目标的 tunnel 引用见 CheckTunnel。
func (t *Target) Validate() error {
	fail := func(format string, a ...any) error {
		return fmt.Errorf("目标 %q：%s", t.Name, fmt.Sprintf(format, a...))
	}
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("目标名不能为空")
	}
	switch t.Kind {
	case KindMySQL, KindRedis:
		if t.Host == "" {
			return fail("%s 类型必须配置 host", t.Kind)
		}
	case KindSSH:
		if t.Host == "" || t.User == "" {
			return fail("ssh 类型必须配置 host 和 user")
		}
	case KindJenkins, KindGitLab:
		u, err := url.Parse(t.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fail("%s 类型必须配置 http(s):// 开头的 url", t.Kind)
		}
		if u.User != nil {
			return fail("url 里不能带账号密码，请改用 user / token 字段")
		}
	case "":
		return fail("缺少 kind（可选 %s）", kindNames())
	default:
		return fail("不支持的 kind %q（可选 %s）", t.Kind, kindNames())
	}
	if t.Port < 0 || t.Port > 65535 {
		return fail("port %d 超出范围", t.Port)
	}
	if t.DB < 0 {
		return fail("db 不能为负数")
	}
	for _, pats := range [][]string{t.Deny, t.Allow} {
		for _, p := range pats {
			if _, err := regexp.Compile(p); err != nil {
				return fail("规则 %q 无法编译：%v", p, err)
			}
		}
	}
	return nil
}

func kindNames() string {
	var out []string
	for _, k := range Kinds() {
		out = append(out, string(k))
	}
	return strings.Join(out, " | ")
}

// CheckTunnel 沿 tunnel 链检查：每一跳都存在、是 ssh 类型、且没有成环。
func CheckTunnel(targets []Target, name string) error {
	byName := map[string]Target{}
	for _, t := range targets {
		if _, dup := byName[t.Name]; !dup {
			byName[t.Name] = t
		}
	}
	seen := map[string]bool{name: true}
	for cur := byName[name]; cur.Tunnel != ""; {
		next, ok := byName[cur.Tunnel]
		if !ok {
			return fmt.Errorf("目标 %q 的跳板 %q 不存在", cur.Name, cur.Tunnel)
		}
		if next.Kind != KindSSH {
			return fmt.Errorf("目标 %q 的跳板 %q 是 %s 类型，必须是 ssh", cur.Name, next.Name, next.Kind)
		}
		if seen[next.Name] {
			return fmt.Errorf("目标 %q 的跳板成环：又回到了 %q", name, next.Name)
		}
		seen[next.Name] = true
		cur = next
	}
	return nil
}

// Diff 返回两个目标取值不同的配置键，按声明顺序；name 不参与比较。
func Diff(a, b Target) []string {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	var out []string
	for i := 0; i < va.NumField(); i++ {
		key := yamlKey(va.Type().Field(i))
		if key == "name" {
			continue
		}
		fa, fb := va.Field(i), vb.Field(i)
		// nil 切片与空切片写进 YAML 是一回事，不算差异。
		if fa.Kind() == reflect.Slice && fa.Len() == 0 && fb.Len() == 0 {
			continue
		}
		if !reflect.DeepEqual(fa.Interface(), fb.Interface()) {
			out = append(out, key)
		}
	}
	return out
}

func yamlKey(f reflect.StructField) string {
	k, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
	return k
}

// toNode 把目标转成 YAML mapping 节点，零值字段按 omitempty 省略。
func (t Target) toNode() (*yaml.Node, error) {
	var n yaml.Node
	if err := n.Encode(t); err != nil {
		return nil, fmt.Errorf("序列化目标 %q：%w", t.Name, err)
	}
	return &n, nil
}
