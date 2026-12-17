# dev-tools-cli (`devx`)

> 给人和 AI agent 共用的运维工具箱：SSH / MySQL / Redis / Jenkins 收进一个二进制，**默认只读、全程留痕、同一套能力同时暴露为 CLI 与 MCP**。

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

## 用

先声明连接目标（参考 [docs/config.example.yaml](./docs/config.example.yaml)）：

```bash
mkdir -p ~/.dev-tools-cli && cp docs/config.example.yaml ~/.dev-tools-cli/config.yaml
devx targets
```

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
devx ssh push -t bastion ./deploy.sh /tmp/deploy.sh

# Jenkins
devx jenkins jobs -t ci
devx jenkins build -t ci order-service --write
devx jenkins log -t ci order-service --tail 100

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

## 给 AI agent 用

两种接法，能力完全一致：

```bash
# 1) MCP（推荐）：registry 直接映射成工具表
devx mcp serve

# 2) 纯 CLI：让 agent 先自学再调用
devx describe -o json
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

skill 同样走完整管道：每一步都受策略约束、都会留痕。需要别的语言写扩展，就放一个 `devx-skill-<name>` 可执行文件到 PATH，用 JSON stdin/stdout 通信。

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
| `internal/modules/*` | mysql / redis / ssh / jenkins 的原子动词 |
| `internal/skill` | YAML 编排引擎与外部插件协议 |
| `mcpsrv` | registry → MCP 工具 |

## 状态

早期开发中，接口可能变。路线：

- [x] 内核：registry / profile / policy / record / 执行管道 / CLI 生成
- [x] 模块：mysql、redis、ssh、jenkins（共 26 个动词）
- [x] MySQL / Redis 经 SSH 跳板，支持多级
- [x] skill 引擎（YAML 编排）
- [x] `devx mcp serve`（手写 JSON-RPC，零 SDK 依赖）
- [ ] 外部 skill 插件协议（`devx-skill-<name>` + JSON stdio）
- [ ] keyring 凭据、`devx doctor`
- [ ] `devx log replay <id>`（只读动作重放）
- [ ] PostgreSQL / Kubernetes 模块

欢迎 issue 和 PR。模块是最容易贡献的部分：实现 `Register(a, r)` 把动词注册进 registry 即可，安全与留痕由管道统一负责。

## License

MIT
