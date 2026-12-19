package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/Fracizz/dev-tools-cli/internal/profile"
	"github.com/Fracizz/dev-tools-cli/internal/registry"
)

// FS 是接收方的 devx 配置目录；本机与 SSH 远端各有一个实现。
// rel 是相对配置目录的正斜杠路径。
type FS interface {
	// ReadFile 在文件不存在时返回满足 errors.Is(err, os.ErrNotExist) 的错误。
	ReadFile(rel string) ([]byte, error)
	// WriteFile 原子写入，权限 0600，已有内容先备份。
	WriteFile(rel string, data []byte) error
	// Exists 检查任意路径（支持 ~）是否存在。
	Exists(path string) (bool, error)
	// MissingEnv 返回未设置的环境变量；known 为 false 表示无法判断。
	MissingEnv(ctx context.Context, names []string) (missing []string, known bool)
	// Where 返回给人看的配置文件位置。
	Where() string
}

// Options 控制合并行为。
type Options struct {
	// Overwrite 为真时覆盖内容不同的同名目标与 skill；默认跳过。
	Overwrite bool
	// KeepPermissions 为真时沿用导出方的 allow_write / allow_danger；默认一律关闭。
	KeepPermissions bool
	// DryRun 为真时只计算结果，不写任何文件。
	DryRun bool
}

// 合并结果的取值。
const (
	ActionAdd       = "新增"
	ActionOverwrite = "覆盖"
	ActionSame      = "相同"
	ActionSkip      = "跳过"
)

// Item 是一个目标或 skill 的合并结果。
type Item struct {
	Name    string   `json:"name"`
	Kind    string   `json:"kind"`
	Action  string   `json:"action"`
	Changed []string `json:"changed,omitempty"`
	// MissingSecrets 是接收方需要自行补上的凭据字段。
	MissingSecrets []string `json:"missing_secrets,omitempty"`
	// PermissionsReset 表示导出方开了写权限，但在接收方被关闭。
	PermissionsReset bool `json:"permissions_reset,omitempty"`
}

// Report 是一次合并的完整结果。
type Report struct {
	Where    string   `json:"where"`
	DryRun   bool     `json:"dry_run"`
	Written  bool     `json:"written"`
	Items    []Item   `json:"items"`
	EnvUnset []string `json:"env_unset,omitempty"`
	// EnvUnknown 是无法在接收方核实的环境变量。
	EnvUnknown  []string `json:"env_unknown,omitempty"`
	KeysMissing []string `json:"key_files_missing,omitempty"`
}

// Apply 把 Bundle 合并进接收方配置。先完成全部计算与校验，再开始写文件。
func Apply(ctx context.Context, fs FS, b *Bundle, o Options) (*Report, error) {
	raw, err := fs.ReadFile("config.yaml")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("读取 %s：%w", fs.Where(), err)
	}
	doc, err := profile.ParseDoc(raw)
	if err != nil {
		return nil, fmt.Errorf("%s：%w", fs.Where(), err)
	}

	rep := &Report{Where: fs.Where(), DryRun: o.DryRun}
	var active []profile.Target // 合并后生效的目标，用于检查依赖
	changed := false
	for _, t := range b.Targets {
		cur, exists, err := doc.Find(t.Name)
		if err != nil {
			return nil, err
		}
		it, merged := merge(t, cur, exists, b, o)
		rep.Items = append(rep.Items, it)
		if it.Action == ActionSkip {
			continue
		}
		active = append(active, merged)
		if it.Action == ActionSame {
			continue
		}
		if err := doc.Put(merged); err != nil {
			return nil, err
		}
		changed = true
	}

	// 跳板可能因为同名而被跳过，所以要对合并后的整体检查引用。
	final, err := doc.Targets()
	if err != nil {
		return nil, err
	}
	for _, t := range active {
		if err := t.Validate(); err != nil {
			return nil, err
		}
		if err := profile.CheckTunnel(final, t.Name); err != nil {
			return nil, err
		}
	}

	skills, err := planSkills(fs, b, o, rep)
	if err != nil {
		return nil, err
	}
	rep.checkDeps(ctx, fs, active)
	if o.DryRun {
		return rep, nil
	}

	for _, name := range skills {
		if err := fs.WriteFile("skills/"+name, []byte(b.Skills[name])); err != nil {
			return nil, err
		}
		rep.Written = true
	}
	if changed {
		out, err := doc.Bytes()
		if err != nil {
			return nil, err
		}
		again, err := fs.ReadFile("config.yaml")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("读取 %s：%w", fs.Where(), err)
		}
		if !bytes.Equal(again, raw) {
			return nil, fmt.Errorf("%s 刚被其他程序修改过，请重试", fs.Where())
		}
		if err := fs.WriteFile("config.yaml", out); err != nil {
			return nil, err
		}
		rep.Written = true
	}
	return rep, nil
}

