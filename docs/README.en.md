# dev-tools-cli (`devx`)

> One ops toolbox for humans and AI agents: SSH / MySQL / Redis / Jenkins / GitLab in a single binary — **read-only by default, every call recorded, the same capabilities exposed as both a CLI and an MCP server**.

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

### Upgrade

```bash
devx update check    # query only
devx update          # download, verify and replace the running binary
```

New versions come from an internal release platform. Packages published there have its address built in; `go install` and GitHub Releases builds do not, so set `update.url` in `config.yaml` or the `DEVX_UPDATE_URL` environment variable.

When a source is configured, `devx` checks once a day and prints a notice to stderr (never with machine-readable output such as `-o json`); `devx mcp serve` asks the agent to tell the user. Set `update.check: false` to turn this off.

## Use

Add your connection targets first:

```bash
devx targets add bastion --kind ssh --host 203.0.113.9 --user ops --key-file ~/.ssh/id_ed25519
devx targets add prod-ro --kind mysql --host 10.0.0.12 --user reader --pass env:PROD_MYSQL_PASS --tunnel bastion
devx targets add git --kind gitlab --url https://gitlab.example.com --token env:GITLAB_TOKEN

devx targets                              # list
devx targets show prod-ro                 # details; plaintext credentials are masked
devx targets set prod-ro --host 10.0.0.13 # changes only the given fields; an empty value clears one
devx targets test                         # check connectivity and authentication
devx targets rm prod-ro --yes
```

Credential flags accept an `env:NAME` reference, or `-` to read from stdin. These commands edit `~/.dev-tools-cli/config.yaml`, keeping comments and saving a `.bak`; you can also write it by hand from [config.example.yaml](./config.example.yaml). They are CLI-only and never appear as MCP tools.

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
devx ssh push -t bastion ./deploy.sh /tmp/deploy.sh --write

# Jenkins
devx jenkins jobs -t ci
devx jenkins build -t ci order-service --write
devx jenkins log -t ci order-service --tail 100

# GitLab
devx gitlab mrs -t git group/app
devx gitlab pipeline -t git group/app --ref main        # latest pipeline with job IDs
devx gitlab job_log -t git group/app 12345 --tail 100
devx gitlab run_pipeline -t git group/app --ref main --wait --write
devx gitlab create_mr -t git group/app --source_branch feat --title "New feature" --write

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

## Moving to another machine

```bash
# Merge straight into the other machine's config over SSH; it needs SFTP, not devx
devx config sync -t bastion --dry-run
devx config sync -t bastion --write        # the target must have allow_write

# Or go through a file
devx config export -f devx.yaml
devx config import devx.yaml --dry-run
devx config import devx.yaml
```

- List target names to move only some of them; the jump hosts they need are included automatically. `--skills` also moves the `skills/` directory
- Targets with the same name but different content are skipped unless you pass `--overwrite`. If the address and account are unchanged, the receiver keeps its own credentials and write permissions
- `allow_write` / `allow_danger` are not carried over unless you pass `--keep-permissions`
- Plaintext credentials are left out by default. `export --with-secrets --passphrase env:NAME` encrypts them into the file; `sync --with-secrets` sends them over SSH and stores them in plaintext in the receiver's config
- Environment variable values and SSH private key files are never moved; missing ones are listed

## For AI agents

Two ways in, identical capabilities:

```bash
devx mcp serve          # MCP over stdio — the registry maps straight to the tool list, plus one tool per skill
devx describe gitlab     # or let the agent look up one module (or action) and call the CLI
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

Agents do not need whole logs. Steps can be conditional and output can keep only the lines that matter:

- `when`: a condition template; the step is skipped if it renders empty or `false`
- `continue_on_error: true`: a failure does not stop the skill; the reason goes into the step's `.error` and `.text`
- Text functions: `errors 60` (error lines with context, about 60 lines), `grep "regex"`, `tail 20`, e.g. `{{.log.text | errors 60}}`
- If `output` is set, only that is returned, without intermediate results

[examples/skills](../examples/skills) has ready-to-copy `jenkins-diagnose`, `gitlab-diagnose` and `host-check`; [agent-skill](../agent-skill) holds the skill instructions for Claude Code / Codex / Cursor.

`devx mcp serve` exposes each skill as a `skill_<name>` tool:

- Names may only contain letters, digits, `_` and `-` (58 characters at most), and parameters cannot be called `write` / `yes`. Anything else is skipped, with the reason on stderr
- If a skill has steps declaring `write: true` / `yes: true`, the caller must also pass `write=true` / `yes=true`; otherwise no step runs. The target's `allow_write` / `allow_danger` still apply
- Restart the MCP server after changing the YAML

Skills run through the same pipeline, so every step is policy-checked and recorded. An external plugin protocol for extensions in other languages is on the roadmap and not implemented yet.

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
| `internal/modules/*` | atomic verbs for mysql / redis / ssh / jenkins / gitlab |
| `internal/transfer` | config export, encryption, merge and sync |
| `internal/skill` | YAML orchestration engine |
| `internal/update` | query, download and install new versions |
| `tools/publish` | build packages and publish them to the platform (maintainers) |
| `mcpsrv` | registry and skills → MCP tools |

## Status

Early development; interfaces may change. Roadmap:

- [x] Core: registry / profile / policy / record / pipeline / CLI generation
- [x] Skill engine, MCP stdio server
- [x] Modules: mysql, redis, ssh, jenkins, gitlab (35 verbs)
- [x] Target management, config export / import / SSH sync
- [x] MySQL and Redis over an SSH jump host, multi-hop
- [ ] External skill plugin protocol (`devx-skill-<name>` over JSON stdio)
- [ ] Keyring credentials, `devx doctor`
- [ ] `devx log replay <id>` for read-only actions
- [ ] PostgreSQL / Kubernetes modules

Contributions welcome. Modules are the easiest place to start: implement `Register(a, r)` to put your verbs in the registry — safety and audit are handled by the pipeline.

## License

MIT
