# 编写 YAML 编排

放进 `~/.dev-tools-cli/skills/<名称>.yaml` 即生效。先看 `examples/` 里最接近的一个再改。

```yaml
name: my-check              # 只用字母、数字、_、-，不超过 58 个字符
description: 一句话说明用途
params:
  target: { type: string, required: true, desc: 目标名 }   # 参数不能叫 write / yes
  id: { type: int, default: "1", desc: 编号 }
steps:
  - id: a
    use: db.query           # 动作 ID，参数见 devx describe db.query
    target: "{{.target}}"
    with: { sql: "SELECT status FROM t WHERE id=?", args: ["{{.id}}"] }
  - id: b
    when: '{{with .a.first}}{{eq .status "failed"}}{{end}}'   # 结果为空或 false 则跳过
    use: jenkins.log
    target: ci
    continue_on_error: true # 失败不中断，原因写进 .b.error 和 .b.text
    with: { job: app, tail: 3000 }
output: |
  状态 {{with .a.first}}{{.status}}{{else}}无记录{{end}}
  {{.b.text | errors 40}}
```

- 步骤结果：`.id.text`、`.id.rows`、`.id.first`（首行）、`.id.count`、`.id.data`、`.id.affected`。
- 文本函数：`errors N`（错误行及前后文，约 N 行）、`grep "正则"`、`tail N`。
- 写了 `output` 就只返回它，长日志务必用上面的函数压缩；不写则返回全部中间数据。
- 要输出字面的双花括号（如 docker `--format`），写成 `{{"{{.Names}}"}}`。
- 写步骤要声明 `write: true`，破坏性步骤再加 `yes: true`；目标权限照常生效。拼进写命令的参数设为 `required`，可选参数不传时是空字符串。
- SQL 的值用 `?` 占位符传，不要拼进语句。

验证：`devx skill run <名称> --dry-run`，再对只读目标实跑一次。
