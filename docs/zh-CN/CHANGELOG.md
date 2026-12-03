# CHANGELOG

[English](../../CHANGELOG.md) · [简体中文](CHANGELOG.md)

KHA Go SDK（`github.com/MoonshotAI/kha`）与 `kha` CLI 的版本变更记录。

[`README.md`](README.md) 与 `kha docs` 描述当前行为；调用方需要知道的版本变化、不兼容变更和迁移步骤按版本记录在这里。

## [Unreleased]

## [v0.6.0] - 2026-12-02

本版本新增项目级 Webhook 管理与验签、内置工具集 `agent_toolset_20261101`、self-hosted worker 的协议版本协商与 Skill 分发，并支持 Plugin 与 Skill 接口通过 `X-Language` 请求本地化文案。
升级时需注意三项不兼容变更：新建 Agent 默认使用 `agent_toolset_20261101`；`ToolResultBlock.StructuredContent` 不再重复携带纯文本工具输出，为空时须回退读取 `Content`；各操作的 429 响应头类型合并为共享的 `TooManyRequestsErrorResponseHeaders`。

### 新增 `agent_toolset_20261101` 并要求显式声明工具集（breaking change）

内置沙箱工具集统一使用 `agent_toolset_<date>` 命名：`agent_toolset_20260901`（`AgentToolsetNameAgentToolset20260901`）与 `agent_toolset_20261101`（`AgentToolsetNameAgentToolset20261101`，包含 `read`、`write`、`edit`、`bash`、`glob`、`grep`、`web_search`、`web_fetch`、`save_artifact`）。
`AgentToolsetNameDefaultToolset20260901`（`"default_toolset_20260901"`）仍作为 `agent_toolset_20260901` 的废弃别名被接受。

- **新建 Agent 默认值**：`POST /v1/agents` 未声明 `agent_toolset` 时会在 `tools` 首位补入 `agent_toolset_20261101`（计入 128 项上限），已有 Agent 版本保持不变。若新建 Agent 仍需使用旧版 0901 工具集，请在 `tools` 中显式声明 `{"type": "agent_toolset", "name": "agent_toolset_20260901"}`。
- **更新与覆盖沿用原工具集**：替换 Agent `tools` 或设置 Session `agent_overrides.tools` 未包含 `agent_toolset` 时，保留当前生效或绑定 Agent 的 `agent_toolset`（原本没有则补入 `agent_toolset_20261101`；更新 Session 传 `tools: []` 仍表示清除覆盖）。每个 `tools` 列表最多声明一个沙箱工具集（400 `invalid_parameter_error`）。历史缺省版本的 Agent 做未携带 `tools` 的更新时返回 400 `failed_precondition_error`，需携带 `tools` 固定工具集。如需关闭全部内置工具，保留 `agent_toolset` 并设置 `default_config: {"enabled": false}`。
- **self-hosted 支持**：self-hosted 环境与 `kha worker` 现已同时支持 `agent_toolset_20261101` 与 `agent_toolset_20260901`（含废弃别名）。本地 worker 执行 `read`、`write`、`edit`、`bash`（按 `KHA_BASH_PATH`、`PATH` 中非工作区/非 WSL 占位的 `bash` 或 Windows Git Bash/MSYS2 查找，Unix 缺失时回退到 `sh`）及 `glob`/`grep`（优先使用 `PATH` 中非工作区的 `rg`，缺失时回退到带遍历上限的纯 Go 实现，`multiline` 需 `rg`）；`web_search` 和 `web_fetch` 由平台执行，`save_artifact` 保持禁用。在 self-hosted Session 选用 `agent_toolset_20261101` 前需先升级 worker；未来新增但尚未适配且含启用工具的沙箱工具集会在写入前返回 400。

### `structured_content` 不再重复写入 `content`（breaking change）

`ToolResultBlock.StructuredContent` 现在只携带工具提供的用户向展示视图（如产物卡片或媒体、搜索摘要），无独立展示视图时返回 `[]`——包括读取纯文本时的 `read`/`read_file`、`write`、`write_file`、`edit`、`bash`、`shell`、`glob`、`grep`、self-hosted worker 工具、MCP 工具以及无展示块的失败调用。
模型向输出（含追加的 `result_hint` 文本块）与原始错误详情统一保留在 `ToolResultBlock.Content`；此前写入的历史事件保留原有 `StructuredContent`，`IsError` 仍用于标记失败。

此前只读取 `StructuredContent` 的调用方在遇到空切片时须回退读取 `Content`。

### 共享 429 响应头类型与协议运行时修正（breaking change）

资源方法、请求与响应模型、`New`/`NewClient` 以及分页、等待和事件流接口的签名保持不变。

- **限流响应头类型合并**：各操作独立的 `<Operation>TooManyRequestsHeaders` 结构体与 `Parse<Operation>TooManyRequestsHeaders` 函数（如 `ListAgentsTooManyRequestsHeaders`）统一替换为共享的 `TooManyRequestsErrorResponseHeaders` 与 `ParseTooManyRequestsErrorResponseHeaders`（`RetryAfter *int32`）。按名称引用这些类型的调用方需改用新名称；从 `HTTPResult.Header` 或 HTTP 错误 metadata 读取 `Retry-After` 的方式不变。
- **JSON、HTTP 与 SSE 修正**：解码前清零结构体，`nan` 等非法 JSON 按语法错误返回，`multipleOf` 与超出 2^53 的 `int64` 边界改用 `math/big` 精确计算，`const`/`uniqueItems` 按规范化 JSON 比较，无判别字段的 `oneOf` 要求恰好命中一个分支，Map 校验错误顺序不作保证；重试与 BaseURL 解析失败时正确关闭响应/请求体，Multipart 上传状态不再泄漏到后续重试，SSE 支持仅含 `CR` 的换行与跨缓冲区长事件，`application/json-seq` 拒绝缺少末尾换行的截断记录。

