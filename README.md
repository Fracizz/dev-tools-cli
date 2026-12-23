# dev-tools-cli (`devx`)

> 给人和 AI agent 共用的运维工具箱：SSH / MySQL / Redis / Jenkins / GitLab 收进一个二进制，**默认只读、全程留痕、同一套能力同时暴露为 CLI 与 MCP**。

[English](./docs/README.en.md) · MIT License

现有的 MCP 连接器都是「一个工具连一个系统」，装四个服务器才能干一件事，而且**没有一个会告诉你 agent 刚才到底执行了什么**。`devx` 的取舍不同：

- **一个二进制** — Go 单文件，无运行时依赖，Windows / Linux / macOS 全平台交叉编译
- **默认拒绝** — 目标默认只读，写操作要 `--write` + 目标 `allow_write`，破坏性语句要 `--yes` + `allow_danger`
- **全程留痕** — 每次调用（含被策略拒绝的）都写进本地 SQLite，`devx log search` 可按目标、模块、关键字、时间查询
- **一次注册，三个出口** — 能力以数据形式注册在 registry，自动派生出 CLI 子命令、MCP 工具表和 `devx describe --json`
- **skill 驱动** — 用 YAML 把原子动词编排成业务任务，放进 `~/.dev-tools-cli/skills/` 即生效，不用重新编译

## 装

```bash
go install github.com/Fracizz/dev-tools-cli/cmd/devx@latest
```