// merge 计算单个目标的合并结果，不做任何写入。
func merge(in, cur profile.Target, exists bool, b *Bundle, o Options) (Item, profile.Target) {
	it := Item{Name: in.Name, Kind: string(in.Kind)}
	// 只有地址与账号完全一致时，才沿用接收方已有的凭据和写权限。
	keepLocal := exists && in.SameEndpoint(cur)

	var missing []string
	curSecrets := map[string]string{}
	for _, f := range cur.SecretFields() {
		curSecrets[f.Key] = *f.Value
	}
	for _, f := range in.SecretFields() {
		if v, ok := b.plain[in.Name][f.Key]; ok {
			*f.Value = v
			continue
		}
		if !slices.Contains(b.SecretFields[in.Name], f.Key) {
			continue
		}
		if keepLocal && curSecrets[f.Key] != "" {
			*f.Value = curSecrets[f.Key]
			continue
		}
		missing = append(missing, f.Key)
	}

	if !o.KeepPermissions {
		write, danger := in.AllowWrite, in.AllowDanger
		in.AllowWrite, in.AllowDanger = keepLocal && cur.AllowWrite, keepLocal && cur.AllowDanger
		it.PermissionsReset = (write && !in.AllowWrite) || (danger && !in.AllowDanger)
	}

	it.Action = ActionAdd
	if exists {
		it.Changed = profile.Diff(cur, in)
		switch {
		case len(it.Changed) == 0:
			it.Action = ActionSame
		case o.Overwrite:
			it.Action = ActionOverwrite
		default:
			// 没有写入，缺凭据和权限重置都无从谈起。
			it.Action, it.PermissionsReset = ActionSkip, false
			return it, cur
		}
	}
	it.MissingSecrets = missing
	return it, in
}

func planSkills(fs FS, b *Bundle, o Options, rep *Report) ([]string, error) {
	var write []string
	for _, name := range sortedKeys(b.Skills) {
		it := Item{Name: name, Kind: "skill", Action: ActionAdd}
		cur, err := fs.ReadFile("skills/" + name)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return nil, fmt.Errorf("读取 skill %s：%w", name, err)
		case string(cur) == b.Skills[name]:
			it.Action = ActionSame
		case o.Overwrite:
			it.Action = ActionOverwrite
		default:
			it.Action = ActionSkip
		}
		if it.Action == ActionAdd || it.Action == ActionOverwrite {
			write = append(write, name)
		}
		rep.Items = append(rep.Items, it)
	}
	return write, nil
}

// checkDeps 检查接收方缺少的环境变量与私钥文件。
func (r *Report) checkDeps(ctx context.Context, fs FS, targets []profile.Target) {
	env := map[string]bool{}
	keys := map[string]bool{}
	for _, t := range targets {
		for _, n := range t.EnvRefs() {
			env[n] = true
		}
		if t.KeyFile != "" {
			keys[t.KeyFile] = true
		}
	}
	if len(env) > 0 {
		missing, known := fs.MissingEnv(ctx, sortedKeys(env))
		if known {
			r.EnvUnset = missing
		} else {
			r.EnvUnknown = sortedKeys(env)
		}
	}
	for _, k := range sortedKeys(keys) {
		// 查不了（例如没有权限）也提示出来，让用户确认，好过沉默。
		if ok, err := fs.Exists(k); err != nil || !ok {
			r.KeysMissing = append(r.KeysMissing, k)
		}
	}
}

// Result 转成可渲染的结果。
func (r *Report) Result() *registry.Result {
	res := &registry.Result{Columns: []string{"NAME", "KIND", "RESULT", "DETAIL"}, Data: r}
	counts := map[string]int{}
	var resets []string
	for _, it := range r.Items {
		counts[it.Action]++
		var notes []string
		if len(it.Changed) > 0 {
			notes = append(notes, "不同："+strings.Join(it.Changed, ", "))
		}
		if len(it.MissingSecrets) > 0 {
			notes = append(notes, "需补凭据："+strings.Join(it.MissingSecrets, ", "))
		}
		if it.PermissionsReset {
			notes = append(notes, "写权限已关闭")
			resets = append(resets, it.Name)
		}
		res.Rows = append(res.Rows, []any{it.Name, it.Kind, it.Action, strings.Join(notes, "；")})
	}

	var sb strings.Builder
	switch {
	case r.DryRun:
		fmt.Fprintf(&sb, "[dry-run] 未写入 %s\n", r.Where)
	case r.Written:
		fmt.Fprintf(&sb, "已写入 %s（原文件备份为 .bak）\n", r.Where)
	default:
		fmt.Fprintf(&sb, "没有需要写入的内容：%s\n", r.Where)
	}
	if counts[ActionSkip] > 0 {
		fmt.Fprintf(&sb, "跳过 %d 个内容不同的同名项，要覆盖请加 --overwrite\n", counts[ActionSkip])
	}
	if len(resets) > 0 {
		sb.WriteString("导出方的 allow_write / allow_danger 没有带过来，要沿用请加 --keep-permissions\n")
	}
	if len(r.EnvUnset) > 0 {
		fmt.Fprintf(&sb, "未设置的环境变量：%s\n", strings.Join(r.EnvUnset, ", "))
	}
	if len(r.EnvUnknown) > 0 {
		fmt.Fprintf(&sb, "无法核实、请确认已设置的环境变量：%s\n", strings.Join(r.EnvUnknown, ", "))
	}
	if len(r.KeysMissing) > 0 {
		fmt.Fprintf(&sb, "缺少的私钥文件：%s\n", strings.Join(r.KeysMissing, ", "))
	}
	res.Text = sb.String()
	return res
}
