# 扩展与远程节点

> 返回 [CLI 命令总览](../CLI_REFERENCE.md)

用于查看、健康检查与完整性锁定 L1/L2/L3 插件、调用或托管 MCP 工具，以及运行 XTwin 受限远程节点 Agent 的命令。

| 命令 | 摘要 |
| :--- | :--- |
| [`xtwin plugin`](#xtwin-plugin) | 列出、探测、完整性锁定、校验并回滚 L1/L2/L3 插件 |
| [`xtwin mcp`](#xtwin-mcp) | 列出、测试调用及桥接内置与工作区 MCP 工具 |
| [`xtwin node`](#xtwin-node) | 运行受限的 `stdio` 或 Unix Socket 远程节点 RPC 宿主 |

---

## `xtwin plugin`

查看、健康检查、完整性锁定并回滚 L1 声明式包、L2 协议插件及 L3 Go SDK 插件。

### 子命令

- `xtwin plugin list`：列出所有内置、SDK、声明式与协议插件。
- `xtwin plugin check`：对已挂载插件运行健康探测。
- `xtwin plugin lock`：审计插件与 L1 技能包，记录 `plugins.lock.json` 并保存原子回滚快照。
  - `--lockfile string`：覆盖 `plugins.lock.json` 路径
  - `--keep int`（`10`）：保留的回滚快照最大数量
  - `--no-snapshot`：仅更新 `plugins.lock.json`，不写入回滚快照
  - `--skip-audit`：跳过静态安全扫描，以 `audit_status=unaudited` 记录摘要
- `xtwin plugin verify [--lockfile <path>]`：对照 `plugins.lock.json` 校验工作区插件与 L1 技能包。
- `xtwin plugin rollback`：从之前的快照原子恢复 `plugins/` 与 `plugins.lock.json`。
  - `--previous`：回滚到当前激活快照的前一个快照
  - `--snapshot string`：恢复指定的快照 ID
  - `--lockfile string`：覆盖 `plugins.lock.json` 路径

```bash
xtwin plugin list -w @solo
xtwin plugin check -w @solo
xtwin plugin lock -w @solo
xtwin plugin verify -w @solo
```

---

## `xtwin mcp`

查看、测试调用并桥接由 XTwin 内置 Provider（`kb__*`、`resource__*`）及已配置的外部 MCP 服务器暴露的工具。

### `xtwin mcp list`

列出所有已发现的内置与已配置 MCP 服务器工具。

```text
xtwin mcp list [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--tools` | `string` | — | 可选逗号分隔的工具白名单（例如 `resource__read_chunk,kb__*`） |

### `xtwin mcp call`

直接调用限定名称的工具（`<server>__<tool>`）以进行测试。

```text
xtwin mcp call [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--tool` | `string` | — | 限定工具名称（`<server>__<tool>`） |
| `--args` | `string` | `"{}"` | 工具参数的 JSON 对象 |

### `xtwin mcp serve`

通过 `stdio` JSON-RPC 2.0 运行 XTwin 内置 MCP 桥接服务。

```text
xtwin mcp serve [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--stdio` | `bool` | `false` | 通过标准输入/输出（stdin/stdout）提供 JSON-RPC 2.0 MCP 协议服务 |
| `--tools` | `string` | `XTWIN_MCP_TOOLS` | 可选逗号分隔的工具白名单 |

```bash
xtwin mcp list -w @solo
xtwin mcp call --tool kb__search --args '{"query":"WAL"}' -w @solo
```

---

## `xtwin node`

通过 NDJSON-RPC 2.0 运行 XTwin 受限远程节点 Agent（`--stdio` 用于 SSH 传输，或 `--unix-socket <path>` 支持后台脱离任务保留）。所有文件、Git 与任务操作均严格限制在显式白名单根目录内，并强制符号链接边界约束。

```text
xtwin node [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--stdio` | `bool` | `false` | 通过标准输入/输出（stdin/stdout）提供 NDJSON-RPC 2.0 服务 |
| `--unix-socket` | `string` | — | 通过本地 `0600` 权限的 Unix 域套接字提供 NDJSON-RPC 2.0 服务 |
| `--allowed-repo-roots` | `strings` | — | 用于检查与基础仓库的只读受限仓库根目录 |
| `--allowed-worktree-roots` | `strings` | — | 用于 worktree 与托管任务的可写受限 worktree 根目录 |
| `--allowed-root` | `string` | — | 旧版 `fs.*`、`git.*`、`node.task_*` 单一受限目录根路径 |
| `--allowed-task-commands` | `strings` | — | 可选 `node.task_start` 可执行文件白名单 |
| `--readonly` | `bool` | `false` | 拦截变更类 Git 与后台脱离任务操作 |

```bash
xtwin node --stdio \
  --allowed-repo-roots /srv/repos \
  --readonly
```