或从 [Releases](https://github.com/Fracizz/dev-tools-cli/releases) 下载对应平台的二进制。

### 升级

```bash
devx update check    # 只查询
devx update          # 下载、校验并替换当前程序
```

新版本来自研发测试平台的「工具发版」。从平台下载的安装包已内置平台地址；`go install` 或 GitHub Releases 的构建没有内置，可在 `config.yaml` 里设 `update.url`，或用环境变量 `DEVX_UPDATE_URL` 指定。

有升级源时，`devx` 每天联网检查一次，有新版本就在 stderr 提示（`-o json` 等机读输出不提示）；`devx mcp serve` 会请 agent 转告用户。设 `update.check: false` 可关闭。

## 用

先添加连接目标：

```bash
devx targets add bastion --kind ssh --host 203.0.113.9 --user ops --key-file ~/.ssh/id_ed25519
devx targets add prod-ro --kind mysql --host 10.0.0.12 --user reader --pass env:PROD_MYSQL_PASS --tunnel bastion
devx targets add git --kind gitlab --url https://gitlab.example.com --token env:GITLAB_TOKEN

devx targets                              # 列出
devx targets show prod-ro                 # 详情，明文凭据显示为 ******
devx targets set prod-ro --host 10.0.0.13 # 只改给出的字段，传空值表示清除
devx targets test                         # 测试连通与认证
devx targets rm prod-ro --yes
```

凭据参数支持 `env:NAME` 引用，或用 `-` 从 stdin 读取。这些命令改的是 `~/.dev-tools-cli/config.yaml`，会保留注释并备份成 `.bak`；也可以照 [docs/config.example.yaml](./docs/config.example.yaml) 手写。它们只在 CLI 上提供，不会成为 MCP 工具。

然后：

```bash
# 数据库：只读查询，自动表格渲染
devx db query -t prod-ro "SELECT id,status FROM orders WHERE id=10086"
devx db tables -t prod-ro
devx db schema -t prod-ro orders

# Redis
devx redis get -t prod-cache "lock:order:10086"
devx redis cmd -t prod-cache --args TTL,lock:order:10086

# SSH
devx ssh exec -t bastion "systemctl is-active nginx"
devx ssh push -t bastion ./deploy.sh /tmp/deploy.sh --write

# Jenkins
devx jenkins jobs -t ci
devx jenkins build -t ci order-service --write
devx jenkins log -t ci order-service --tail 100

# GitLab
devx gitlab mrs -t git group/app
devx gitlab pipeline -t git group/app --ref main        # 最新流水线及作业 ID
devx gitlab job_log -t git group/app 12345 --tail 100
devx gitlab run_pipeline -t git group/app --ref main --wait --write
devx gitlab create_mr -t git group/app --source_branch feat --title "新功能" --write

# 查自己（或 agent）干过什么
devx log search --since 24h --failed
devx log show 3f2a91 --full
devx log stats --by target
```

写操作与破坏性操作的闸门：

```bash
$ devx db exec -t prod-ro "UPDATE orders SET status=1 WHERE id=1"
错误：db.exec 会修改数据：需要显式加 --write

$ devx db exec -t prod-ro "UPDATE orders SET status=1 WHERE id=1" --write
错误：目标 "prod-ro" 是只读的：要放行请在 config.yaml 里给它设 allow_write: true
```

`ssh exec` 与 `redis cmd` 是透传动词，按**只读白名单**判定：认得出是只读的命令（如 `ls`、`grep`、`systemctl status`、`TTL`、`HGETALL`）直接执行；其余命令，以及重定向、命令替换、变量展开等无法静态判定的写法，一律按写操作处理。它是防误操作的闸门，不是沙箱，目标账号的权限仍应收紧。

## 迁移到另一台机器

```bash
# 经 SSH 直接合并进对方配置；对方只需开启 SFTP，不需要装 devx
devx config sync -t bastion --dry-run
devx config sync -t bastion --write        # 该目标要有 allow_write

# 或者走文件
devx config export -f devx.yaml
devx config import devx.yaml --dry-run
devx config import devx.yaml
```

- 可以在后面写目标名只迁移一部分，依赖的跳板会自动带上；`--skills` 连同 `skills/` 目录一起迁移
- 同名但内容不同的目标默认跳过，`--overwrite` 才覆盖；地址和账号没变时沿用对方已有的凭据与写权限
- `allow_write` / `allow_danger` 默认不带过去，要沿用加 `--keep-permissions`
- 明文凭据默认不带。`export --with-secrets --passphrase env:NAME` 会加密写进文件；`sync --with-secrets` 经 SSH 传输，在对方配置里以明文保存
- 环境变量的值和 SSH 私钥文件始终不迁移，缺少的会列出来

## 给 AI agent 用

两种接法，能力完全一致：

```bash
# 1) MCP（推荐）：registry 直接映射成工具表，skill 一并暴露
devx mcp serve

# 2) 纯 CLI：让 agent 先自学再调用
devx describe                 # 全部动作
devx describe gitlab          # 某个模块或动作的参数
devx db query -t prod-ro "..." -o json
```

Claude Code / Codex / Cursor 的 MCP 配置：

```json
{
  "mcpServers": {
    "devx": { "command": "devx", "args": ["mcp", "serve"] }
  }
}
```

## skill：把原子动词编排成业务任务

```yaml
# ~/.dev-tools-cli/skills/check-order-stuck.yaml
name: check-order-stuck
description: 查订单卡单：DB 状态 + Redis 锁 + 最近一次发布
params:
  order_id: { type: string, required: true }
steps:
  - id: row
    use: db.query
    target: prod-ro
    with:
      sql: "SELECT id,status,updated_at FROM orders WHERE id=?"
      args: ["{{.order_id}}"]
  - id: lock
    use: redis.cmd
    target: prod-cache
    with:
      args: ["GET", "lock:order:{{.order_id}}"]
  - id: deploy
    use: jenkins.last_build
    target: ci
    with: { job: order-service }
output: |
  状态 {{.row.first.status}} / 锁 {{.lock.text}} / 末次发布 {{.deploy.data.result}}
```

```bash
devx skill run check-order-stuck --order_id 10086
devx skill list -o json      # agent 用这个发现可用任务
```

长日志不必整份交给 agent。步骤可以带条件，输出可以只留关键行：

- `when`：条件模板，渲染为空或 `false` 时跳过这一步
- `continue_on_error: true`：失败不中断，原因写进该步骤的 `.error` 和 `.text`
- 文本函数：`errors 60`（错误行及前后文，约 60 行）、`grep "正则"`、`tail 20`，写法如 `{{.log.text | errors 60}}`
- 写了 `output` 就只返回它，不再附带中间结果

[examples/skills](./examples/skills) 里有可直接复制使用的 `jenkins-diagnose`、`gitlab-diagnose`、`host-check`；[agent-skill](./agent-skill) 是给 Claude Code / Codex / Cursor 用的技能说明。

`devx mcp serve` 会把每个 skill 暴露成 `skill_<名称>` 工具，agent 可以直接调用整件事，不用自己逐步拼装：

- 名称只能含字母、数字、`_`、`-`，不超过 58 个字符；参数不能叫 `write` / `yes`。不符合的会跳过，并在 stderr 说明原因
- 步骤里声明了 `write: true` / `yes: true` 的 skill，调用方还要自己传 `write=true` / `yes=true`，否则一步都不执行；目标的 `allow_write` / `allow_danger` 照常生效
- 增改 YAML 后需重启 MCP 服务

skill 同样走完整管道：每一步都受策略约束、都会留痕。用其他语言写扩展的外部插件协议还在路线图里，尚未实现。

## 架构

```
registry（动词 = 数据：参数 schema + 策略标签）
   ├─→ CLI 子命令树（cobra 动态挂载）
   ├─→ MCP server（devx mcp serve）
   └─→ describe --json（agent 自学）

执行管道（三个出口共用，行为一致）：
   resolve(target) → policy(只读/黑白名单/确认) → connect(池化/跳板)
        → exec → record(SQLite) → render(table|json|ndjson)
```

| 包 | 职责 |
|---|---|
| `internal/registry` | 动词注册、参数声明与校验 |
| `internal/profile` | 连接目标清单、凭据解析 |
| `internal/policy` | 只读闸门、内置危险操作黑名单、目标级 allow/deny |
| `internal/record` | SQLite 操作记录、大输出落盘、检索与聚合 |
| `internal/app` | 执行管道 |
| `internal/modules/*` | mysql / redis / ssh / jenkins / gitlab 的原子动词 |
| `internal/transfer` | 配置的导出、加密、合并与同步 |
| `internal/skill` | YAML 编排引擎 |
| `internal/update` | 查询、下载并安装新版本 |
| `tools/publish` | 构建安装包并发布到平台（维护者用） |
| `mcpsrv` | registry 与 skill → MCP 工具 |

## 状态

早期开发中，接口可能变。路线：

- [x] 内核：registry / profile / policy / record / 执行管道 / CLI 生成
- [x] 模块：mysql、redis、ssh、jenkins、gitlab（共 35 个动词）
- [x] 目标增删改查、配置导出 / 导入 / SSH 同步
- [x] MySQL / Redis 经 SSH 跳板，支持多级
- [x] skill 引擎（YAML 编排）
- [x] `devx mcp serve`（手写 JSON-RPC，零 SDK 依赖）
- [ ] 外部 skill 插件协议（`devx-skill-<name>` + JSON stdio）
- [ ] keyring 凭据、`devx doctor`
- [ ] `devx log replay <id>`（只读动作重放）
- [ ] PostgreSQL / Kubernetes 模块

## 发布到平台（维护者）

把 `DEVX_UPDATE_URL`、`DEVX_S3_ENDPOINT`、`DEVX_S3_ACCESS_KEY`、`DEVX_S3_SECRET_KEY` 写进 Git 忽略的 `.release.env`，提交改动后执行：

```bash
go run ./tools/publish -version 1.2.0 -check
go run ./tools/publish -version 1.2.0 -note "一句话更新说明"
```

它会构建 Windows / Linux amd64 安装包，上传后合并 `releases/index.json`。已发布或在平台上删除过的版本号不能重用；把版本标记为「已废弃」后，不再推荐给用户。

## 贡献

欢迎 issue 和 PR。模块是最容易贡献的部分：实现 `Register(a, r)` 把动词注册进 registry 即可，安全与留痕由管道统一负责。

## License

MIT
