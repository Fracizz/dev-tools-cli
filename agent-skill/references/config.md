# 目标与配置

配置在 `~/.dev-tools-cli/config.yaml`（目录可用 `DEVX_HOME` 覆盖），模板见 `examples/config.example.yaml`。

## 目标

```bash
devx targets show <目标>                    # 明文凭据显示为 ******
devx targets add git --kind gitlab --url https://gitlab.example.com --token env:GITLAB_TOKEN
devx targets add db1 --kind mysql --host 10.0.0.12 --user reader --pass env:DB1_PASS --tunnel <ssh 目标>
devx targets set <目标> --host 10.0.0.13    # 只改给出的字段，传空值表示清除
devx targets test [目标...]                 # 不写名字则测全部
devx targets rm <目标> --yes
```

- `--kind`：mysql、redis、ssh、jenkins、gitlab。
- 凭据写成 `env:NAME`，或用 `-` 从 stdin 读；`keyring:` 尚未实现。不要让用户把明文凭据发到对话里。
- `set` / `rm` 保留注释并备份 `.bak`，但会去掉空行。

## 迁移到另一台机器

```bash
devx config sync -t <ssh 目标> --dry-run    # 先看差异，给用户确认
devx config sync -t <ssh 目标> --write      # 对方只需开启 SFTP，不用装 devx
devx config export -f devx.yaml             # 或者走文件
devx config import devx.yaml --dry-run      # 确认后去掉 --dry-run
```

- 命令后可写目标名只迁移一部分；`--skills` 连同 YAML 编排一起带上。
- 同名但内容不同的目标默认跳过，`--overwrite` 才覆盖；写权限默认不带过去。
- 明文凭据默认不带。`--with-secrets` 须由用户明确要求：`export` 会加密（需 `--passphrase env:NAME`），`sync` 则在对方配置里存为明文。
- 环境变量的值和 SSH 私钥不迁移，缺少的会列出来，转告用户补齐。

## MCP

```json
{ "mcpServers": { "devx": { "command": "<devx 完整路径>", "args": ["mcp", "serve"] } } }
```

工具表约 18 KB，会常驻上下文；能执行命令的 agent 用 CLI 更省。YAML 编排以 `skill_<名称>` 暴露，增改后需重启服务；`targets` 与 `config` 不经 MCP 提供。
