# dev-tools-cli (`devx`)

> One ops toolbox for humans and AI agents: SSH / MySQL / Redis / Jenkins in a single binary — **read-only by default, every call recorded, the same capabilities exposed as both a CLI and an MCP server**.

[中文](../README.md) · MIT License

Today's MCP connectors are one-tool-per-system: you run four servers to answer one question, and **none of them tells you what the agent actually executed**. `devx` makes different trade-offs:

- **One binary** — pure Go, no runtime deps, cross-compiled for Windows / Linux / macOS
- **Deny by default** — targets are read-only; writes need `--write` plus `allow_write` on the target; destructive statements need `--yes` plus `allow_danger`
- **Full audit trail** — every call, including the ones policy rejected, lands in a local SQLite database, queryable by target, module, keyword and time
- **Register once, three surfaces** — capabilities are data in a registry, which derives the CLI command tree, the MCP tool list and `devx describe --json`
- **Skill-driven** — compose atomic verbs into business tasks in YAML; drop a file into `~/.dev-tools-cli/skills/` and it works, no recompile

## Install

```bash
go install github.com/Fracizz/dev-tools-cli/cmd/devx@latest
```

Or grab a binary from [Releases](https://github.com/Fracizz/dev-tools-cli/releases).

## Use

Declare your connection targets first (see [config.example.yaml](./config.example.yaml)):

```bash
mkdir -p ~/.dev-tools-cli && cp docs/config.example.yaml ~/.dev-tools-cli/config.yaml
devx targets
```

Then:

```bash
# Databases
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

# Audit what you (or an agent) did
devx log search --since 24h --failed
devx log show 3f2a91 --full
devx log stats --by target
```

The safety gates:

```console
$ devx db exec -t prod-ro "UPDATE orders SET status=1 WHERE id=1"
错误：db.exec 会修改数据：需要显式加 --write

$ devx db exec -t prod-ro "UPDATE orders SET status=1 WHERE id=1" --write
错误：目标 "prod-ro" 是只读的：要放行请在 config.yaml 里给它设 allow_write: true
```

`ssh exec` and `redis cmd` pass input straight through, so they are checked against a **read-only allowlist**: recognised read commands (`ls`, `grep`, `systemctl status`, `TTL`, `HGETALL`, …) run as is; everything else, including redirects, command substitution and variable expansion, is treated as a write. This guards against mistakes, it is not a sandbox — still restrict the target account itself.

## For AI agents

Two ways in, identical capabilities:

```bash
devx mcp serve          # MCP over stdio — the registry maps straight to the tool list
devx describe -o json   # or let the agent learn the CLI and call it with -o json
```

MCP client config (Claude Code / Codex / Cursor):

```json
{
  "mcpServers": {
    "devx": { "command": "devx", "args": ["mcp", "serve"] }
  }
}
```

Agent calls are tagged `caller=mcp` in the audit log, so you can always tell a human operation from an agent one.

## Skills

```yaml
# ~/.dev-tools-cli/skills/check-order-stuck.yaml
name: check-order-stuck
description: Why is this order stuck? DB status + Redis lock + last deploy
params:
  order_id: { type: string, required: true }
steps:
  - { id: row,    use: db.query,           target: prod-ro,    with: { sql: "SELECT id,status FROM orders WHERE id=?", args: ["{{.order_id}}"] } }
  - { id: lock,   use: redis.get,          target: prod-cache, with: { key: "lock:order:{{.order_id}}" } }
  - { id: deploy, use: jenkins.last_build, target: ci,         with: { job: order-service } }
output: |
  status {{.row.first.status}} / lock {{.lock.text}} / last deploy {{.deploy.data.result}}
```

```bash
devx skill run check-order-stuck --order_id 10086
devx skill list -o json     # agents use this to discover available tasks
```

Skills run through the same pipeline, so every step is policy-checked and recorded. For extensions in another language, drop a `devx-skill-<name>` executable on `PATH` that speaks JSON over stdin/stdout.

## Architecture

```
registry (verbs as data: parameter schema + policy flags)
   ├─→ CLI command tree (mounted dynamically by cobra)
   ├─→ MCP server (devx mcp serve)
   └─→ describe --json (agent self-discovery)

Pipeline shared by all three surfaces:
   resolve(target) → policy(read-only / allow-deny / confirm) → connect(pool, SSH tunnel)
        → exec → record(SQLite) → render(table | json | ndjson)
```

| Package | Responsibility |
|---|---|
| `internal/registry` | verb registration, parameter declaration and validation |
| `internal/profile` | connection targets, credential resolution |
| `internal/policy` | read-only gate, built-in danger lists, per-target allow/deny |
| `internal/record` | SQLite audit trail, large-output spill, search and stats |
| `internal/app` | execution pipeline |
| `internal/modules/*` | atomic verbs for mysql / redis / ssh / jenkins |
| `internal/skill` | YAML orchestration engine and external plugin protocol |
| `mcpsrv` | registry → MCP tools |

## Status

Early development; interfaces may change. Roadmap:

- [x] Core: registry / profile / policy / record / pipeline / CLI generation
- [x] Skill engine, MCP stdio server
- [x] Modules: mysql, redis, ssh, jenkins (26 verbs)
- [x] MySQL and Redis over an SSH jump host, multi-hop
- [ ] External skill plugin protocol (`devx-skill-<name>` over JSON stdio)
- [ ] Keyring credentials, `devx doctor`
- [ ] `devx log replay <id>` for read-only actions
- [ ] PostgreSQL / Kubernetes modules

Contributions welcome. Modules are the easiest place to start: implement `Register(a, r)` to put your verbs in the registry — safety and audit are handled by the pipeline.

## License

MIT