### 项目级 Webhook 管理与验签

- 通过 `client.Webhooks` 与 `Webhooks.All` 分页迭代器管理项目级 Webhook 与轮换签名密钥（按创建时间从新到旧排序）。新端点初始禁用，创建与换钥响应只返回一次签名密钥；启用时省略 `disabled_reason`，禁用时返回 `manual` 或 `delivery_failures`（`*WebhookDisabledReason`）。
- 生成的 `WebhookEvent.Data` 访问器提供强类型业务事件数据；`WebhookSender` 可直接投递事件，`WithRequestHook` 可对最终请求体字节计算签名。
- 手动禁用、自动禁用和删除只停止捕获后续新事件，已捕获事件与重试继续使用原地址和原签名密钥。
- `VerifyProjectWebhookSignature` 接受完整 `whsec_<base64>` 密钥，对原始请求字节验证 HMAC-SHA256 签名并检查 ±5 分钟时间窗（先验签后解析、按事件 ID 去重与换钥期间保留旧密钥示例见 `README.md`）。既有 Trigger 通知继续使用接受 Vault 原始密钥的 `VerifyWebhookSignature`。

### Self-hosted worker 协议版本、Skill 分发与可靠性

- **worker 协议版本**：`kha worker poll` 与 `environments work poll` 上报 `worker_version=1`。只声明 `agent_toolset_20260901`（含废弃别名）或未声明沙箱工具集的会话所需版本为 0，声明 `agent_toolset_20261101` 的会话为 1（修改 `agent_overrides` 会重算存量 pending 工作项）。旧版 worker（版本 0）在升级期间仍可继续认领 0901 会话，不会误领不兼容工作。
- **Skill 分发与 `${KHA_WORKDIR}`**：获取会话请求新增 `Include`（`resolved_skills`，在 `Session.ResolvedSkills` 中复用 `SkillVersion` 返回），`Skills.GetVersionContent` 新增 `Format`（`markdown` 或 `archive`，继续返回 `HTTPResult[io.ReadCloser]`）。worker 下载 Skill archive 前会清空 `KHA_WORKDIR/skills` 与残留 `.kha-staging-*` 目录，请将自有文件放在 workdir 其他位置。self-hosted 会话向模型宣告 `${KHA_WORKDIR}/skills/<name>/SKILL.md`（云端路径仍为 `/mnt/agents/skills/<name>/SKILL.md`）；文件工具展开 `${KHA_WORKDIR}` 并将相对路径解析到 workdir，shell/bash 命令在该目录运行并注入 `KHA_WORKDIR`。
- **租约与空闲结算边界**：队列与事件请求设置单次超时（`Heartbeat`/`ListEvents`/`Ack` 为 30s，`Poll` 为 `block_ms + 15s`），超时按可重试错误处理。有效 TTL 内无成功心跳时 worker 放弃租约（不调用 `Stop`），发现租约丢失立即取消进行中的工具调用。`--max-idle`（或 `--session-max-idle`）大于 0 时，无进行中工具调用且静默超过 `max(3*maxIdle, 3m)` 即发起结算（Session 仍在运行时返回 `409` 并重置静默窗口）。
- **`read_file` 输出格式**：self-hosted `read_file` 统一输出无空格填充的 `<行号>\t<原文>`，去除 `cat -n` 头部与尾部多余空行，与托管平台一致（旧版 worker 在上下文压缩期间仍兼容）。

### 插件与技能接口支持按 `X-Language` 请求本地化文案

Plugin（`List`、`Get`、`Create`、`CreateVersion`）与 Skill（`List`、`Get`、`Create`）请求结构体新增可选字段 `XLanguage`，用于按单次请求传递 `X-Language` 请求头（BCP 47，如 `en-US`、`zh-CN`）。省略或传入不支持的语言时默认使用 `zh-CN` 并在无覆盖时回退基础文案，已有调用方无需修改。

### 历史分页与实时流游标

生成的事件列表文档现明确区分历史分页 `next_page_token` 与实时流 `stream_cursor`：升序分页取末页游标，倒序分页保留最新首页游标；实时流重连使用最新 SSE 事件 ID 并按事件 `id` 去重。

### CLI 示例与内嵌 skill

CLI 帮助示例与内嵌 skill（`kha install-skill`）已改用 `agent_toolset_20261101` 与 `kimi-k3.1-pro`，补充了更新与覆盖沿用当前 `agent_toolset` 的规则，并提示 `agent.tool_result` 在 `data.tool_result.structured_content` 为空时回退读取 `data.tool_result.content`。
升级后请重新运行 `kha install-skill`（用户级安装请加 `-g`）刷新本地副本（使用 `kha upgrade` 会自动刷新标准目录副本）。
