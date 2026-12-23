---
name: dev-tools-cli
description: devx（dev-tools-cli）运维 CLI：查 MySQL / Redis，SSH 远程执行与主机健康检查，Jenkins / GitLab 构建、流水线、MR、日志与失败诊断，管理或迁移 devx 目标，查操作记录。用户提到 devx、dev-tools-cli，或要求用它做这些事时使用。
---

# devx

二进制在本文件同目录：Windows 用 `bin/devx.exe`，Linux amd64 用 `bin/devx`（无执行权限先 `chmod +x`）。下文 `devx` 指它的完整路径。

## 流程

1. 不知道目标名：`devx targets`。
2. 有现成诊断就用它，不要自己逐步拼：

| 场景 | 命令 |
| --- | --- |
| Jenkins 构建失败 | `devx skill run jenkins-diagnose --target <目标> --job <job> [--build <号>]` |
| GitLab 流水线失败 | `devx skill run gitlab-diagnose --project <组/项目> [--ref <分支> 或 --id <流水线>] [--target <目标>]` |
| 主机健康检查 | `devx skill run host-check --target <ssh 目标>` |

   其他编排见 `devx skill list`；提示没有该 skill 时，把本目录 `examples/` 下的同名 YAML 复制到 `~/.dev-tools-cli/skills/`。
3. 否则用原子动作，格式 `devx <模块> <动作> -t <目标> <位置参数> [--选项]`：

| 模块 | 只读 | 写（需 `--write`；带 ! 的另需 `--yes`） |
| --- | --- | --- |
| db | query tables schema databases explain | exec |
| redis | get ttl keys info dbsize cmd | set del! |
| ssh | exec cat ls pull | push |
| jenkins | jobs status last_build log queue | build stop! |
| gitlab | projects mrs mr pipelines pipeline job_log | run_pipeline retry_pipeline create_mr |

参数不确定时查 `devx describe <模块>` 或 `devx describe <模块>.<动作>`，不要用不带参数的 `describe -o json`（约 20 KB）。

```bash
devx db query -t <目标> "SELECT id,status FROM orders WHERE id=10086"
devx redis cmd -t <目标> --args TTL --args "lock:order:10086"
devx ssh exec -t <目标> "systemctl is-active nginx"
devx jenkins build -t <目标> <job> --params K=V --wait --write
```

## 省输出

- 默认表格最省；只有要用程序解析时才加 `-o json`。
- 日志先取 `--tail 100`，不够再加；SQL 只选需要的列并加 `LIMIT`；远程命令用 `grep`、`tail`、`head` 收窄。
- 完整输出已在本地留底：`devx log search --since 1h` 找 ID，`devx log show <ID> --full` 查看，不必重跑。

## 失败处理

- 连接、认证失败或「环境变量未设置」：**立即停止，不重试，不对同一目标批量调用**。用 `devx targets test <目标>` 确认一次，把缺的变量名或原因告诉用户；设置后要重启终端或 agent 才生效。
- 批量查询前先成功跑通一条。
- 被策略拒绝：把原因告诉用户，不改配置绕过。

## 安全

- 写操作需 `--write` 且目标 `allow_write: true`；破坏性操作（带 !、`DROP`、无 `WHERE` 的更新、`rm -rf` 等）另需 `--yes` 和 `allow_danger: true`。执行前先得到用户确认，可用 `--dry-run` 预览。
- **不要替用户打开写权限**，包括 `--allow-write`、`--allow-danger`、`--keep-permissions`。
- `ssh exec`、`redis cmd` 只放行白名单内的只读命令；其余命令，以及重定向、`$(...)`、变量展开，都按写操作处理。管道和 `;`、`&&` 的每一段都要在白名单内；正则含 `|` 时用双引号。

## 升级

`devx update check` 查询新版本，`devx update` 升级本机程序。看到新版本提示时转告用户，用户同意后再升级。

## 按需阅读

- 增删改目标、迁移配置到另一台机器、接入 MCP：`references/config.md`
- 编写 YAML 编排：`references/yaml-skills.md`
