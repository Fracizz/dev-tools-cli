package profile

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Doc 是可编辑的 config.yaml。它直接改 YAML 节点树而不是整份重新序列化，
// 因此用户写的注释、未知字段和未改动的目标都会保留（空行会被 YAML 库规整掉）。
type Doc struct {
	raw    []byte
	root   yaml.Node
	prefix []byte // 文件只有注释时，YAML 库会丢掉它们，单独留存
}

// ParseDoc 解析配置内容；空内容得到一份空配置。
func ParseDoc(raw []byte) (*Doc, error) {
	d := &Doc{raw: raw}
	if err := yaml.Unmarshal(raw, &d.root); err != nil {
		return nil, fmt.Errorf("解析配置：%w", err)
	}
	if d.root.Kind == 0 {
		if s := bytes.TrimSpace(raw); len(s) > 0 {
			d.prefix = append(append([]byte{}, s...), '\n', '\n')
		}
		d.root = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	if d.root.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("解析配置：根节点应为键值结构")
	}
	// 提前解码一次，类型不对的配置在动手修改之前就报错。
	if _, err := d.Targets(); err != nil {
		return nil, err
	}
	return d, nil
}

// LoadDoc 读取本机配置文件；不存在时返回空配置。
func LoadDoc(path string) (*Doc, error) {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("读取配置 %s：%w", path, err)
	}
	return ParseDoc(raw)
}

// Raw 返回解析时的原始内容，用于写回前检查有没有被别人改过。
func (d *Doc) Raw() []byte { return d.raw }

// Targets 解码当前全部目标（不填默认端口）。
func (d *Doc) Targets() ([]Target, error) {
	var cfg Config
	if err := d.root.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("解析配置：%w", err)
	}
	return cfg.Targets, nil
}

// Find 按名字取目标。
func (d *Doc) Find(name string) (Target, bool, error) {
	ts, err := d.Targets()
	if err != nil {
		return Target{}, false, err
	}
	for _, t := range ts {
		if t.Name == name {
			return t, true, nil
		}
	}
	return Target{}, false, nil
}

// Put 新增或更新一个目标。更新时只动取值有变化的键，其余节点连同注释原样保留。
func (d *Doc) Put(t Target) error {
	fresh, err := t.toNode()
	if err != nil {
		return err
	}
	old, exists, err := d.Find(t.Name)
	if err != nil {
		return err
	}
	seq, err := d.targetsNode()
	if err != nil {
		return err
	}
	if !exists {
		if len(seq.Content) == 0 {
			seq.Style = 0 // `targets: []` 改成逐行写法
		}
		seq.Content = append(seq.Content, fresh)
		return nil
	}
	_, node, err := d.locate(seq, t.Name)
	if err != nil {
		return err
	}
	for _, key := range Diff(old, t) {
		setKey(node, key, mapValue(fresh, key))
	}
	// 通过 `<<: *锚点` 继承来的键删不掉，改完核对一遍，别让用户以为改成了。
	got, _, err := d.Find(t.Name)
	if err != nil {
		return err
	}
	if left := Diff(got, t); len(left) > 0 {
		return fmt.Errorf("目标 %q 的 %v 来自 YAML 锚点，请手动编辑", t.Name, left)
	}
	return nil
}

// Remove 删除目标，返回是否存在。
func (d *Doc) Remove(name string) (bool, error) {
	_, exists, err := d.Find(name)
	if err != nil || !exists {
		return false, err
	}
	seq, err := d.targetsNode()
	if err != nil {
		return false, err
	}
	i, _, err := d.locate(seq, name)
	if err != nil {
		return false, err
	}
	seq.Content = append(seq.Content[:i], seq.Content[i+1:]...)
	return true, nil
}

// Bytes 序列化，并重新解析一遍确认结果仍是合法配置（例如删掉了被引用的锚点）。
func (d *Doc) Bytes() ([]byte, error) {
	var buf bytes.Buffer
	buf.Write(d.prefix)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&d.root); err != nil {
		return nil, fmt.Errorf("序列化配置：%w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("序列化配置：%w", err)
	}
	if _, err := ParseDoc(buf.Bytes()); err != nil {
		return nil, fmt.Errorf("修改后的配置不合法，未保存：%w", err)
	}
	return buf.Bytes(), nil
}

// Save 写回本机文件；读取之后文件被改过则拒绝，避免覆盖别人的修改。
func (d *Doc) Save(path string) error {
	out, err := d.Bytes()
	if err != nil {
		return err
	}
	cur, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("读取配置 %s：%w", path, err)
	}
	if !bytes.Equal(cur, d.raw) {
		return fmt.Errorf("%s 刚被其他程序修改过，请重试", path)
	}
	return WriteFile(path, out)
}

// targetsNode 返回 targets 序列节点，缺失或为空时就地创建。
func (d *Doc) targetsNode() (*yaml.Node, error) {
	m := d.root.Content[0]
	v := mapValue(m, "targets")
	if v == nil {
		v = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		m.Content = append(m.Content, scalar("targets"), v)
	}
	if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
		v.Kind, v.Tag, v.Value = yaml.SequenceNode, "!!seq", ""
	}
	if v.Kind != yaml.SequenceNode {
		return nil, errors.New("配置里的 targets 用了 YAML 锚点等特殊写法，请手动编辑")
	}
	return v, nil
}

func (d *Doc) locate(seq *yaml.Node, name string) (int, *yaml.Node, error) {
	for i, n := range seq.Content {
		if v := mapValue(n, "name"); v != nil && v.Value == name {
			return i, n, nil
		}
	}
	return 0, nil, fmt.Errorf("目标 %q 用了 YAML 锚点等特殊写法，请手动编辑", name)
}

func scalar(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// setKey 设置或（v 为 nil 时）删除一个键，保留原值上的注释。
func setKey(m *yaml.Node, key string, v *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value != key {
			continue
		}
		if v == nil {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
		old := m.Content[i+1]
		v.HeadComment, v.LineComment, v.FootComment = old.HeadComment, old.LineComment, old.FootComment
		m.Content[i+1] = v
		return
	}
	if v != nil {
		m.Content = append(m.Content, scalar(key), v)
	}
}

// WriteFile 原子写入配置类文件：权限 0600，已有内容先备份成 <path>.bak。
// path 是符号链接时写到链接指向的文件，不破坏链接本身。
func WriteFile(path string, data []byte) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("创建目录：%w", err)
	}
	old, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := replaceFile(path+".bak", old); err != nil {
			return fmt.Errorf("备份 %s：%w", path, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("读取 %s：%w", path, err)
	}
	if err := replaceFile(path, data); err != nil {
		return fmt.Errorf("写入 %s：%w", path, err)
	}
	return nil
}

func replaceFile(path string, data []byte) error {
	// CreateTemp 创建的文件权限就是 0600。
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
