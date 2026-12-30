# CLIProxyAPIHome Cluster Management API 文档

本文档描述 CLIProxyAPIHome 当前 DB-backed Management API。Home 启动时会初始化 runtime database，并注册 Home runtime 使用的 database-backed management route set。

基础路径：

```text
http://<host>:<port>/v8/management
```

可选管理面板：

```text
GET /
GET /index.html
GET /management.html
GET /user.html
GET /assets/*
```

Panel assets 会在构建时内嵌到二进制中。

Home 示例端口通常为 `8327`。显式 `-addr` 优先；未指定时，Home 使用 `cluster.yaml` 中的 `node.port`。runtime config 的 `server.port` 仅下发给 CPA 节点，不参与 Home 监听端口配置。

## API 版本

本文介绍 v8 Management API。`/v0/management` 已移除，旧接口返回 `404`，不提供重定向。请按文末的路由和配置映射迁移至 `/v8/management`；配置请求体及部分资源路径也已改变，不能只替换 URL 前缀。

| 接口 | 基础路径 | 契约 |
| --- | --- | --- |
| Management API | `/v8/management` | 配置树和 Home 管理资源。 |
| 已移除的 Management API | `/v0/management` | 已移除，请使用 v8 路由和请求体。 |
| User API | `/user` | 基础路径及用户 token 认证保持不变，见 [User API](../user/api_CN.md)。 |
| 插件资源 | `/v0/resource/plugins/...` | Home 返回的资源 URL 保留原路径。 |

v8 配置格式声明 `config-version: 8`。它与 Home 发布版本号独立，也不表示 User API 或 RESP 协议升级到 v8。下方字段参考使用 v8 YAML/JSON 配置键路径；通过 HTTP 访问子树时，将点号换成 `/`。

## Runtime 模型

Home management state 存储在 database-backed cluster repository 中。如果存在 `cluster.yaml`，repository 使用其中配置的后端，例如 PostgreSQL 或 SQLite。如果不存在 cluster config，Home 仍会打开本地 SQLite runtime database，并使用同一套 DB-backed management handlers。

下面的 route 清单是 `cmd/home` 通过 `WithDatabaseManagement` 注册的 database-backed route set。

## 认证

`/v8/management/*` 管理路由需要 management key。例外是 `GET/POST /v8/management/oauth/callback`：该接口通过待完成的 OAuth `state` 校验，不经过管理密钥中间件；仍受接口可用性检查约束，Management API 禁用时 v8 回调也禁用。

支持的请求头：

| Header | Value |
| --- | --- |
| `Authorization` | `Bearer <MANAGEMENT_KEY>` 或原始 `<MANAGEMENT_KEY>` |
| `X-Management-Key` | `<MANAGEMENT_KEY>` |

访问规则：

| 规则 | 行为 |
| --- | --- |
| 本地请求 | 仍需要有效 management key。 |
| 远程请求 | 需要启用远程管理，例如 `management.allow-remote: true`，或者内部 override。 |
| API 未启用 | 未设置 `management.secret-key` 且未设置 `MANAGEMENT_PASSWORD` 时，Management API route 通常返回 `404`。 |
| 失败封禁 | 同一客户端 IP 连续 5 次失败后封禁 30 分钟；封禁期间即使 key 正确也会失败。 |

常见认证错误：

```json
{ "error": "missing management key" }
{ "error": "invalid management key" }
{ "error": "remote management disabled" }
{ "error": "remote management key not set" }
{ "error": "IP banned due to too many failed attempts. Try again in 29m59s" }
```

Home 管理接口会额外写入以下响应头：

| Header | 说明 |
| --- | --- |
| `x-cpa-home-version` | Home 构建版本。 |
| `x-cpa-home-commit` | Home 构建 commit。 |
| `x-cpa-home-build-date` | Home 构建日期。 |
| `X-CPA-SUPPORT-PLUGIN` | `1` 表示当前二进制在启用 CGO 的情况下构建；否则为 `0`。语义与 CPA 管理接口一致。 |

## 通用响应

多数写入接口成功时返回：

```json
{ "status": "ok" }
```

v8 配置写入成功时返回：

```json
{ "status": "ok", "config-version": 8 }
```

DB-backed handler 通常同时返回机器可读 `error` 和可读 `message`：

```json
{ "error": "invalid body", "message": "username is required" }
```

其他常见错误结构：

```json
{ "error": "invalid body" }
{ "error": "invalid_config", "message": "validation detail" }
```

## 已注册 Routes

以下 v8 清单根据 `internal/managementhttp/routes_v8.go` 和 `server.go` 中的 OAuth 回调注册整理。除显式写出完整路径外，本文路径均相对于 `/v8/management`。`*path` 表示用 `/` 分隔的配置键路径。OAuth 回调采用上文说明的例外认证方式。

| Method | Path |
| --- | --- |
| `DELETE` | `/access/api-keys` |
| `GET` | `/access/api-keys` |
| `PATCH` | `/access/api-keys` |
| `POST` | `/access/api-keys` |
| `PUT` | `/access/api-keys` |
| `GET` | `/billing/balance-records` |
| `POST` | `/billing/balance-records/deduct` |
| `POST` | `/billing/balance-records/recharge` |
| `GET` | `/billing/charges` |
| `GET` | `/billing/model-prices` |
| `POST` | `/billing/model-prices` |
| `DELETE` | `/billing/model-prices/:id` |
| `PATCH` | `/billing/model-prices/:id` |
| `POST` | `/billing/model-prices/import/apply` |
| `GET` | `/billing/model-prices/import/operations/:id` |
| `POST` | `/billing/model-prices/import/preview` |
| `GET` | `/billing/overview` |
| `GET` | `/billing/settings` |
| `PATCH` | `/billing/settings` |
| `GET` | `/billing/settings/diagnostics` |
| `GET` | `/capabilities` |
| `POST` | `/certificates/clients` |
| `GET` | `/channel-group-credential-candidates` |
| `GET` | `/channel-group-details` |
| `POST` | `/channel-group-details` |
| `DELETE` | `/channel-group-details/:id` |
| `GET` | `/channel-group-details/:id` |
| `PATCH` | `/channel-group-details/:id` |
| `PUT` | `/channel-group-details/:id` |
| `GET` | `/channel-groups` |
| `POST` | `/channel-groups` |
| `DELETE` | `/channel-groups/:id` |
| `GET` | `/channel-groups/:id` |
| `PATCH` | `/channel-groups/:id` |
| `PUT` | `/channel-groups/:id` |
| `GET` | `/config` |
| `PATCH` | `/config` |
| `PUT` | `/config` |
| `GET` | `/config.yaml` |
| `PUT` | `/config.yaml` |
| `DELETE` | `/config/*path` |
| `GET` | `/config/*path` |
| `PATCH` | `/config/*path` |
| `PUT` | `/config/*path` |
| `DELETE` | `/credentials` |
| `GET` | `/credentials` |
| `POST` | `/credentials` |
| `GET` | `/credentials/:credential_id/proxy` |
| `PUT` | `/credentials/:credential_id/proxy` |
| `DELETE` | `/credentials/:credential_id/proxy` |
| `GET` | `/credentials/:credential_id/concurrency-policy` |
| `PATCH` | `/credentials/:credential_id/concurrency-policy` |
| `DELETE` | `/credentials/:credential_id/cooldown` |
| `GET` | `/credentials/concurrency` |
| `GET` | `/credentials/concurrency-policies` |
| `GET` | `/credentials/download` |
| `PATCH` | `/credentials/fields` |
| `GET` | `/credentials/in-flight` |
| `GET` | `/credentials/in-flight/summary` |
| `GET` | `/credentials/models` |
| `GET` | `/credentials/model-states` |
| `GET` | `/credentials/:credential_id/model-states` |
| `POST` | `/credentials/quota/fetch` |
| `GET` | `/credentials/quota/providers` |
| `POST` | `/credentials/quota/reset` |
| `POST` | `/credentials/refresh` |
| `PATCH` | `/credentials/status` |
| `GET` | `/model-group-details` |
| `POST` | `/model-group-details` |
| `DELETE` | `/model-group-details/:id` |
| `GET` | `/model-group-details/:id` |
| `PATCH` | `/model-group-details/:id` |
| `PUT` | `/model-group-details/:id` |
| `GET` | `/model-groups` |
| `POST` | `/model-groups` |
| `DELETE` | `/model-groups/:id` |
| `GET` | `/model-groups/:id` |
| `PATCH` | `/model-groups/:id` |
| `PUT` | `/model-groups/:id` |
| `GET` | `/models` |
| `GET` | `/nodes` |
| `PATCH` | `/nodes/:node_id` |
| `GET` | `/oauth/auth-url` |
| `GET` | `/oauth/callback` |
| `POST` | `/oauth/callback` |
| `POST` | `/oauth/import` |
| `DELETE` | `/oauth/session` |
| `GET` | `/oauth/status` |
| `DELETE` | `/observability/logs` |
| `GET` | `/observability/logs` |
| `GET` | `/observability/logs/errors` |
| `GET` | `/observability/logs/errors/:name` |
| `GET` | `/observability/logs/requests/:id` |
| `GET` | `/observability/transaction-details` |
| `PUT` | `/observability/transaction-details` |
| `GET` | `/observability/usage/api-keys` |
| `GET` | `/observability/usage/queue` |
| `GET` | `/plugin-store-auth` |
| `POST` | `/plugin-store-auth` |
| `DELETE` | `/plugin-store-auth/:id` |
| `GET` | `/plugin-store-auth/:id` |
| `PATCH` | `/plugin-store-auth/:id` |
| `GET` | `/plugins` |
| `DELETE` | `/plugins/:id` |
| `DELETE` | `/plugins/:id/quota` |
| `GET` | `/plugins/:id/quota` |
| `POST` | `/plugins/:id/quota` |
| `GET` | `/plugins/store` |
| `POST` | `/plugins/store/:id/install` |
| `POST` | `/plugins/store/:id/uninstall` |
| `POST` | `/proxy/proxy-pools/import` |
| `PATCH` | `/proxy/proxy-pools/batch` |
| `POST` | `/proxy/proxy-pools/batch/test` |
| `PUT` | `/users/:id/proxy` |
| `DELETE` | `/users/:id/proxy` |
| `GET` | `/proxy/proxy-pools` |
| `POST` | `/proxy/proxy-pools` |
| `DELETE` | `/proxy/proxy-pools/:id` |
| `PATCH` | `/proxy/proxy-pools/:id` |
| `POST` | `/proxy/proxy-pools/:id/test` |
| `POST` | `/quota/collect` |
| `GET` | `/quota/credentials` |
| `GET` | `/quota/credentials/:credential_id` |
| `GET` | `/request-events` |
| `GET` | `/request-events/:id` |
| `GET` | `/request-events/export` |
| `GET` | `/request-events/filter-options` |
| `GET` | `/request-logs` |
| `POST` | `/requests/api-call` |
| `GET` | `/routing/antigravity/tos-pause` |
| `POST` | `/routing/cooldown/reset` |
| `GET` | `/routing/model-definitions/:channel` |
| `GET` | `/server/latest-version` |
| `GET` | `/topology` |
| `GET` | `/usage/aggregates` |
| `GET` | `/usage/export` |
| `GET` | `/usage/health/credentials` |
| `GET` | `/usage/health/providers` |
| `GET` | `/usage/overview` |
| `GET` | `/usage/realtime` |
| `GET` | `/usage/records` |
| `GET` | `/usage/records/:id` |
| `GET` | `/usage/session-tree` |
| `GET` | `/users` |
| `POST` | `/users` |
| `DELETE` | `/users/:id` |
| `GET` | `/users/:id` |
| `PATCH` | `/users/:id` |
| `PUT` | `/users/:id` |
| `GET` | `/users/:id/period-limits` |
| `POST` | `/users/:id/period-limits/reset` |

## 配置接口

### GET `/config`

返回持久化 Home 配置和数据库中上游 API Key 凭证的规范化 v8 视图，包含 `config-version: 8`。这是持久化配置视图，不保证列出所有运行时默认值；未配置的可选字段可以省略。读取响应设置 `Cache-Control: no-store`。

v8 配置 GET（包括子树和 YAML）读取已提交数据，不初始化生命周期配置，也不对其加行锁。初始化和生命周期校验在启动阶段完成；生命周期记录缺失时返回 `500 config_load_failed`，不会在读取时创建默认值。

响应节选：

```json
{
  "config-version": 8,
  "server": { "port": 8317, "trusted-proxies": [] },
  "routing": {
    "strategy": "weighted-round-robin",
    "retry": { "request-retry": 3, "max-retry-credentials": 0, "max-retry-interval": 30 },
    "cooldown": { "disable-cooling": false }
  },
  "requests": { "proxy-url": "", "payload": { "filter": [] } },
  "oauth": { "providers": { "aistudio": { "ws-auth": false } } },
  "observability": { "usage": { "usage-statistics-enabled": true } }
}
```

v8 配置树可以包含 `server`、`management` 和上游密钥内容。JSON 读取（包括子树读取）仅明确隐藏 `oauth.providers.codex.live-media-relay.ice-servers[]` 中的 `username` 和 `credential`，并非通用脱敏接口。YAML 接口包含这些 TURN 凭据。

### GET/PUT/PATCH/DELETE `/config/*path`

`*path` 是用 `/` 分隔的对象键，例如 `/config/routing/retry/request-retry`。路径不支持数组下标，不能通过 `/config/api-keys/codex/0` 编辑单个分组；应读取并替换整个 provider 列表。

| 方法 | 请求体 | 行为 |
| --- | --- | --- |
| `GET` | 无 | 直接返回所选值：对象、数组、数值、布尔值、字符串或 `null`。路径不存在时返回 `404 {"error":"not_found"}`。 |
| `PUT` | 原始 JSON 值 | 替换所选子树或叶节点，未提交的子字段被删除；可创建缺失的对象祖先节点。 |
| `PATCH` | 原始 JSON 值 | 对象递归合并，数组和标量整体替换，未提交的兄弟字段保留。`null` 保留为值，不表示删除。 |
| `DELETE` | 无 | 删除所选字段，并清理变空的祖先节点。路径不存在返回 `404`；不支持删除整个配置。 |

请求体直接发送值，不使用 v0 的 `{"value":...}`、`{"items":...}` 或重复根键包装。只有支持继承的字段才能用 `null` 表达继承，修改后的完整文档仍需通过类型校验。删除字段应使用 `DELETE`。

调用示例（每个请求都需要管理认证）：

```http
PUT /v8/management/config/routing/retry/request-retry
Authorization: Bearer <MANAGEMENT_KEY>
Content-Type: application/json

0
```

```http
PATCH /v8/management/config/routing
Authorization: Bearer <MANAGEMENT_KEY>
Content-Type: application/json

{"strategy":"weighted-round-robin","retry":{"max-retry-credentials":2}}
```

```http
DELETE /v8/management/config/oauth/excluded-models/claude
Authorization: Bearer <MANAGEMENT_KEY>
```

配置写入成功响应：

```json
{ "status": "ok", "config-version": 8 }
```

### PUT/PATCH `/config`

请求体必须是使用 v8 布局的 JSON 对象。`PATCH` 只修改提交的字段；`PUT` 替换完整配置，包括其中的上游凭证家族：完整替换中省略之前存在的家族会清空对应凭证。局部修改优先使用子树接口；完整替换前先读取当前文档，并保留 Home 管理的 revision 字段。

每次修改在同一事务内读取数据库权威视图并应用变更，原子协调配置、生命周期设置及变化的 provider 凭证，随后重载 Home 配置，必要时重载凭证。未改变的凭证保留 ID、运行时冷却状态和刷新诊断。读取时 Home 可能规范化分组名、拆分原生 provider 分组；分组名称和位置不是凭证身份，编辑时应保留各 key 返回的 `id`。

`access.api-keys` 仅投影普通客户端 Key 的值。替换 `/config/access/api-keys` 会创建或恢复指定普通 Key，保留已有归属和策略，软删除遗漏的普通 Key。删除该设置或在全量替换配置时省略该设置只会清空普通 Key。专属 Key 和私有池 Key 独立保存在数据库中。使用 `/access/api-keys` 查询三类 Key 的类型、ID、归属和分组。用户通过 `/user/api-keys` 管理自己的普通 Key。上游供应商分组位于 `/config/api-keys`。

### GET/PUT `/config.yaml`

`GET` 返回同一份持久化 v8 配置树的 YAML，响应类型为 `application/yaml; charset=utf-8`，并设置 `Cache-Control: no-store`。内容从数据库重建，不保留原始注释、排版或分组方式。

`PUT` 接收完整 v8 YAML 对象，遵循与 `PUT /config` 相同的完整替换、校验、凭证协调和只读字段规则。未注册 `PATCH /config.yaml`。旧 V8 provider/client 字段作为别名接受，写入使用最新布局；其他旧字段和未知字段仍拒绝。

JSON 写入仅在新旧 ICE server 的 `urls` 列表内容和顺序相同时保留被省略的 TURN `username` / `credential`。显式 `""` 或 `null` 清空对应秘密字段；修改 URL 后不会继承另一服务器的秘密字段。YAML 完整替换不恢复省略的 TURN 凭据。

### 校验与 Home 管理字段

| 状态码 | error | 含义 |
| --- | --- | --- |
| `400` | `invalid_json`、`invalid_body`、`config_must_be_object` | 请求格式错误或完整配置不是对象。 |
| `400` | `invalid_path`、`cannot_delete_config` | 路径遍历不支持，或尝试删除配置根节点。 |
| `400` | `invalid_config` | 未知字段或不支持的旧字段、不支持的版本/provider、类型错误、分组或权重不合法。提交 `config-version` 时必须为整数 `8`。 |
| `400` | `read_only_field` | 修改或删除了 Home 管理的 revision；`field` 返回 `/` 分隔的字段路径。 |
| `404` | `not_found` | 所选配置字段不存在。 |
| `409` | `credential_identity_conflict` | 凭证身份与持久化记录冲突。 |
| `422` | `invalid_config`、`invalid_credential` | 运行时配置或凭证协调校验失败。 |
| `500` | `config_load_failed`、`auth_load_failed`、`write_failed`、`reload_failed` | 数据库、读取、写入或重载失败。重载错误可能发生在提交之后，重试前应重新读取状态。 |

只读路径为 `credentials/concurrency/lifecycle-config-revision`、`credentials/concurrency/observation-barrier-revision` 和 `plugins/auth-revision`。替换包含这些字段的对象时，必须保留它们当前是否存在以及对应的值；直接设置或删除会被拒绝。

Home 将 `observability.usage.usage-statistics-enabled` 规范化为 `true`。旧的 `oauth.providers.aistudio.ws-auth` 仅为兼容保留并规范化为 `false`，不再下发；CPA 在 Home 模式下不提供 `/v1/ws`。`routing.cooldown.disable-cooling` 仍控制 Home 本地调度冷却，下发给 CPA 的配置独立强制关闭 CPA 本地冷却。`server.port` 配置的是 CPA，运行中的 CPA 需重启才重新绑定端口；Home 监听仍使用 `-addr` 或 `cluster.yaml` 的 `node.port`。`oauth.auth-dir` 仍是导入导出路径，不是运行时文件写入位置。

### 模型目录来源

`models` 子树持久化在数据库配置快照中，对应 `config` 表内键为 `models`、值为 JSON 对象的一行。可通过 Management API 设置，或使用 `-import` 从 `config.yaml` 导入；Home 在运行时从数据库读取。`config.yaml` 仅为导入/导出交换格式，单独修改文件不会更新运行中的 Home。

`models` 配置子树支持 `catalog`、`codex-catalog` 和 `devin-catalog`。各字段必须为 HTTP(S) URL 或绝对本地文件路径；空值保留内嵌回退目录和官方远程刷新。目录每 3 小时及来源变更时刷新；刷新失败保留最后一次有效目录，自定义来源不会回退到官方 URL。

Home 会加载全部三类目录，并将完整 `models` 子树下发给 CPA 节点，节点通过 `codex-catalog` 选择 Codex 客户端目录。Home 模式的 CPA 节点从 Home 获取通用及 Devin 模型列表，忽略节点自身的 `catalog` 和 `devin-catalog` 来源。通过现有 v8 配置或配置子树接口（例如 `/config/models`）修改这些字段。

对于 Codex OAuth 套餐，只有上游模型 ID 与 `codex-catalog` 中的模板 slug 完全匹配，且模板声明 `supports_reasoning_effort_updates: true` 时，`/models` 和 `/routing/model-definitions/:channel` 才返回 `support_configuration_update: true`，否则省略该字段。通用目录中的旧标记不再生效。Codex API Key 模型仍使用各自的 `support-configuration-update` 配置。

### Payload 和 OAuth Provider 子树

Payload 规则使用 `/config/requests/payload`，Antigravity OAuth 配置使用 `/config/oauth/providers/antigravity`。二者都遵循上述配置树规则：直接返回值、对象递归合并、数组整体替换、保留 `null`。

`PUT /config/requests/payload/filter` 请求体示例：

```json
[
  {
    "models": [{ "name": "*", "protocol": "responses" }],
    "params": ["metadata.debug"]
  }
]
```

`PATCH /config/oauth/providers/antigravity` 请求体示例：

```json
{
  "sensitive-words": ["API", "proxy"],
  "sensitive-words-replace": {
    "You are Codex, an agent based on GPT-5.": "You are a helpful coding assistant."
  },
  "connection-pool": { "enabled": true }
}
```

`oauth.providers` 下的设置仅作用于 OAuth。API Key 凭证使用自己的分组/key 选项，不会隐式继承 v8 OAuth provider 配置。

共享的提供商默认设置放在顶层 `upstream`：`upstream.codex`、
`upstream.claude`（包含 `header-defaults` 和 `disable-cloaking-model-list`）
以及 `upstream.xai`。这些设置在原有执行条件下同时作用于 OAuth 和 API Key 请求，
凭据自身的显式设置仍保留原有优先级。认证目录和刷新并发使用
`oauth.auth-dir`、`oauth.auth-auto-refresh-workers`；
`client` 保留客户端专属配置，例如 `client.codex.optimize-multi-agent-v2`。

启动和导入兼容旧 OAuth 路径和旧扁平字段。规范路径按字段是否存在取得优先权，
包括显式 `false`、`0`、空字符串和 `null`；没有规范字段时，旧 OAuth 路径优先于
扁平字段。旧 V8 provider/client 路径和请求体仍可使用，写入使用规范名称。
Home 在数据库和下发配置中保留兼容的
运行时字段投影，让当前依赖的 CPA SDK 也能消费共享值。

#### Home 策略与 CPA 执行配置

现有配置接口也支持下列字段。所有值均持久化到数据库，并在配置读取和导入导出中保留。显式的 `false`、`0`、空集合和 `null` 会原样保留，SDK 默认值不会回写。CPA 执行字段依据 Home 当前依赖的 CPA SDK 版本校验，因此升级 SDK 通常即可支持新选项，无需改动 Home；未知字段仍被拒绝。标为 CPA 的配置仅由 Home 保存和下发，不会作用于 Home 自身的 HTTP 服务或上游连接；旧 CPA 节点可能忽略尚未支持的选项。

| 范围 | 字段 |
| --- | --- |
| Home 调度 | `routing.session-affinity-rebind-on`；`oauth.providers.antigravity.tos-pause-window`；`oauth.providers.antigravity.aicode-endpoint-mode`；`oauth.providers.antigravity.skip-refresh-on-tos-violation` |
| Home 模型目录 | `oauth.settings.<provider>[]`（`name`、可选 `alias`、`max-context-length`） |
| CPA 服务 | `server.max-request-body-bytes`、`server.response-compression.enabled/min-bytes`、`server.shutdown-timeout`、`server.github-token` |
| CPA 客户端兼容 | `client.codex.enable-apply-patch`、`client.codex.extra-user-agents`、`client.codex.web-search-result-cache.enabled/ttl/limit`、`client.claude.show-codex-commentary` |
| CPA Codex 执行 | `upstream.codex.upstream-request-compression`、`upstream.codex.upstream-request-compression-min-bytes`、`upstream.codex.websocket-compression`；`oauth.providers.codex.signin-with-chatgpt-identifier` |
| CPA Claude 执行 | `upstream.claude.server-side-fallback`、`upstream.claude.session-date-pin-days`（仅内存模式；使用 Home KV 时忽略）；`upstream.claude.header-defaults.native-entrypoints/anthropic-beta-strip/anthropic-beta-append/inject-diagnostics/client-request-id` |
| CPA 提示词策略 | `oauth.providers.antigravity.sensitive-patterns-replace`、`oauth.providers.devin.sensitive-patterns-replace`、`api-keys.claude[].keys[].cloak.sensitive-patterns-replace`；按顺序执行的 `{pattern, replacement}` Go RE2 规则 |
| 凭证执行选项 | 上游 API Key 的 `account-id`、`api-keys.vertex[].openapi`、`api-keys.vertex[].openapi-location`、`api-keys.<provider>[].connection-pool` 和 `api-keys.vertex[].stream-function-call-arguments`（组级和单 Key）、`api-keys.vertex[].keys[].interactions`（仅单 Key）、`api-keys.vertex[].models[].openapi`、`oauth.model-alias.vertex[].openapi` |

`routing.session-affinity-rebind-on` 控制已绑定凭证不可用时的切换行为：`any`（默认）在任何切换时重新绑定；`quota` 在临时故障时保留原绑定，仅在配额、认证或模型支持错误时重绑；`never` 拒绝从仍有效的绑定切换。可用提供商变化不会改变会话绑定作用域：禁用已绑定提供商的最后一个凭证时，`never` 会拒绝调度；启用其他提供商也不会替换健康绑定。`routing.session-affinity-rebind-on-models` 接受规范化后的模型名称精确匹配，不支持模式或通配符；例如 `gpt-*` 不会匹配 `gpt-5`。命中时强制采用 `never`，优先于全局的 `any` 或 `quota`。命中模型仍有有效绑定但所绑定的凭证不可用时，即使存在其他可用凭证，也会拒绝调度。过期绑定始终可以重新选择。重绑定只依据请求模型的当前故障或凭证级阻断；`quota` 下临时的并发避让或重试排除不会触发重绑。

`tos-pause-window` 在 Home 中默认 `0`（关闭）。省略或留空时显式下发 `"0"`，避免 CPA 节点回退到自身默认值；显式非空值保持不变。设置 `6h` 等正时长可启用；设为 `0`、`off`、`false`、`none` 或 `disabled` 可禁用。带 `ErrorInfo.reason=TOS_VIOLATION` 的 Google RPC 403 `PERMISSION_DENIED` 会在该窗口内暂停整个 Antigravity 凭证池。暂停期间 Home 仅排除 Antigravity 候选，其他提供商的已有绑定保持有效，`never` 策略下也不受影响。

`oauth.providers.antigravity.aicode-endpoint-mode` 控制下发给 CPA 节点与 Home 主动配额采集器的 Antigravity 上游协议模式，支持 `v1internal`（默认）、`auto` 和 `v1alpha`。设置为 `auto` 或 `v1alpha` 时，Home 会签发降权 `auth/aicode` 令牌并调用 `aicode.googleapis.com`（`GET /v1alpha:fetchQuotaStatus` 与 `GET /v1alpha:fetchLicenses`）；若旧凭据缺少 `aicode` 作用域，会自动回退至 `v1internal` 并进入 30 分钟作用域冷却。运行时环境变量 `USE_AICODE=true|false` 可覆盖配置值。

`oauth.providers.antigravity.skip-refresh-on-tos-violation` 默认为 `false`（保持现有自愈刷新行为）。设为 `true` 后，Home 后台刷新调度器与下发后的 CPA 节点均会跳过处于 `403 TOS_VIOLATION` 状态的 Antigravity 凭据的周期性后台 OAuth `/token` 刷新，避免被标记账号继续经由共享代理 IP 触发刷新；健康、重新启用及非 TOS 错误凭据仍正常刷新。

`oauth.settings.<provider>[]` 覆盖 OAuth 模型的 `max-context-length`，在排除规则和别名之后、前缀之前应用。对于带命名空间的渠道（`copilot`、`devin`），`name` 同时支持裸目录 ID 和 provider 限定源名（例如 `gpt-5.3-codex` 或 `copilot/gpt-5.3-codex`、`swe-2` 或 `devin/swe-2`）。匹配 `alias` 的条目优先于匹配 `name` 的条目，凭据前缀副本会继承解析结果。不影响 API Key 模型。

`connection-pool` 需显式启用：空块 `connection-pool: {}` 使用 CPA 默认值（`idle-conn-timeout: 300s`、`max-idle-conns-per-host: 2`）。字段为 `enabled`、`idle-conn-timeout`、`max-idle-conns-per-host`。单 Key 配置覆盖组配置；缺失或 `null` 的字段继承组值，`enabled: false` 表示该 Key 禁用。有效配置随凭证下发，Home 自身不创建连接池。

八类 API Key 的 V8 回读和 YAML 导出都会保留提交时的组成员、分组连接池和单 Key 覆盖。可以区分字段缺省、`null`、`{}`、显式的 `enabled: false` 和 `max-idle-conns-per-host: 0`。旧凭据若已丢失原始分组，会保留现有表示，直到用户重新提交分组。凭据 ID、轮换后的密钥和删除状态均以数据库中的当前记录为准。

`api-keys.vertex[].models[].openapi` 和 `oauth.model-alias.vertex[].openapi` 的显式 `true`/`false` 会在凭证下发时投影到 `vertex_model_openapi` 属性；未设置或 `null` 时保留 CPA 的自动路由。凭证级规则优先于 OAuth 别名规则，别名规则不影响 API Key 凭证。删除设置后，下次派发或刷新即不再携带该投影，无需重写数据库凭证。凭证执行选项格式损坏时，合成、派发或刷新会明确失败，不会静默丢弃。

`server.github-token` 是下发给可信 CPA 节点的秘密，不是 Home 管理密钥。凭证身份、秘密和调度信息仍保存在 Auth 记录中；凭证的原始私有配置仅保留供导出，不随凭证下发给 CPA。

#### Credential concurrency lifecycle 字段

两个配置响应都包含 `credentials.concurrency` 对象。`lifecycle-config-revision` 和 `observation-barrier-revision` 由 Home 管理：替换整个配置或该子树时，客户端必须保留这两个字段的当前值；Home 从单例记录派生它们。observation barrier 初始为 `0`，在 policy 变更时单调递增，Home 始终下发当前值。不能通过 YAML import 或 Management API 修改这两个 revision。

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `lifecycle-config-revision` | 初始化时为 `1` | Home 管理的单调递增 lifecycle revision。 |
| `observation-barrier-revision` | 初始化时为 `0` | Home 管理的单调递增 policy observation barrier revision。 |
| `cpa-heartbeat-timeout` | `3s` | CPA heartbeat timeout。 |
| `cpa-cancel-bound` | `5s` | CPA cancellation 的最大 bound。 |
| `reclaim-grace` | `5s` | reclaim 前的 grace period。 |
| `cleanup-interval` | `5s` | lifecycle cleanup interval。 |

所有 duration 必须为正数。Home 还要求 `node.heartbeat-timeout + reclaim-grace > cpa-heartbeat-timeout + cpa-cancel-bound`，duration 求和溢出也会被视为无效。存在状态为 `active` 或 `canceling` 的 CPA membership 时，仅对 `cpa-heartbeat-timeout`、`cpa-cancel-bound`、`reclaim-grace` 或 `cleanup-interval` 的变更返回 `lifecycle configuration is in use`；完全相同的配置会按未变更接受，非安全时序调优字段仍可更新。

Home 在下发的配置中声明 `home-heartbeat-protocol: 1`。支持该协议的 CPA 在配置订阅参数末尾追加 `home-heartbeat/1`，默认每秒发送一次 `PING home-heartbeat/1`。Home 校验 membership 并成功持久化心跳后才返回带相同载荷的 PONG。CPA 仅在收到该 PONG 后延长接收期限。配置推送、集群消息和 RTT 探测均不能为任一端续期。任一端不支持该协议时，连接沿用由 Home 定时发起的旧心跳。双方均升级后才能可靠识别静默失联的 CPA。

临时数据库超时时，Home 跳过本次 PONG。若在 `cpa-heartbeat-timeout` 内一直未能成功持久化心跳，Home 会隔离该连接对应的 lifetime。计时在同步客户端数量与发送初始消息之前开始，断线或退订不会取消计时。即使数据库不可用，到期也会取消关联命令连接和本地任务。明确的 membership 失效或 Home 被隔离仍立即触发连接隔离。

## 节点、版本和证书

### GET `/nodes`

列出当前连接到 Home 集群的 CPA 节点。多 Home 节点共享数据库时，接口返回所有 live Home 上报的 CPA 连接快照，而不只返回当前处理请求的 Home 进程内连接。

输入：无。

输出示例：

```json
{
  "plugin_report_required": true,
  "plugin_report_statuses": [
    {
      "schema_version": 1,
      "task": "plugin-sync",
      "node_type": "cpa",
      "node_id": "node-1",
      "client_ip": "10.0.0.12",
      "status": "success",
      "phase": "load",
      "ok": true,
      "updated_at": "2026-05-27T10:29:59Z",
      "platform": { "goos": "linux", "goarch": "amd64" },
      "plugins": [
        { "id": "sample-provider", "install_status": "installed", "load_status": "loaded" }
      ]
    }
  ],
  "nodes": [
    {
      "ip": "10.0.0.12",
      "node_id": "node-1",
      "node_name": "primary-cpa",
      "connected_time": "2026-05-27T10:30:00Z",
      "last_seen_at": "2026-05-27T10:30:02Z",
      "last_heartbeat_at": "2026-05-27T10:30:03Z",
      "client_count": 1,
      "healthy": true,
      "home_id": "10.0.0.10:8327",
      "home_ip": "10.0.0.10",
      "home_port": 8327,
      "plugin_report_state": "reported_ok",
      "plugin_report_statuses": [
        {
          "node_id": "node-1",
          "status": "success",
          "phase": "load",
          "ok": true
        }
      ]
    }
  ]
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `nodes` | array | 权威活动 CPA 列表。只有存在 config subscription，且证书 fingerprint 与完整 Home incarnation 都匹配 active `cpa_node_membership` owner 的快照才会返回；draining 和 revision-only 快照不会进入此列表。 |
| `plugin_report_required` | boolean | 当前 Home 配置是否期望 CPA 上报插件状态；至少一个已启用插件带有固定的 store manifest 时为 `true`。 |
| `plugin_report_statuses` | array | 共享数据库中保存的最新插件上报，按上报节点和上报元数据分组；单插件删除上报可以和其他插件保留的状态行同时存在。它们会一直保留到节点再次上报或被显式清理，不按 TTL 自动过期。这是 CPA 自报告的观测信息，不是强可信安装事实。 |
| `nodes[].node_id` | string | 从 Home 客户端证书得到的 CPA node ID。 |
| `nodes[].node_name` | string/null | Home 管理的可选 CPA 节点名称；未命名时为 `null`。 |
| `nodes[].ip` | string | 节点 IP 地址。 |
| `nodes[].connected_time` | string | 当前活跃节点条目的首次连接时间。 |
| `nodes[].last_seen_at` | string | 服务 Home 最近一次刷新派生 `cpa_node` 快照的时间。 |
| `nodes[].last_heartbeat_at` | string | 活动 membership 最近一次持久化的心跳时间。使用旧协议时，即使没有收到 CPA 消息，Home 也可能刷新该时间。 |
| `nodes[].client_count` | integer | 当前 IP 下活跃 RESP 订阅连接数。 |
| `nodes[].healthy` | boolean | CPA membership heartbeat 与精确服务 Home incarnation 是否都健康；插件上报不影响此字段。 |
| `nodes[].home_id` | string | 当前服务此 CPA 的 Home 节点身份，格式为 `home_ip:home_port`。 |
| `nodes[].home_ip` | string | 当前服务此 CPA 的 Home 节点 IP 或集群广播身份。 |
| `nodes[].home_port` | integer | 当前服务此 CPA 的 Home 节点 RESP/cluster 端口。 |
| `nodes[].plugin_report_state` | string | 当前已配置插件的观测状态：`not_required`、`missing_report`、`reported_partial`、`reported_failed` 或 `reported_ok`；当前不需要的插件上报失败不会让该状态变为失败。 |
| `nodes[].plugin_report_statuses` | array | 关联到当前活跃节点的插件上报，优先按 node ID 匹配，缺失时按 IP fallback。 |
| `plugin_report_statuses[].node_type` | string | 上报节点类型；CPA 节点上报为 `cpa`，`home` 预留给 Home 节点上报。 |
| `plugin_report_statuses[].node_id` | string | 从 CPA Home 客户端证书得到的节点 ID。 |
| `plugin_report_statuses[].status` | string | 此上报分组的插件任务状态，当前为 `success` 或 `failed`。 |
| `plugin_report_statuses[].phase` | string | 此上报分组的任务阶段，例如 `install`、`load` 或 `delete`。 |
| `plugin_report_statuses[].ok` | boolean | 节点自报告的任务是否成功。 |
| `plugin_report_statuses[].plugins` | array | 属于此上报分组的每个插件安装/加载/删除结果。 |

### GET `/topology`

返回共享数据库中的 Home 和 CPA 拓扑快照。活动连接的归属以 `cpa_node_membership` 为准，`cpa_node` 保存用于诊断的快照。订阅快照的证书指纹或完整的 `(HomeIP, HomePort, HomeStartedAt)` 归属信息与活动 membership 不匹配时，快照显示为 `draining`。

只有当选主进程仍然活跃且租约有效时，拓扑才会显示当前 master。其他进程持有有效租约期间，恢复通信的 Home 以从节点身份加入。只有持有租约的进程可以续租。没有合格进程持有有效租约时，最先获得选主锁并成功提交选举事务的合格 Home 成为主节点。

输入：无。

输出示例：

```json
{
  "summary": {
    "home_count": 1,
    "healthy_home_count": 1,
    "stale_home_count": 0,
    "unknown_home_count": 0,
    "cpa_count": 1,
    "healthy_cpa_count": 1,
    "stale_cpa_count": 0,
    "unknown_cpa_count": 0,
    "plugin_attention_count": 0,
    "attention_count": 0,
    "missing_master": false,
    "stale_after_seconds": 20,
    "retention_after_seconds": 120
  },
  "management": {
    "home_id": "10.0.0.10:8327",
    "home_ip": "10.0.0.10",
    "home_port": 8327
  },
  "master": {
    "id": "10.0.0.10:8327",
    "ip": "10.0.0.10",
    "port": 8327,
    "role": "master",
    "is_master": true,
    "reported_master": true,
    "health": "healthy",
    "healthy": true,
    "client_count": 1,
    "started_at": "2026-05-27T10:00:00Z",
    "last_seen_at": "2026-05-27T10:30:02Z",
    "lease_until": "2026-05-27T10:30:22Z",
    "cpa_count": 1,
    "healthy_cpa_count": 1,
    "stale_cpa_count": 0,
    "unknown_cpa_count": 0
  },
  "homes": [
    {
      "id": "10.0.0.10:8327",
      "ip": "10.0.0.10",
      "port": 8327,
      "role": "master",
      "is_master": true,
      "reported_master": true,
      "health": "healthy",
      "healthy": true,
      "client_count": 1,
      "started_at": "2026-05-27T10:00:00Z",
      "last_seen_at": "2026-05-27T10:30:02Z",
      "lease_until": "2026-05-27T10:30:22Z",
      "cpa_count": 1,
      "healthy_cpa_count": 1,
      "stale_cpa_count": 0,
      "unknown_cpa_count": 0
    }
  ],
  "cpas": [
    {
      "node_id": "node-1",
      "node_name": "primary-cpa",
      "ip": "192.0.2.10",
      "connected_time": "2026-05-27T10:05:00Z",
      "last_seen_at": "2026-05-27T10:30:02Z",
      "last_heartbeat_at": "2026-05-27T10:30:03Z",
      "client_count": 1,
      "state": "active",
      "health": "healthy",
      "healthy": true,
      "home_id": "10.0.0.10:8327",
      "home_ip": "10.0.0.10",
      "home_port": 8327,
      "plugin_report_state": "reported_ok",
      "plugin_report_statuses": []
    }
  ]
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `summary.home_count` | integer | 共享 cluster 表中已知的 Home 节点数量。 |
| `summary.healthy_home_count` | integer | `last_seen_at` 未超过 `stale_after_seconds` 的 Home 节点数量。 |
| `summary.stale_home_count` | integer | 数据库已知但已超过 stale cutoff 的 Home 节点数量。 |
| `summary.unknown_home_count` | integer | 因身份或 heartbeat 数据缺失而无法判断健康状态的 Home 节点数量。 |
| `summary.cpa_count` | integer | 按证书 fingerprint 对 active 和 draining 快照去重后的逻辑 CPA 数。 |
| `summary.healthy_cpa_count` | integer | membership heartbeat 与精确 Home incarnation 都健康的活动 CPA 数。 |
| `summary.stale_cpa_count` | integer | membership heartbeat 或精确 Home incarnation 已 stale 的活动 CPA 数。 |
| `summary.unknown_cpa_count` | integer | 无法确认精确服务 Home incarnation 的活动 CPA 数。 |
| `summary.plugin_attention_count` | integer | 插件上报为必需时，插件状态缺失、部分上报或失败的 CPA 节点数量。 |
| `summary.attention_count` | integer | 合计关注数量：stale/unknown Home 节点、需要关注的 CPA 节点各计一次，再加缺失 master。 |
| `summary.missing_master` | boolean | 没有存活的 Home 进程持有有效主租约时为 true，即使其他 Home 健康。 |
| `summary.stale_after_seconds` | integer | 判定 Home 健康状态和校验租约所用的心跳超时时间。各 CPA membership 有独立的心跳超时时间。 |
| `summary.retention_after_seconds` | integer | 拓扑快照保留窗口；早于该窗口的记录不会出现在 `homes[]` 和 `cpas[]` 中。 |
| `management.home_id` | string | 当前 Management runtime 的 Home 身份，格式为 `home_ip:home_port`。 |
| `management.home_ip` | string | 当前 Management runtime 的 Home IP 或集群广播身份。 |
| `management.home_port` | integer | 当前 Management runtime 的 Home 端口。 |
| `master` | object/null | 任期有效、租约未过期且精确匹配活动进程身份的 Home，没有符合条件的节点时为 `null`。 |
| `homes[]` | array | Home 节点一等拓扑资源。 |
| `homes[].id` | string | Home 身份，格式为 `ip:port`。 |
| `homes[].ip` | string | Home IP 或集群广播身份。 |
| `homes[].port` | integer | Home cluster/RESP 端口。 |
| `homes[].role` | string | `master`、`follower` 或 `unknown`。 |
| `homes[].is_master` | boolean | 此 Home 是否持有当前有效的主租约。 |
| `homes[].reported_master` | boolean | 数据库中的 `cluster.is_master` 标记。租约到期后该标记仍可能为真。 |
| `homes[].lease_until` | string | 主租约到期时间，仅当前 master 返回该字段，同时见 `master.lease_until`。 |
| `homes[].health` | string | `healthy`、`stale` 或 `unknown`。 |
| `homes[].healthy` | boolean | `homes[].health` 是否为 `healthy`。 |
| `homes[].client_count` | integer | 此 Home 上报的活跃 CPA config subscription 总数。 |
| `homes[].started_at` | string | Home 进程启动时间。 |
| `homes[].last_seen_at` | string | 共享数据库中保存的最后一次 Home heartbeat 时间。 |
| `homes[].cpa_count` | integer | 此精确 Home incarnation 当前拥有的活动 CPA 数。 |
| `homes[].healthy_cpa_count` | integer | 此 Home incarnation 拥有的健康活动 CPA 数。 |
| `homes[].stale_cpa_count` | integer | 此 Home incarnation 拥有的 stale 活动 CPA 数。 |
| `homes[].unknown_cpa_count` | integer | 此 Home incarnation 拥有的未知健康活动 CPA 数。 |
| `cpas[]` | array | active 与 draining CPA 诊断快照；revision-only 快照不会返回。 |
| `cpas[].node_id` | string | 从客户端证书得到的 CPA node ID。 |
| `cpas[].node_name` | string/null | Home 管理的可选 CPA 节点名称；未命名时为 `null`。 |
| `cpas[].ip` | string | 服务它的 Home 观测到的 CPA 节点 IP。 |
| `cpas[].connected_time` | string | 此 CPA 快照在服务它的 Home 上首次观测到活跃连接的时间。 |
| `cpas[].last_seen_at` | string | 服务 Home 最近一次刷新此派生快照的时间。 |
| `cpas[].last_heartbeat_at` | string/null | 活动 membership 的含义同 `nodes[].last_heartbeat_at`。正在清理的快照（`draining`）返回 `null`。 |
| `cpas[].client_count` | integer | 此 CPA 快照代表的活跃 RESP 订阅数。 |
| `cpas[].state` | string | subscription 与权威 membership owner 匹配时为 `active`，否则为 `draining`。 |
| `cpas[].health` | string | `healthy`、`stale` 或 `unknown`。 |
| `cpas[].healthy` | boolean | `cpas[].health` 是否为 `healthy`；为保持向后兼容而保留。 |
| `cpas[].home_id` | string | 服务此 CPA 的 Home 身份，格式为 `home_ip:home_port`。 |
| `cpas[].home_ip` | string | 服务此 CPA 的 Home IP 或集群广播身份。 |
| `cpas[].home_port` | integer | 服务此 CPA 的 Home cluster/RESP 端口。 |
| `cpas[].plugin_report_state` | string | 与 `nodes[].plugin_report_state` 语义相同。 |
| `cpas[].plugin_report_statuses` | array | 关联到此 CPA 节点的插件上报，优先按 node ID 匹配，缺失时按 IP fallback。 |

### GET `/server/latest-version`

通过 GitHub release API 获取 CLIProxyAPIHome 最新版本；配置 `proxy-url` 时会使用该代理。

输入：无。

输出示例：

```json
{ "latest-version": "v7.0.0" }
```

常见错误码：

```json
{ "error": "request_create_failed", "message": "detail" }
{ "error": "request_failed", "message": "detail" }
{ "error": "unexpected_status", "message": "status 502: detail" }
{ "error": "decode_failed", "message": "detail" }
{ "error": "invalid_response", "message": "missing release version" }
```

## Plugin Management

### GET `/plugins`

列出 Home 进程可见的插件条目。响应包含 Home 配置中的插件条目，以及 Home 进程已经加载并完成 runtime registration 的插件。通过 store 安装的插件只有在配置中显式允许 Home 加载时才会在 Home 注册，例如 `plugins.configs.<pluginID>.load-in-home: true`。

输入：无。

输出示例：

```json
{
  "plugins_enabled": true,
  "plugins_dir": "plugins",
  "plugins": [
    {
      "id": "sample-provider",
      "path": "",
      "configured": true,
      "registered": true,
      "enabled": true,
      "effective_enabled": true,
      "supports_oauth": true,
      "oauth_provider": "sample-provider",
      "logo": "/v0/resource/plugins/sample-provider/logo.png",
      "config_fields": [],
      "menus": [],
      "metadata": {
        "name": "Sample Provider",
        "version": "0.2.0",
        "author": "author-name",
        "github_repository": "https://github.com/author-name/sample-provider",
        "logo": "/v0/resource/plugins/sample-provider/logo.png",
        "config_fields": []
      }
    }
  ]
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `plugins_enabled` | boolean | 当前全局 `plugins.enabled` 值。 |
| `plugins_dir` | string | Home 和 CPA 节点配置的本地插件产物目录。 |
| `plugins[].configured` | boolean | Home 配置中是否存在 `plugins.configs.<id>`。 |
| `plugins[].registered` | boolean | Home 进程是否已经加载该插件并收到 runtime registration。 |
| `plugins[].effective_enabled` | boolean | 全局 plugins、单插件 enabled、runtime registration 都生效时为 true。 |
| `plugins[].supports_oauth` | boolean | runtime registration 中是否包含 auth provider 登录能力。 |
| `plugins[].oauth_provider` | string | OAuth UI 和 `GET /<provider>-auth-url` 使用的 provider key。 |
| `plugins[].menus` | array | 预留给插件资源菜单。Home 当前不会暴露插件资源路由，因此这里返回空列表。 |
| `plugins[].metadata` | object | runtime registration 返回的插件 metadata，包括展示字段和配置字段描述。 |

## Plugin Store

插件商店接口用于列出 registry 中的插件，并把选中的插件写入数据库驱动的 Home 配置。安装接口将固定版本的 manifest 写入 `plugins.configs.<pluginID>.store`。GitHub release 安装固定 repository、version 和 release tag。direct 安装固定版本、来源 registry URL 以及各平台的文件地址和 SHA-256。如果旧版 direct 清单只保存了版本和来源地址，CPA 请求同步时，Home 会从该来源解析固定版本，并返回对应平台的文件。通过商店安装的 provider/auth 插件若需在 Home 运行时执行，使用 `plugins.configs.<pluginID>.load-in-home: true`。ACP 目录读取使用短生命周期的子进程。

已启用的 ACP 插件在安装版本存在目录时，会在可用模型列表中发布 `acp/<完整注册 ID>`。所有 CPA 使用 Home 解析出的同一份目录。同名凭证模型和显式别名优先。多个 ACP 插件注册相同 ID 时，选择 `priority` 最大的插件，同值按插件 ID 升序选择。收到请求的 CPA 使用本机账号状态执行选定插件，传入插件注册的完整模型 ID。

要为所有 ACP 插件和客户端 API key 排除模型，可向 `PUT /config/oauth/excluded-models/acp` 提交 JSON 数组，例如 `["agy/*-preview", "acp/team/experimental"]`。Home 对插件注册 ID 和完整公开 ID 都做匹配，忽略大小写，支持通配符 `*`。命中的插件路由从模型列表中移除，直接请求会返回 `model_not_found`。如果同名公开 ID 由凭证路由占用，该路由仍遵循自身的访问规则。提交 `[]` 或删除这个配置项即可清除 ACP 过滤。

Home 通过插件的静态模型接口，从商店固定版本的插件包读取模型定义和注册 ID。发布 ACP 模型要求商店条目带有 `ACP` 标签。插件需要在无登录账号时返回静态目录，并提供适用于 Home 平台的原生产物。通过 `PATCH /config/plugins/configs/<插件ID>` 修改插件配置。停用插件会撤回路由并保留固定版本的目录文件。升级或卸载插件后，Home 会在目录读取结束后清理本机平台已过期的目录文件。

Home 会为每个目录子进程设置 `CLIPROXY_PLUGIN_MODE=catalog`。支持此模式的插件在注册时向当前工作目录的 `catalog-v1.ready` 写入单个字符 `1`，末尾不加换行。第一个子进程读取插件在 `Metadata.ConfigFields` 中声明的字段名，第二个子进程收到这些字段对应的配置值，再读取静态模型。两个子进程各用一个新的工作目录，插件需要分别写入回执。没有回执的插件仅在配置中只有宿主字段时才能发布默认目录。Home 独立加载各插件，目录就绪后即可发布其中的模型。

### GET `/plugins/store`

列出内置官方 registry 和 `plugins.store-sources` 配置的额外 registry。

输入：无。

输出示例：

```json
{
  "plugins_enabled": true,
  "plugins_dir": "plugins",
  "sources": [
    {
      "id": "official",
      "name": "Official",
      "url": "https://raw.githubusercontent.com/router-for-me/CLIProxyAPI-Plugins-Store/main/registry.json"
    }
  ],
  "plugins": [
    {
      "store_id": "official/sample-provider",
      "source_id": "official",
      "source_name": "Official",
      "source_url": "https://raw.githubusercontent.com/router-for-me/CLIProxyAPI-Plugins-Store/main/registry.json",
      "id": "sample-provider",
      "name": "Sample Provider",
      "description": "Adds sample provider support.",
      "author": "author-name",
      "version": "0.2.0",
      "repository": "https://github.com/author-name/sample-provider",
      "install_type": "github-release",
      "auth_required": false,
      "installed": true,
      "installed_version": "0.2.0",
      "configured": true,
      "registered": false,
      "enabled": true,
      "effective_enabled": true,
      "update_available": false
    }
  ]
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `plugins_enabled` | boolean | 当前全局 `plugins.enabled` 值。 |
| `plugins_dir` | string | 各节点本地插件产物目录。 |
| `sources` | array | 本次查询使用的插件 registry 来源。 |
| `source_errors` | array | 部分 registry 查询失败时的来源级错误。 |
| `plugins[].install_type` | string | registry 安装类型，目前为 `github-release` 或 `direct`。 |
| `plugins[].auth_required` | boolean | registry 声明该插件来源可能需要认证。 |
| `plugins[].platforms` | array | direct registry 条目声明的可用平台；GitHub release 条目为空。 |
| `plugins[].installed` | boolean | 当前配置中是否存在该插件的 store manifest。 |
| `plugins[].installed_version` | string | 当前配置 manifest 固定的版本。 |
| `plugins[].enabled` | boolean | `plugins.configs.<id>.enabled` 值。 |
| `plugins[].effective_enabled` | boolean | 全局 plugins 和单插件 enabled 同时为 true 时为 true。 |
| `plugins[].update_available` | boolean | registry 版本高于当前 manifest 版本时为 true。 |

常见错误：

```json
{ "error": "plugin_store_source_invalid", "message": "detail" }
{ "error": "plugin_store_registry_failed", "message": "detail" }
```

### POST `/plugins/store/:id/install`

从 registry 条目安装插件配置 manifest。如果多个来源包含同一插件 ID，传入 `?source=<source_id>` 指定来源。`github-release` 条目默认安装 GitHub 最新 release。传入 `version` 可固定安装指定 release tag，例如 `1.0.3` 或 `v1.0.3`。`direct` 条目将所选版本的各平台文件写入 v2 manifest。传入的 `version` 必须匹配 registry 条目的顶层版本或 `versions[]` 中的某个版本。

输入 body：可选 JSON。

```json
{ "version": "1.0.3" }
```

Query：

| Query | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `source` | string | 否 | 插件 ID 在多个 registry 中有歧义时指定来源 ID。 |
| `version` | string | 否 | 要安装的插件版本；支持带或不带前导 `v`。 |

输出示例：

```json
{
  "status": "installed",
  "source_id": "official",
  "source_name": "Official",
  "source_url": "https://raw.githubusercontent.com/router-for-me/CLIProxyAPI-Plugins-Store/main/registry.json",
  "id": "sample-provider",
  "version": "0.2.0",
  "install_type": "github-release",
  "path": "",
  "plugins_enabled": true,
  "restart_required": false
}
```

常见错误：

```json
{ "error": "plugin_not_found", "message": "plugin not found in registry" }
{ "error": "plugin_store_source_required", "message": "multiple plugin store sources contain this plugin id; specify source" }
{ "error": "plugin_release_failed", "message": "detail" }
{ "error": "plugin_release_invalid", "message": "detail" }
{ "error": "plugin_manifest_invalid", "message": "detail" }
{ "error": "invalid_config", "message": "detail" }
```

### POST `/plugins/store/:id/uninstall`

从整个 Home/CPA 集群卸载插件。接口会从共享 Home 配置中移除该插件的 store manifest，并为所有 CPA 节点创建删除任务；活跃 Home 节点在应用配置变化时也会删除本机当前平台的插件文件。

输入 body/query：无。

输出示例：

```json
{
  "status": "uninstalled",
  "id": "sample-provider",
  "configured_removed": true,
  "target_node_type": "all",
  "restart_required": false,
  "task": {
    "id": 12,
    "operation": "delete",
    "plugin_id": "sample-provider",
    "target_node_type": "all"
  }
}
```

常见错误：

```json
{ "error": "invalid_plugin_id", "message": "invalid plugin id" }
{ "error": "plugin_task_create_failed", "message": "detail" }
{ "error": "invalid_config", "message": "detail" }
```

### 插件商店凭证接口

Home 将插件商店凭证加密保存在共享数据库中。Secret 为只写字段：任何响应都不会返回明文凭证或密文。创建、实际更新或删除规则会记录集群事件，供后续下游同步使用。规则按数据库创建顺序匹配，第一条匹配规则生效。`match` 必须是无 userinfo、query 和 fragment 的绝对 HTTPS URL。

请求 body 上限为 64 KiB，必须只包含一个 JSON object，并且不允许未知字段。超出上限返回 `413`，格式错误返回 `400`。

接口：

- `GET /plugin-store-auth`：返回 `200` 和 `{ "items": [...] }`。
- `POST /plugin-store-auth`：创建规则并返回 `201`。
- `GET /plugin-store-auth/:id`：返回单条规则和 `200`。
- `PATCH /plugin-store-auth/:id`：部分更新并返回 `200`；省略或设为 `null` 的 secret 字段保留原值。
- `DELETE /plugin-store-auth/:id`：返回 `200` 和 `{ "status": "ok" }`。

创建示例：

```json
{
  "name": "Private artifacts",
  "match": "https://downloads.example/private/",
  "apply_to": ["artifact"],
  "auth_type": "bearer",
  "token": "write-only-token",
  "enabled": true
}
```

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `name` | 是 | 非空显示名称。 |
| `match` | 是 | 绝对 HTTPS 匹配前缀。 |
| `apply_to` | 否 | 可包含 `registry`、`metadata`、`artifact`；空数组表示适用于全部请求类型。 |
| `auth_type` | 否 | `none`（默认）、`bearer`、`basic`、`header` 或 `github-token`。 |
| `token` | 按类型 | `bearer` 和 `github-token` 必填。 |
| `username`、`password` | 按类型 | `basic` 必须同时提供。 |
| `header_name`、`header_value` | 按类型 | `header` 必须同时提供，且名称和值必须是合法 HTTP header 数据。 |
| `enabled` | 否 | 默认为 `true`。 |

响应包含 `id`、`name`、`match`、`apply_to`、`auth_type`、可选的 `header_name`、`enabled`、`version` 和 `credentials_configured`。常见错误包括 `400 invalid_request`、`404 plugin_store_auth_*_failed`、更新冲突时的 `409 plugin_store_auth_*_failed`、`413 invalid_request` 和 `422 plugin_store_auth_invalid`。

### POST `/certificates/clients`

创建 pending client certificate enrollment record，并返回节点完成证书注册所需的 Home JWT。

输入：可选 JSON 对象。无请求体、`{}` 或顶层 `null` 都保留旧版未命名行为。请求体上限为 4 KiB；提供对象时，它必须是唯一的 JSON 值且只能包含 `node_name`。格式错误、未知字段和尾随 JSON 返回 `400 invalid_request`；超出上限返回 `413 invalid_request`。

```json
{ "node_name": "primary-cpa" }
```

输出示例：

```json
{
  "id": "cert-uuid",
  "home_jwt": "eyJhbGciOi...",
  "node_name": "primary-cpa"
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | Pending client certificate ID。 |
| `home_jwt` | string | 包含 Home target 信息和 enrollment secret 的注册 JWT。 |
| `node_name` | string/null | Home 管理的可选 CPA 节点名称；未提供或规范化为空时为 `null`。 |

常见错误：

```json
{ "error": "invalid_request", "message": "detail" }
{ "error": "cluster_unavailable", "message": "cluster_unavailable" }
{ "error": "certificate_jwt_target_invalid", "message": "certificate_jwt_target_invalid" }
{ "error": "certificate_create_failed", "message": "detail" }
{ "error": "certificate_jwt_failed", "message": "detail" }
{ "error": "cpa_node_name_invalid", "message": "detail" }
```

### PATCH `/nodes/:node_id`

设置或清除 Home 管理的 CPA 节点名称。`node_id` 是客户端证书 ID。请求必须包含 `node_name`；字符串用于设置名称，`null` 或空字符串用于清除名称。名称会去除首尾空格，可以重复，最多 128 个 Unicode 字符且不能包含控制字符。请求体上限为 4 KiB，且必须只包含一个仅含 `node_name` 的 JSON 对象；格式错误、缺失或未知字段以及尾随 JSON 返回 `400 invalid_request`，超出上限返回 `413 invalid_request`。

输入：

```json
{ "node_name": "primary-cpa" }
```

清除名称：

```json
{ "node_name": null }
```

输出示例：

```json
{
  "node_id": "cert-uuid",
  "node_name": "primary-cpa"
}
```

常见错误：

```json
{ "error": "invalid_request", "message": "detail" }
{ "error": "cpa_node_name_invalid", "message": "detail" }
{ "error": "cpa_node_not_found", "message": "detail" }
```

## 私有凭证与固定代理

以下管理操作均使用 `/v8/management` 和管理密钥。用户通过[用户接口](../user/api_CN.md#我的凭证与-oauth)添加私有凭证，可从 `GET /user/capabilities` 获取已配置的 OAuth 供应商列表。管理端代理列表沿用现有接口，含敏感代理地址，应限制管理员访问。日志不得记录请求体、授权头、回调地址或未脱敏代理列表。

### 设置代理容量

通过 `POST /proxy/proxy-pools` 或 `PATCH /proxy/proxy-pools/:id` 配置以下字段，沿用已有的 `scope=global` 和 `priority`。

| 字段 | 含义 |
| --- | --- |
| `max_users` | 整数 0–1,000,000。新增或导入合法的 SOCKS5、SOCKS5H 代理时默认 4 个凭证名额。显式设为 0 停止新分配，设为 1 表示仅容纳一个凭证。降低容量保留现有绑定。 |
| `failure_threshold` | 判定故障所需的连续失败次数，1–100，默认 1。 |
| `check_interval_seconds` | 0 关闭定时检测，否则为 10–86,400 秒。协调节点通过数据库租约领取到期检测任务。 |

`POST /proxy/proxy-pools/import` 接收包含 1–1,000 行的 JSON 数组。控制台每行粘贴一个 SOCKS5 地址，显式提供主机与端口。认证信息中的保留字符需使用百分号编码。`socks5` 和 `socks5h` 均由代理解析目标域名。忽略空行，检查本次导入内及已有未删除记录中的重复项，包括已禁用记录。失败明细仅包含从 1 开始的行号和安全原因码。可同时指定 `enabled`、`priority`、`max_users`、`failure_threshold` 和 `check_interval_seconds`。

```json
{"lines":["socks5://user:password@192.0.2.1:1080","socks5://192.0.2.2:1080","socks5://192.0.2.2:1080","bad-line"],"max_users":20,"enabled":true,"priority":10,"failure_threshold":2,"check_interval_seconds":300}
```

```json
{"imported":2,"failed":1,"duplicates":1,"errors":[{"line":3,"reason":"duplicate"},{"line":4,"reason":"invalid_socks5_url"}]}
```

`PATCH /proxy/proxy-pools/batch` 在一个事务中修改选中记录。提供 1–1,000 个不同的 `ids` 和待修改设置。例如 `{"ids":["proxy_a","proxy_b"],"max_users":20,"enabled":true}` 返回 `{"updated":2}`。`POST /proxy/proxy-pools/batch/test` 接收 `{"ids":["proxy_a","proxy_b"]}`，返回 `{"items":[{"id":"proxy_a","result":"passed","message":"Proxy test returned HTTP 204"},{"id":"proxy_b","result":"failed","message":"Proxy test failed"}]}`。单项、批量与定时检测共用同一检测逻辑。

`GET /proxy/proxy-pools` 的 `items[]` 和 `stats` 均返回 `max_users`、`credential_count`、`public_credential_count`、`private_credential_count`、`bound_users`、`reserved_users`、`remaining_users` 和 `load_ratio`。`bound_users` 沿用旧字段名，值与 `credential_count` 相同，等于公用和私有凭证数之和。`reserved_users` 是尚未完成的新增授权数。`stats` 另含 `total`、`healthy` 和 `failed`。

单条记录含 `health_status`（`untested`、`passed`、`failed`）、`consecutive_failures`、`last_tested_at`、`last_test_result` 及上述设置。首次检测前，已启用且容量为正的合法 SOCKS5 代理可以参与分配。一次检测失败即停止新分配，达到连续失败阈值后暂停已绑定凭证的调度，检测通过后恢复。检测成功不会撤销管理员的禁用操作。可先以 `max_users=0` 导入，检测通过后再提高上限。

### 分配与恢复

整个代理池共用 `scope=global`。每个凭证占一个名额，同一用户的多个私有凭证分别计数，可以分到不同代理。下游调用 Key 的数量不影响名额。例如上限为 4 的代理已有 1 个公用凭证、2 个私有凭证及 1 次新增授权预占，此时剩余名额为 0。

- 私有凭证在每次发起新增 OAuth 授权时预占一个名额。Home 比较 `(bound_users + reserved_users) / max_users`，优先选择负载率低的代理，同负载选 `priority` 数值较高者，再相同则随机选择。满载、禁用、检测失败、已删除或无效的代理不参与新分配。降容后负载率可能超过 1。重新授权沿用原凭证的代理，即使满载也不新增预占。
- 公用凭证（管理员 OAuth 和上游 API Key）沿用原有的直连、自带代理或全局代理。Home 不会自动为其分配代理。自带或继承的 SOCKS5 地址命中池内代理时也计一个名额，`socks5` 与 `socks5h` 按同一地址匹配。管理员将其显式绑定到同一代理不会重复计数。向已满或不可用的池内出口增加占用时，凭证导入、代理字段更新和供应商或全局配置保存返回 `409 proxy_unavailable`。批量配置按一次事务内的净增量检查，等量交换可正常提交。
- 预占与会话写入在同一事务中完成。PostgreSQL 使用事务级 advisory lock，SQLite 先取得写锁。每次新增授权各占一个名额，会话默认 20 分钟过期。只有一个节点可领取令牌交换任务。凭证、专属 Key、绑定及授权结果一起提交，网络请求在事务外执行。失败、取消或过期释放该次预占。
- 代理故障不会触发自动换绑或私有凭证直连。管理员可以修复代理或手动换绑。私有池 Key 仍能使用其他健康出口上的可用凭证。修改代理 URL 会同步更新所有显式绑定的公私凭证，取消使用旧地址的授权并清除旧检测结果。仅地址匹配的原配置保持不变。把已绑定凭证移到已有公用凭证使用的地址时，新增占用会超限则返回 `409 proxy_unavailable`。

### 管理用户和凭证

以下单凭证接口的 `:credential_id` 使用 `GET /credentials` 返回的 OAuth 凭证 ID，或 `GET /config/api-keys/<provider>` 返回的上游 `keys[].id`。不要填入用户调用 Key 的 ID 或密钥值。

| 操作 | 行为 |
| --- | --- |
| `GET /credentials/:credential_id/proxy` | 返回 `credential_id`、`ownership`、`proxy_id`、`effective_proxy_id` 和 `proxy_name`。`proxy_id` 表示显式绑定，无绑定时为空。`effective_proxy_id` 还包括原配置命中的池内代理。响应不含代理地址。 |
| `PUT /credentials/:credential_id/proxy` | 提交 `{"proxy_id":"proxy_b"}` 分配或换绑单个公用或私有凭证。相同绑定可重复提交。换绑时仅取消该凭证进行中的重新授权。 |
| `DELETE /credentials/:credential_id/proxy` | 公用凭证恢复自带代理、全局代理或直连，原配置仍命中池内代理时照常计数。私有凭证释放名额并暂停服务，等待管理员重新分配。 |

写入成功返回 `200 {"status":"ok"}`。缺少 `proxy_id` 返回 `400 proxy_id_required`，凭证不存在返回 `404 credential_not_found`。目标代理或需恢复的池内出口满载或不可用时返回 `409 proxy_unavailable`，保留原绑定。对已分配的公用 OAuth 凭证直接修改 `proxy_url` 返回 `409 credential_proxy_assigned`。供应商配置回读、凭证下载及普通导出保留公用凭证的原配置。

- `GET /credentials?ownership=private&user_id=7&proxy_id=proxy_b&provider=codex&status=active` 支持独立筛选。`ownership` 为 `public` 或 `private`，`proxy_id` 按实际命中的池内出口筛选。私有凭证还返回 `user_id`、`username` 和 `api_key_id`。禁止任意修改私有凭证字段。
- `GET /users?proxy_id=proxy_a` 匹配任一关联代理。`GET /users` 和 `GET /users/:id` 返回 `disabled` 与 `proxy_binding`。`assignments` 列出每个私有凭证和新增授权预占。状态为 `bound`、`unbound` 或 `reserved`。预占项包含 `reserved_until`。代理或状态不一致时汇总为 `mixed`，请以明细为准。空状态表示没有分配。
- `PUT /users/:id/proxy` 提交 `{"proxy_id":"proxy_b"}` 一次迁移该用户当前的全部私有凭证。容量只计算新增名额，容量不足时整批回滚。无凭证时仅保存首次授权偏好（`preferred`），不占名额。`DELETE /users/:id/proxy` 解除全部绑定并暂停新增授权，直至重新分配。改变用户级绑定时取消该用户进行中的授权。
- `POST /users` 和 `PUT/PATCH /users/:id` 接受 `disabled`。禁用用户会使会话失效并停止调度。停用用户或凭证保留绑定。删除凭证释放对应名额，删除用户撤销 Key 并释放全部关联名额。删除仍有凭证或有效预占的代理返回 `409 proxy_in_use`。
- `GET /access/api-keys` 的 `key_type` 区分三类 Key。普通 Key（`public`）只访问公共池。专属 Key（`dedicated`）只访问 `auth_id` 对应的单个凭证，删除该凭证时同步撤销。私有池 Key（`private_pool`）按 `user_id` 动态选择该用户的私有凭证，空池不回退。每人可通过[用户接口](../user/api_CN.md#私有池-key)主动创建、查看、轮换或撤销一把私有池 Key。
- 两类私有 Key 均不能转移所有者或改变类型。管理端可通过 `PATCH /access/api-keys` 轮换值或设置分组。调度使用该 Key 自身的渠道组、模型组与凭证范围的交集。指定凭证、重试和会话亲和均遵守这一范围。固定代理、计费、并发、冷却和额度规则继续生效。

```json
{
  "user_id": 7, "username": "alice", "status": "mixed", "credential_count": 2,
  "proxy_id": "", "proxy_name": "", "health_status": "", "enabled": false,
  "assignments": [
    {"credential_id":"account-a","proxy_id":"proxy_a","proxy_name":"West","status":"bound","health_status":"passed","enabled":true},
    {"credential_id":"account-b","proxy_id":"proxy_b","proxy_name":"East","status":"bound","health_status":"untested","enabled":true}
  ]
}
```

### 升级与网络出口

先备份数据库，排空旧 Home 节点，统一升级后再开放自助授权。避免旧调度器读取含私有凭证的数据库。启动时 SQLite 和 PostgreSQL 自动迁移到版本 23。启用私有池 Key 之前必须更新全部 Home 节点，旧版可能将池 Key 识别为普通 Key。SQLite 每个数据库只能运行一个 Home 进程，多节点使用 PostgreSQL。升级会保留原有密钥值和归属。新增的 `api_key.private_pool` 默认为 `false`，唯一索引限制每位用户至多一把有效私有池 Key。有效私有身份和专属 Key 关联有唯一索引。旧用户默认启用且不自动分配代理。`auth.proxy_id` 保存每个凭证的绑定，`auth.original_proxy_url` 保存被覆盖的公用凭证配置。`user_proxy_binding` 仅保留首次授权偏好和管理员暂停状态。OAuth 会话保存用户、代理、重新授权目标和 PKCE 数据。从没有 `max_users` 字段的旧版本迁移时，原有代理的容量初始化为 0，并沿用可用的历史检测结果。已设置的容量保持不变。

使用 `-db-export <snapshot.zip>` 和 `-db-import <snapshot.zip>` 备份和恢复私有凭证、用户归属、专属 Key、私有池 Key、正式代理绑定及并发策略。恢复时跳过 OAuth 会话和临时预占。快照包含凭证及代理认证信息，请妥善保管。

普通 `-export` 排除私有凭证、专属 Key、私有池 Key 及其并发策略。`-import` 时，省略 `credential-concurrency-policies` 保留所有原策略，提供该段则全量替换公共凭证的策略，`{}` 会清空公共限制。显式填写私有凭证 ID 会导致导入失败并回滚。私有凭证已有的总并发和模型级上限保持不变，管理员仍可通过 `PATCH /credentials/:credential_id/concurrency-policy` 修改。

本地浏览器使用用户网络。Home 使用该凭证绑定的 SOCKS5 代理进行私有凭证授权、令牌刷新及受支持的额度采集，绑定缺失或故障时拒绝执行。现有 RESP/mTLS 响应携带凭证级 `ProxyURL`。CPA v8.1.39（`3fd0027da`）可能优先使用请求级代理，HTTP 代理构建失败时可能沿用上下文或默认传输，WebSocket 遇到非法配置时可能保留环境代理或默认连接路径。Home 无法收回已下发的结果或控制已建立的连接。建议将 Home 和 CPA 的网络出口限制到批准的代理地址和必要内部服务，限制可信调用方的代理覆盖能力，并在实际部署验证 HTTP、SSE 和 WebSocket。协议本身不能保证绝对防直连。

对未经改动的 CPA v8.1.39（`3fd0027da`）做了本地回环测试，覆盖 Codex HTTP、SSE、WebSocket 及流式 WebSocket。每条路径测试三种代理配置，每种发送两次请求，共 24 次。代理正常时两次请求均经过指定 SOCKS5。使用合法地址但端口关闭时请求失败，模拟上游未收到直连请求。直接给执行器传入不支持的代理协议时，四条路径都通过默认网络到达了模拟上游。Home 在调度前拒绝此类地址。CPA 保留的 WebSocket 会话可能复用已选凭证，要求即时撤销时应同时排空这些会话。测试只使用本地模拟服务，生产出口策略仍需单独验证。

## Users

User records 存储在 cluster repository 中。

### GET `/users`

列出用户。服务端只支持可选的 `proxy_id` 查询参数。按用户名查找时，在响应中匹配 `users[].username`，保存数字 `id`，以后用 `GET /users/:id` 精确查询。用户名可以修改。列表和详情均不返回用户邮箱地址。

输出示例：

```json
{
  "users": [
    {
      "id": 1,
      "username": "alice",
      "password_set": true,
      "credits": 10.5,
      "credits_unlimited": false,
      "mfa": { "enabled": true },
      "passkey": [{ "id": "credential-id" }],
      "created_at": "2026-05-27T10:00:00Z",
      "updated_at": "2026-05-27T10:00:00Z",
      "deleted_at": null
    }
  ]
}
```

### GET `/users/:id`

按数字 ID 读取单个用户。

Path 参数：

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | integer | 是 | `user.id`；必须大于 `0`。 |

输出示例：

```json
{
  "user": {
    "id": 1,
    "username": "alice",
    "password_set": true,
    "credits": 10.5,
    "credits_unlimited": false,
    "period_limits_summary": {
      "enabled_windows": ["5h", "1d"],
      "zero_limit_windows": []
    },
    "mfa": { "enabled": true },
    "passkey": [{ "id": "credential-id" }],
    "created_at": "2026-05-27T10:00:00Z",
    "updated_at": "2026-05-27T10:00:00Z",
    "deleted_at": null
  }
}
```

用户记录包含 `period_limits_summary`：由记录本身推导的轻量概览（不查询用量）。`enabled_windows` 列出已配置限额的窗口（`5h`/`1d`/`7d`/`30d`），`zero_limit_windows` 列出限额为 `0`（立即阻断）的窗口。实时 used/remaining 请使用 `GET /users/:id/period-limits`。

### POST `/users`

创建用户。

输入示例：

```json
{
  "username": "alice",
  "password": "plaintext-password",
  "credits": 10.5,
  "mfa": { "enabled": true },
  "passkey": [{ "id": "credential-id" }]
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `username` | string | 是 | 用户名；也接受 `user_name`、`user-name`。 |
| `password` | string | 否 | 非空明文会以 bcrypt hash 存储。已有合法 bcrypt hash 会原样保留，便于迁移。响应不返回密码材料，只返回 `password_set`。 |
| `credits` | number | 否 | 用户点数余额；默认为 `0`。当客户端 API key 绑定到该用户且 credits `<= 0` 时，RESP `RPOP auth` 返回 `user_credits_insufficient`。对于计费工作流，优先使用 `/billing/balance-records/recharge` 和 `/billing/balance-records/deduct`，以便余额变更拥有分类账记录。 |
| `credits_unlimited` | boolean | 否 | 为 `true` 时，派发忽略总 `credits` 余额，计费扣费也不减少余额；周期限额仍生效。默认 `false`。 |
| `billing_multiplier` | number 或 null | 否 | 作用于该用户所有 API key 扣费的非负倍率（如 `0.8` 表示八折，`0` 表示免费）。`null` 表示清除，即按 `1` 计。非法值返回 `400`，code 为 `invalid_limit`。用户响应包含该值。 |
| `timezone` | string | 否 | 自然日/周/月使用的 IANA 时区；默认 `Asia/Shanghai`。 |
| `limit_5h_credits` | number/null | 否 | 5 小时 credits 限额。`null` 清除/关闭。`0` 立即不可用。 |
| `window_mode_5h` | string | 否 | `first_use`（默认；别名 `fixed`）或 `sliding`。 |
| `limit_1d_credits` | number/null | 否 | 1 天 credits 限额。 |
| `window_mode_1d` | string | 否 | `first_use`、`sliding`（别名 `rolling`）或 `calendar`（默认 `first_use`）。 |
| `limit_7d_credits` | number/null | 否 | 7 天 credits 限额。 |
| `window_mode_7d` | string | 否 | `first_use`、`sliding`（别名 `rolling`）或 `calendar`（默认 `first_use`）。 |
| `week_reset_day` | integer | 否 | 自然周起点，`1=周一` .. `7=周日`（默认 `1`）。 |
| `week_reset_hour` | integer | 否 | 自然周起点小时 `0-23`（默认 `0`）。 |
| `limit_30d_credits` | number/null | 否 | 30 天/自然月 credits 限额。 |
| `window_mode_30d` | string | 否 | `first_use`、`sliding`（别名 `rolling`）或 `calendar`（默认 `first_use`）。`calendar` 为自然月。 |
| `mfa` | any valid JSON | 否 | 存入 `user.mfa`。 |
| `passkey` | any valid JSON | 否 | 存入 `user.passkey`。 |

输出：与 `GET /users/:id` 相同。

语义校验失败，以及结构合法 JSON 中可定位的字段类型错误，会返回 HTTP `400` 并携带结构化的 `field_errors` 数组，客户端无需解析 message 字符串即可本地化并定位字段：

```json
{
  "error": "invalid body",
  "message": "window_mode_5h: window mode must be \"first_use\" or \"sliding\"",
  "field_errors": [{ "field": "window_mode_5h", "code": "invalid_window_mode" }]
}
```

| `field_errors[].code` | `field_errors[].field` | 含义 |
| --- | --- | --- |
| `required` | `username` | 用户名缺失或为空。 |
| `invalid_type` | `credits_unlimited` | 值不是 boolean 或 `null`。 |
| `invalid_timezone` | `timezone` | IANA 时区无效，或值的类型不是 string/`null`。 |
| `invalid_limit` | `limit_5h_credits`、`limit_1d_credits`、`limit_7d_credits`、`limit_30d_credits` | 限额为负数、不是有限数字，或不是 number/`null`。 |
| `invalid_window_mode` | `window_mode_5h`、`window_mode_1d`、`window_mode_7d`、`window_mode_30d` | 模式不受支持，或值不是 string/`null`（`5h` 拒绝 `calendar`）。 |
| `invalid_week_reset_day` | `week_reset_day` | 超出 `1`–`7`，或不是 integer/`null`。 |
| `invalid_week_reset_hour` | `week_reset_hour` | 超出 `0`–`23`，或不是 integer/`null`。 |

JSON 语法错误，或请求体无法解析到足以可靠定位具体字段时，仍返回 `400` 和 `error: "invalid body"`，但可能不包含 `field_errors`。

### PUT/PATCH `/users/:id`

更新用户。`PUT` 和 `PATCH` 当前都是局部更新语义：只修改请求体中出现的字段。

输入示例：

```json
{
  "username": "alice-updated",
  "password": "new-plaintext-password",
  "credits": 20,
  "mfa": { "enabled": false },
  "passkey": []
}
```

所有字段均可选；如果出现 `username`，则不能为空。`credits` 如果出现，会替换用户当前点数余额。对于计费工作流，优先使用 `/billing/balance-records/recharge` 和 `/billing/balance-records/deduct`，以便余额变更拥有分类账记录。
当用户需要无限总余额、但仍受独立周期限额约束时，将 `credits_unlimited` 设为 `true`。
请求中出现 `password` 且更新成功时，会递增用户 session version，使此前签发的所有 User API bearer token 失效。Management API 不会签发替换用户 session。

校验失败使用与 `POST /users` 相同的 `field_errors` 契约。

输出：与 `GET /users/:id` 相同。


### GET `/users/:id/period-limits`

返回用户周期限额配置与当前用量。

响应包含 `timezone`、`credits`、`credits_unlimited` 和 `windows[]`：

| 字段 | 说明 |
| --- | --- |
| `id` | `5h`、`1d`、`7d` 或 `30d`。 |
| `enabled` | 已配置限额时为 `true`（`limit != null`）。 |
| `limit` | 窗口 credits 上限；`null` 表示关闭。 |
| `used` | 当前窗口已消费 credits（`SUM(billing_charge.amount)`）。 |
| `remaining` | 启用时为 `max(limit - used, 0)`。 |
| `mode` | 规范值为 `first_use`、`sliding` 或 `calendar`（`calendar` 仅 `1d`/`7d`/`30d`）。别名 `fixed`→`first_use`，`rolling`→`sliding`。 |
| `window_start` / `window_end` / `reset_at` | 活跃窗口边界。 |
| `usage_epoch` | 软重置标记；只统计该时间之后的扣费。 |

`5h` 支持 `first_use`（默认，**首次成功计费扣费**开 5h 窗；兼容别名 `fixed`）或 `sliding`（滚动 5h）。`1d`/`7d`/`30d` 支持 `first_use`（默认，首次计费起算时长；兼容别名 `fixed`）、`sliding`（滚动时长）或 `calendar`（自然日/周/月）。派发探测不会打开 `first_use` 窗口。自然周期使用 `timezone`（默认 `Asia/Shanghai`）。自然周使用 `week_reset_day`（1=周一..7=周日）和 `week_reset_hour`。自然 `30d` 按自然月计算。

产品对齐（Claude Code / Codex）：
- 短窗 `5h` 默认 `first_use`：首次成功计费开启 5 小时会话窗，窗内是 credits 预算（不是“能连续工作 5 小时”）。
- 长窗 `7d`/`30d` 可独立叠加；两层同时生效（AND）。
- 需要自然日/周/月刷新时，对 `1d`/`7d`/`30d` 选 `calendar`。
- 需要“随时间滚动恢复”时选 `sliding`（别名 `rolling`）。

### POST `/users/:id/period-limits/reset`

软重置周期计数，不删除账单历史。

请求体：

```json
{ "windows": ["5h", "1d"], "mode": "counter" }
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `windows` | string[] | 否 | `5h`/`1d`/`7d`/`30d` 子集。空/省略表示全部。 |
| `mode` | string | 否 | `counter`（默认）：对选中窗口设置 `usage_epoch_* = now` 并清除对应 `period_window_start_*`。`window_only`：清除 `period_window_start_*`；对 `sliding`/`calendar` 窗口同时写 `usage_epoch_*`（否则无法真正清零 used）。 |

空请求体、省略 `windows`、`windows: []` 或 `windows: null` 都固定重置四个窗口，并按稳定顺序返回 `5h`、`1d`、`7d`、`30d`；即使某个窗口当前未启用或未激活，也会包含在目标集合中。

响应：

```json
{
  "status": "ok",
  "user_id": 1,
  "reset": { "mode": "counter", "windows": ["5h", "1d"], "at": "2026-07-09T12:00:00Z" },
  "limits": {
    "user_id": 1,
    "timezone": "Asia/Shanghai",
    "credits": 10.5,
    "credits_unlimited": false,
    "windows": [
      {
        "id": "5h",
        "enabled": true,
        "limit": 5,
        "used": 0,
        "remaining": 5,
        "mode": "first_use",
        "active": false,
        "window_start": null,
        "window_end": null,
        "reset_at": null,
        "usage_epoch": "2026-07-09T12:00:00Z"
      }
    ]
  }
}
```

`limits` 是重置后的完整状态（在同一事务内重建），结构与 `GET /users/:id/period-limits` 完全一致；客户端可直接用响应更新本地状态，无需额外读取。

校验失败和可定位的 JSON 类型错误返回 HTTP `400`，携带用户写入章节描述的 `field_errors` 契约，错误码为 `invalid_reset_mode`（字段 `mode`）与 `invalid_reset_windows`（字段 `windows`）。JSON 语法错误可能不包含 `field_errors`。

周期限额在派发时对用户名下所有 API key 生效（`user_credits_insufficient` 与 `user_period_limit_exceeded`）。当 `credits_unlimited=true` 时跳过总余额检查，但已启用的周期窗口仍会拦截。

执行模型为 **soft limit**：费用在请求完成后才记账，因此允许尾笔/并发 in-flight 请求把 used 顶过 limit；下一笔派发会被拦截。`first_use` 在首次 **billable charge** 开窗，不在 dispatch 探活时开窗。

### DELETE `/users/:id`

软删除用户，撤销相关 Key 和私有凭证并释放代理容量。

输入：无 body。

输出示例：

```json
{ "status": "ok" }
```

常见错误：

```json
{ "error": "not_found", "message": "record not found" }
{ "error": "invalid body", "message": "username is required" }
```

## 客户端 API Keys

API key 写入若显式引用已软删除的凭证范围或模型范围，会原子拒绝并返回 `400 invalid_access_group`；请刷新范围列表后重试。此规则同时适用于管理端和用户端 API key 写入。禁用但未删除的范围仍可绑定，并保留其限制。未知 ID 保持原有的拒绝放行行为。

### GET `/access/api-keys`

响应会包含表示完整可见 API key 集合的强 `ETag` header。执行“读取-修改-写回”全量替换的客户端，应在 `PUT /access/api-keys` 时通过 `If-Match` 回传该值。

返回 Home 接受的客户端 API keys。

输入：无。

输出示例：

```json
{
  "api-keys": ["client-key-1"],
  "items": [
    {
      "id": 1,
      "api_key_id": 1,
      "key_type": "public",
      "auth_id": null,
      "api-key": "client-key-1",
      "api_key": "client-key-1",
      "display_name": "生产环境 key",
      "user-id": 1,
      "user_id": 1,
      "channels": [1],
      "model_groups": [2]
    }
  ],
  "api_key_entries": [
    {
      "id": 1,
      "api_key_id": 1,
      "key_type": "public",
      "auth_id": null,
      "api-key": "client-key-1",
      "api_key": "client-key-1",
      "display_name": "生产环境 key",
      "user-id": 1,
      "user_id": 1,
      "channels": [1],
      "model_groups": [2]
    }
  ]
}
```

字段说明：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `api-keys` | array of string | 兼容旧客户端的原始 key 列表。 |
| `items` | array of `APIKeyEntry` | 结构化 API key records。 |
| `api_key_entries` | array of `APIKeyEntry` | `items` 的 alias。 |
| `APIKeyEntry.id` | integer | API key 的稳定数据库主键。 |
| `APIKeyEntry.api_key_id` | integer | `id` 的 alias。 |
| `APIKeyEntry.api-key` | string | 客户端 API key。 |
| `APIKeyEntry.api_key` | string | `api-key` 的 alias。 |
| `APIKeyEntry.display_name` | string or null | 可选、可编辑的展示名称；仅作为元数据，不影响鉴权或绑定。 |
| `APIKeyEntry.user-id` | integer or null | 绑定的 `user.id`；`null` 表示未绑定。 |
| `APIKeyEntry.user_id` | integer or null | `user-id` 的 alias。 |
| `APIKeyEntry.key_type` | string | 只读。`public`、`dedicated`、`private_pool` 的自动生成前缀分别为 `sk_public_`、`sk_private_`、`sk_pool_`。旧 Key 和自定义值按数据库绑定识别。 |
| `APIKeyEntry.auth_id` | string or null | 专属 Key 绑定的凭证 ID，只读。普通 Key 和私有池 Key 均为 `null`。 |
| `APIKeyEntry.channels` | array of integer | 绑定的渠道组 ID。空数组通常不额外限制。 |
| `APIKeyEntry.model_groups` | array of integer | 绑定的模型组 ID。空数组通常不额外限制。 |
| `APIKeyEntry.channels_removed`、`APIKeyEntry.model_groups_removed` | boolean | 仅专属 Key 和私有池 Key 返回。为 `true` 表示最后一个分组已删除，该 Key 暂停使用。管理员可通过 `PATCH /access/api-keys` 显式设置相应分组字段来恢复。 |

新建或更改密钥值时，使用其他类型的保留前缀会返回 `400 invalid_api_key_prefix`。改变前缀无法改变 Key 类型。

### POST `/access/api-keys`

原子创建一个客户端 API key，不替换现有列表。

```json
{
  "api_key": "client-key-1",
  "display_name": "生产环境 key",
  "user_id": 1,
  "channels": [1],
  "model_groups": [2]
}
```

密钥字段也接受 `api-key`、`key` 或 `value`；`user-id` 和 `model-groups` 作为别名。`display_name` 可选；首尾空白会被去除，空字符串或 `null` 表示不设置展示名称。展示名称最多包含 128 个 Unicode 字符且不能包含控制字符；无效名称返回 `400 invalid_display_name`。

新的密钥值会获得新的稳定标识。如果重新添加与历史软删除记录完全相同的密钥值，则恢复原记录并复用原标识。创建已存在的活跃密钥会返回 `409 api_key_exists`。

成功输出：

```json
{
  "api_key": {
    "id": 1,
    "api_key_id": 1,
    "key_type": "public",
    "auth_id": null,
    "api-key": "client-key-1",
    "api_key": "client-key-1",
    "display_name": "生产环境 key",
    "user-id": 1,
    "user_id": 1,
    "channels": [1],
    "model_groups": [2]
  }
}
```

### PUT `/access/api-keys`

整体替换客户端 API key 列表。

输入可以是原始字符串数组：

```json
["client-key-1", "client-key-2"]
```

或：

```json
{ "items": ["client-key-1", "client-key-2"] }
```

也接受结构化 entry。Wrapper key 可以是 `items`、`api-keys`、`api_keys` 或 `api_key_entries`：

```json
{
  "api_key_entries": [
    {
      "api_key": "client-key-1",
      "display_name": "生产环境 key",
      "user_id": 1,
      "channels": [1],
      "model_groups": [2]
    }
  ]
}
```

Entry 字段：

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `api_key` | string | 条件必填 | 客户端 API key；也接受 `api-key`、`key`、`value`。 |
| `display_name` | string or null | 否 | 可选展示名称，最多 128 个 Unicode 字符且不能包含控制字符。对未变化的 key 省略该字段会保留原名称；传空字符串或 `null` 会清空名称。 |
| `user_id` | integer or null | 否 | 绑定的 `user.id`；也接受 `user-id`。对未变化的 key 省略时保留原归属；传 `0` 或 `null` 清空绑定。 |
| `channels` | array of integer | 否 | Channel group IDs；对未变化的 key 省略时保留原 channel 绑定。 |
| `model_groups` | array of integer | 否 | Model group IDs；也接受 `model-groups`；对未变化的 key 省略时保留原 model group 绑定。 |

如果 `user_id` 引用不存在的用户，接口返回 `404 user_not_found`。

`PUT` 是普通 Key 的完整列表替换操作，采用 last-write-wins 语义；同一 key 重复出现时使用最后一条。对于此操作，`id` 和 `api_key_id` 仅用于响应，在结构化输入中会被忽略。未改变的密钥值保留原标识，遗漏的普通 Key 会软删除，遗漏的专属 Key 和私有池 Key 会保留，新值会获得新标识；如果新值恢复了完全相同的软删除记录，则复用原标识。对于已有 key 值（包括正在恢复的软删除记录），省略 `display_name`、`user_id`、`channels` 或 `model_groups` 会分别保留数据库中的值，因此原始字符串 entry 也保持兼容；数据库中不存在的新 key 对省略字段使用空默认值。

为兼容旧客户端，`If-Match` 为可选 header。提供该 header 时，Home 会在同一事务内将一个或多个强 ETag 与当前集合 ETag 原子核对；过期、弱、通配符或格式错误的 validator 返回 `412 api_keys_precondition_failed`，且不会修改任何 key。不提供 `If-Match` 时保留旧版无条件替换行为。显式空数组（`[]`，或任一支持的 wrapper 包含 `[]`）仅删除普通 Key。专属 Key 随凭证删除而撤销，私有池 Key 由用户单独撤销；`null`、null/空白/无效 entry、缺少 key 值、互相冲突的 key alias 或同时提供多个 wrapper alias 都会返回 `400`，且不修改集合。`POST`、`PUT`、`PATCH` 请求体上限为 1 MiB；超过限制返回 `413 request_body_too_large`。

成功输出：

```json
{ "status": "ok" }
```

### PATCH `/access/api-keys`

更新一个客户端 API key。优先使用稳定的 `id` / `api_key_id` 定位。旧的 `index`、`old/new` 和原始 key selector 继续作为兼容方式，后端会先将其解析到一条数据库记录，再执行定向更新。使用 `old/new` 时，如果旧值不存在，会原子创建 `new`。此接口还可以更新已有 API key 的 `display_name`、`user_id`、`channels` 和 `model_groups`。

按 ID 更新：

```json
{
  "id": 1,
  "value": {
    "api_key": "new-key",
    "display_name": "生产环境 key",
    "user_id": 1,
    "channels": [1],
    "model_groups": [2]
  }
}
```

仅更新绑定时，可以按 ID 定位而不重复发送密钥值：

```json
{ "api_key_id": 1, "channels": [1] }
```

仅更新展示名称不会轮换 key，也不会改变归属和分组绑定：

```json
{ "api_key_id": 1, "display_name": "主生产 key" }
```

传空字符串或 `null` 可以清空展示名称：

```json
{ "api_key_id": 1, "display_name": null }
```

按下标更新：

```json
{ "index": 0, "value": "new-key" }
```

按 old/new 更新：

```json
{ "old": "old-key", "new": "new-key" }
```

绑定更新：

```json
{
  "api_key": "client-key-1",
  "user_id": 1,
  "channels": [1],
  "model_groups": [2]
}
```

清空 user 绑定：

```json
{ "api_key": "client-key-1", "user_id": 0 }
```

字段说明：

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | integer | 条件必填 | 推荐使用的稳定 API key 标识；别名：`api_key_id`、`api-key-id`。 |
| `index` | integer | 条件必填 | 从 0 开始的下标。 |
| `value` | string or `APIKeyEntry` | 条件必填 | 和 `id` 或 `index` 配套的新值；支持结构化 entry。 |
| `old` | string | 条件必填 | 要查找的旧 key。 |
| `new` | string | 条件必填 | 新 key；旧值不存在时追加。 |
| `api_key` | string | 条件必填 | 旧版原始 key selector；和 `id` 同时提交时必须匹配该记录；也接受 `api-key`、`key`。 |
| `display_name` | string or null | 否 | 替换展示名称，最多 128 个 Unicode 字符且不能包含控制字符；首尾空白会被去除，空字符串或 `null` 会清空名称。 |
| `user_id` | integer or null | 否 | 绑定的 `user.id`；也接受 `user-id`；传 `0` 或 `null` 清空绑定。 |
| `channels` | array of integer | 否 | Channel group IDs。 |
| `model_groups` | array of integer | 否 | Model group IDs；也接受 `model-groups`。 |

成功输出：

```json
{
  "api_key": {
    "id": 1,
    "api_key_id": 1,
    "key_type": "public",
    "auth_id": null,
    "api-key": "client-key-1",
    "api_key": "client-key-1",
    "display_name": "主生产 key",
    "user-id": 1,
    "user_id": 1,
    "channels": [1],
    "model_groups": [2]
  }
}
```

### DELETE `/access/api-keys`

删除一个客户端 API key。优先使用稳定 ID；下标和值 selector 继续作为兼容方式。

Query 参数：

| Query | 类型 | 说明 |
| --- | --- | --- |
| `id` | integer | 推荐使用的稳定 API key 标识；别名：`api_key_id`、`api-key-id`。 |
| `index` | integer | 删除指定从 0 开始下标的 key。 |
| `value` | string | 删除 trim 后匹配的 key。 |
| `api_key` | string | `value` 的 alias。 |
| `api-key` | string | `value` 的 alias。 |
| `key` | string | `value` 的 alias。 |

输出示例：

```json
{ "status": "ok" }
```

未知 ID 返回 `404 api_key_not_found`。如果同时提交的 ID 和 key selector 指向不同记录，接口返回 `400 invalid_api_key_selector`。

## Billing

本节所有路径都相对于 Management API 基础 URL，例如 `/v8/management/billing/overview` 或 `/v8/management/proxy/proxy-pools`。这些不是 `/user` 路由，调用时需要管理密钥。

只有 `/billing/overview`、`/billing/charges` 和 `/billing/balance-records` 会将 `from` 和 `to` 解析为 `YYYY-MM-DD`、RFC3339 或 Unix 秒。三个路由统一使用半开区间 `[from,to)`：包含 `from`，不包含 `to`。可选的 `timezone` 参数是报表时区覆盖，并且必须是 IANA 时区名称。未提供时，路由使用 `/billing/settings.report_timezone`，该设置默认为 `UTC`。纯日期值使用实际报表时区中的日历日期，纯日期形式的 `to` 会规范化为下一个本地零点，因此即使跨越 DST，也会完整包含结束日期。显式时间戳是精确的排他上界，不会因报表时区被移动或扩展。`/billing/overview` 还使用实际报表时区生成 `range` 日历日期和 `daily_trend` 分桶，因此一个自然日不会在 UTC 午夜被拆成两天。报表时区只控制查询边界和报表分组，不会重新计算不可变 charge、修改价格快照或改变用户余额。分页参数 `limit` 和 `offset` 仅适用于 `/billing/charges` 和 `/billing/balance-records`；这些路由的 `limit` 默认值为 `50`，最大值为 `200`，负数 `offset` 会规范化为 `0`。`/billing/model-prices` 仅支持 `provider`、`model` 和 `enabled` 查询参数。`/proxy/proxy-pools` 当前不解析查询参数。

不支持的时区名称返回 `400 invalid_timezone`。`from` 晚于 `to` 时返回 `400 invalid_time_range`。

### GET `/billing/overview`

返回管理员计费摘要。

查询参数：

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `from` | string | 可选开始时间：`YYYY-MM-DD`、RFC3339 或 Unix 秒。 |
| `to` | string | 可选排他结束时间；纯日期通过使用下一个本地零点，完整包含 `timezone` 中的结束日期。 |
| `timezone` | string | 可选的 IANA 报表时区覆盖，用于纯日期边界、响应范围日期和每日趋势分桶；默认使用 `/billing/settings.report_timezone`。 |
| `user` | string | 可选用户名、用户文本或用户 ID 过滤；别名：`user_text`、`username`。 |
| `user_id` | integer | 可选精确用户 ID 过滤；别名：`uid`。 |
| `provider` | string | 可选 provider 过滤。 |
| `model` | string | 可选 model 过滤。 |

响应字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `range` | object | 实际使用的日历 `from`/`to`、精确 UTC `from_at`/`to_at_exclusive` 和 `timezone`；未传对应查询边界时，精确边界为 `null`。 |
| `total_charge_amount` | number | 总扣费金额。 |
| `total_recharge_amount` | number | 总充值金额。 |
| `total_deduct_amount` | number | 总手工扣减金额。 |
| `total_balance` | number | 当前用户总余额。 |
| `request_count` | integer | 扣费请求数量。 |
| `input_tokens` | integer | input token 总数。 |
| `output_tokens` | integer | output token 总数。 |
| `cache_tokens` | integer | cache token 总数。 |
| `active_user_count` | integer | 范围内有扣费记录的用户数量。 |
| `daily_trend[]` | array | 按 `range.timezone` 分组的每日扣费金额和请求数量。 |
| `top_users[]` | array | 用户排行，字段为 `id`、`label`、`amount`、`request_count`。 |
| `top_models[]` | array | 模型排行，字段为 `id`、`label`、`amount`、`request_count`。 |
| `top_providers[]` | array | Provider 排行，字段为 `id`、`label`、`amount`、`request_count`。 |

### GET `/billing/charges`

扣款查询的 `input_tokens` 与 `output_tokens` 使用读取时归一化的展示口径：关联 usage 的 Token Accounting 为 v2 且质量为 `complete` 时，输入包含未缓存输入、缓存读取与缓存写入，输出包含普通输出与推理 Token；尚未回填、非完整或缺失 usage 的记录保留扣款快照原值。此转换不改写数据库，不改变扣款金额、价格快照、余额或价格档位选择。 `/billing/overview` 的输入与输出合计按每条扣款使用相同规则求和；`cache_tokens` 保持不变。

管理员扣款响应还包含 `cache_read_tokens` 与 `cache_write_tokens`：仅当关联 usage 的 Token Accounting 为 v2 且质量为 `complete` 时返回规范的缓存读取/写入桶（包含零值），否则为 `null`。任一值为 `null` 时，客户端应回退展示合并的 `cache_tokens`，而不是自行假设拆分。

列出扣费记录，并返回管理员上下文。响应会暴露用户 ID、脱敏 API-key 元数据、价格快照、匹配的价格规则、request ID、endpoint，以及 `balance_before`/`balance_after`。计费扣费响应永不暴露原始 API key。

查询参数：

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `from` | string | 可选开始时间：`YYYY-MM-DD`、RFC3339 或 Unix 秒。 |
| `to` | string | 可选排他结束时间；纯日期通过使用下一个本地零点，完整包含 `timezone` 中的结束日期。 |
| `timezone` | string | 可选的 IANA 报表时区覆盖，用于纯日期边界；默认使用 `/billing/settings.report_timezone`。 |
| `user` | string | 可选用户名、用户文本或用户 ID 过滤；别名：`user_text`、`username`。 |
| `user_id` | integer | 可选精确用户 ID 过滤；别名：`uid`。 |
| `provider` | string | 可选 provider 过滤。 |
| `model` | string | 可选 model 过滤。 |
| `cost_diagnostic` | string | 可选零费用诊断过滤：`unpriced_model`、`zero_price`，或 `any` 表示所有被标记的 charge。 |
| `auth_index` | string | 可选的服务凭证精确过滤。 |
| `limit` | integer | 可选分页大小；默认 `50`，最大 `200`。 |
| `offset` | integer | 可选分页偏移；负数会规范化为 `0`。 |

旧扣款的诊断为空、`matched_price_rule` 为 `default:zero` 且金额为零时，管理列表返回 `cost_diagnostic: unpriced_model` 和 `cost_diagnostic_inferred: true`。筛选和总数包含这些记录，原始快照与账本保持不变。

响应结构：

```json
{
  "items": [
    {
      "id": "charge_xxx",
      "created_at": "2026-06-10T10:00:00Z",
      "user_id": 1,
      "api_key_label": "Alice key",
      "api_key_masked": "cpa_...abcd",
      "provider": "openai",
      "model": "gpt-4.1-mini",
      "original_model": "gpt-4.1-mini",
      "actual_model": "gpt-4.1-mini",
      "input_tokens": 1000,
      "output_tokens": 500,
      "cache_tokens": 0,
      "amount": 1.25,
      "balance_before": 20,
      "balance_after": 18.75,
      "request_id": "req_xxx",
      "endpoint": "/v1/chat/completions",
      "matched_price_rule": "openai:gpt-5.5:priority:272001",
      "price_snapshot": { "request_price": 0, "input_price_per_million": 2.5, "matched_service_tier": "priority", "min_input_tokens": 272001, "context_input_tokens": 300000, "price_model_source": "model", "requested_service_tier": "priority", "response_service_tier": "default", "service_tier_source": "request", "effective_service_tier": "priority", "response_tier_fallback": false },
      "cache_read_tokens": 0,
      "cache_write_tokens": 0
    }
  ],
  "total": 1,
  "limit": 50,
  "offset": 0
}
```

### GET `/billing/balance-records`

列出管理员充值和扣费分类账记录。

查询参数：

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `from` | string | 可选开始时间：`YYYY-MM-DD`、RFC3339 或 Unix 秒。 |
| `to` | string | 可选排他结束时间；纯日期通过使用下一个本地零点，完整包含 `timezone` 中的结束日期。 |
| `timezone` | string | 可选的 IANA 报表时区覆盖，用于纯日期边界；默认使用 `/billing/settings.report_timezone`。 |
| `user` | string | 可选用户名、用户文本或用户 ID 过滤；别名：`user_text`、`username`。 |
| `user_id` | integer | 可选精确用户 ID 过滤；别名：`uid`。 |
| `limit` | integer | 可选分页大小；默认 `50`，最大 `200`。 |
| `offset` | integer | 可选分页偏移；负数会规范化为 `0`。 |

响应结构：

```json
{
  "items": [
    {
      "id": "balance_xxx",
      "user_id": 1,
      "type": "recharge",
      "amount": 50,
      "balance_before": 0,
      "balance_after": 50,
      "operator": "admin",
      "note": "manual recharge",
      "created_at": "2026-06-10T10:00:00Z"
    }
  ],
  "total": 1,
  "limit": 50,
  "offset": 0
}
```

### POST `/billing/balance-records/recharge`

新增充值分类账记录，并更新用户 `credits`。

请求体：

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `user_id` | integer | 是 | 目标用户 ID。 |
| `amount` | number | 是 | 正数充值金额。 |
| `note` | string | 否 | 可选操作备注。 |

管理密钥操作当前的 `operator` 为 `admin`。

响应：

```json
{ "status": "ok", "balance_record": { "id": "balance_xxx", "type": "recharge" } }
```

### POST `/billing/balance-records/deduct`

新增扣减分类账记录，并更新用户 `credits`。

请求体：

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `user_id` | integer | 是 | 目标用户 ID。 |
| `amount` | number | 是 | 正数扣减金额。 |
| `note` | string | 是 | 扣减原因，必填。 |

管理密钥操作当前的 `operator` 为 `admin`。

响应：

```json
{ "status": "ok", "balance_record": { "id": "balance_xxx", "type": "deduct" } }
```

### GET `/billing/model-prices`

列出模型价格规则。

响应始终包含 `price_rule_schema_version: 2`，即使 `items` 为空。规则先匹配规范化后的精确 service tier，再回退到兼容通配符 `*`，然后选择不大于 usage 完整提示上下文（未缓存 input + cache-read + cache-write token）的最大 `min_input_tokens`。规则的 `provider` 可以为 `*` 以匹配所有 provider，`model` 可以以单个 `*` 结尾进行不区分大小写的前缀匹配（如 `gemini-3.5-*`，或 `*` 匹配所有模型）；`*` 出现在其他位置会返回 `400 invalid_body`。模型比较不区分大小写。查价按特异性从高到低逐级尝试实际执行的 `model` 和客户端请求的 `alias`：精确 provider + 精确模型、精确 provider + 最长匹配模式、`*` provider + 精确模型、`*` provider + 最长匹配模式。因此精确 alias 优先于模型通配。全部未命中时扣费使用 `default:zero`。`price_snapshot.price_match` 记录命中级别（`exact`、`model_pattern`、`any_provider`、`any_provider_model_pattern`）。未配价 dispatch 拦截同样接受精确与通配规则。

查询参数：

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `provider` | string | 可选 provider 过滤。 |
| `model` | string | 可选 model 过滤。 |
| `enabled` | boolean | 可选 enabled 过滤。 |

模型价格字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 模型价格记录 ID。 |
| `provider` | string | Provider 名称。 |
| `model` | string | Model 名称。 |
| `service_tier` | string | 规范化后的 service tier，或兼容通配符 `*`。 |
| `min_input_tokens` | integer | 上下文分段的包含式下界。 |
| `input_price_per_million` | number | Input-token 价格。 |
| `output_price_per_million` | number | Output-token 价格。 |
| `cache_read_price_per_million` | number | Cache-read token 价格。 |
| `cache_write_price_per_million` | number | Cache-write token 价格。 |
| `request_price` | number | 每请求价格。 |
| `cache_write_30m_price_per_million` | number 或 null | 30 分钟缓存写入单价；`null` 回退到 cache-write 单价（其为 0 时回退到 input 单价）。 |
| `cache_write_1h_price_per_million` | number 或 null | 1 小时缓存写入单价；`null` 回退到 30 分钟缓存写入单价。 |
| `cache_write_12h_price_per_million` | number 或 null | 12 小时缓存写入单价；`null` 回退到 1 小时缓存写入单价。 |
| `reasoning_price_per_million` | number 或 null | 思考输出 token 单价；`null` 按 output 单价计费。 |
| `image_input_price_per_million` | number 或 null | 图片输入 token 单价；`null` 回退到 input 单价。 |
| `image_output_price_per_million` | number 或 null | 图片输出 token 单价；`null` 回退到 output 单价。 |
| `audio_input_price_per_million` | number 或 null | 音频输入 token 单价；`null` 回退到 input 单价。 |
| `audio_output_price_per_million` | number 或 null | 音频输出 token 单价；`null` 回退到 output 单价。 |
| `web_search_price_per_call` | number 或 null | 每次联网搜索的美元价格；`null` 表示不收费。 |
| `image_price_per_image` | number 或 null | 每张生成图片的美元价格；`null` 表示不收费。 |
| `reasoning_effort_multipliers` | object 或 null | 规范化 reasoning effort 到 token 费用倍率的映射；usage 的 `reasoning_effort` 不在映射中时不乘倍率。 |
| `source` | string | 价格来源。 |
| `enabled` | boolean | 规则是否启用。 |
| `note` | string | 操作备注。 |
| `created_at` | string | 创建时间。 |
| `updated_at` | string | 最近更新时间。 |
| `revision` | integer | 用于导入并发冲突检测的单调递增规则版本。 |

可选维度单价作用于从 v2 规范桶中拆出的子桶，因此总 token 数不变：`cache_write_30m`/`cache_write_1h`/`cache_write_12h` 来自 cache-write 桶，`image_input`/`audio_input` 来自未缓存输入，`reasoning` 来自输出，`image_output`/`audio_output` 来自非思考输出。Home 从 usage 的 `tokens` 对象或顶层结构化字段读取可选计数 `cache_creation_30m_tokens`（别名 `cache_write_30m_tokens` 或 `cache_details.ephemeral_30m_input_tokens`）、`cache_creation_1h_tokens`（别名 `cache_write_1h_tokens` 或 `cache_details.ephemeral_1h_input_tokens`）、`cache_creation_12h_tokens`（别名 `cache_write_12h_tokens` 或 `cache_details.ephemeral_12h_input_tokens`）、`image_input_tokens`、`image_output_tokens`、`audio_input_tokens`、`audio_output_tokens`，并将每项截断到其父桶；当未显式上报分档计数且 `cache_details.ttl` 为 `30m`、`1h` 或 `12h` 时，缓存写入会归入对应 TTL 档位。CPA 未上报某计数时该子桶为空，按父桶单价计费。显式 `0` 表示该子桶免费；`null` 不会导致少收。

按次附加费使用 `web_search_requests`（回退 `tool_usage_details.web_search_calls`）与 `image_count`（回退 `tool_usage_details.image_generation_calls`）计数，读取自 usage 的 `tokens` 对象或 payload 顶层，在 `cost_breakdown` 中以 `count * 单价` 记为 `web_search_calls`、`images` 项，与 `request_price` 一样直接累加，不乘 `reasoning_effort_multipliers`。未配置单价时不收费。

#### 价格表达式

`pricing_expr`（string，可选）设置后会替代该规则的全部价格列，包括 `request_price` 和可选维度单价；空字符串表示清除。规则匹配（provider、model、service tier、`min_input_tokens`）不变；`reasoning_effort_multipliers` 和用户 `billing_multiplier` 仍作用于计算结果。

表达式的结果单位为“美元/百万 token”：每个 token 变量乘以 `$/1M` 系数，例如 `p * 3 + c * 15` 表示未缓存输入 $3/M、输出 $15/M。`usd(x)` 表示固定美元金额，例如 `req * usd(0.01)` 为每请求收费。

| 名称 | 含义 |
| --- | --- |
| `p` | 未缓存文本输入 token。 |
| `c` | 非思考文本输出 token。 |
| `r` | 思考输出 token。 |
| `cr` | 缓存读取 token。 |
| `cc`、`cc30m`、`cc1h`、`cc12h` | 5 分钟、30 分钟、1 小时、12 小时缓存写入 token。 |
| `img`、`imgo`（`img_o`）、`ai`、`ao`、`vi`、`vo`、`fi` | 图片输入、图片输出、音频输入、音频输出、视频输入、视频输出、文件/文档输入 token。 |
| `img_cr`、`acr`（`ai_cr`）、`ct`、`apred`、`rpred` | 图片缓存读取、音频缓存读取、文本缓存读取、采纳预测、拒绝预测 token。 |
| `len`、`total` | 完整提示上下文（未缓存 + 缓存读 + 缓存写）及总 token（输入 + 输出），用于条件判断。 |
| `req` | 成功请求为 `1`，失败请求为 `0`。 |
| `ws`、`wsq`、`wf`、`xs`、`ce`（`ci`）、`fs`、`ds`、`mcp`、`maps`、`src`、`st` | `tool_usage_details` 服务端工具计数：联网搜索调用/查询、网页抓取、X 搜索、代码执行、文件/集合搜索、文档搜索、MCP 调用、Google Maps 接地块数、引用源数、服务端工具总调用数。表达式未引用 `ws` 时，仍按规则 `web_search_price_per_call` 收费。 |
| `imgn`（`image_count`）、`pmedia`、`cmedia`、`paudio`、`asec`、`upcost` | 生成图片张数、提示/输出媒体数、提示音频数（`media_counts`）、音视频秒数（`media_counts.audio_seconds`）、上游上报美元成本（`cost_details`）。表达式未引用 `imgn`/`image_count` 时，仍按规则 `image_price_per_image` 收费。 |
| `tier`、`upstream_tier`、`speed`、`geo`、`cache_ttl`、`img_size`、`img_res`、`img_quality`、`img_ratio`、`img_tier`、`byok`、`response_model`、`effort`、`model`、`provider`、`endpoint` | 生效 service tier、上游返回 service tier、推理速度、推理地域、缓存 TTL/retention、图片尺寸/分辨率/质量/宽高比/归一化尺寸档位（`1k`/`2k`/`4k`）、BYOK 标记、上游实际响应模型、reasoning effort、实际模型、provider、endpoint 字符串；字符串 `==`/`!=` 不区分大小写。 |
| `hour(tz)`、`minute(tz)`、`weekday(tz)`、`month(tz)`、`day(tz)` | usage 时间在 IANA 时区字面量下的值（默认 `UTC`）；`weekday` 中周日为 `0`。 |
| `tier(name, expr)`、`fixed(x)`、`usd(x)`、`u(path)`、`s(path)`（`param(path)`）、`min(...)`、`max(...)`、`abs(x)`、`ceil(x)`、`floor(x)`、`round(x)`、`contains(s, sub)`（`has(s, sub)`） | 辅助函数。`tier(name, expr)` 会在 `cost_breakdown` 中记录 `matched_tier`；`fixed(x)` 按 `req * usd(x)` 计费；`u(path)` 与 `s(path)` 动态读取 usage JSON 数值与字符串字段；兼容可选 `v1:` 前缀。 |

支持 `+ - * /`、比较运算、`&& || !` 以及 `cond ? a : b`。示例：`len > 200000 ? p * 6 + c * 22.5 + cr * 0.6 : p * 3 + c * 15 + cr * 0.3`；峰谷示例：`(hour('Asia/Shanghai') >= 9 && hour('Asia/Shanghai') < 18 ? 1 : 0.5) * (p * 2 + c * 8)`。

文本缓存 `ct` 从缓存读取桶拆出，并限制在扣除图片/音频缓存读取后的剩余 token 数内，避免重复计费。表达式未引用的 token 桶会在求值前并入父桶，保证不漏计：`ct` 并入 `cr`，`cc12h` 并入 `cc1h`（或 `cc`），`cc1h` 并入 `cc`，`cc`、`cr`、`img`、`ai` 并入 `p`，`imgo`、`ao`、`r` 并入 `c`。如需某桶免费，需显式引用，例如 `cr * 0`。保存时会校验语法、变量与函数名、时区字面量，并用样例数据求值，结果必须为有限非负数，否则返回 `400 invalid_body`。扣费时若求值失败（如除零），Home 改用规则价格列计费并标记 `cost_diagnostic: pricing_expr_error`，错误写入 `cost_breakdown.expression_error`。成功的扣费会记录 `price_snapshot.pricing_expr`、`cost_breakdown.pricing_expr`、并桶后的 token 数（`expr:<name>` 项）以及结果（`expression` 项）。用户价格阶梯在使用表达式的档位上返回 `pricing_expr`。

### POST `/billing/model-prices`

创建模型价格规则。省略的价格字段默认为 `0`，`enabled` 默认为 `true`。

请求体字段：

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `provider` | string | 是 | Provider 名称。 |
| `model` | string | 是 | Model 名称。 |
| `service_tier` | string | 否 | 精确 tier 或 `*`，默认 `*`；`auto`、`default` 和 `standard` 都归一为本地 `standard` tier。 |
| `min_input_tokens` | integer | 否 | 非负、包含式上下文分段下界，默认 `0`。 |
| `input_price_per_million` | number | 否 | 非负 input-token 价格。 |
| `output_price_per_million` | number | 否 | 非负 output-token 价格。 |
| `cache_read_price_per_million` | number | 否 | 非负 cache-read token 价格。 |
| `cache_write_price_per_million` | number | 否 | 非负 cache-write token 价格。 |
| `request_price` | number | 否 | 非负每请求价格。 |
| `cache_write_30m_price_per_million` | number 或 null | 否 | 可选非负 30 分钟缓存写入单价；`PATCH` 时 `null` 表示清除。 |
| `cache_write_1h_price_per_million` | number 或 null | 否 | 可选非负 1 小时缓存写入单价；`PATCH` 时 `null` 表示清除。 |
| `cache_write_12h_price_per_million` | number 或 null | 否 | 可选非负 12 小时缓存写入单价；`PATCH` 时 `null` 表示清除。 |
| `reasoning_price_per_million` | number 或 null | 否 | 可选非负思考输出单价；`PATCH` 时 `null` 表示清除。 |
| `image_input_price_per_million` | number 或 null | 否 | 可选非负图片输入单价；`PATCH` 时 `null` 表示清除。 |
| `image_output_price_per_million` | number 或 null | 否 | 可选非负图片输出单价；`PATCH` 时 `null` 表示清除。 |
| `audio_input_price_per_million` | number 或 null | 否 | 可选非负音频输入单价；`PATCH` 时 `null` 表示清除。 |
| `audio_output_price_per_million` | number 或 null | 否 | 可选非负音频输出单价；`PATCH` 时 `null` 表示清除。 |
| `web_search_price_per_call` | number 或 null | 否 | 可选非负每次联网搜索美元价格；`PATCH` 时 `null` 表示清除。 |
| `image_price_per_image` | number 或 null | 否 | 可选非负每张图片美元价格；`PATCH` 时 `null` 表示清除。 |
| `reasoning_effort_multipliers` | object | 否 | 可选的 reasoning effort（不区分大小写，如 `xhigh`）到非负 token 费用倍率的映射，不作用于每请求价格；`PATCH` 时 `{}` 表示清除。 |
| `pricing_expr` | string | 否 | 可选价格表达式，替代价格列，详见“价格表达式”；`PATCH` 时 `""` 表示清除。 |
| `source` | string | 否 | 价格来源，例如 `manual`。 |
| `enabled` | boolean | 否 | 规则是否启用；默认 `true`。 |
| `note` | string | 否 | 操作备注。 |

响应：

```json
{ "status": "ok", "model_price": { "id": "price_xxx", "provider": "openai", "model": "gpt-4.1-mini" } }
```

### PATCH `/billing/model-prices/:id`

局部更新模型价格规则，并保留未指定字段。请求体接受与 `POST /billing/model-prices` 相同的字段。

响应：

```json
{ "status": "ok", "model_price": { "id": "price_xxx", "enabled": false } }
```

### DELETE `/billing/model-prices/:id`

软删除模型价格规则。

输入：无 body。

响应：

```json
{ "status": "ok" }
```

### GET `/billing/settings`

返回 DB-backed 计费策略。`model_source` 默认为 `request`，允许值为 `request` 或 `response`（`request` 优先按请求侧模型 ID 匹配价格，未命中时回退到 `response_model`；`response` 优先按上游 `response_model` 匹配价格，未命中时回退到请求侧模型）。`service_tier_source` 默认为 `request`，允许值为 `request` 或 `response`。`report_timezone` 必须是受支持的 IANA 时区，默认值为 `UTC`；当 Management Billing 请求未提供 `timezone` 覆盖时，它作为报表默认日历时区。修改该设置只影响后续报表的边界和分组，不会重新计算历史 charge、重写价格快照或改变余额。无论哪种 tier-source 模式，`auto`、`default` 和 `standard` 都按本地 Standard 价格 tier 匹配。

`allow_unpriced_models` 默认为 `true`，从未执行该限制的旧版本升级后也保持允许。通过 PATCH 设为 `false` 后，用户所属 API key 调度时会跳过未定价的路由（包括 ACP 插件）。每条候选路由须有匹配其 provider 和上游模型或请求别名的启用价格规则，不区分服务层级或上下文分段。查价时统一去除模型 ID 和别名的思考后缀。未定价路由不参与冷却时间和重试时机的计算。持久化计费配置损坏时返回错误，不回退到默认值。若所有候选均未定价，dispatch 返回 `model_not_found`（`model <id> has no configured price`）。价格全为 0 的规则也算已配置，因此显式免费的模型仍可调用。不属于用户的 API key 不受此限制。设为 `true` 后允许调用未配价模型，其扣费按 $0 记录并标记 `cost_diagnostic: unpriced_model`。管理员扣费响应还包含扣费时固化的字段：`billed_cache_read_tokens`、`billed_cache_write_tokens`、`billed_reasoning_tokens`（v2 完整核算下实际计价的 token 桶，旧版核算为 `null`），以及 `cost_breakdown`（`{ "request": number, "items": { "<bucket>": { "tokens", "price_per_million", "cost" } }, "total": number }`）。扣费金额、余额增减和余额在入库前统一量化到 8 位小数，因此 `cost_breakdown.total` 与 `amount` 一致。管理员扣费响应还包含 `base_amount`（规则倍率后、用户 `billing_multiplier` 前的标价金额）、`billing_multiplier` 和 `auth_index`（服务凭证）。`amount = round(base_amount * billing_multiplier, 8)`。按 `auth_index` 汇总 `base_amount` 可衡量每个凭证的产出价值，不受客户折扣影响；`amount` 为实际收入。`cost_breakdown` 同样记录 `base_total`、`billing_multiplier` 和实际生效的 `reasoning_effort_multiplier`。默认 `request` 来源优先使用 CPA 上报的 `effective_service_tier`（CPA 配置覆盖后实际发往上游的 tier），缺失时才回退到客户端的 `service_tier`，因此被 CPA 升级为 `priority` 的请求按 priority 计费，被降级的请求按较低 tier 计费；快照记录为 `outbound_service_tier`。失败请求仅在上游报告了已消耗 token 时计费（如 prompt 已处理后客户端取消的 `499` 流），此类扣费不含 `request_price` 与按次附加费，并在 `price_snapshot` 中记录 `failed_request: true` 与 `fail_status_code`；无 token 的失败请求不计费。`/images/generations` 或 `/images/edits` 请求在 CPA 未上报 `image_count` 时至少按 1 张图片收取 `image_price_per_image`。管理员扣费响应中的 `cost_diagnostic` 为空表示正常，`unpriced_model` 表示未命中任何价格规则，`zero_price` 表示命中规则但金额为 $0；同一值也写入 `price_snapshot.cost_diagnostic`。

```json
{ "model_source": "request", "service_tier_source": "request", "report_timezone": "UTC", "allow_unpriced_models": true }
```

### PATCH `/billing/settings`

局部更新计费设置。所有字段均为可选。在 `response` 模式下，如果 response tier 缺失，会回退到 request tier，并在扣费价格快照中记录该回退。非法 tier-source 值或不支持的时区名称返回 `400 invalid_body`。

```json
{ "model_source": "request", "service_tier_source": "response", "report_timezone": "Asia/Shanghai" }
```

OpenAI 规定未传 `service_tier` 时为 `auto`；`auto` 是 Home 的内部表示，不能作为字面量直接发给 Codex backend。参见 [OpenAI 定价页](https://developers.openai.com/api/docs/pricing) 和 [Responses Create 参考](https://developers.openai.com/api/reference/resources/responses/methods/create)。Home 保存请求 `service_tier` 和可选上游 `response_service_tier`，方便后续切换计费来源而无需重新灌入 usage。默认 `request` 来源按 `service_tier`（客户端请求 tier）计费。在 `response` 模式下优先使用 `response_service_tier`，上游未返回时回退请求 tier。`auto`、`default` 和 `standard` 都映射到本地 Standard 规则；使用 `flex` 或 `priority` 时请配置相应规则。

扣费 `price_snapshot` 审计数据包含 `requested_service_tier`、可选的 `response_service_tier`、`service_tier_source`、`effective_service_tier`、`response_tier_fallback`、`matched_service_tier`、`min_input_tokens`、`context_input_tokens` 和 `price_model_source`（`model` 或 `alias`，未命中规则时省略）。上下文分段使用 `context_input_tokens`，即包含 cache-read 和 cache-write 的完整提示上下文，因此缓存命中率高的 Anthropic usage 与等长未缓存请求会命中同一分段。在 OpenAI Responses 协议中，`input_tokens` 已包含 cache-read 和 cache-write token。Home 会先从普通 input 中扣除 cache-read token，再应用 cache-read 价格；当 `cache_write_price_per_million` 大于零时，也会先从普通 input 中扣除 cache-write token，再应用独立的 cache-write 价格；价格为零或未提供时，这些 cache-write token 仍按普通 input 计费。在 Anthropic Messages 协议中，`input_tokens`、`cache_read_input_tokens` 和 `cache_creation_input_tokens` 是相互独立的 bucket，因此 Home 会分别计费，不会从 input 中扣除任何 cache bucket。cache 字段兼容回填只更新 usage 计数；已有不可变 `billing_charge` 快照和余额不会自动重算，历史修正需要显式、可审计的余额调整。

### POST `/billing/model-prices/import/preview`

OpenRouter 时段定价表达式的每个分支均保留图片/音频、思考及缓存写入 TTL token 单价。可选 token 单价未设置时使用父桶单价，显式为零时保持免费；即使其他分支配置了同一细分维度，也不会漏计。

创建服务端的不可变模型价格导入预览，支持 `source` 为 `"models.dev"`、`"openrouter"`、`"litellm"` 或 `"auto"`。服务端拉取并固定来源快照，也可以直接解析请求中的 `catalog_json`。客户端可提供 `targets` 或设置 `auto_discover: true`。自动发现会合并已有用量与价格规则、Copilot 和 Devin 静态目录、按凭证解析出的计价 ID（含 Devin 插件路由和旧版注册路由），以及已发布的 ACP 路由。ACP 计价目标使用插件 ID 作为 provider，模型名使用完整注册 ID，首次调用前即可导入。客户端还可指定匹配策略、别名、行倍率及来源匹配覆盖。客户端可控的输入无效时返回 `422 invalid_import_preview`，目录拉取失败时返回 `502 models_dev_fetch_failed`，内部 preview 持久化失败时返回 `500 billing_import_preview_failed`。成功响应包含 `preview_id`、`preview_revision`、来源信息、`generated_at`、`expires_at`、明确的 `atomic: true`、行和精确汇总。

可选的 `policy.include_cache_prices` 默认为 `true`。设为 `false` 时，预览保留 `official` 原价，最终缓存读写单价为零，应用时清除 30m、1h、12h 分时覆盖。与手动规则相同，缓存写入单价为零时按普通输入计费。全零规则仍遵循 `include_zero_cost`。含计价表达式的行需复核（`cache_exclusion_with_expression`），排除缓存价格时不可导入。内联目录格式不匹配返回 `422 invalid_import_catalog`。

自动发现合并各来源后最多接受 10,000 个不同的目标。超出上限时，Home 会在拉取定价目录前返回 `422 import_target_limit_exceeded`，不创建预览。此时可显式提供 `targets` 分批导入。

当前 preview target 只描述通配符 base 规则（`service_tier: "*"`、`min_input_tokens: 0`）；其他 target scope 会被拒绝，不会被静默改写。已匹配行会包含官方价格、倍率后的最终价格、精确的 `write_rule`、带 `revision` 的完整可选 `existing_rule` 快照，以及机器可读的原因。models.dev 上下文分段会生成不同包含式下界的通配符行；`row_multipliers` 按返回的精确 row key 生效，包含 context-band 行。cache-read 和 cache-write 价格从固定的 catalog snapshot 导入。当 cost 对象包含 input 价格但省略 `cache_read` 或 `cache_write` 时，Home 分别按 `input * 0.1` 或 `input * 1.25` 派生缺失价格；显式值（包括零）保持不变。出现不支持的价格维度、格式错误或无效的价格/分段、重复分段，或 tier 缺少 base 已配置价格维度时，整个 target 都不可应用；服务端不会导入可能低估计费的子集。

`policy.overwrite_mode` 可为 `missing`、`sync` 或 `all`。`missing` 只创建缺失规则，`sync` 可更新已有 `source=sync` 规则，`all` 还可覆盖 manual/default 规则。`overwrite` 行在 apply 时必须确认。

### POST `/billing/model-prices/import/apply`

在一个数据库事务中应用 preview 的选中行。请求体包含 `preview_id`、`preview_revision`、非空且唯一的 `selected_keys`、`confirm_overwrite` 和 `idempotency_key`；相同 key 也可放在 `Idempotency-Key` 请求头中，两者同时存在时必须一致。

预览过期返回 `410`，预览版本不符返回 `412`，已有规则已变化（包括同一身份被并发创建）返回 `409`；无效选择、未确认覆盖或用不同请求复用幂等 key 返回 `422`。相同 key 的等价重放返回原始不可变 operation，且不会再次写入。成功时同步返回 `200`，包含 `operation_id`、`preview_id`、`status: "applied"`、`atomic: true`、`applied_at`、汇总和每个选中行的结果。每个成功行都包含非空 `resource_id`。过期 preview 最多保留 24 小时用于诊断，完成的 operation 最多保留 30 天；后续创建 preview 时会清理它们。

### GET `/billing/model-prices/import/operations/:id`

返回持久化的不可变 apply operation 结果。未知 operation ID 返回 `404`。当前 apply 为同步执行，因此终态是 `applied`，而不是 `pending` 或 `running`。

### GET `/billing/settings/diagnostics`

返回基于存储 usage 的 tier 证据：`supported`、`window_start`、`window_end`、`eligible_requests`、`response_tier_requests`、`fallback_requests` 和可选的 `last_response_tier_at`。eligible request 指近期带 request service tier 的记录；fallback request 指其中没有 response service tier 的记录。该接口只报告实际观测到的 payload 数据，不推断 response-tier 覆盖率。

### GET `/proxy/proxy-pools`

列出代理池记录。

唯一支持的范围为 `scope=global`。容量大于零的 SOCKS5 代理供公私凭证共同使用，每个凭证占一个名额。容量字段和批量操作详见[私有凭证与固定代理](#私有凭证与固定代理)。

响应：

```json
{
  "items": [
    {
      "id": "proxy_xxx",
      "name": "Primary proxy",
      "proxy_url": "http://127.0.0.1:18080",
      "enabled": true,
      "scope": "global",
      "priority": 10,
      "last_tested_at": "2026-06-10T10:00:00Z",
      "last_test_result": "passed",
      "note": "manual entry",
      "updated_at": "2026-06-10T10:00:00Z"
    }
  ]
}
```

### POST `/proxy/proxy-pools`

创建代理池记录。省略 `enabled` 时默认 `true`。`scope` 仅支持 `global`。

请求体字段：

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `name` | string | 是 | 展示名称。 |
| `proxy_url` | string | 是 | 需要存储和测试的代理 URL。 |
| `max_users` | integer | 否 | 合法的 SOCKS5、SOCKS5H 代理默认容纳 4 个凭证，HTTP 和 HTTPS 代理仅支持 0。PATCH 时省略该字段保留原上限。 |
| `enabled` | boolean | 否 | 记录是否启用；默认 `true`。 |
| `scope` | string | 否 | 仅支持 `global`。 |
| `priority` | integer | 否 | 可用代理负载相同时，优先选择数值较大的代理。 |
| `note` | string | 否 | 操作备注。 |

响应：

```json
{ "status": "ok", "proxy_pool": { "id": "proxy_xxx", "scope": "global", "enabled": true } }
```

### PATCH `/proxy/proxy-pools/:id`

局部更新代理池记录，并保留未指定字段。

请求体：`POST /proxy/proxy-pools` 字段的任意子集。

响应：

```json
{ "status": "ok", "proxy_pool": { "id": "proxy_xxx", "enabled": false } }
```

缺失记录返回：

```json
{ "error": "proxy_pool_not_found", "message": "record not found" }
```

### DELETE `/proxy/proxy-pools/:id`

删除无关联的代理。存在绑定或有效预占时返回 `409 proxy_in_use`。

输入：无 body。

响应：

```json
{ "status": "ok" }
```

缺失记录返回 `proxy_pool_not_found`。

### POST `/proxy/proxy-pools/:id/test`

测试已存储的代理池记录。当条目存在且测试完成时，接口返回 `200`，`result` 为 `"passed"` 或 `"failed"`，并更新该记录的 `last_tested_at` 和 `last_test_result`。

输入：无 body。

响应：

```json
{
  "status": "ok",
  "result": "passed",
  "message": "proxy test returned HTTP 204"
}
```

缺失记录返回：

```json
{ "error": "proxy_pool_not_found", "message": "record not found" }
```

## 上游 API Key 配置

上游 provider key 通过 v8 配置树管理，与 `/access/api-keys` 管理的客户端访问密钥不同。

| 配置路径 | 凭证 provider |
| --- | --- |
| `/config/api-keys/gemini` | `gemini` |
| `/config/api-keys/interactions` | `gemini-interactions`（Google 原生 Interactions） |
| `/config/api-keys/vertex` | `vertex`（API key） |
| `/config/api-keys/codex` | `codex` |
| `/config/api-keys/claude` | `claude` |
| `/config/api-keys/xai` | `xai` |
| `/config/api-keys/meta` | `meta` |
| `/config/api-keys/openai-compatibility` | `openai-compatible-<小写组名>`（例如 `openai-compatible-copilot`） |

所有路径支持 `GET`、`PUT`、`PATCH` 和 `DELETE`。`GET` 直接返回分组数组。`PUT` 和 `PATCH` 都替换该家族的整个数组，不追加元素，也不按下标修改单个 key。`DELETE` 移除家族并清空其 provider-key 记录；也可提交 `[]` 清空列表。删除单个 key 时，需提交保留其他 key 及其 `id` 的完整家族列表。成功响应为 `{"status":"ok","config-version":8}`。

JSON 读取会为每个 key 附加只读的 `auth_index`，值等于该 key 的凭证 `id`；无 key 的 `openai-compatibility` 分组则附加在分组上。它就是 `/requests/api-call` 接受的 `auth_index` 选择器，与 CPA 的 v8 配置读取一致。`GET /config.yaml` 不包含该字段；写入时会从分组和 key 上移除 `auth_index` 与 `auth-index`，因此读取结果可以原样写回。

### 原生 Provider 分组

`PUT /config/api-keys/codex` 请求体示例：

```json
[
  {
    "name": "team-a",
    "base-url": "https://api.example.com/v1",
    "priority": 10,
    "prefix": "team-a",
    "headers": { "X-Team": "a" },
    "request-retry": 3,
    "disable-cooling": true,
    "models": [
      {
        "name": "gpt-5",
        "alias": "reasoner",
        "display-name": "Team Reasoner",
        "max-context-length": 128000,
        "thinking": { "levels": ["none", "low", "high", "auto"] },
        "support-configuration-update": true
      }
    ],
    "keys": [
      { "api-key": "provider-key-a", "weight": 5, "disable-codex-cloaking": false },
      { "api-key": "provider-key-b", "weight": 2, "request-retry": 0, "disable-cooling": false, "headers": null }
    ]
  }
]
```

原生 provider 的分组接受 `name`、`base-url`、`keys` 及下列共享字段。`base-url` 必须放在分组上，放入 key 会被拒绝。`keys` 必须存在且是对象数组。provider 专属选项应放在各 key 上，不能放在分组上；字段是否支持仍以对应 provider 的凭证类型为准。

| 共享字段 | 类型 | 含义 |
| --- | --- | --- |
| `priority` | integer | 优先选择可用且优先级更高的凭证。 |
| `prefix` | string | 可选模型命名空间。 |
| `proxy-url` | string | 出站代理；`direct` 显式绕过已配置代理。 |
| `headers` | string 对象 | 完整上游请求头映射。 |
| `models` | array | provider 对应的模型定义和别名。 |
| `excluded-models` | string array | 模型排除模式。 |
| `disable-cooling` | boolean | 显式 `true` / `false` 覆盖 Home 全局冷却策略。 |
| `request-retry` | integer | 额外重试轮次；`0` 禁止额外轮次，负值回退到全局配置。 |
| `request-scoped-errors` | rule array | Gemini/Interactions、Claude、Codex、xAI、Meta 的凭证级错误规则；Vertex API key 不支持该字段。 |

key 上缺省或为 `null` 的共享字段继承分组值，再使用该字段的运行时默认行为。支持的字段中，显式 `false`、`0`、`""`、`[]`、`{}` 会覆盖继承值。对象和数组整体替换，key 的 headers 不与分组 headers 合并。Home 持久化的是有效凭证配置，因此读回时可能展开继承并为每个原生凭证生成单独分组；不要依赖分组名、顺序或原始 `null` 写法在保存后不变。

`api-key` 是上游秘密字段。`id` 是读取和导出返回的不可变凭证 UUID；`uuid` 仅作为输入兼容别名，规范化为 `id`。修改路由属性或秘密字段时保留 `id`，以延续凭证身份。原生 key 的配置 schema 不接受运行时 `disabled` 字段；`/credentials/status` 作用于 OAuth/文件凭证，OpenAI 兼容分组则支持自己的 `disabled` 开关。

### 权重和加权调度

将 `routing.strategy` 设为 `weighted-round-robin` 启用加权凭证选择；仍支持 `round-robin` 和 `fill-first`。权重在路由、优先级、可用性筛选之后作用于候选凭证，不覆盖模型限制、并发限制或冷却。

每个 key 可设置整数 `weight`，缺省为 `1`，最大 `1000000`；非正数仅在启用加权调度时排除该凭证。权重属于 key，不能放在分组上。配置 key 列表中的显式 `null`、字符串和小数均不合法。OAuth/文件凭证可在上传的 auth JSON 顶层携带数值 `weight`。

开启 `routing.session-affinity` 后，粘性命中（包括继承父会话绑定）的请求也会消耗权重额度，但不会为了均衡迁移已有绑定；新建或重新选择的会话优先分配给低于目标份额的凭证。不同优先级层、allowlist、重试排除和冷却子集按实际候选凭证集合隔离额度，回到原候选池时继续使用保留额度。粘性请求只与绑定凭证同优先级层的可用凭证记账，固定凭证（pinned）请求在固定凭证所属优先级层内按固定前的合格候选池记账，低优先级绑定不会改变高优先级凭证之间的比例。

结算后的额度限制在候选池总权重的 ±32 倍，因此请求比例是近似目标而非严格保证。粘性请求的完整额度增量无法放入上限时，保留绑定但不预留、不记账；新会话继续赚取额度和偿还欠额，避免超额粘性流量饿死小权重凭证。并发选择能看到未提交的预留；存在未结算预留时，已提交余额可暂时超出上限，抵消额度保留至整个池结算完毕，最后一个预留回滚也会触发裁剪。绑定提交及并发准入成功后确认预留，失败或重试时释放，不消耗已提交额度。

额度保存在各 Home 进程内，进程重启、选择器替换或有界候选池缓存淘汰后重置；权重变化会重置对应池额度并使该池的旧预留失效。数据库共享绑定不变。

### Provider 专属 Key 选项

| 字段 | Provider | 含义 |
| --- | --- | --- |
| `disable-codex-cloaking` | Codex | 可选布尔值，控制该 API Key 凭证的 Codex 身份请求头。 |
| `http-to-websockets` | Codex | 将 HTTP 请求转到上游 WebSocket，默认关闭。 |
| `websockets` | Codex、xAI | 启用 Responses WebSocket 传输。 |
| `alpha-search` | Codex | 允许 `/v1/alpha/search` 通过配置的上游 `/alpha/search` 执行。 |
| `cloak` | Claude | 包含 `mode`、`strict-mode`、`sensitive-words`、`sensitive-words-replace`、`sensitive-patterns-replace`、`cache-user-id` 的对象。 |
| `experimental-cch-signing` | Claude | 兼容保留；支持的直连上游已自动签名。 |
| `rebuild-mid-system-message` | Claude | 重建会话正文中间的 system 消息。 |
| `native-tool-search` | Claude | 信任自定义 base URL 支持 Anthropic 原生 tool search（`defer_loading` + `tool_reference`），用于 Codex `tool_search`；官方 `api.anthropic.com` 凭证自动启用。需要开启 `upstream.claude.tool-search`。 |
| `fingerprint-profile` | Claude | 可选指纹配置，如 `claude-code-cli`；空值由调用方控制。 |
| `request-scoped-errors` | Gemini/Interactions、Claude、Codex、xAI、Meta | 覆盖继承的请求级错误规则。 |

Gemini/Interactions 接受 API key 或非空分组 base URL。Vertex 将 `api-key` 作为 `x-goog-api-key` 发送。原生 xAI 要求 base URL，通常为 `https://api.x.ai/v1`；其用量以 `provider=xai` 出现在用量、聚合、计费和 `/observability/usage/api-keys` 中。

### OpenAI 兼容分组

`api-keys.openai-compatibility[]` 保留兼容 provider 的结构，用 `keys` 替代旧 `api-key-entries`。分组字段包括 `name`、`base-url`、`priority`、`disabled`、`prefix`、`models`、`headers`、`disable-cooling`、`request-retry`、`request-scoped-errors` 和 `support-prompt-cache-key`。每个 key 仅接受 `id` / 输入兼容 `uuid`、`api-key`、`proxy-url` 和 `weight`，不支持原生 provider 的 key 级共享字段覆盖。`keys` 为空数组时保留已有的无 key 回退凭证行为，其身份由分组 `id` 表示。

配置中仍使用原组名。路由、分发和模型计费目标使用带前缀的 provider 键；已有的 `openai-compatible-` 前缀不会重复添加。空名称或保留名 `openai-compatibility` 使用 `openai-compatibility`。共享数据库升级到版本 21 前，请先停止所有旧版 Home，避免旧节点写回裸键。迁移保留凭证 ID 和模型别名；请核对使用裸组名的价格规则，它们不会自动改绑到兼容组。

`PUT /config/api-keys/openai-compatibility` 请求体示例：

```json
[
  {
    "name": "example",
    "base-url": "https://api.example.com/v1",
    "support-prompt-cache-key": true,
    "keys": [{ "api-key": "provider-key", "weight": 3 }],
    "models": [
      {
        "name": "upstream-model",
        "alias": "my-model",
        "display-name": "My Model",
        "max-context-length": 32768,
        "input-modalities": ["text", "image"],
        "output-modalities": ["text"],
        "thinking": { "levels": ["low", "high"] },
        "use-max-completion-tokens": true
      }
    ]
  }
]
```

### 模型与错误规则字段

| 模型字段 | 范围 | 含义 |
| --- | --- | --- |
| `name`、`alias` | 所有家族 | 上游模型标识和客户端别名。 |
| `display-name`、`force-mapping` | 所有家族 | 目录显示名；可选将响应模型字段改为映射后的上游名称。 |
| `thinking` | 所有家族 | 显式 thinking 能力：`min`、`max`、`zero-allowed`、`dynamic-allowed`、`levels`、`modes`。配置树 JSON 同样使用 YAML 风格的连字符键；业务模型 JSON 则使用 `zero_allowed` / `dynamic_allowed`。 |
| `max-context-length` | 所有家族 | 正数表示配置的上下文上限，对外作为模型 `context_length` 返回。 |
| `is-compat` | Vertex 之外的家族 | 执行器兼容选项，用于保留空签名 thinking 块；不属于模型目录响应字段。 |
| `support-configuration-update` | Codex | 为该配置模型启用 Responses `configuration_update`，默认 `false`。 |
| `image` | OpenAI compatibility | 标记图像模型，目录类型为 `openai-image`。 |
| `input-modalities`、`output-modalities` | OpenAI compatibility | 模型目录公布的显式模态列表。 |
| `use-max-completion-tokens` | OpenAI compatibility | 使用上游 `max_completion_tokens` 参数。 |

`thinking.levels` 和 `thinking.modes` 分别去除首尾空白、转小写并去重。`levels` 中的 `none` 启用零预算支持，`auto` 启用动态预算支持。`modes` 声明 `ultra`、`persistent` 等客户端工作模式，不参与推理强度排序。Home 在模型列表和调度元数据中传递这些声明，由 CPA 处理客户端兼容性和请求校验。

显式 `thinking` 和正数上下文上限在凭证持久化后保留，并进入模型/调度元数据。OpenAI 兼容非图像模型在省略 thinking 时仍默认 `low`、`medium`、`high`；图像模型不自动获得该默认值。

请求级错误规则必须使用准确字段名 `match-regexr`：

```json
[
  { "status": 400, "match": ["invalid request"], "action": "stop" },
  { "status": 429, "match-regexr": ["rate.*limit"], "action": "continue-and-cooldown" }
]
```

支持的 action 为 `stop`、`stop-and-cooldown`、`continue` 和 `continue-and-cooldown`。API key 使用分组/key 的 `request-scoped-errors`，OAuth 使用 `/config/oauth/request-scoped-errors` 下按 provider 索引的映射。

## Auth Files 和 OAuth

### GET `/credentials`

列出 OAuth/file-backed credentials。

默认同时列出公共和私有凭证。可组合使用 `ownership`（`public` 或 `private`）、`user_id`、`proxy_id`、`provider`（不区分大小写）和 `status` 筛选。结果按 `name` 升序排列，同名项保持数据库行 ID 的顺序。

下载、启停、字段更新、删除和刷新均先应用相同的查询筛选条件，再定位凭证。

- `proxy_id` 按每条凭证的 `effective_proxy_id` 筛选，包括自带或继承的代理地址命中池内记录的公用凭证。同一用户的凭证分属多个代理时，只匹配所选代理上的凭证。批量删除默认只影响公用凭证，删除私有凭证时须显式指定 `ownership=private`。
- 单条操作建议使用列表返回的 `id`。显式指定的 ID 不在筛选范围内时返回 `404`，不会再按文件名查找。筛选后名称仍匹配多条记录时返回 `409 ambiguous_credential_name`，请改用 ID。
- 支持查询参数 `index` 的接口按当前筛选结果从 0 开始计数，请携带与列表相同的筛选条件。按序号命中私有凭证但未指定 `ownership=private` 时返回 `400 private_ownership_required`。列表可能发生变化时请使用 ID。
- 归属无效、重复传入同一查询参数、同一定位字段的别名取值冲突、序号格式错误或为负数、将序号与其他定位参数混用时返回 `400`。

输出示例：

```json
{
  "files": [
    {
      "id": "auth-db-id",
      "auth_index": "auth-db-id",
      "name": "auth-db-id.json",
      "file_name": "auth-db-id.json",
      "type": "codex",
      "provider": "codex",
      "label": "user@example.com",
      "status": "active",
      "status_message": "",
      "disabled": false,
      "unavailable": false,
      "runtime_only": false,
      "source": "db",
      "email": "user@example.com",
      "prefix": "team-a",
      "proxy_url": "socks5://127.0.0.1:1080",
      "priority": 10,
      "note": "operator note",
      "websockets": true,
      "disable-cooling": false,
      "request-retry": 2,
      "created_at": "2026-05-27T10:00:00Z",
      "updated_at": "2026-05-27T10:00:00Z",
      "modtime": "2026-05-27T10:00:00Z"
    }
  ]
}
```

列表项会投影可编辑元数据，Management 客户端无需下载凭证 JSON 即可展示并更新当前值：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `prefix` | string | 模型命名空间前缀；未设置时为空字符串。 |
| `ownership` | string | `public` 或 `private`。私有凭证还提供 `user_id`、`username` 和 `api_key_id`。 |
| `proxy_id` | string | 凭证绑定的代理 ID。未绑定的公用凭证省略。 |
| `effective_proxy_id` | string | 实际匹配的代理池 ID，包含自带或继承的配置。没有匹配时为空。 |
| `proxy_name` | string | 匹配的代理池记录名称。 |
| `proxy_url` | string | 公用凭证自带的代理地址，未设置时为空字符串。私有凭证和明确绑定代理的公用凭证省略。 |
| `priority` | integer | 凭证选择优先级；未设置时省略。 |
| `note` | string | 运维备注；为空时省略。 |
| `websockets` | boolean | 实际生效的运行时 WebSocket 标志。 |
| `http_to_websockets` | boolean | 配置过该选项时返回，表示是否允许 Codex 通过上游 WebSocket 发送 HTTP 请求。 |
| `disable-cooling` | boolean | 可选凭证级冷却覆盖。`true` 禁用冷却，`false` 显式启用；未设置时省略该字段并继承全局设置。 |
| `request-retry` | integer | 可选凭证级额外重试轮次覆盖。`0` 禁用额外轮次；未设置时省略该字段并继承全局设置。 |

v8 列表项仅在匹配到 Home 进程中已注册的可用额度插件时额外返回以下字段。通过商店安装的插件只有被 Home 加载后才参与匹配，例如设置 `plugins.configs.<pluginID>.load-in-home: true`。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `supports_quota` | boolean | 匹配到额度插件时为 `true`，否则省略。 |
| `quota_provider` | string | 凭证的 provider key。 |
| `quota_plugin_id` | string | 后端按插件宿主两轮匹配规则选出的插件 ID，可直接用于 `/plugins/:id/quota`。 |

匹配会归一化 provider key，排除熔断插件；插件可显式支持内置 provider。仅带有 `quota_probe` 或具有 Home 内置采集器的凭证不会因此声明支持插件额度。

### GET `/credentials/models?name=<name-or-id>`

返回指定 auth file 或 auth ID 对应的模型。

Query 参数：

| Query | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `name` | string | 是 | Auth filename、auth ID、display name 或 runtime index。 |

输出示例：

```json
{
  "models": [
    {
      "id": "gpt-5.5",
      "display_name": "GPT-5.5",
      "type": "codex",
      "owned_by": "openai"
    }
  ],
  "exclusion_models": [
    {"id": "gpt-5.5", "display_name": "GPT-5.5", "type": "codex", "owned_by": "openai"}
  ]
}
```

`models` 是凭据当前已注册的客户端可见模型 ID，已经应用排除规则、OAuth 别名和前缀。该列表用于查看实际路由模型，不应用于生成排除规则。

`exclusion_models` 是当前 Home 节点在上述转换之前保存的候选模型快照，包含已被排除的模型。条目结构与 `models` 相同，其中 `id` 是 `excluded_models` 实际匹配的 ID。即使所有候选模型都已被排除，该列表仍保留。没有候选快照时返回 `null`（例如凭据已禁用，或该 Provider 路径不应用凭据排除规则）；空数组表示已知的空候选列表。旧版 Home 不返回该字段。候选列表不可用时，客户端应保留手动规则编辑，不得使用 `models` 代替。

### GET `/credentials/model-states` 与 `/credentials/:credential_id/model-states`

读取**当前 Home 节点运行时**中的模型执行历史和有效阻断状态。这是只读快照，不进行凭证选取、不读取数据库完整凭证、不混合持久化状态，也不汇总其他 Home 节点。

| Query | 类型 | 说明 |
| --- | --- | --- |
| `credential_id` | string | 列表接口按精确 credential ID 过滤；单凭证接口使用路径 ID。不支持 filename 或 display name 查询。 |
| `provider` | string | 可选，按 provider 过滤（如 `xai`、`codex`），不区分大小写。 |
| `model` | string | 可选，不区分大小写。支持带前缀的可见 ID、API-key/OAuth alias、强制前缀下的裸 alias 和上游模型 ID。映射到同一上游模型的多个可见路由均可能匹配，筛选前缀和模型名的大小写不影响匹配结果。此诊断行为不改变 Dispatch 的前缀匹配规则。 |

列表接口**始终**返回 `{status, source, node, observed_at, total, credentials}`，携带 `credential_id` 时也不改变结构。不匹配的凭证及无匹配模型的凭证不会返回；无结果时为 `total: 0`、`credentials: []`。

路径接口返回 `{status, source, node, observed_at, credential}`。凭证不存在、路径 ID 为空或仅含空白、provider 不匹配时返回 `404 credential_not_found`；已提供的路径 ID 不会被 query ID 替换。model 无匹配时返回该凭证及 `models: []`。运行时 auth manager 不可用时，两个接口均返回 `503 runtime_unavailable`。

单凭证响应示例：

```json
{
  "status": "ok",
  "source": "runtime",
  "node": {"ip": "192.0.2.10", "port": 8317},
  "observed_at": "2026-10-09T08:05:00Z",
  "credential": {
    "credential_id": "auth-uuid-1",
    "provider": "xai",
    "prefix": "team",
    "state_version": 7,
    "status": "error",
    "disabled": false,
    "unavailable": false,
    "refresh_blocked": false,
    "models": [
      {
        "model": "team/fast",
        "upstream_model": "grok-4.7-build-fast",
        "state_key": "grok-4.7-build-fast",
        "registered": true,
        "status": "error",
        "status_message": "context canceled",
        "unavailable": true,
        "blocked": false,
        "block_reason": "none",
        "last_error": {
          "http_status": 499,
          "message": "context canceled",
          "retryable": false
        },
        "updated_at": "2026-10-09T08:01:16Z"
      }
    ]
  }
}
```

快照及凭证字段：

- `source` 固定为 `runtime`；`node` 标识当前查询的 Home IP/端口，`observed_at` 为阻断判断时间。
- `state_version` 是该运行时凭证最后接受的存储版本，并不是每次本地请求结果的递增版本；本地模型历史可能更新于此版本。
- `prefix`、`label`、`status_message`、凭证级 `last_error` 和凭证级 `next_retry_after` 有值时返回。
- `refresh_blocked` 标识凭证级刷新阻断。刷新阻断或禁用凭证可以在没有模型错误历史时阻断所有模型。

模型项字段：

| 字段 | 说明 |
| --- | --- |
| `model` | 已注册的客户端可见路由 ID，或未注册的历史状态键。 |
| `upstream_model` | 复用 Dispatch 的前缀与 alias 解析所得上游模型 ID。未注册的历史状态键不会再次做 alias 解析。 |
| `state_key` | 本次返回模型历史所使用的键。通常为上游 ID；旧路由状态阻断调度或上游历史不存在时，可以是旧路由键。凭证级刷新阻断或禁用不会隐藏已有模型历史。 |
| `registered` | 当前凭证是否注册了该路由。`registered: false` 的历史状态不代表路由可被调度。 |
| `display_name` | 可选，已注册模型的显示名。 |
| `status`、`status_message`、`unavailable`、`last_error`、`quota`、`updated_at` | `state_key` 的执行历史，不等于当前有效可用性。 |
| `blocked`、`block_reason` | 应用当前全局及凭证级 `disable-cooling` 策略后的凭证/模型状态阻断。原因为 `none`、`cooldown`（额度）、`disabled` 或 `other`（包括刷新与非额度错误）。 |
| `next_retry_after`、`remaining_cooldown` | 被阻断模型的未来有效重试时间和剩余时间，剩余时间向上取整到秒。未阻断或不存在未来截止时间时省略。 |

因此，499 记录没有重试截止时间时，可以同时表现为 `status: error`、`unavailable: true`、`blocked: false`。禁用冷却也会保留历史错误，但移除对应的有效阻断。旧 alias 状态阻断路由时，返回它的错误详情及对应有效重试时间，避免字段来自不同状态。

模型可选字段无值时省略，不序列化为 `null`；只有额度已超限或记录的恢复时间非零时返回 `quota`。模型与凭证均按 ID 排序。

**范围限制：** `blocked: false` 不保证请求一定会选中该凭证。此快照不检查调度分片缓存、完整凭证复查、API-key/渠道权限、权重、重试排除、并发准入或上游模型健康情况。排查节点差异时，应分别查询每个 Home 节点。

### GET `/credentials/download`

按 `GET /credentials` 的筛选条件和排序下载单条凭证的 JSON 文件。

Query 参数：

| Query | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `name` | string | 条件必填 | Filename 或 display name。 |
| `file` | string | 条件必填 | Filename alias。 |
| `filename` | string | 条件必填 | Filename alias。 |
| `id` | string | 条件必填 | DB auth ID。 |
| `uuid` | string | 条件必填 | `id` 的 alias。 |
| `auth_index` | string | 条件必填 | Auth ID 或 runtime index。 |
| `index` | integer | 条件必填 | 目标在筛选后列表中的序号，从 0 开始。 |

输出：`application/json; charset=utf-8` 附件。

### POST `/credentials`

上传一个或多个 credential JSON payload。

Multipart 输入：

| Form field | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| 任意 file field | file | 是 | 一个或多个 `.json` credential 文件。 |

Raw JSON 输入：请求体是 credential JSON payload；`name` 不是必填，Home 会推导或分配 UUID-backed 文件名。

新上传的 OAuth 凭证如包含 `weight`，必须使用 JSON 整数。小数、数字字符串或超出 CPA SDK 上限的值会返回 `400`，该凭证不会写入数据库。读取已保存的旧凭证时仍兼容可解析的整数字符串。

OAuth 凭证可通过 `model_aliases`（兼容旧名称 `model-aliases`）设置模型别名，值为对象数组或 `null`。例如，`[{"name":"upstream","alias":"public","force-mapping":true}]` 会将对 `public` 的请求派发到 `upstream`。`fork`、`force-mapping` 和 `openapi` 使用 JSON 布尔值。数组格式无效或任一条目无法解码时，Home 返回 `400`，不保存该凭证。

输出示例：

```json
{ "status": "ok" }
```

```json
{ "status": "ok", "uploaded": 2, "files": ["a.json", "b.json"] }
```

Raw JSON 输出：

```json
{ "status": "ok", "name": "uuid.json" }
```

### DELETE `/credentials`

删除 OAuth 或文件凭证。支持与 `GET /credentials` 相同的筛选条件。单条删除建议使用列表返回的 `id`。同时提供 ID 和文件名时，只按 ID 查找。

Query 参数：

| Query | 类型 | 说明 |
| --- | --- | --- |
| `name` | string | Filename 或 display name。 |
| `file` | string | Filename alias。 |
| `filename` | string | Filename alias。 |
| `id` | string | DB auth ID。 |
| `uuid` | string | `id` 的 alias。 |
| `auth_index` | string | Auth ID 或 runtime index。 |
| `index` | integer | 使用相同筛选条件和排序时，目标在当前列表中的序号，从 0 开始。按序号删除私有凭证须指定 `ownership=private`。 |
| `all` | `true`、`1` 或 `*` | 默认只删除匹配的公共凭证。显式指定 `ownership=private` 时只删除匹配的私有凭证。 |

例如，`DELETE /v8/management/credentials?all=true&ownership=private&user_id=7` 只删除用户 7 的私有凭证，并撤销这些凭证绑定的专属 Key。

将 `all` 与单条定位参数混用时返回 `400`。名称匹配多条凭证时返回 `409 ambiguous_credential_name`。没有匹配项时，单条删除返回 `404`，批量删除返回 `200` 且 `deleted` 为 0。

输出示例：

```json
{ "status": "ok" }
```

`all` 输出：

```json
{ "status": "ok", "deleted": 2 }
```

### PATCH `/credentials/status`

启用或禁用 OAuth/file-backed auth。

输入示例：

```json
{
  "name": "codex-user.json",
  "disabled": true
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `name` | string | 是 | Filename、DB auth ID、runtime auth index 或 display name。 |
| `disabled` | boolean | 是 | `true` 禁用，`false` 启用。 |

请求体必须包含 `name`。文件名重复时，将凭证 ID 传入 `name`。请求体中独立的 `id`、`uuid`、`auth_index` 和 `index` 字段会被忽略。查询参数支持 `GET /credentials` 的筛选条件。

输出示例：

```json
{ "status": "ok", "disabled": true }
```

### PATCH `/credentials/fields`

更新可编辑 auth metadata。

输入示例：

```json
{
  "name": "codex-user.json",
  "id": "auth-db-id",
  "uuid": "auth-db-id",
  "auth_index": "auth-db-id",
  "prefix": "team-a",
  "proxy_url": "http://127.0.0.1:7890",
  "proxy-url": "http://127.0.0.1:7890",
  "headers": { "X-Test": "1" },
  "priority": 10,
  "note": "operator note",
  "websockets": true,
  "disabled": false
}
```

Selector 字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `name`, `file`, `filename` | string | Filename 或 display name。 |
| `id`, `uuid`, `auth_index` | string | DB auth ID selector。 |
| query `index` | integer | 目标在筛选后列表中的序号，从 0 开始。为兼容旧客户端，JSON 请求体中的 `index` 仍表示凭证 ID。 |

查询参数支持 `GET /credentials` 的筛选条件，仅修改并发上限时也会生效。查询参数和请求体应指向同一条凭证。

可编辑字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `prefix` | string | 模型命名空间前缀；空值清空。 |
| `proxy_url` | string | 仅未绑定的公用凭证可以编辑。空值清除自带代理并继承全局设置。指定代理池出口请使用 `PUT /credentials/:credential_id/proxy`。 |
| `proxy-url` | string | `proxy_url` 的 alias。 |
| `headers` | object string to string | 额外上游 headers。空字符串会删除单个 header。 |
| `priority` | integer or numeric string | 凭证选择优先级。 |
| `weight` | 整数或 `null` | 上限由 CPA SDK 定义，当前为 1,000,000。非正数使该凭证退出加权轮询，`null` 恢复默认权重 1。非法权重返回 `400`，同一请求中的其他字段和并发策略也不会写入。 |
| `plan_type`、`id_token` | 字符串或 `null` | Codex 优先使用显式套餐。清空 `plan_type` 后会从 `id_token` 解析套餐。修改任一字段都会重建用于模型调度的套餐属性。 |
| `http_to_websockets`、`http-to-websockets` | 布尔值 | Codex 可将下游 HTTP 请求通过上游 WebSocket 发送。 |
| `note` | string | 操作备注；空值清空。 |
| `websockets` | boolean or string bool | 支持的 auth 的 runtime websocket flag。 |
| `disabled` | boolean or string bool | 更新 auth disabled state 和 status。 |
| `disable-cooling` | boolean 或 `null` | 凭证级 cooling 覆盖。`true` 禁用冷却，`false` 启用冷却，`null` 清除覆盖并继承全局设置。该 hyphenated response 字段可直接用于此 PATCH 接口。 |
| `request-retry` | integer 或 `null` | 凭证级额外重试轮次覆盖。`0` 禁用额外轮次；`null` 或负值继承全局设置。接受 `request-retry` 和 `request_retry`；两者同时提供时以 `request_retry` 优先。 |
| `auth_kind` | string 或 `null` | 文件凭证显式认证类型（`apikey` / `api_key` / `api-key`、`oauth` / `oauth2`，或 `null` 清空）。更新或删除 `auth_kind` 时会同步更新运行时 `auth_kind` 属性；对 Codex 凭证而言，`use_siwc: true` 始终优先识别为 `oauth`。 |
| `excluded_models`, `excluded-models` | string array 或 `null` | 凭证级模型排除规则。非空时对该凭证优先于全局 OAuth 排除规则（覆盖而非合并）。`[]` 或 `null` 清除凭证级规则，使该凭证继承当前的全局 OAuth 排除规则。两种名称同时提供时以 `excluded_models` 优先。非法类型、包含非字符串元素的数组及该字段下的 nested path 返回 `400`，不会应用任何修改。 |
| `model_aliases`, `model-aliases` | 对象数组或 `null` | 替换凭证的模型别名并立即更新派发规则。`[]` 或 `null` 清除该字段的覆盖，`models` 中的别名、插件默认别名和全局规则仍可生效。两种名称同时提供时以 `model_aliases` 优先。条目无法解码或使用嵌套路径时返回 `400`，整次修改均不生效。 |
| 其他任意 nested path | any valid JSON | 可以设置任意 metadata path，例如 `token.access_token`。 |

输出示例：

```json
{ "status": "ok" }
```

### POST `/credentials/refresh`

通过 Home 刷新协调器和数据库所有权规则，手动刷新 OAuth/文件凭证。

| JSON 字段 / 查询参数 | 类型 | 含义 |
| --- | --- | --- |
| `name` | string | OAuth 凭证查找使用的文件名、名称或标识。 |
| `auth_index`、`id`、`uuid` | string | 凭证 ID。 |
| query `index` | integer | 目标在筛选后列表中的序号，从 0 开始。 |
| `all` | boolean | 刷新筛选范围内已启用的 OAuth 或文件凭证。查询参数形式为 `all=true`。 |
| `ownership`、`user_id`、`proxy_id`、`provider`、`status` | 同列表 | 单条和批量刷新都支持这些筛选条件。请求体与查询参数的筛选条件冲突时返回 `400`。 |

通过查询参数指定目标时可以省略 JSON 请求体。请求体中的定位参数优先于同名查询参数。未指定 `all` 时须指定单条凭证。

为兼容旧客户端，任一位置的 `all=true` 都优先于 `name` 和 `auth_index`。将 `all=true` 与 `id`、`uuid` 或查询参数 `index` 混用时返回 `400`。未传筛选条件时，批量刷新同时覆盖公共和私有凭证。只刷新公共池可使用 `POST /v8/management/credentials/refresh?all=true&ownership=public`。

显式分类为 `apikey`（含 `api_key` / `api-key` 别名，启用 `use_siwc: true` 的 Codex 凭证除外）的文件凭证在 `all=true` 批量刷新时会被跳过，在单凭证刷新时会直接拒绝且不触发上游 OAuth 换票。Copilot 仅官方支持标准 OAuth 设备流换票。

单凭证成功返回 `{"ok":true,"auth":{...}}`，`auth` 使用 `/credentials` 的条目结构。私有凭证包含归属和代理绑定字段，省略 `proxy_url`。批量刷新成功时，响应逐条列出实际尝试刷新的结果。

```json
{
  "ok": true,
  "results": [
    { "id": "credential-uuid-a", "success": true },
    { "id": "credential-uuid-b", "success": false, "error": "refresh failed" }
  ]
}
```

批量请求即使部分刷新失败也返回 `200`，应检查 `results[].success`。输入错误返回 `400`，单凭证不存在返回 `404`，单凭证刷新失败返回 `500 refresh_failed`，协调器不可用返回 `503`。

Codex 在发送轮换请求前，先在共享数据库中占用该刷新凭证。确认尚未发送的失败可以重试。结果不确定时返回 `refresh_outcome_unknown`，可通过已完成的回执恢复，或替换凭证后再刷新。

并发 Codex 刷新的等待方会独立响应自身取消或超时，不会取消共享刷新或其他调用者。发起方保留刷新结果，包括已返回的令牌轮换结果。

Home 在 `codex_refresh_journal` 中保存 Codex 轮换占用和完成回执，数据库备份应包含该表。另一节点可以从回执取回已完成的轮换。滚动升级期间，将 Codex 刷新任务交给已升级节点，旧版刷新 worker 会忽略回执。

### GET `/oauth/auth-url`

创建 provider 登录 URL 或设备授权会话。必填查询参数 `provider` 对内置 provider 去除首尾空白且忽略大小写。

| Provider | 流程 |
| --- | --- |
| `claude` | Anthropic OAuth；启动参数使用 `claude`，不使用旧 `anthropic-auth-url` 的拼写。 |
| `codex` | Codex OAuth。 |
| `google-ultra` | Google AI Ultra 授权码流程，使用 PKCE。需配置 `oauth.providers.google-ultra` 下的 `client-id`、`client-secret` 和 `client-version`。配置缺失或无效时返回 `400`，不发布默认模型。成功时 `expires_in` 表示授权会话的有效秒数。 |
| `antigravity` | Antigravity OAuth。 |
| `kimi` | 默认 Kimi 域名的设备授权流程。 |
| `kimi-ai` | `kimi.ai` 的设备授权流程，凭证保留 `kimi-ai` provider/domain。 |
| `xai` | xAI OAuth。 |
| `devin` | Devin PKCE OAuth。 |
| `meta` | Meta 设备授权流程。 |
| `copilot` | GitHub Copilot 设备授权流程。 |
| 插件 `oauth_provider` | 由 Home 已加载并注册的插件处理登录。 |

Google AI Ultra 的客户端密钥、刷新令牌和 DPoP 私钥由 Home 保管。执行节点需要支持仅凭客户端版本和访问令牌执行请求的 CPA 版本。

通用响应：

```json
{
  "status": "ok",
  "url": "https://provider.example/oauth/authorize?...",
  "state": "oauth-state"
}
```

Home 在后台完成设备授权。Kimi 和 Kimi AI 用户直接打开返回的 `url`。Home 优先使用 `verification_uri_complete`，缺少该字段时使用 `verification_uri`，即使上游没有单独返回 `user_code` 也可继续。Meta 用户按页面提示输入返回的 `user_code`。GitHub Copilot 用户打开 `url` 并输入返回的 `user_code`。通过 `/oauth/status?state=...` 轮询完成状态，也可调用 `DELETE /oauth/session?state=...` 取消会话。

插件需在 `/plugins` 中满足 `supports_oauth: true`、`effective_enabled: true` 且 `oauth_provider` 非空。插件 provider key 由小写字母、数字、连字符组成；v8 插件收到的回调路由为 `/v8/management/oauth/callback`。缺少 provider 返回 `400 {"error":"provider is required"}`，未知或不可用 provider 返回 `404 {"error":"provider_not_found"}`。

### DELETE `/oauth/session`

必填查询参数 `state`。取消数据库中待完成的登录会话，阻止后续回调或轮询保存该会话的凭证，包括在其他 Home 节点上完成的操作。不会删除已完成登录或已有凭证。

```json
{ "status": "ok", "cancelled": true }
```

没有修改待完成会话时返回 `200` 和 `cancelled:false`，包括未知、已完成或已取消的 state。缺失或不合法的 state 返回 `400`。轮询已取消会话得到 `Authentication cancelled`，提交其回调得到 `409 oauth flow is not pending`。

### GET `/oauth/status`

返回当前 OAuth session 状态。

Query 参数：

| Query | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `state` | string | 否 | OAuth state token。 |

输出示例：

```json
{ "status": "ok" }
{ "status": "wait" }
{ "status": "error", "error": "Authentication failed" }
{ "status": "error", "error": "unknown or expired state" }
```

未知或已过期的 state token 会返回错误，不再被视为已完成。已完成 session 会作为短期 tombstone 保留，使最后一次轮询能够返回 `{ "status": "ok" }`；tombstone 过期后，同一 state 会按未知状态处理。

对于插件 OAuth session，该接口会轮询 Home 已加载的插件。插件返回 success 后，Home 会把插件返回的 auth data 转成 DB-backed auth records，注册该 auth 的模型，完成 OAuth session，然后返回 `{ "status": "ok" }`。

未传 `state` 时返回 `200 {"status":"ok"}`，不能据此确认登录成功。已取消的会话返回 `200 {"status":"error","error":"Authentication cancelled"}`；state 格式不合法时返回 `400`。

### GET/POST `/oauth/callback`

此 v8 接口不要求管理密钥，通过数据库中待完成的 OAuth state 校验，仍受 Management API 可用性检查约束。

`GET` 接受查询参数，`POST` 接受 JSON：

```json
{
  "provider": "codex",
  "redirect_url": "http://localhost/callback?code=CODE&state=STATE",
  "code": "CODE",
  "state": "STATE",
  "error": ""
}
```

| 字段 | 是否必填 | 说明 |
| --- | --- | --- |
| `state` | 是 | 待完成的 OAuth state；POST 可从 `redirect_url` 提取。 |
| `code` | 条件必填 | 未提供错误时的授权码。 |
| `error` | 条件必填 | 未提供 code 时的 provider 错误；GET 还接受 `error_description` 作为回退。 |
| `provider` | 否 | 默认取 state 对应会话的 provider。内置回调兼容 `anthropic`/`claude`、`codex`/`openai`、`antigravity`/`anti-gravity`、`xai`/`x-ai`/`x.ai`/`grok`、`devin`/`cognition`、`google-ultra`/`google_ultra`/`google-ai-ultra`。插件会话使用其 `oauth_provider`。 |
| `redirect_url` | 否，仅 POST | 完整回调 URL，用于补全缺失的 state、code 或 error。 |

Kimi、Kimi AI、Meta 和 Copilot 使用设备授权，不通过此回调完成。provider 与 state 不匹配会被拒绝。成功返回 `200 {"status":"ok"}` 仅表示接受回调，不代表 token 交换完成。内置 provider 在后台交换 code；插件回调保存元数据，后续 `/oauth/status` 轮询插件并持久化成功的凭证。

| 状态码 | error |
| --- | --- |
| `400` | `invalid body`、`invalid redirect_url`、`state is required`、`invalid state`、`code or error is required`、`unsupported provider`、`provider does not match state` |
| `404` | `unknown or expired state` |
| `409` | `oauth flow is not pending` |
| `500` | `oauth_session_failed` |

### POST `/oauth/import?provider=vertex`

必须传查询参数 `provider=vertex`。缺少 provider 返回 `400`；不支持的 provider 返回 `404 provider_not_found`。

上传 Vertex service account JSON 并创建 Vertex OAuth/file-backed credential。

输入：

| Form field or query | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| form `file` | file | 是 | Vertex service account JSON。 |
| form/query `location` | string | 否 | Vertex location；默认 `global`。 |

输出示例：

```json
{
  "status": "ok",
  "auth-file": "11111111-2222-4333-8444-555555555555.json",
  "project_id": "project-id",
  "email": "service-account@example.iam.gserviceaccount.com",
  "location": "global"
}
```

Home 会把生成的 credential 作为 DB-backed OAuth auth records 存储，并在 `auth-file` 中返回生成的 `<uuid>.json` 名称。

## 凭证额度和冷却操作

### GET `/routing/antigravity/tos-pause`

Home 读取调度器使用的 Antigravity 共享暂停截止时间。截止时间晚于观测时间时，整个池处于暂停状态。窗口已关闭、截止时间缺失或已过期时，返回 `"paused": false, "resume_at": null`。`observed_at` 为服务端观测时间，`resume_at` 为预计恢复时间，两者均使用 UTC（RFC 3339）。运行时不可用或截止时间读取失败时返回 `503 antigravity_tos_pause_unavailable`。响应使用 `Cache-Control: no-store`。

```json
{ "paused": true, "resume_at": "2026-11-20T04:30:00Z", "observed_at": "2026-11-20T04:25:00Z" }
```

### POST `/routing/cooldown/reset`

清除所选凭证在 Home 中的调度冷却，包括模型冷却。不会重置上游账号额度，也不会删除持久化额度快照。仅清理某个模型时，使用已有的 `DELETE /credentials/:credential_id/cooldown`。

```json
{ "auth_index": "credential-uuid" }
```

成功响应：

```json
{ "status": "ok", "auth_index": "credential-uuid", "models": ["model-a"] }
```

`auth_index` 必填，直接用于 Home 权威凭证查找，应使用凭证 ID。输入错误返回 `400`，凭证不存在返回 `404 cooldown_reset_failed`，core manager 不可用返回 `503`；其他清理失败使用 `cooldown_reset_failed`。

### GET `/credentials/quota/providers`

列出 Home 插件宿主注册的额度 provider 以及可用的内置采集器，先按 `provider`、再按 `plugin_id` 排序。

```json
{
  "providers": [
    { "plugin_id": "", "provider": "codex", "supported_providers": ["codex"], "supports_reset": false },
    { "plugin_id": "example-plugin", "provider": "example", "display_name": "Example", "supported_providers": ["example"], "supports_reset": true }
  ]
}
```

`display_name` 和 `supported_providers` 可省略。仅在 Home 配置了采集触发器时列出内置条目；当前内置 provider key 为 `claude`、`antigravity`、`codex`、`devin`、`kimi`、`xai`、`meta`。插件是否支持重置由 `supports_reset` 表示。

### POST `/credentials/quota/fetch`

请求体：

```json
{ "auth_index": "credential-uuid-or-runtime-index", "plugin_id": "", "provider": "" }
```

`auth_index` 必填，还接受 `authIndex`、`AuthIndex` 别名，优先级依次降低。支持凭证 ID 或运行时 index。可选 `provider` 默认取凭证 provider，`plugin_id` 指定首先尝试的插件。

Home 先调用匹配插件。插件接管请求时，成功以 `200` 直接返回规范化额度对象。插件未接管且凭证实际 provider 有内置采集器时，Home 排队执行采集并返回 `202`：

```json
{ "accepted": 1, "running": true, "credential_id": "credential-uuid" }
```

`accepted` 可以为 `0`；`running` 精确表示 `accepted > 0`，不是全局采集器运行状态。异步采集后通过 `/quota/credentials/:credential_id` 读取持久化快照。即使显式指定插件，该插件未接管时仍可回退到内置采集器。

插件同步响应示例：

```json
{
  "subscription": { "plan": "pro", "tierName": "Pro", "tierId": "pro" },
  "summary": [{ "key": "balance", "label": "Balance", "value": 12.5, "format": "currency", "currency": "USD" }],
  "serverTimeOffsetMs": 250,
  "groups": [
    {
      "displayName": "Requests",
      "buckets": [{ "window": "daily", "remainingFraction": 0.75, "resetTime": "2026-09-30T00:00:00Z", "description": "Daily allowance" }]
    }
  ]
}
```

插件额度所有顶层字段都可省略。`subscription` 包含 `plan`、`tierName`、`tierId`；summary metric 包含 `key`、`label`、数值 `value`，可选 `unit`、`format`（`number` 或 `currency`）、`currency`。group 可包含 `displayName` 和 `buckets`；bucket 始终输出数值 `remainingFraction`，可包含 `window`、`resetTime`、`description`。插件额度对象与 Home 数据库快照响应结构不同。

| 状态码 | 含义 |
| --- | --- |
| `400` | JSON 错误或缺少 auth index。 |
| `404` | `auth not found`。 |
| `501` | `no quota provider available for credential`。 |
| `502` | 插件接管请求，但额度获取失败。 |
| `500` | 凭证查询或异步采集触发失败。 |

### POST `/credentials/quota/reset`

使用与 fetch 相同的 JSON 选择器。该操作要求插件实现额度重置，不回退到内置采集器。上游重置成功后，Home 同时清除该凭证的调度冷却。

```json
{ "status": "ok", "auth_index": "runtime-auth-index", "message": "Reset completed" }
```

`message` 可省略。输入错误返回 `400`；凭证不存在或指定插件没有额度 provider 返回 `404`；插件宿主不可用或没有匹配的额度 provider 返回 `501`；插件失败、拒绝或 provider 未接管重置返回 `502`。若上游已成功重置、但 Home 无法清除调度冷却，则返回 `500`，重试前应重新读取状态。

### GET/POST/DELETE `/plugins/:id/quota`

通过路径选择插件，不回退到 Home 内置采集器。

| 方法 | 凭证选择器 | 结果 |
| --- | --- | --- |
| `GET` | 查询参数 `auth_index` 或 `authIndex` | 主动获取上游插件额度，以 `200` 返回规范化对象，不是缓存读取。 |
| `POST` | JSON `auth_index`、`authIndex` 或 `AuthIndex` | 与 GET 相同的获取行为。 |
| `DELETE` | 查询参数 `auth_index`/`authIndex`，或查询缺省时的 JSON 选择器别名 | 重置插件额度并清除 Home 调度冷却，返回 `status`、`auth_index` 和可选 `message`。 |

由路径 `:id` 决定插件，JSON `plugin_id` 和 `provider` 不覆盖它。缺少 auth index 返回 `400`；凭证或插件额度 provider 不存在、请求未接管返回 `404`；插件失败或拒绝重置返回 `502`；数据库或本地冷却重置失败返回 `500`。

### DELETE `/plugins/:id`

`POST /plugins/store/:id/uninstall` 的别名，使用 Home 数据库驱动的卸载 handler。删除固定版本插件配置，并创建相同的集群删除任务；返回 Plugin Store 章节说明的 `status:"uninstalled"`、task 和 restart 字段。它不是配置树 DELETE，不使用配置写入响应结构。

## API Call Proxy

### POST `/requests/api-call`

选用 Antigravity Unified OAuth 凭证时，Home 仅为可信 Cloud Code `v1internal` 目标自动添加 `X-Aicode-Account-Track`。显式设置的值优先；重定向至非可信目标时移除自动添加的请求头。

从 Home server 发起任意 HTTP 请求。该 route 本身受 Management API 认证保护。

输入示例：

```json
{
  "auth_index": "auth-index",
  "authIndex": "auth-index",
  "AuthIndex": "auth-index",
  "method": "GET",
  "url": "https://api.example.com/v1/ping",
  "header": {
    "Authorization": "Bearer $TOKEN$",
    "Content-Type": "application/json",
    "Host": "api.example.com"
  },
  "data": "{}"
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `auth_index`, `authIndex`, `AuthIndex` | string | 否 | 来自 `GET /credentials` 或 provider-key routes 的 credential index，用于选择代理和替换 `$TOKEN$`。 |
| `method` | string | 是 | HTTP method；会转成大写。 |
| `url` | string | 是 | 带 scheme 和 host 的绝对 URL。 |
| `header` | object string to string | 否 | 请求头；包含 `$TOKEN$` 的 header value 会替换为选中 auth token。`Host` 会设置 request host override。 |
| `data` | string | 否 | 原始请求体字符串。`$TOKEN$` 会替换为所选凭证的 token，并安全转义 JSON 字符串值。 |

替换 `$TOKEN$` 的请求仅跟随同源重定向（相同 scheme、host 与有效端口）；不安全重定向返回 HTTP `502`，不会继续转发凭证。

Token 替换更严格：只要任意 header 或请求体包含 `$TOKEN$`，`auth_index` 就必须解析到 DB auth 或 runtime auth，否则返回：

```json
{ "error": "auth not found" }
```

代理优先级：

1. 选中 credential 的 proxy。
2. 全局 `requests.proxy-url`。
3. 禁用环境代理的直连 transport。

输出示例：

```json
{
  "status_code": 200,
  "header": {
    "Content-Type": ["application/json"]
  },
  "body": "{\"ok\":true}"
}
```

## 用量和日志

### GET `/observability/usage/api-keys`

返回内存中的 API-key usage，按 provider 和 `<base_url>|<api_key>` 分组。即使文件凭证和插件凭证声明了 API Key，也不会在这里返回。

输入：无。

输出示例：

```json
{
  "gemini": {
    "https://generativelanguage.googleapis.com|AIza...": {
      "success": 10,
      "failed": 1,
      "recent_requests": [
        { "time": "10:00-10:10", "success": 8, "failed": 0 }
      ]
    }
  }
}
```

### DELETE `/credentials/:credential_id/cooldown`

清除 Home 管理的单个凭证的执行配额冷却。省略模型时，清除该凭证所有模型的配额冷却。指定 `?model=<model>` 时，Home 使用与请求调度相同的规则解析完整模型名。对于 Copilot 和 Devin，若已发布完整别名 `public(high)`，则优先匹配该别名，其次才考虑基础路由 `public`。Home 从解析得到的上游模型名中移除请求选项后缀，再按大小写不敏感的方式查找状态。重置范围包括账户级冷却下的模型配额层，以及该上游模型对应的历史兼容键。

CPA 反馈可以限制单个模型或整把凭证。指定模型时只清除该模型自身的配额冷却，省略模型时会清除账户配额和所有模型的配额冷却。两种操作都会保留独立的非配额冷却，包括被账户级 429 覆盖的模型 403。账户级冷却变更不会推进模型自身的执行时间戳。重置会拦截旧配额报告，不会丢弃独立故障：迟到的模型 403 或账号停用反馈，只要比同一作用域的上一次结果更新，仍会生效。冷却前已发出的请求即使稍后成功，也不会解除仍在生效的账号冷却。后续 `state_only` 补报只更新凭证状态，不写入用量表、不增加请求次数、不触发计费或用量插件投递，也不会重复扣减复用选择的调度权重。缺少 canonical model 的 CPA 执行结果不会进入 cooldown 状态机。

有效策略优先采用凭证/provider 的显式 `disable-cooling`，没有覆盖时才继承全局值：`true` 会让受覆盖的请求错误及 429 结果保持可调度，并在 auth reload 时清除已有且受覆盖的请求错误和 quota cooldown；`false` 会显式启用冷却。启用冷却时，配额型 429 采用 CPA 上报的重试延迟，包括超过 60 天的供应商重置窗口。没有供应商提示时，使用 CPA 的指数退避。对于普通 API Key 的模型级错误，Home 遵循独立 CPA 的规则：启用冷却时，401 暂停该模型 30 分钟，`model_not_supported` 默认暂停 12 小时；禁用冷却时，两者都不会触发冷却。

该操作是幂等的，只清除 quota-exceeded/HTTP 429 产生的 cooldown 状态，包括 quota 标记、retry deadline 和 backoff level。它不会启用人工 disabled 的凭证，不会清除模型级 401/403/404/5xx 状态，不会改变 refresh 调度、修改 provider quota snapshot，也不会消费 provider reset credit。

示例：

```http
DELETE /credentials/credential-db-id/cooldown
DELETE /credentials/credential-db-id/cooldown?model=gpt-5
```

指定 model 的响应示例：

```json
{
  "status": "ok",
  "credential_id": "credential-db-id",
  "scope": "model",
  "model": "gpt-5",
  "cleared": true,
  "cleared_models": ["gpt-5"]
}
```

全模型请求的 `scope` 为 `all`，且不返回 `model`。凭证存在但目标范围当前没有 quota cooldown 时，`cleared` 为 `false`。未知凭证返回 HTTP `404` 和 `error: "credential_not_found"`；显式提供空 `model` 返回 HTTP `400` 和 `error: "model_required"`；原子状态后端不可用时返回 HTTP `503` 和 `error: "cooldown_reset_unavailable"`。

### Credential in-flight observation

`GET /credentials/in-flight` 只返回从最新完整 CPA snapshot 派生的有界请求详情。它支持可选的精确匹配 `credential_id`、`model` 过滤，以及 `limit` 和 `offset`。`limit` 默认 100，范围为 1 到 1000；`offset` 默认 0。每项包含 `request_id`、`credential_id`、规范化上游 `model`、`request_kind` 和 `started_at`。`request_id` 只是展示和关联字段，不保证每行唯一；即使 request ID 重复，客户端也必须保留后端返回的不同记录。带有策略的凭证还会包含权威 `limiter` 状态。接口绝不暴露 CPA 身份、token 或请求 payload。每个响应还会返回 `total`、可空的 `next_offset`、可空的 `snapshot_cursor`、可空的 `snapshot_cursor_read_at` 和可空的 `snapshot_expires_at`。当 `offset + 本页返回条数 < total` 时，`next_offset` 必须等于该和值；否则 `next_offset` 为 `null`。

当 `capabilities.credential_in_flight_snapshot_cursor=true` 时，客户端可以进行稳定的多页读取。第一页发送 `stable_snapshot=true`；如果仍有下一页，Home 会把过滤后的 observation 和已联结 limiter state 作为短期不可变数据库视图保存，并返回不透明的 `snapshot_cursor`、RFC 3339 格式的 `snapshot_cursor_read_at` 与 `snapshot_expires_at`。读取时间和过期时间来自同一个数据库时钟，因此客户端可以推导相对剩余有效期，而无需把数据库时间直接与浏览器或 Home 进程时钟比较。cursor 有效期为 2 分钟，共享同一数据库的任意 Home 实例都可读取。后续每一页必须携带与第一页完全相同的 `credential_id`、`model` 以及该 `snapshot_cursor`；`offset` 应使用上一页的 `next_offset`，`limit` 可以调整。客户端还必须保证所有页面的 `total` 和 `snapshot_expires_at` 与第一页一致；每次成功读取页面时都会重新返回 `snapshot_cursor_read_at`。若第一页没有下一页，则三个 cursor 字段都为 `null`。即使底层已摄取更新的 CPA snapshot，cursor 中的 items 和 limiter 值仍保持不变。freshness 诊断不会被冻结：截止时间继续基于原始 CPA snapshot 在 Home 数据库中的摄取时间，创建 cursor 不会重新获得一段 freshness。超过该截止时间后，任一稳定分页响应都会返回 `stale=true`、`coverage_complete=false`。

无效、已过期、schema 不兼容或过滤条件不匹配的 cursor 返回 HTTP `409` 和 `error: "in_flight_snapshot_cursor_expired"`；客户端必须丢弃已经累积的全部页面并从 offset 0 重新开始。第一页 cursor 持久化失败返回 HTTP `500` 和 `error: "in_flight_snapshot_cursor_store_failed"`。Home 会将每个 cursor 关系化保存为 header、request item、observed credential、limiter state 和 limiter model 行，并按有界批次写入；后续请求只读取指定 item 页及该页 credential 对应的 projection，因此不再受单个 JSON payload 大小限制。存储压力或其他数据库写入失败仍返回 `in_flight_snapshot_cursor_store_failed`，客户端可退回一次有界的非稳定请求。已保存关系行缺失或不一致时返回 HTTP `500` 和 `error: "in_flight_snapshot_cursor_load_failed"`。创建新 cursor 时，会按有界的 relation row 预算顺带清理过期 cursor relation；读取过期 cursor 不执行清理，较大的过期视图可能需要后续多次创建 cursor 才能完成移除。所有 cursor 表都属于临时的 migration-only 数据：运行时会自动迁移，但数据库 snapshot 导入和导出均不包含它们。

`GET /credentials/in-flight/summary` 返回最终一致的观测总数。对于带有并发策略的凭证，它还会联结权威的 `max_in_flight`、已准入计数、剩余容量、饱和状态和 `limiter` 对象。`in_flight` 仍然来自 snapshot；`observed` 将 accounted/unaccounted snapshot 总数与权威 limiter 状态分开。没有策略的凭证保持兼容的 `null`/`false` limiter 字段。

两个响应都包含 `observed_at`、`stale`、`coverage_complete`、`aggregates_complete`、`protocol_coverage_complete`、`minimum_processed_barrier_revision` 和 `details_truncated`。minimum barrier 是具有可见 snapshot 的精确 active membership lifetime 中已处理 barrier 的最小值。freshness 由 Home 数据库摄取时间计算，而不是 CPA 的墙上时钟。只有完整 multipart revision 对外可见。详情截断不会使 aggregate 不完整；canceling membership、active lifetime 不匹配、存在不完整/更新的 attempt 或非 v1 active protocol 会使诊断不完整。

`GET /credentials` 按稳定的 DB credential UUID（`id`/`auth_index`）联结 observation 和权威 limiter 状态。它始终公开兼容 in-flight 字段：`in_flight`、`max_in_flight`、`max_in_flight_by_model`、`remaining`、`total_saturated`、`saturated_model_count` 和 `admitted_in_flight`，以及 `observed` 和 `limiter`。没有匹配 observation 的 credential 的 `in_flight` 和 `observed` 为 `null`；有策略时仍会返回权威 limiter 计数。observation 和 limiter 是独立的 optional join：任一读取失败时只将对应 projection 设为 `null`，auth files 仍会成功返回。

`GET /credentials/concurrency-policies` 列出存储的策略。`GET` 和 `PATCH /credentials/:credential_id/concurrency-policy` 读取或替换具备 presence-aware 语义的 `max_in_flight` 和 `max_in_flight_by_model` 字段。`PATCH` 可选接收策略 `version`；版本过期返回 HTTP `409`。`GET /credentials/concurrency` 只消费策略和已准入计数；它绝不读取 observation，始终返回 `observed: null` 和 `fully_enforced: "unknown"`。

在 `/credentials/in-flight`、`/credentials/in-flight/summary` 或 `/credentials` 将 observation 联结到策略时，`fully_enforced` 仅用于诊断：observation 缺失、stale、canceling、不完整、非 v1 protocol 或 barrier 落后时为 `"unknown"`；覆盖和 barrier 检查均已知且 credential 存在 unaccounted observed work 时为 `"false"`；检查均已知且 unaccounted work 为零时为 `"true"`。只有精确 active-lifetime observation 的 minimum processed barrier 不低于 policy barrier，才视为已确认策略 barrier。optional limiter 读取失败时，in-flight summary 和 details 仍会返回 observation，且 `limiter: null`。

`PATCH /credentials/fields` 可接收相同 limiter 字段及可选 `version`。auth metadata 与策略在同一个数据库 transaction 中写入，二者要么同时成功，要么同时回滚。limiter 字段不会写入 auth JSON。

### Credential concurrency policy 和 limiter 路由

启用 policy 前：

- 每个 SQLite 数据库只能有一个 active Home；多个 active Home 必须使用 PostgreSQL，即使所有 limit 均已关闭。
- 每个 Home 和 CPA 节点必须使用独立的 mTLS certificate 和 private key；不得在节点间共享身份，也不得为替换节点复用身份。
- 升级全部 Home 和 CPA 期间保持所有 limit 关闭。确认旧进程已停止、所有 active CPA membership 使用 protocol version `1`，且每个 live Home 经认证的 `GET /capabilities` 均返回 `capabilities.credential_concurrency_limits_v2: true`。
- 存在 legacy CPA、旧 Home 或缺少 capability 的 Home 时，不支持 active policy。启用或继续使用 policy 前，必须将这些节点移出服务，并移除或 fence 对应的 membership/incarnation；不得通过直接修改数据库绕过检查。

policy 路由组为 `GET /credentials/concurrency-policies`、`GET /credentials/:credential_id/concurrency-policy` 加 `PATCH /credentials/:credential_id/concurrency-policy`，以及 `GET /credentials/concurrency`。前两组读取已存储的 policy；PATCH 只替换明确提供的字段；最后一个路由读取 policy 和权威 admitted-counter state。`PATCH /credentials/fields` 是同一 policy patch 的 auth-files compatibility 形式。

PATCH body 必须是有效 JSON，且至少提供 `max_in_flight` 或 `max_in_flight_by_model` 之一。提供的总量或 model limit 可以是 `0`（删除该 limit），或 `1` 到 `credentials.concurrency.max-limit` 的整数；model key 必须是有效的 canonical model key，且 canonicalization 后不能冲突。`null` 会清除明确提供的总量或 model map。`version` 是可选的 optimistic concurrency control：响应会包含当前 `version`，提交过期 version 会被拒绝，不会覆盖较新的 policy。

`admitted_in_flight` 是权威 counter，不是重新计算出的 observation。`GET /credentials/concurrency` 从不 join snapshot，因此每个 item 都是 `observed: null` 和 `fully_enforced: "unknown"`。兼容的 `/credentials` 字段保持为 `in_flight`、`max_in_flight`、`max_in_flight_by_model`、`remaining`、`total_saturated`、`saturated_model_count`、`admitted_in_flight`、`observed` 和 `limiter`；observation 缺失不会隐藏仍可用的权威 counter。

Management capability `credential_concurrency_limits_v2` 声明 policy 和 admitted-counter 支持。policy 错误始终使用 `{ "error": "<code>", "message": "<message>" }` envelope。客户端必须根据下表中的精确 HTTP status 和 `error` code 分支；`message` 中的 decoder 和 database detail 不稳定。

| 条件 | HTTP status | `error` code | wire 上的 `message` |
| --- | --- | --- | --- |
| PATCH body 不是有效 JSON 或无法 decode | `400` | `invalid body` | JSON decoder detail。 |
| PATCH 未提供 `max_in_flight` 和 `max_in_flight_by_model` | `400` | `no fields to update` | `no fields to update` |
| 提供的 limit 或 model 无效，或 canonical model key 冲突 | `400` | `invalid_concurrency_policy` | validation detail，例如 `invalid credential concurrency limit`、`invalid credential concurrency model` 或 `duplicate credential concurrency model: <model>`。 |
| credential 不存在 | `404` | `not_found` | `credential concurrency policy credential not found` |
| 提交的 `version` 已过期 | `409` | `concurrency_policy_version_conflict` | `credential concurrency policy version conflict` |
| 处理 `PATCH /credentials/fields` 期间凭证已刷新或被另一个请求修改，请重新读取后重试 | `409` | `credential_version_conflict` | `credential version conflict` |
| activation 被 legacy CPA、缺少 capability 的 Home，或 SQLite 上多个 active Home 阻止 | `500` | `concurrency_policy_write_failed` | 依次为 `legacy CPA membership is active`、`active Home lacks credential concurrency limiter capability` 或 `active concurrency limits require a single SQLite Home`。 |
| 无法加载 policy list 或 PATCH 后的 policy | `500` | `concurrency_policy_load_failed` | Database error detail。 |
| 无法加载权威 limiter state | `500` | `concurrency_state_load_failed` | Database error detail。 |
| 发生其他 policy write failure | `500` | `concurrency_policy_write_failed` | Underlying write error detail。 |

`credential_in_flight_snapshots` capability 独立于 `credential_concurrency_limits_v2`。后者声明 Management concurrency policy 和权威已准入计数支持。`credential_in_flight_snapshot_cursor` 独立声明 `GET /credentials/in-flight` 的数据库稳定分页契约。snapshot 可用性、freshness、barrier acknowledgement、staging、overflow 和 cleanup 从不参与 admission 或 release。observation 失败仅按 best effort 处理，绝不阻塞流量。

Home 管理的 CPA 使用数据库支持的 observation 配置。`credentials.in-flight.snapshot-interval` 默认 `2s`；`stale-after` 默认 `10s`，且至少为三个 snapshot interval；`max-part-bytes`、`max-part-count`、`max-revision-bytes`、`max-aggregate-groups`、`max-details` 和 `max-string-bytes` 的默认值依次为 `262144`、`64`、`16777216`、`100000`、`10000` 和 `256`；`staging-retention` 默认 `1m`。cleanup 使用 Home 数据库时间。closed lifetime 仅以精确的 fingerprint 和 `membership_connected_at` 删除；stale staging 不会删除 active 或 canceling lifetime 的 watermark 或最高 revision parts。

请求详情仅限本文档所列字段，禁止包含 header、body、credential、API key、token 和证书材料。

历史 `in_flight_lease` 表不被此功能使用，自动 migration 也不会删除它们。只有确认没有旧部署依赖后，运维人员才能通过明确且单独规划的维护流程清理这些 legacy 表。

### GET `/capabilities`

返回当前 Home Management API 暴露的前端能力开关和构建信息。该接口用于管理面板判断是否可以启用用量总览、请求明细、聚合排行、导出、实时诊断、健康归因和 request log index。

输出字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `capabilities.usage` | boolean | 是否支持旧版 `GET /observability/usage/api-keys` 能力。 |
| `capabilities.antigravity_tos_pause_status` | boolean | 是否支持读取 Antigravity 凭据池当前的暂停状态。 |
| `capabilities.quota_snapshots` | boolean | 是否支持 DB-backed `GET /quota/credentials` 额度快照列表。 |
| `capabilities.quota_snapshot_details` | boolean | 是否支持 `GET /quota/credentials/:credential_id`。 |
| `capabilities.quota_recollect` | boolean | 是否支持 `POST /quota/collect` 按需额度采集。 |
| `capabilities.usage_overview` | boolean | 是否支持 `GET /usage/overview`。 |
| `capabilities.usage_records` | boolean | 是否支持 `GET /usage/records`。 |
| `capabilities.usage_record_details` | boolean | 是否支持 `GET /usage/records/:id`。 |
| `capabilities.usage_aggregates` | boolean | 是否支持 `GET /usage/aggregates`。 |
| `capabilities.usage_export` | boolean | 是否支持 `GET /usage/export`。 |
| `capabilities.usage_provider_health` | boolean | 是否支持 `GET /usage/health/providers`。 |
| `capabilities.usage_credential_health` | boolean | 是否支持 `GET /usage/health/credentials`。 |
| `capabilities.usage_realtime` | boolean | 是否支持 `GET /usage/realtime`。 |
| `capabilities.usage_token_breakdown_v2` | boolean | 是否所有已持久化 usage 行都具备规范化 Token Accounting v2 明细。可恢复的历史回填未完成时保持 `false`。 |
| `capabilities.billing_unpriced_dispatch` | boolean | 当前节点在调度时执行未定价模型策略，含 ACP。启用限制前应确认全部调度节点均支持。 |
| `capabilities.billing_cost_diagnostics` | boolean | 支持扣款费用诊断和服务端筛选。 |
| `capabilities.billing_advanced_prices` | boolean | 模型价格支持高级单价、推理倍率和计价表达式。 |
| `capabilities.billing_catalog_json` | boolean | 价格导入预览支持内联目录。 |
| `capabilities.billing_import_cache_prices` | boolean | 价格导入预览支持 `policy.include_cache_prices`。 |
| `capabilities.transaction_details` | boolean | 支持临时开启逐笔事务日志。 |
| `capabilities.usage_session_tree` | boolean | 是否支持 `GET /usage/session-tree` 按需获取多层级会话树与时序时间线。 |
| `capabilities.request_log_index` | boolean | 是否支持 `GET /request-logs`。 |
| `capabilities.request_events` / `capabilities.requestEvents` | boolean | 是否支持 `GET /request-events`。 |
| `capabilities.request_event_details` / `capabilities.requestEventDetails` | boolean | 是否支持 `GET /request-events/:id`。 |
| `capabilities.request_event_export` / `capabilities.requestEventExport` | boolean | 是否支持 `GET /request-events/export`。 |
| `capabilities.request_event_filters` / `capabilities.requestEventFilters` | boolean | 是否支持 `GET /request-events/filter-options`。 |
| `capabilities.oauth_usage` | boolean | OAuth/file-backed credential usage 归因是否可靠。 |
| `capabilities.logs` | boolean | 是否支持应用日志接口。 |
| `capabilities.request_error_logs` | boolean | 是否支持 request error log file list/download。 |
| `capabilities.model_channel_bindings` | boolean | model group detail 是否支持通过 `channels` 配置模型级 channel group 绑定。 |
| `capabilities.topology` | boolean | 是否支持 `GET /topology` Home + CPA 集群拓扑接口。 |
| `capabilities.users` | boolean | 是否支持 `/users` 用户管理路由。 |
| `capabilities.access_groups` | boolean | 是否支持 `/channel-groups` 与 `/model-groups` 访问范围路由。 |
| `capabilities.channel_group_credential_candidates` | boolean | 添加凭证范围绑定时可读取轻量候选列表。 |
| `capabilities.user_period_limits` | boolean | 是否支持用户周期限额配置字段，以及 `GET /users/:id/period-limits` 和 `POST /users/:id/period-limits/reset`。 |
| `capabilities.credential_in_flight_snapshots` | boolean | 是否支持独立的 CPA in-flight observation snapshot 接口。 |
| `capabilities.credential_in_flight_snapshot_cursor` | boolean | `GET /credentials/in-flight` 是否支持数据库支持的稳定 snapshot cursor 多页读取。 |
| `capabilities.credential_concurrency_limits_v2` | boolean | 是否支持 concurrency policy 和权威已准入计数接口。 |
| `capabilities.credential_cooldown_reset` | boolean | 是否支持通过 `DELETE /credentials/:credential_id/cooldown` 清除全部模型或指定模型的 quota cooldown。 |
| `server_info.home_version` | string | Home 构建版本。 |
| `server_info.home_commit` | string | Home 构建 commit。 |
| `server_info.home_build_date` | string | Home 构建时间。 |

### 额度快照通用约定

Devin 使用 Connect-RPC JSON 调用 `https://server.codeium.com/exa.seat_management_pb.SeatManagementService/GetUserStatus`，将数据库中的 `api_key` 或 `session_token` 放入 `metadata.apiKey`。从 `userStatus.planStatus` 生成稳定的 `devin-daily` 和 `devin-weekly` 账号窗口，分别记录日／周剩余比例、周期以及 Unix 秒重置时间。`planInfo.planName` 和 `planEnd` 提供套餐名称与可选订阅到期时间。可选套餐字段异常不影响有效额度；套餐缺失或格式异常时保留上次套餐，零值或非法到期时间不输出。接受数值字符串；缺失或非法余量保持未知，不补成零。只持久化包含有效剩余额度数值的周期；部分响应标记 `partial`，与仍有效的旧周期合并，未观测周期保留原数值、采集时间与有效期。完全没有有效剩余额度数值（包括仅有重置时间）的响应按采集失败处理并保留旧快照。已提供的重置时间过期时忽略该周期。各窗口分别使用其采集有效期与自身重置时间中的较早者，即使重置时刻恰好发生在解析与持久化之间；某个周期重置不会使其他周期提前失效。快照与定时重采集采用有效窗口中最早的有效期；部分合并时也包含保留的旧窗口，并遵守上游要求的最早重试时间。采集不触发凭证刷新。额度探测收到 HTTP `426` 时记录 `UPSTREAM_CLIENT_OUTDATED`，与授权失败分开表示。

额度快照接口是纯只读 DB 视图。读取不会请求上游 Provider、刷新 OAuth token、改变调度优先级或消费队列。凭证存在但从未产生快照且从未尝试采集时返回 `quota_status=unknown`、`freshness=never`、空窗口和 HTTP `200`。如果第一次采集在获得任何可用额度事实前失败，则返回 `quota_status=error`、`freshness=never` 和 `collection_status=failed`。Provider 明确不在当前采集规划内时返回 `unsupported`。凭证删除后不再可见，对应额度表记录同时删除；凭证 Provider 或凭证类型发生变化时，也会清除旧身份的额度快照。

所有时间为 RFC3339 UTC 或 `null`；比例为 `[0,1]`；数量字段允许 `null`；无限额度使用 `is_unlimited=true`。不同 Provider 周期始终保留为独立窗口。快照仍为 fresh 时，单独到期的合并窗口会从当前结果中移除且不再参与状态/source 汇总；快照整体变为 stale 后，详情仍保留最后已知窗口用于诊断。`earliest_reset_at` 是该凭证项所代表的完整内部窗口集合中，全部非空 `reset_at` 的最小值；stale 的最后已知数据可能返回过去时间。

当前被动采集从 CPA usage 事件的 `response_headers` 中提取受限 `quota_headers`。Home 只保留 Codex `X-Codex-*` 额度 Header allowlist，以及通过语法校验且不具有 secret 特征的 upstream request ID，并在 usage payload 入库前删除 raw `response_headers`。核心事务开始前，会并发地按 active auth UUID、runtime index、ID 依次解析上报的 `auth_index`，并把稳定 UUID、规范化 Provider/凭证类型身份与额度身份代次写入 usage 行；并发删除或身份变更会通过代次隔离该行与替换后的凭证，不会串行化 usage 入库。核心 usage/billing 事务提交后，Codex Header 观测才在隔离的额度事务中归一化并 upsert；非法额度元数据或额度持久化失败都不能回滚核心 usage 或 billing 写入。比 Home 接收时间超前五分钟以上的时间戳会归一化为接收时间。迟到事件不能覆盖更新快照，首次并发写入也遵守该规则。Codex Header 观测始终视为稀疏滚动更新：按稳定 limit 身份和周期合并，保留仍有效的旧窗口以及权威主动探测得到的元数据，不清除正在执行的 probe lease，不延后下一次主动探测，也不绕过失败重试退避。无前缀 Primary/Secondary 窗口仅在 `X-Codex-Active-Limit` 提供合法 limit 身份时摄取：`codex` 与 `premium` 映射到默认 account family，`codex_bengalfox` 映射到 Spark model family，其他合法身份保持为彼此隔离的 model family。active-limit 缺失或非法时只忽略无前缀窗口，明确分组的窗口仍可使用。同一 active family 也出现在明确分组中时，身份与周期相同的窗口合并为一项：额度值以无前缀观测为准，label 可由明确分组补充。同一 limit 周期重复出现的 Primary/Secondary 观测也会合并为一个窗口；已过期窗口不会参与新快照状态汇总。

Home 同时为 Claude、Antigravity、Codex、Devin、Kimi、xAI、Meta 的 OAuth/file credential 运行固定目标主动 collector。Codex 读取官方 usage endpoint，使用 `metered_feature` 作为 additional limit 的稳定身份，并推导规范化套餐元数据。无论 usage 汇总是否包含 `rate_limit_reset_credits`，collector 都会独立查询 reset-credit 详情 endpoint。详情请求失败且 usage 汇总报告了正数当前次数时，collection 返回 `partial`，保存本次最新次数和空详情列表，不再沿用旧数量或已过期 credit；两个 endpoint 都没有提供可靠 reset-credit 信息时，会清除旧 reset-credit 数据，但不影响仍然可用的额度窗口。Codex `primary_windows` 会分别保留默认 account family 与 `codex_bengalfox` family 的一个代表窗口，并在每个 family 内优先最长周期（通常为 weekly），因此默认 5 小时窗口或 code-review limit 不会挤掉 Spark。使用位置型 `*-primary`/`*-secondary` ID 的 Codex v1 旧快照会在下一次满足活动门控的定时扫描中触发立即 v2 主动重采集，即使 freshness 或 `next_probe_at` 原本会推迟采集；升级尝试会在发起请求前记录，失败后恢复正常 retry backoff，不会持续绕过退避。旧 raw windows 仍保留用于诊断，但成功升级前 API 表现为 `unknown`/`stale`，升级失败后表现为 `error`/`stale`；v2 成功后原子替换旧 ID，后续被动 Header 观测也不能降低快照版本。Management API 不提供消费 reset credit 的操作。Claude 查询 usage 和 profile，额度成功但 profile 元数据失败时返回 `partial`。Antigravity 携带 credential `project_id` 请求分组额度汇总 endpoint，只将 `gemini-5h`、`gemini-weekly`、`3p-5h` 和 `3p-weekly` 映射到稳定的 `gemini` 与 `third-party` model scope，并请求 `loadCodeAssist`（`{"metadata":{"ideType":"ANTIGRAVITY"}}`）推导订阅套餐元数据（优先读取 `paidTier`，其次回退 `currentTier`，将 `g1-ultra-tier`、`g1-ultra-lite-tier`、`g1-pro-tier`、`free-tier` 分别映射为 `Ultra`、`Ultra Lite`、`Pro`、`Free`；订阅读取失败或畸形时标记为 `partial` 并保留最后已知套餐）。数字、数字字符串和百分数字符串形式的比例都可解析；disabled、未知或畸形 bucket 会被逐项忽略。只有两个 weekly bucket 都有效时，响应才可以替换最后已知快照；两个 5 小时 bucket 分别可选，不要求成对出现。`primary_windows` 每个稳定 scope 保留一个窗口，并在存在时优先该 scope 的 5 小时窗口。使用旧模型 ID 的 Antigravity v1 快照会在下一次满足活动门控的定时扫描中触发立即主动重采集；升级期间 API 返回 `unknown`/`stale`，失败后返回 `error`/`stale` 并遵循正常 retry backoff，成功后原子替换旧模型窗口。Kimi 查询 coding usage，保留账号 usage 汇总和每个 limit 窗口，并兼容数字或字符串形式的数值字段。Kimi 的 Provider limit 优先进入 `primary_windows`，避免聚合 summary 挤掉周限额或 duration 限额。无法使用这些 OAuth collector 的 Provider API-key credential 返回 `unsupported`。

xAI 在单次探测超时内并行查询三个固定 Grok CLI endpoint：billing、其 `format=credits` 变体以及 `/v1/user?include=subscription`。所有请求携带 CLI token-auth、Grok CLI `1.0.70` client-version、一致的 pager/shell User-Agent 和可选 user-ID Header。支持 camelCase/snake_case 账单字段，以及 `{ "val": ... }`、数字或字符串 cents。

- 套餐资格与账单数值分别判断。订阅档位明确为 null、空字符串、`Free` 或 `None` 时记录为 `Free`，忽略所有周额度及产品用量窗口，即使 credits 响应包含周期或百分比。已确认免费且月度响应有效但没有额度时，采集成功，清除旧付费额度，返回空窗口与 `quota_status=unknown`。
- 已识别付费档位包括 `SuperGrok`、`SuperGrokPlus`、`SuperGrokPro`、`SuperGrokHeavy`、`XPremiumPlus`；兼容大小写、分隔符和 `SUBSCRIPTION_TIER_` 前缀。profile 套餐优先于月度上限推导（15000 cents -> SuperGrok，150000 cents -> SuperGrok Heavy）。订阅字段缺失、畸形、查询失败或未知档位都不能确认付费资格；未知字符串保留为套餐名称。profile 无法提供套餐时，月度上限推导仅在主动采集的快照锁内补充缺失套餐，不能覆盖已有套餐名称、高级套餐标识或订阅到期时间；后续明确的 profile 结果可以更新这些历史元数据。
- 有效的显式 `creditUsagePercent`（0–100）生成 `xai-weekly-usage`，以当前周期结束时间作为重置时间。无论数值显式返回还是按省略字段推导，已提供的周周期元数据必须有效且相互一致；结束时间过期或非法、开始时间在未来、周期类型错误或别名冲突时，忽略整个周额度及产品用量观测。显式有效数值缺少重置元数据时，重置时间保持未知。每个月度、周额度及产品窗口的有效期均不超过自身已观测重置时间，即使采集完成时已经跨过该时刻；采集有效期从窗口自身的观测时间起算。快照有效期取各窗口有效期的最早值。仅当本次 profile 确认已识别付费档位、响应明确为周周期且结束时间在未来、可选开始时间有效且不在未来、产品用量不与零值矛盾时，省略的百分比才按零用量处理。显式 null、非法或越界数值、冲突的别名字段、非法周期均不能推导出剩余 100%。产品数值缺失或非法时保持未知，不补成零；产品百分比表示同一额度的用量明细，不是独立配额；它们仍可在详情中展示，但不会独立决定凭证的额度汇总状态，部分采集后保留的历史产品用量也不参与该判定。
- `monthlyLimit` 为正数时才生成月度 USD 窗口 `xai-monthly-spend`；零值或缺失不表示耗尽。正数 `onDemandCap` 生成 `xai-on-demand`，优先使用显式或推导出的用量，无法确定时保持未知；cap 缺失或为零时不输出该窗口。
- 任一组件查询失败或数据不完整时，保留其他可用数值并返回 `partial`。至少一个组件提供有效数值时，月度／按量付费与周额度／产品明细两组分别替换：失败组保留仍有效的旧窗口、原数值、采集时间及有效期，未知新数值不能覆盖仍有效的旧数值。成功组可以清除已关闭的上限或已移除的条目；已确认免费时清除周额度及产品明细。已过期保留窗口会被清理，后续完整响应正常替换旧值。完全没有有效用量数值的失败或不完整采集保留旧快照、套餐及采集时间，并遵循正常重试退避。客户端需升级、授权失败及限流错误优先于笼统的解析错误。部分成功和整次失败均遵守所有失败组件中最长的 `Retry-After`，不受展示哪条错误影响；它只延后定时采集，不延长额度有效期。后续采集成功时清除错误及失败计数。已确认免费且额度为空的成功快照按上述规则替换旧值。
- 低于 v3 的 xAI 快照在下一次满足活动门控的定时扫描中触发重采集，即使旧快照仍在有效期内。升级尝试在请求前记录，失败后遵循正常退避；成功时原子替换旧额度。

collector 直接读取 DB 凭证，不接受 HMC 提交 URL。携带凭证的额度请求仅跟随原 scheme、host 及有效端口相同的重定向；跨源重定向及 HTTPS 降级会在转发请求前被拒绝。探测前会重新解析最新 DB 凭证，并直接使用其中当前保存的 access token，不会调用 OAuth 刷新；凭证刷新仍由独立的 runtime 刷新子系统负责。全局代理使用热更新后的当前配置，凭证级代理仍优先。统一使用 20 秒 timeout、PostgreSQL 下每个 Provider 并发上限 3（SQLite 下全局为 1）、单凭证 DB 租约，以及从 5 分钟开始、带凭证级 jitter、约 1 小时封顶的指数退避；`Retry-After` 可延后下次尝试。禁用凭证以及因 OAuth 刷新失败而被阻断调度的凭证不会被主动探测；模型执行 cooldown 不会阻止额度采集，额度采集自身的重试退避（`next_probe_at`）会推迟定时扫描但不会阻断人工强制重采集。冷却过期或刷新阻断解除后，持久化的 unavailable/error 状态不再永久阻止恢复探测。成功快照默认 30 分钟有效。探测失败时保留最后已知窗口，只写结构化脱敏错误。

凭证核心字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `credential_id` | string | Home 稳定 auth UUID，也是详情路径 ID。 |
| `auth_index` | string/null | 当前 runtime auth index。 |
| `provider` | string | 规范化 Provider ID。 |
| `credential_type` | string | `oauth`、`provider_api_key`、`file_auth`、`vertex` 或 `unknown`。 |
| `label` | string | 安全展示标签，无标签时提供稳定 fallback。 |
| `account`、`project` | string/null | 已脱敏的账号和项目展示元数据；搜索使用同一展示值。 |
| `credential_status` | string | `enabled`、`disabled`、`unavailable`、`cooldown` 或 `unknown`。 |
| `quota_status` | string | `healthy`、`low`、`exhausted`、`unknown`、`error` 或 `unsupported`。 |
| `freshness` | string | `fresh`、`stale` 或 `never`；当前时间达到 `expires_at` 后动态变为 `stale`，旧数据存在观测时间但缺少有效期时也视为 `stale`。 |
| `collection_status` | string | `idle`、`collecting`、`success`、`partial`、`failed` 或 `unsupported`。 |
| `source` | string/null | `response_header`、`active_probe`、`mixed` 或 `null`。 |
| `observed_at`、`expires_at` | string/null | 最近有效观测与新鲜度截止时间。 |
| `earliest_reset_at` | string/null | 全部有效窗口中的最早重置时间，包含未进入 `primary_windows` 的窗口；stale 的最后已知值可能是过去时间。 |
| `last_attempt_at`、`last_success_at`、`next_probe_at` | string/null | 采集调度元数据。 |
| `consecutive_failures` | integer | 连续采集失败次数。 |
| `primary_windows` | array | 按 Provider 规则稳定选出的最多两个当前窗口。Codex 在存在对应 family 时，分别返回默认 account 与 `codex_bengalfox` 的一个最长周期代表窗口。 |
| `window_count` | integer | 全部当前窗口数。 |
| `error` | object/null | 已脱敏采集错误，message 最多 500 bytes。 |
| `runtime` | object/null | Home 和 CPA 归属元数据。 |
| `plan` | object/null | collector 推导的 Provider 订阅套餐元数据，例如 Codex `Pro 20x` 或 xAI `SuperGrok`。形状：`{"name": "Pro 20x", "premium": true}`；可选 `expires_at` 为上游报告的订阅到期时间（RFC3339 UTC），与额度重置时间及快照有效期分开记录。可选订阅元数据不可用时保留上次套餐；权威响应确认免费档位时，将旧付费套餐替换为 `Free`。 |

额度窗口字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 凭证内稳定的窗口 ID。 |
| `label`、`scope_id`、`currency` | string/null | 可选展示元数据。 |
| `scope` | string | `account`、`project`、`model`、`organization` 或 `unknown`。 |
| `mode` | string | `rolling`、`fixed`、`balance` 或 `unknown`。 |
| `status` | string | 窗口级额度状态。 |
| `unit` | string | `requests`、`tokens`、`credits`、`currency`、`percentage` 或 `unknown`。 |
| `used`、`remaining`、`limit` | number/null | 规范化数量。 |
| `used_ratio`、`remaining_ratio` | number/null | `[0,1]` 区间内的规范化比例。 |
| `is_unlimited` | boolean | 该窗口是否无有限额度上限。 |
| `reset_at` | string/null | 下次重置时间边界。 |
| `window_seconds` | integer/null | 具备安全秒级表示时的窗口时长。 |
| `period_unit`、`period_value` | mixed | 结构化展示周期。单位为 `minute`、`hour`、`day`、`week`、`month` 或 `unknown`；已知周期单位时 `period_value` 为正整数，`unknown` 时为 `null`。 |
| `source` | string | 窗口采集来源。 |
| `observed_at` | string | 窗口实际观测时间。 |

### GET `/quota/credentials`

返回筛选、分页后的当前凭证额度快照。

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `limit` | integer | `50` | 1 到 200。 |
| `offset` | integer | `0` | 非负偏移。 |
| `search` | string | 无 | 对 label、account、project、auth index 和 provider 做不区分大小写包含匹配。 |
| `ids` | string/CSV | 无 | 一个或多个大小写敏感的精确 credential ID，用于直接批量 join。带 IDs 的读取只加载目标凭证的 quota windows，`global_summary` 仍保持全局未筛选语义。 |
| `provider` | string/CSV | 无 | 一个或多个 Provider。 |
| `quota_status` | string/CSV | 无 | 一个或多个额度状态。 |
| `freshness` | string/CSV | 无 | `fresh`、`stale`、`never`。 |
| `source` | string/CSV | 无 | `response_header`、`active_probe`、`mixed` 或 `none`。 |
| `credential_status` | string/CSV | 无 | 一个或多个凭证状态。 |
| `collection_status` | string/CSV | 无 | 一个或多个采集状态。 |
| `sort` | string | `risk_desc` | `risk_desc`、`observed_at_desc`、`observed_at_asc`、`reset_at_asc`、`provider_asc`、`label_asc`。`reset_at_asc` 使用响应中的 `earliest_reset_at`，`null` 排在最后。 |

`summary` 和 `facets` 基于完整筛选结果计算，不受分页影响；`global_summary` 基于全部可见凭证且不受列表筛选影响。`needs_attention` 对非 healthy、非 fresh、partial 或 failed 凭证按凭证去重计数。

```json
{
  "items": [],
  "total": 0,
  "limit": 50,
  "offset": 0,
  "sort": "risk_desc",
  "generated_at": "2026-07-16T01:00:00Z",
  "summary": {
    "total_credentials": 0,
    "healthy": 0,
    "low": 0,
    "exhausted": 0,
    "unknown": 0,
    "error": 0,
    "unsupported": 0,
    "stale": 0,
    "never": 0,
    "collecting": 0,
    "needs_attention": 0,
    "last_observed_at": null
  },
  "global_summary": {
    "total_credentials": 0,
    "healthy": 0,
    "low": 0,
    "exhausted": 0,
    "unknown": 0,
    "error": 0,
    "unsupported": 0,
    "stale": 0,
    "never": 0,
    "collecting": 0,
    "needs_attention": 0,
    "last_observed_at": null
  },
  "facets": {
    "providers": [],
    "quota_statuses": [],
    "freshness": [],
    "sources": [],
    "credential_statuses": [],
    "collection_statuses": []
  }
}
```

### GET `/quota/credentials/:credential_id`

返回与列表相同的 credential 核心对象、全部当前窗口、可选的 Provider 专用只读详情元数据、collection 元数据和 `generated_at`。当前凭证为 unknown 或 unsupported 时返回 HTTP `200`；不存在、已删除或不可见凭证返回 `404`。

```json
{
  "credential": {
    "credential_id": "auth-db-id",
    "provider": "codex",
    "quota_status": "low",
    "plan": {"name": "Pro 20x", "premium": true},
    "earliest_reset_at": "2026-07-16T01:10:00Z",
    "primary_windows": [],
    "window_count": 1
  },
  "windows": [],
  "reset_credits": {
    "available_count": 3,
    "observed_at": "2026-07-16T01:00:00Z",
    "credits": [
      {
        "status": "available",
        "granted_at": "2026-07-15T01:00:00Z",
        "expires_at": "2026-07-27T07:40:51Z"
      }
    ]
  },
  "collection": {
    "source": "response_header",
    "freshness": "fresh",
    "status": "success",
    "observed_at": "2026-07-16T01:00:00Z",
    "expires_at": "2026-07-16T01:30:00Z",
    "last_attempt_at": "2026-07-16T01:00:00Z",
    "last_success_at": "2026-07-16T01:00:00Z",
    "next_probe_at": "2026-07-16T01:30:00Z",
    "consecutive_failures": 0,
    "error": null
  },
  "generated_at": "2026-07-16T01:01:00Z"
}
```

Claude 的套餐信息来自 `/api/oauth/profile`；资料请求失败或未识别出套餐时，保留上次已知套餐。重置次数通过独立的 `GET /api/oauth/usage?cedar_ember=1&skip_spend=1` 读取。账号符合资格且 grant 列表有效时，`reset_credits.available_count` 汇总已开始、未过期且未暂停的 grant 剩余重置次数。它表示剩余次数，不代表当前使用量下可以立即执行重置。Claude 的 grant 可包含多次重置，不等同于 Codex 的单次 credit，因此 `credits` 数组为空。上游未报告或账号不符合资格时返回 `reset_credits: null`；重置请求失败或数据格式无效时，清除旧的重置观测并将采集状态标记为 `partial`，保留成功采集的窗口和套餐信息。Home 仅查询这些信息，不会消费重置 grant。

Provider 未报告该能力或没有可靠观测时，`reset_credits` 为 `null`。该字段只在详情响应中提供，不包含在 `GET /quota/credentials` 列表项里。`available_count` 是 Provider 最近一次报告的当前可用次数，`observed_at` 是该次 reset-credit 观测时间，`credits` 是经过数量限制并按过期时间排序的当前可用 Codex rate-limit reset credit 列表。usage 汇总提供正数次数、但独立详情请求失败时，`available_count` 保持本次最新值，`credits` 为空且 `collection_status=partial`；旧数量和已过期详情不会继续表现为当前数据。credit 条目只暴露状态和时间元数据，不返回 Provider 的 reset-credit 标识。该 endpoint 只读，不会消费 reset credit。

定时额度 collector 每 1 分钟扫描一次。通常，只有 Home 在最近 30 分钟内收到过该凭证的 usage，且这批 usage 晚于上次主动探测已消费的活动水位时，才会主动探测该凭证；恰好 30 分钟未使用视为不活跃。Devin 凭证仍在配额冷却期间是例外：即使没有流量，Home 也会每小时复查。只有新探测确认日、周余额均为正，才会提前解除对应范围的配额冷却；余额缺失或为零不会放行。Home 使用精确接收时间记录活动。claim lease 时只捕获具备资格的活动水位，不立即消费；只有成功或失败的探测结果完成入库后才消费该水位，因此其他 Home 可以接管已放弃且过期的 lease，探测期间收到的新 usage 也会继续保持待处理。新的 usage 不会绕过 snapshot freshness、`next_probe_at`、已有 DB lease 或额度 retry backoff，只会让凭证在其他调度条件到期后具备下一次定时探测资格。活动水位属于内部 runtime 状态，不通过这些 API 暴露。

usage 活动归属于通过 `auth_index` 解析出的当前 DB 凭证，因此委托 executor 上报的 Provider 不会阻止定时采集；Provider 专用的被动观测仍要求上报 Provider 与凭证 Provider 一致。定时扫描发现已过期的 `collecting` lease 且没有可恢复的近期活动水位时，会清除 lease 并把采集状态恢复为 `idle`，不会再次请求上游。

### POST `/quota/collect`

启动一轮异步按需额度采集，返回进入本地 collector 队列的凭证数量。这是唯一非只读的额度端点。按需任务与定时采集共享进程级 Provider 并发限制；同一凭证在本地排队或执行期间会去重。

请求体(所有字段可选;空 body 采集全部符合条件的凭证):

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `credential_ids` | string array | 仅采集这些 credential ID。 |
| `providers` | string array | 仅采集这些 provider：`claude`、`antigravity`、`codex`、`devin`、`kimi`、`xai`、`meta`；`grok` 作为 `xai` alias 接受，`muse` 作为 `meta` alias 接受。其他值返回 `400`。两个过滤条件按 AND 语义组合。 |

响应 `202`:

```json
{
  "accepted": 2,
  "running": true
}
```

`accepted` 统计本次新进入队列的符合条件凭证数。disabled、collector 不支持，以及已在本地排队/执行的凭证会跳过；执行 cooldown 既不会触发也不会阻止额度采集。定时 collector 仍要求近期存在未消费的新 usage，并遵循 snapshot freshness、`next_probe_at`、额度 retry backoff 和 DB probe lease，因此冷却后没有新请求的凭证不会持续定期采集。任务取得并发槽后会强制申请 DB probe lease：已有未过期 lease 仍优先，但定时 collector 的活动与调度门控不会阻止这次人工请求。采集只更新额度快照，不会清除执行 cooldown。采集在后台运行；完成后通过 `GET /quota/credentials` 读取更新快照。运行时未接入 quota collector 时，该路由返回 `404`（`QUOTA_RECOLLECT_UNSUPPORTED`），且 `capabilities.quota_recollect` 为 `false`。


额度端点校验错误格式：

```json
{
  "error": {
    "code": "INVALID_FILTER",
    "message": "quota_status contains an unsupported value",
    "request_id": "",
    "retryable": false
  }
}
```

非法筛选、排序或分页返回 `400`；凭证不存在返回 `404`；临时数据库/上下文不可用返回 `503`；其他数据库读取失败返回 `500`。

### 用量观测接口通用约定

这些接口读取持久化 `usage`、`billing_charge`、`api_key`、`user` 和 `auth` 数据。响应不会返回 raw client access key、provider API key、OAuth token、cookie、authorization header、完整 payload 或完整失败 body。允许返回 `api_key_masked`、脱敏 `body_preview` 和 payload summary。

只有 `capabilities.usage_token_breakdown_v2=true` 时，客户端才能消费规范化 Token Accounting。客户端必须读取该显式能力，不能通过探测 usage 路由推断支持，也不能使用旧 Token 字段自行拼装明细。能力为 `false` 时，服务端可能已经为新归一化记录返回 `token_breakdown`，但所选范围仍可能包含等待回填的历史记录。旧的 `input_tokens`、`output_tokens`、`reasoning_tokens`、`cached_tokens`、`cache_read_tokens`、`cache_creation_tokens` 和 `total_tokens` 继续用于诊断与向后兼容；这些字段并非互斥，不能直接堆叠求和。

`input_tokens` 与 `output_tokens` 在以下接口使用同一显示口径：`/usage/overview`（`totals`、`trend[]`、`model_efficiency[]` 与 `top`）、`/usage/records`、`/usage/records/:id`、`/usage/export`、`/usage/aggregates`、`/usage/realtime`（`current_usage[]`）、`/usage/session-tree`，以及 `/request-events` 的列表、详情和导出。该口径与 `/billing/charges`、`/billing/overview` 一致。usage 记录为 Token Accounting v2 且质量为 `complete` 时，`input_tokens` 包含未缓存输入、缓存读取和缓存写入，`output_tokens` 包含普通输出与推理 Token；等待回填以及 `unclassified`、`inconsistent` 记录保留原始计数。聚合结果按该逐条口径求和。`reasoning_tokens`、`cached_tokens`、`cache_read_tokens`、`cache_creation_tokens`、`total_tokens` 和 `token_breakdown` 不变。请求事件和用量记录（含导出）的 `performance.tps` 为显示的 `output_tokens` 除以请求总耗时（秒），不扣除 TTFT。耗时或显示输出量非正时，TPS 返回 `null`。该转换只在读取时进行，不改写已存储的 usage 记录。

能力启用后，`totals`、每个 `trend[]` 桶、每条 usage record 和每个 aggregate item 都包含以下结构：

```json
{
  "token_breakdown": {
    "schema_version": 2,
    "quality": "complete",
    "total_tokens": 39346,
    "input": {
      "total_tokens": 39320,
      "uncached_tokens": 6040,
      "cache_read_tokens": 33280,
      "cache_write_tokens": 0
    },
    "output": {
      "total_tokens": 26,
      "non_reasoning_tokens": 26,
      "reasoning_tokens": 0
    },
    "unclassified_tokens": 0
  }
}
```

所有数值都必须非负，各桶互斥。强制不变量为：`input.total_tokens = uncached_tokens + cache_read_tokens + cache_write_tokens`、`output.total_tokens = non_reasoning_tokens + reasoning_tokens`、`total_tokens = input.total_tokens + output.total_tokens + unclassified_tokens`。`quality` 取值为 `complete`、`unclassified` 或 `inconsistent`。上游总量互相矛盾时不会静默修正：权威总量会进入 `unclassified_tokens`，quality 标记为 `inconsistent`。已知协议族的旧记录会在写入时或可恢复的后台回填中归一化；无法确认 Provider 语义的记录保持 `unclassified`。回填使用持久化高水位游标和 PostgreSQL advisory lock，在混合版本运行期间会重新检查后写入的 pre-v2 记录，不修改历史 billing charge，且只有不存在 pre-v2 记录后才启用该 capability。

汇总范围参数适用于 `/usage/overview`、`/usage/aggregates`、`/usage/realtime`、`/usage/health/providers`、`/usage/health/credentials`，也作为 `/usage/records` 和 `/usage/export` 的基础范围。所有 usage 范围统一采用半开区间 `[from,to)`：包含 `from`，不包含 `to`。仅日期形式的 `to` 会归一化为下一个本地午夜，因此即使跨越 DST，也会完整包含所选日历日。`/usage/overview` 和 `/usage/aggregates` 在缺少 `from` 或 `to` 时会自动补齐最近 24 小时窗口；`/usage/records` 和 `/usage/export` 不自动补齐时间范围。

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `from` | string | `/usage/overview` 和 `/usage/aggregates` 默认为 `to - 24h`；其他接口无 | 起始时间，支持 `YYYY-MM-DD`、RFC3339 或 Unix 秒；只有日期时按 `timezone` 解释为当天 00:00:00。 |
| `to` | string | `/usage/overview` 和 `/usage/aggregates` 默认为当前时间；其他接口无 | 不包含的结束时间，支持 `YYYY-MM-DD`、RFC3339 或 Unix 秒；只有日期时使用下一个本地午夜作为排他边界，从而按 `timezone` 完整包含当天。 |
| `timezone` | string | `UTC` | 用于日期型 `from`/`to` 和 `day`/`week` 趋势桶的统计时区。 |
| `provider` | string | 无 | Provider 精确筛选。 |
| `model` | string | 无 | 模型模糊筛选。 |
| `credential_type` | string | 无 | 执行凭证类型：`provider_api_key`、`oauth`、`file_auth`、`vertex`、`unknown`。 |
| `home_ip` | string | 无 | Home 节点 IP。 |
| `endpoint` | string | 无 | endpoint 模糊筛选。 |

金额字段使用当前 Home billing 系统中的 credits/points 口径。启用 billing 且 usage 可归因到 `billing_charge` 时，`amount` 或 `total_amount` 返回数值，`currency` 返回 `credits`，`billing_basis` 返回 `billing_charge`；无法可靠归因时金额返回 `null`，不会伪造估算金额。

`UsageRecordSummary` 关键字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `account_id` | string/null | 上游 API Key 配置的逻辑账号标识。 |
| `upstream_origin` | string/null | CPA 观测到的上游源地址，不含用户信息。 |
| `upstream_endpoint` | string/null | 上游请求方法和路径（WebSocket 仅路径），不含查询字符串。 |
| `upstream_transport` | string/null | `http`, `websocket`, `websocket_relay`. |
| `upstream_request_id` | string/null | payload 中可解析到的上游 request ID。 |
| `session_id` | string/null | 该轮对话关联的会话标识。 |
| `parent_session_id` | string/null | 派生自父级 Agent/任务时的父会话标识。 |
| `root_session_id` | string/null | 顶层根会话标识，用于跨 Agent/多轮对话全流程贯通。 |
| `event_type` | string/null | 事件类型，来自 payload 字段或由 endpoint 派生。 |
| `upstream_status_code` | integer/null | 从结构化 usage 列或 payload 字段解析出的上游状态码。 |
| `source` | string/null | CPA 上报的来源。来源为空时返回 `null`，与本次请求的 `api_key` 相同时按 `client.api_key_masked` 的格式脱敏。 |
| `service_tier` | string/null | usage payload 的 service tier。 |
| `reasoning_effort` | string/null | usage payload 的 reasoning effort。 |
| `token_breakdown` | object | Token Accounting v2 的互斥输入、输出和未分类 Token 桶；仅在 `capabilities.usage_token_breakdown_v2=true` 时消费。 |
| `client.client_ip` | string/null | payload 中可关联的调用方 IP；不会被当作 CPA 节点 IP。 |
| `client.user_agent` | string/null | payload 中上报的调用方 User-Agent。 |
| `credential.api_key_preview` | string/null | 仅 provider API key 可用时返回脱敏 preview；不会返回 raw key。 |
| `billing.balance_before` / `billing.balance_after` | number/null | 关联 `billing_charge` 时的扣款前后余额。 |
| `runtime.home_ip` / `runtime.home_port` | string/integer/null | 写入 usage 的 Home 节点标识。 |
| `runtime.cpa_node_id` / `runtime.cpa_ip` / `runtime.cpa_port` / `runtime.cpa_label` | mixed | CPA 归属信息；CPA payload 未上报时，Home 会从可信 RESP/mTLS 运行时身份补齐 CPA node ID/IP。 |
| `runtime.request_log_available` | boolean | request log 是否已存在于本地，或可通过已配置的集群转发下载。远端可用表示路由可达，不保证远端文件一定存在。 |
| `runtime.log_home_ip_required` | boolean | 下载 request log 时是否必须带上 Home IP。 |

### GET `/usage/overview`

返回请求用量总览，包括范围、短窗口 live snapshot、总量、趋势、默认 top groups 和 activity 桶。

Query 参数除汇总范围参数外还支持：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `interval` | string | `auto` | `minute`、`hour`、`day`、`week` 或 `auto`。`day` 和 `week` 会按 `timezone` 切桶，响应时间仍为 UTC RFC3339。响应最多包含 10,000 个趋势桶；`auto` 会在需要时自动提升粒度，显式 interval 超出限制时返回 `400 invalid_interval_range`。 |

输出顶层字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `range` | object | 应用后的时间范围、timezone 和 interval。 |
| `live` | object | 最近短窗口 RPM、TPM、错误率和延迟。 |
| `totals` | object | 请求数、成功/失败数、token、`token_breakdown`、金额、延迟和活跃主体数量。 |
| `trend` | array | 与已应用半开区间相交的连续 `interval` 趋势桶，包含请求数为零的时间桶；每个桶都包含 `token_breakdown`，首尾桶可能是不完整桶。 |
| `cost_breakdown` | array | 当前不伪造不可拆分的费用明细，无法可靠拆分时为空数组。 |
| `model_efficiency` | array | 按总 token 排序的模型效率列表。 |
| `top` | object | `users`、`client_keys`、`credentials`、`providers`、`models`、`endpoints` 和 `errors`。 |
| `activity` | array | 与连续趋势桶一一对齐的健康活动序列。请求数为零时 `status` 为 `empty`；错误率低于 5% 为 `healthy`；5%（含）至 50%（不含）为 `degraded`；达到 50% 为 `unavailable`。 |

### GET `/usage/records`

返回请求明细表，服务端分页、筛选和排序。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `limit` | integer | `50` | 最大 `200`。 |
| `offset` | integer | `0` | page offset。 |
| `sort` | string | `timestamp_desc` | 支持 `timestamp_desc`、`timestamp_asc`、`tokens_desc`、`tokens_asc`、`cost_desc`、`cost_asc`、`latency_desc`、`latency_asc`、`failed_first`。 |
| `search` | string | 无 | request ID、provider、model、endpoint、Home IP、CPA node ID/IP/label、username、masked key、credential label 的宽松搜索。 |
| `status` | string | 无 | `success` 或 `failed`。 |
| `status_code` | integer | 无 | HTTP/失败状态码；2xx/3xx 会匹配成功请求，其他值匹配 `fail_status_code`。 |
| `request_id` | string | 无 | 输入 8 位时按 request ID 字面后缀筛选，其他长度精确匹配。返回所有匹配记录并保留完整 `request_id`；`%` 和 `_` 不作为通配符。 |
| `session_id` / `parent_session_id` / `root_session_id` | string | 无 | 会话层级筛选（支持原始会话名与确定性规范化 canonical UUIDv8 双向容错匹配）。 |
| `event_type` | string | 无 | 事件类型筛选，常见值为 `completion`、`response`、`message`、`embedding`、`stream`。 |
| `cpa_node` | string | 无 | 按结构化 CPA node ID、CPA IP、CPA label、CPA port 做模糊筛选。 |
| `user` / `user_id` | string / integer | 无 | 用户名或用户 ID。 |
| `client_key` / `client_key_id` | string / integer | 无 | client access key 的 masked/label/ID 筛选。 |
| `credential_id` / `auth_index` | string | 无 | 执行凭证筛选。 |
| `executor_type` | string | 无 | executor type 精确筛选。 |
| `min_latency_ms` / `max_latency_ms` | integer | 无 | 延迟范围。 |
| `min_amount` / `max_amount` | number | 无 | billing amount 范围。 |

响应包含 `items`、`total`、`limit`、`offset`、`sort` 和 `sortable_fields`。`items[]` 为脱敏后的请求摘要，包含旧版 `tokens`、规范化 `token_breakdown`、`performance`、`client`、`credential`、`billing`、`runtime` 和可选 `error`。

### GET `/usage/records/:id`

返回单条 usage 详情。`id` 为 usage ID。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `include_payload` | boolean | `false` | 返回脱敏 payload summary。 |
| `include_logs` | boolean | `false` | 找到本地 request log 时返回最多 20 行脱敏日志片段；远端节点或文件不存在时返回空数组。 |

响应包含 `record`、`payload_summary`、`log_excerpt` 和 `related`。`payload_summary` 只包含 `method`、`stream`、`message_count`、`tool_count`，不会返回原始 payload。`related.request_log` 包含 `request_id`、`home_ip`、`home_port`、`available` 和 `download_url`，本地文件与远端转发的可用性语义与请求事件接口一致。

### GET `/usage/session-tree`

按需获取指定会话、根会话或请求 ID 的多层级会话树（Session Tree）与各分支时序时间线。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `session_id` / `root_session_id` / `request_id` / `id` | string | 无 | 待检索的会话或请求标识（支持原始名称、带前缀标识或规范化 UUIDv8）。传入子任务、具体请求 ID 或 `id` 别名时会自动解析顶层根会话并返回全量层级树。 |

响应包含 `root_session_id`、`total_sessions`、`total_requests`、`total_tokens` 和 `tree[]`。每个树节点包含该分支的累计 Token 统计（`input_tokens` 与 `output_tokens` 使用 usage 显示口径）、起止时间、报错次数、可选子代理节点元数据（`node_kind`、`is_fork`、`is_compaction`）、子分支列表（`children[]`）与请求轮次时间线（`timeline[]`）。

### GET `/usage/aggregates`

返回服务端全量排序后的聚合排行。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `group_by` | string | 必填 | `user`、`client_key`、`credential`、`provider`、`model`、`endpoint`、`home_ip`、`executor_type`、`status_code`。 |
| `metric` | string | `request_count` | `request_count`、`total_tokens`、`total_amount`、`failed_count`、`avg_latency_ms`、`p95_latency_ms`。 |
| `direction` | string | `desc` | `desc` 或 `asc`。 |
| `limit` | integer | `20` | 最大 `100`。 |
| `offset` | integer | `0` | page offset。 |

响应包含 `group_by`、`metric`、`direction`、`items`、`total`、`limit`、`offset` 和 `sortable_metrics`。每个 `items[]` 除旧 Token 字段外还包含规范化 `token_breakdown`。

### GET `/usage/export`

按当前 records 筛选导出脱敏后的请求记录。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `format` | string | `csv` | `csv` 或 `jsonl`。 |
| records filters | mixed | 无 | 与 `GET /usage/records` 相同。未显式传 `limit` 时默认最多导出 `10000` 条；显式 `limit` 也最多 `10000` 条。 |

响应为 attachment。CSV 使用 `text/csv; charset=utf-8`，JSONL 使用 `application/x-ndjson`。

导出字段是展平后的脱敏摘要，除 records 响应中的核心字段外，还包含 `error_status_code`、`error_message`、`error_body_preview`、`request_log_available` 和 `log_home_ip_required`。Token Accounting v2 使用 `token_breakdown_schema_version`、`token_breakdown_quality`、`token_breakdown_total_tokens`、四个 `token_breakdown_input_*` 字段、三个 `token_breakdown_output_*` 字段和 `token_breakdown_unclassified_tokens` 展平导出。

### GET `/request-events`

返回面向管理界面的请求事件列表。该接口是 DB-backed、非破坏性只读接口，数据来源为持久化 usage observability records，不读取也不消费 `/observability/usage/queue`。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `from` / `to` / `timezone` | string | 无 / `UTC` | 与 `/usage/records` 相同。 |
| `limit` / `offset` | integer | `50` / `0` | 服务端分页，`limit` 最大 `200`。 |
| `sort` | string | `timestamp_desc` | 支持 `timestamp_desc`、`timestamp_asc`、`latency_desc`、`latency_asc`、`tokens_desc`、`tokens_asc`、`cost_desc`、`cost_asc`、`failed_first`。 |
| `search` | string | 无 | request ID、provider、model、endpoint、Home IP、username、masked key、credential label 的宽松搜索。 |
| `request_id` | string | 无 | 输入 8 位时按 request ID 字面后缀筛选，其他长度精确匹配。即使末 8 位相同，也会保留各请求的独立记录和完整 ID。 |
| `session_id` / `parent_session_id` / `root_session_id` | string | 无 | 会话层级筛选（支持原始会话名与确定性规范化 canonical UUIDv8 双向容错匹配）。 |
| `event_type` | string | 无 | 事件类型筛选。当前由 payload 中的 `event_type`/`type` 或 endpoint 派生，常见值为 `completion`、`response`、`message`、`embedding`、`stream`。 |
| `status` / `status_code` | string / integer | 无 | `success`、`failed` 或状态码筛选。 |
| `provider` / `model` | string | 无 | Provider 精确筛选，model 模糊筛选。 |
| `home_ip` | string | 无 | Home 节点筛选。 |
| `cpa_node` | string | 无 | 按结构化 CPA node ID、CPA IP、CPA label、CPA port 做模糊筛选；CPA payload 未上报时，Home 会尽量从可信 RESP/mTLS 运行时身份补齐。 |
| `credential_id` / `auth_index` | string | 无 | 执行凭证筛选。 |
| `user` | string | 无 | 用户名或用户 ID 搜索。 |
| `client_key` | string | 无 | client access key 的 masked/label/ID 搜索。 |
| `min_latency_ms` / `max_latency_ms` | integer | 无 | 延迟范围。 |

响应包含 `items`、`total`、`limit`、`offset` 和 `sort`。`items[]` 为请求事件对象，关键字段包括：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 稳定事件 ID，格式为 `evt_<usage_id>`。 |
| `session_id` / `parent_session_id` / `root_session_id` | string/null | 会话层级标识字段，用于追踪多轮对话与子 Agent 链路。 |
| `event_type` | string | 事件类型，优先来自 payload，缺失时由 endpoint 派生。 |
| `status` / `failed` / `status_code` / `upstream_status_code` | mixed | 请求成功/失败和 HTTP 状态。成功请求默认 `status_code=200`。 |
| `provider` / `model` / `original_model` / `model_alias` / `endpoint` | mixed | 模型和路由信息。 |
| `runtime.home_ip` / `runtime.home_port` / `runtime.home_id` | mixed | 写入 usage 的 Home 节点；有端口时 `home_id` 为 `home_ip:home_port`。 |
| `runtime.cpa_node_id` / `runtime.cpa_ip` / `runtime.cpa_port` / `runtime.cpa_label` | mixed | CPA 归属信息；CPA payload 未上报时，Home 会从可信 RESP/mTLS 运行时身份补齐 CPA node ID/IP。 |
| `source` | string/null | CPA 上报的来源，与 `/usage/records` 相同。 |
| `credential` | object | 执行凭证类型、ID、auth index、provider、label、source 和脱敏 `api_key_preview`。 |
| `client` | object | 用户、client key ID/label、脱敏 `client_key_masked` 和 client IP。 |
| `error` | object | 脱敏错误状态、上游状态、原因、消息和 body preview。 |
| `tokens` / `performance` / `billing` | object | token、latency/TTFT/TPS 和 billing 关联信息。`tokens.input_tokens` 与 `tokens.output_tokens` 使用“用量观测接口通用约定”中的显示口径；列表、详情和导出返回相同数值。 |
| `token_breakdown` | object | 规范化 v2 互斥的 input/output/unclassified token 分组，与 `/usage/records` 返回的对象相同。仅当 `capabilities.usage_token_breakdown_v2=true` 时消费；否则读取旧版 `tokens` 计数器。 |
| `related.request_log` | object | request log 关联信息；可用时包含 `home_ip` 和 `home_port`。本地可用性按文件系统精确检查；远端 Home 在集群转发已配置时返回 `available=true` 和 download URL，表示可以尝试下载。 |

### GET `/request-events/filter-options`

返回请求事件筛选 UI 所需的紧凑选项列表。该接口接受与 `GET /request-events` 相同的筛选参数，忽略分页参数，并从筛选后的结果集中返回去重值。

响应字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `event_types` | array | 去重后的事件类型。 |
| `providers` | array | 去重后的 provider。 |
| `models` | array | 去重后的 model。 |
| `home_ips` | array | 去重后的 Home IP。 |
| `cpa_nodes` | array | 去重后的 CPA label、node ID 或 IP。 |
| `status_codes` | array | 去重后的 HTTP/上游状态码，以字符串返回，便于前端 select 控件使用。 |

### GET `/request-events/:id`

返回单条请求事件详情。`id` 接受 `evt_<usage_id>` 或原始 usage ID。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `include_payload` | boolean | `false` | 返回脱敏 payload summary；不会返回原始 payload。 |
| `include_logs` | boolean | `false` | 找到本地 request log 时返回最多 20 行脱敏日志片段。 |
| `include_related` | boolean | `false` | 兼容参数；事件对象始终包含 `related`。 |

响应包含 `event`、`payload_summary` 和 `log_excerpt`。`event` 与列表项同形；`payload_summary.body_preview` 当前固定为 `null`，避免暴露 request body。日志片段只读取本地文件；远端日志应通过 `related.request_log.download_url` 下载。

### GET `/request-events/export`

按当前筛选条件导出请求事件。支持 `format=csv` 和 `format=jsonl`，响应为 attachment，文件名分别为 `request-events.csv` 或 `request-events.jsonl`。

该接口接受与 `GET /request-events` 相同的筛选和排序参数，但忽略分页参数，最多导出 `10000` 条。导出字段是列表事件对象的展平脱敏摘要，包含 Home/CPA、credential、client、error、tokens、performance、billing 和 request log 关联字段。

### GET `/usage/realtime`

返回短窗口实时快照，适合管理面板短轮询。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `window_seconds` | integer | `900` | 统计窗口。 |
| `bucket_seconds` | integer | `60` | velocity bucket 大小。 |
| `group_by` | string | `model` | `model`、`provider`、`client_key`、`credential`。 |

除上述参数外支持汇总范围参数。响应包含 `velocity`、`latency_distribution` 和按 `group_by` 聚合的 `current_usage`。

### GET `/usage/health/providers`

返回 provider 维度最近窗口健康状态。支持 `window_seconds` 和汇总范围参数。

`items[]` 包含 `id`、`label`、`status`、`provider`、`recent_success_count`、`recent_failed_count`、`recent_error_rate`、`last_error_at`、`last_error_status`、`last_error_message`、`next_retry_at`、`avg_latency_ms` 和 `p95_latency_ms`。`next_retry_at` 来自执行凭证的 retry/cooldown 元数据，无法归因时为 `null`。`status` 为 `healthy`、`degraded`、`unavailable` 或 `unknown`。

### GET `/usage/health/credentials`

返回执行凭证维度最近窗口健康状态。参数与 provider health 相同，响应 `subject` 为 `credential`，`items[].credential_type` 来自 usage/auth 元数据。凭证 metadata 标记为 `disabled` 或 `unavailable` 时，`status` 优先返回该状态。

### GET `/request-logs`

返回 request log index。索引基于 usage 记录生成；本地记录在当前 Home 文件系统中检查，远端记录在集群转发已配置时标记为可路由。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `request_id` | string | 无 | 输入 8 位时按 request ID 字面后缀筛选，其他长度精确匹配。下载日志前应从候选记录中选择完整 `request_id`。 |
| `home_ip` | string | 无 | Home 节点筛选。 |
| `from` / `to` | string | 无 | 时间范围。 |
| `provider` / `model` | string | 无 | Provider/model 筛选。 |
| `status` / `status_code` | string / integer | 无 | 状态筛选。 |
| `limit` / `offset` | integer | `50` / `0` | 分页。 |
| `search` | string | 无 | 对 request ID、model、provider 和 status 做 DB 侧宽松搜索；纯数字时间戳或 `.log` 文件名搜索会在最多 `10000` 条基础记录内匹配本地文件名。 |

`items[]` 包含 `id`、`request_id`、`timestamp`、`home_ip`、`home_port`、`file_name`、`size_bytes`、`available`、`provider`、`model`、`status` 和 `download_url`。本地文件会返回精确的可用性、文件名和大小。远端记录在集群转发已配置时返回 `available=true` 和非空 `download_url`；当前 Home 不读取远端文件系统，因此 `file_name` 和 `size_bytes` 可以为 `null`。实际下载使用 `GET /observability/logs/requests/:id`，有 `home_port` 时 URL 会同时携带 `home_ip` 和 `home_port`。下载请求仍是最终结果：远端文件已删除时可返回 `404`，目标 Home 不可用时可返回 `502`。

### GET `/observability/usage/queue`

弹出最早排队的 usage records。

Query 参数：

| Query | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `count` | positive integer | `1` | 要弹出的记录数量。 |

输出示例：

```json
[
  {
    "request_id": "req-1",
    "executor_type": "CodexWebsocketsExecutor",
    "model": "gpt-5.5",
    "endpoint": "/v1/responses",
    "failed": false
  }
]
```

### GET / PUT `/observability/transaction-details`

GET 查询集群逐笔事务日志开关。PUT `{"enabled":true,"duration":600}` 临时开启，时长为 1–86400 秒，默认 600 秒。PUT `{"enabled":false}` 关闭。其他节点在下一次集群事件轮询时同步，节点重启不会重置集群到期时间。

两个接口均返回 `{"enabled":true,"effective":false,"expires_at":"2026-12-19T04:00:00Z"}`。`enabled` 表示集群开关是否仍在有效期内，`effective` 表示响应节点是否实际输出明细，只有全局 Debug 开启时才会生效。接口不会修改 Debug。关闭或到期时 `expires_at` 为 null。汇总及告警策略不变。

### GET `/observability/logs`

返回数据库 `log` 表中的应用日志记录。

返回的 `request_id` 为存储 ID 的末 8 位，不足 8 位时保持原样，因此现有运行日志界面无需修改前端即可显示短 ID。数据库和 usage 接口仍保留完整 request ID。不同日志记录可以有相同的显示 ID，列表行应使用各记录的 `id` 区分。

Query 参数：

| Query | 类型 | 说明 |
| --- | --- | --- |
| `home_ip` | string | 可选 Home node IP 过滤条件。 |
| `client_ip` | string | 可选 CPA client IP 过滤条件。 |
| `request_id` | string | 对存储 ID 的可选筛选。输入 8 位时按字面后缀筛选，其他长度精确匹配。返回所有匹配日志，响应中使用短显示 ID；`%` 和 `_` 不作为通配符。 |
| `level` | string | 可选日志级别过滤条件。 |
| `search` | string | 可选日志内容过滤条件，对 `line` 内容做大小写不敏感的包含匹配；设置后响应中会回显 `search` 字段，便于客户端识别后端是否支持。 |
| `after` | integer 或 RFC3339 | 可选 timestamp 下界。 |
| `before` | integer 或 RFC3339 | 可选 timestamp 上界。 |
| `anchor_id` | positive integer | 可选入库 ID 上界（包含，`id <= anchor_id`）。历史翻页时沿用服务端返回的值；该上界独立于日志时间顺序。 |
| `before_id` | positive integer | 可选向前翻旧游标记录 ID（不包含，按 `(timestamp DESC, id DESC)` 顺序获取更早日志）。 |
| `after_id` | positive integer | 可选向后追新游标记录 ID（不包含，按 `(timestamp DESC, id DESC)` 顺序获取更新日志）。 |
| `limit` | integer | 最大返回记录数；默认 `100`，最大 `1000`。 |
| `offset` | integer | 分页偏移量；默认 `0`。 |

游标分页仅适用于 v8 路由。不传 `anchor_id` 时，服务端读取日志表当前最大 ID，并通过 `anchor_id` 返回（整个日志表为空时省略）。该 ID 对应的记录可能不在当前过滤条件或当前页内，不能用返回的首条日志 ID 推算。历史翻页时将其与 `offset`，或 `before_id` 加 `offset=0` 一起传回，即可排除之后分配的新 ID，包括时间较早的迟到日志。所有过滤条件和游标边界取交集，结果始终按 `(timestamp DESC, id DESC)` 排序。`before_id`、`after_id` 表示不含边界的时间排序位置，不是单纯比较入库 ID。`total` 是应用全部条件后、应用 `limit` 和 `offset` 前的记录数，因此带 `before_id` 的响应表示剩余旧日志数，不是原列表总数。传入的 `before_id`、`after_id` 会在响应中回显。

单次请求的上界、总数、游标时间和记录使用同一数据库读取快照。ID 上界不跨请求保留数据库快照：删除日志、恢复数据库，以及 PostgreSQL 中已分配较小 ID 但稍后才提交的事务，仍可能改变范围内的数据。时间游标用于按时间顺序导航，单独使用 `after_id` 不保证获取时间更早的迟到日志。

游标 ID 必须处于数据库有符号 64 位 ID 范围内，同时不能超过服务端 `uint` 范围。非法值返回 HTTP `400`，错误码为 `invalid_anchor_id`、`invalid_before_id` 或 `invalid_after_id`。`before_id` 或 `after_id` 对应的记录不存在时，返回 HTTP `409` 和 `log_cursor_expired`；客户端应刷新列表并重新开始分页，不应反复重试原游标。数据库读取失败返回 HTTP `500` 和 `log_load_failed`。即使对应记录被删除，`anchor_id` 仍可作为 ID 上界使用。

输出示例：

```json
{
  "logs": [
    {
      "id": 1,
      "timestamp": "2026-05-29T01:02:03Z",
      "client_ip": "10.0.0.5",
      "request_id": "req-1",
      "home_ip": "192.0.2.10",
      "level": "warn",
      "line": "[2026-05-29 09:02:03] [req-1] [warn] message",
      "created_at": "2026-05-29T01:02:04Z"
    }
  ],
  "anchor_id": 1,
  "total": 1,
  "limit": 100,
  "offset": 0
}
```

### DELETE `/observability/logs`

删除共享数据库 `log` 表中的全部应用日志记录。在集群部署中，此操作会清除所有 Home 和 CPA 节点的记录，但不会删除或截断本地日志文件。响应字段 `removed` 表示删除的数据库记录数。

输入：无。

输出示例：

```json
{
  "success": true,
  "message": "Logs cleared successfully",
  "removed": 3
}
```

### GET `/observability/logs/errors`

当详细 request logging 禁用时列出 `error-*.log` 文件；详细 request logging 启用时返回空列表。

输入：无。

输出示例：

```json
{
  "files": [
    {
      "name": "error-2026-05-27.log",
      "size": 2048,
      "modified": 1779876000
    }
  ]
}
```

### GET `/observability/logs/errors/:name`

下载 request error log 文件。

Path 参数：

| Path | 类型 | 说明 |
| --- | --- | --- |
| `name` | string | 文件名必须以 `error-` 开头并以 `.log` 结尾；拒绝 slash。 |

输出：文件附件。

### GET `/observability/logs/requests/:id`

从对应 Home 本机 `logs` 目录下载 request log 文件。`home_ip` 用来指明文件属于哪台 Home，可选 `home_port` 用于区分共享同一 IP 的多个 Home 节点；当目标不是当前 Home 时，当前 Home 会通过内部 mTLS-only cluster route 转发到目标 Home。文件按 request ID 匹配，文件系统仍是事实来源，所以文件已被删除时返回 `404`。

存储和 usage 关联仍使用完整 request ID。下载时，完整 ID 和短显示 ID 统一以 `<id>.log` 作为文件名的字面后缀匹配。多个文件匹配时，Home 返回修改时间最新的文件。

Path 参数：

| Path | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 存储的完整 request ID 或 8 位显示 ID；拒绝 slash。 |

Query 参数：

| Query | 类型 | 说明 |
| --- | --- | --- |
| `home_ip` | string | 必填 request log 所属 Home node IP。 |
| `home_port` | integer | 可选 Home node 端口。多个 Home 可能共享同一 IP 时建议传入。 |

输出：文件附件。

## 模型

### GET `/models?scope=available|static`

可用模型包含 `route_source`。凭证注册的路由使用 `credential`，已启用的 ACP 插件发布的路由使用 `acp`。ACP 模型的 `id` 是公开 ID，唯一的 `billing_models` 项给出插件 ID 和完整注册模型 ID。同名凭证别名优先，即使计费身份也相同，该路由仍返回 `route_source: "credential"`。静态目录省略该字段。

可用模型在 v8 响应中额外包含 `billing_models`，元素为 `{"provider": "z-ai", "model": "glm-5.3-flash"}`。这些计价身份按凭证使用实际调度解析器生成，去重后按供应商和模型排序。公开 `id`（例如 `team/MY-MODEL`）可能对应多个上游模型，同一供应商下也可能存在多个映射。模型价格编辑器应使用这些组合，不能把公开别名或合并后的 `name` 当作计价模型。空数组表示未解析到可靠身份，不应回退猜测。

Copilot 和 Devin 的 v8 静态目录也返回 `billing_models`。例如，Copilot 的静态 `id` 为 `claude-fable-5`，对应的计价组合为 `{"provider":"copilot","model":"copilot/claude-fable-5"}`。Devin 的 `swe-2` 对应 `devin/swe-2`。价格编辑器按计价组合合并静态目录和可用路由。旧版 Home 省略该字段时，编辑器可为这两家的静态原生 ID 补上供应商前缀。其他静态模型沿用 `(providers[], id)`。此元数据不会修改已有价格规则或历史账单。

从当前 runtime registry 或静态模型目录返回模型定义。

每个模型都包含 `providers`，其值是 `usage.provider` 和 Billing 模型价格规则使用的权威
provider 标识。客户端必须按每个 `(provider, model)` 组合生成一个候选项，不能从 `type`、
`owned_by` 或静态目录分组名称推导 Billing provider。
如果模型记录缺少 `providers` 或数组为空，客户端必须忽略该记录，因为它没有安全的 Billing
匹配标识。

Provider 实现必须把所有可能写入 `usage.provider` 的 executor 标识，以相同的归一化 provider
key 注册到 runtime registry。新增或重命名 executor 标识时，必须同步更新 registry 映射和本模型
契约。

Query 参数：

| Query | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `scope` | string | 否 | `available` 返回当前 active credentials 已注册的模型；`static` 返回静态模型定义。默认：`available`。Alias：`source`、`mode`、`type`。 |
| `channel` | string | 否 | 仅用于静态模型，筛选单个 channel。Alias：`provider`。 |

支持的 `scope` alias：

| 值 | 行为 |
| --- | --- |
| `available`, `active`, `current` | 返回当前 runtime 可用模型。 |
| `static`, `all-static`, `definitions` | 返回静态模型定义。 |

可用模型输出示例：

```json
{
  "scope": "available",
  "models": [
    {
      "id": "gpt-5.5",
      "object": "model",
      "created": 1704067200,
      "owned_by": "openai",
      "type": "openai",
      "providers": ["codex"],
      "display_name": "GPT-5.5"
    }
  ]
}
```

静态模型输出示例：

```json
{
  "scope": "static",
  "models": {
    "codex-pro": [
      {
        "id": "gpt-5.5",
        "object": "model",
        "created": 1704067200,
        "owned_by": "openai",
        "type": "openai",
        "providers": ["codex"],
        "display_name": "GPT-5.5"
      }
    ]
  }
}
```

可用模型元数据会反映凭证持久化后的 `display-name`、正数 `max-context-length` 和显式 `thinking`。OpenAI 兼容模型还会公布配置的输入/输出模态，`image` 为 true 时类型为 `openai-image`；OAuth 别名的 `display-name` 覆盖也会进入运行时目录。Thinking levels 会规范化，业务模型 JSON 仍使用 `zero_allowed` / `dynamic_allowed`，不同于配置树的连字符键名。静态查询描述内置目录，不应用各凭证的覆盖值。

### GET `/routing/model-definitions/:channel`

返回指定 channel 的静态模型 metadata。对于 `antigravity` 以及启用了 OAuth 插件动态模型发现的 channel，还会将活跃凭证动态发现的排除前原生候选模型与静态或插件声明条目合并，并保留已有静态元数据。
返回的模型记录同样包含上文所述的权威 `providers` 字段。
对于 `copilot` 和 `devin`，返回的模型 `id` 会带有命名空间前缀（`copilot/<id>`、`devin/<id>`），与 OAuth 排除规则和别名规则（应用别名与凭证前缀前）保持一致。

支持的 channel：

```text
claude
gemini
gemini-interactions
vertex
codex
codex-free
codex-team
codex-plus
codex-pro
kimi
kimi-ai
antigravity
xai
x-ai
grok
copilot
devin
meta
muse
```

Path 或 query 参数：

| Path/query | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `channel` | string | 是 | Channel 名称。`x-ai` 和 `grok` 是 `xai` 的别名，`muse` 是 `meta` 的别名；`kimi-ai` 使用 Kimi 目录并保留独立 provider 身份。 |

输出示例：

```json
{
  "channel": "codex",
  "models": [
    {
      "id": "gpt-5.5",
      "object": "model",
      "created": 1704067200,
      "owned_by": "openai",
      "type": "openai",
      "display_name": "GPT-5.5",
      "name": "gpt-5.5",
      "version": "gpt-5.5",
      "description": "",
      "inputTokenLimit": 0,
      "outputTokenLimit": 0,
      "supportedGenerationMethods": [],
      "context_length": 0,
      "max_completion_tokens": 0,
      "supported_parameters": [],
      "supportedInputModalities": ["TEXT"],
      "supportedOutputModalities": ["TEXT"],
      "thinking": {
        "min": 0,
        "max": 24576,
        "zero_allowed": true,
        "dynamic_allowed": true,
        "levels": ["low", "medium", "high"]
      }
    }
  ]
}
```

未知 channel 输出：

```json
{ "error": "unknown channel", "channel": "bad-channel" }
```

## Channel Groups

渠道组限制客户端 API Key 可以使用的凭证。空 `channels` 数组通常不增加限制。专属 Key 始终只绑定原凭证，私有池 Key 仅限同一用户的私有凭证。两者在最后一个渠道组被删除时都会暂停使用。

客户端通过 CPA 使用 API key 获取模型列表时，只展示该 key 的凭证范围和模型范围内、由已启用凭证注册的模型，并应用模型明细的专属 channel 绑定。两类范围取交集；受限范围内没有匹配凭证或模型时，Home 返回空模型目录，不会回退到完整列表。CPA 收到 Home 的合法空模型目录时，按客户端协议返回 HTTP 200 和空列表。鉴权失败、权限查询失败和目录响应格式异常仍返回错误，不会转换成空列表。权限查询失败时返回错误。过滤先于模型去重和能力汇总，短暂冷却或并发占满不会使原本有权访问的模型从列表中消失。管理端模型目录保持不变。

### GET `/channel-groups`

输出示例：

```json
{
  "channel_groups": [
    {
      "id": 1,
      "channel_name": "team-a",
      "disabled": false,
      "enabled": true,
      "created_at": "2026-05-27T10:00:00Z",
      "updated_at": "2026-05-27T10:00:00Z",
      "deleted_at": null
    }
  ]
}
```

### GET `/channel-groups/:id`

返回单个 channel group：

```json
{
  "channel_group": {
    "id": 1,
    "channel_name": "team-a",
    "disabled": false,
    "enabled": true,
    "created_at": "2026-05-27T10:00:00Z",
    "updated_at": "2026-05-27T10:00:00Z",
    "deleted_at": null
  }
}
```

### POST `/channel-groups`

创建 channel group。

输入示例：

```json
{
  "channel_name": "team-a",
  "disabled": false
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `channel_name` | string | 是 | Group 名称；也接受 `name`。 |
| `disabled` | boolean | 否 | 禁用状态，默认 `false`。 |
| `enabled` | boolean | 否 | `disabled` 的反向 alias；如果同时传入，二者必须一致。 |

输出：`{ "channel_group": ... }`。

### PUT/PATCH `/channel-groups/:id`

更新 channel group。请求字段同 `POST /channel-groups`，所有字段均可选。

输出：`{ "channel_group": ... }`。

### DELETE `/channel-groups/:id`

Home 在同一事务中软删除渠道组及其明细，并从 API Key 和模型明细的 `channels` 移除该组 ID。普通 Key 在最后一个渠道被删除后恢复继承。专属 Key 或私有池 Key 的最后一个渠道被删除后，该 Key 暂停使用。模型明细的最后一个渠道被删除时，该明细的 `channels_removed` 为 `true`，无法再为专属 Key 或私有池 Key 放行该模型。管理员可显式重新设置相应渠道来恢复。保留其他绑定和禁用的分组。绑定变更会发布配置事件并刷新本地运行时配置。

升级后的启动迁移也会清理历史上已软删除凭证范围的残留引用，不会静默移除未知范围 ID。

输出：

```json
{ "status": "ok" }
```

### GET `/channel-group-credential-candidates`

列出可供绑定编辑器展示的 OAuth 凭证和提供商 API 密钥。每项具有可直接作为绑定 `auth_id` 提交的规范 ID、显示名称、可选的 `provider` 和 `state`。已删除的凭证和身份不一致的旧记录会被排除。已禁用或暂不可用的凭证带有状态，可用于解释为何无法选择。

```json
{ "credential_candidates": [{ "auth_id": "auth-db-id", "display_name": "Team A", "provider": "codex" }] }
```

### GET `/channel-group-details`

列出 channel group detail rows。

Query 参数：

| Query | 类型 | 说明 |
| --- | --- | --- |
| `channel_group_id` | integer | 按 group ID 过滤；也接受 `channel-group-id`、`group_id`、`group-id`。 |
| `auth_id` | string | 按 auth ID 过滤；也接受 `auth-id`。 |
| `include` | string | 传入 `credential` 时附带每条绑定的凭证摘要。 |

输出示例：

```json
{
  "channel_group_details": [
    {
      "id": 10,
      "channel_group_id": 1,
      "auth_id": "auth-db-id",
      "created_at": "2026-05-27T10:00:00Z",
      "updated_at": "2026-05-27T10:00:00Z",
      "deleted_at": null
    }
  ]
}
```

带上 `include=credential` 时，每行增加 `credential`，对象字段与候选列表相同。仅当绑定的原始 `auth_id` 与凭证表的 `uuid`、`id` 和 `index` 完全一致时才解析。名称优先取凭证标签，其次为兼容提供商名称，邮箱标签会脱敏，缺少名称时显示原始 ID。状态按优先级为 `deleted`、`disabled`、`unavailable`，未设置表示没有这些标记；调度还取决于请求与运行时策略。凭证的删除状态独立于绑定行的 `deleted_at`。

已完成查询但无法确认身份时，`credential` 为 `null`。若摘要查询出错，仍返回绑定行，同时省略各行的 `credential` 并在响应顶层设置 `credential_metadata_unavailable: true`。未请求摘要或旧版服务忽略该参数时，响应沿用基础格式。

### GET `/channel-group-details/:id`

支持与列表接口相同的 `include=credential` 参数和摘要状态。

返回单个 detail row：

```json
{
  "channel_group_detail": {
    "id": 10,
    "channel_group_id": 1,
    "auth_id": "auth-db-id",
    "created_at": "2026-05-27T10:00:00Z",
    "updated_at": "2026-05-27T10:00:00Z",
    "deleted_at": null
  }
}
```

### POST `/channel-group-details`

创建 channel group 到 auth 的绑定。

输入示例：

```json
{
  "channel_group_id": 1,
  "auth_id": "auth-db-id"
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `channel_group_id` | integer | 是 | 已存在的 channel group ID。 |
| `auth_id` | string | 是 | Auth record ID。 |

输出：`{ "channel_group_detail": ... }`。

### PUT/PATCH `/channel-group-details/:id`

更新 detail row。

输入示例：

```json
{
  "channel_group_id": 2,
  "auth_id": "other-auth-id"
}
```

所有字段均可选；如果传入 `channel_group_id`，必须大于 `0`。

输出：`{ "channel_group_detail": ... }`。

### DELETE `/channel-group-details/:id`

软删除 detail row。

输出：

```json
{ "status": "ok" }
```

## Model Groups

模型组限制客户端 API Key 可以使用的模型。空 `model_groups` 数组通常不增加模型限制。`model_groups_removed` 为 `true` 的专属 Key 和私有池 Key 仍暂停使用。

每条 model group detail 还可以通过 `channels` 指定允许执行该模型的 channel group IDs。`channels` 为空或省略时继承客户端 API key 原有的凭证范围，保持旧行为不变。非空时，Home 会解析这些 channel groups 中已启用的凭证，并按 auth ID 与 API key 自身的 `channels` 凭证范围取交集；如果 API key 不限制凭证，则直接应用模型级范围。最终凭证集合为空时调度会 fail closed，不会回退为无限制凭证。

同一模型出现在一个 API key 选中的多个 model groups 中时，Home 会合并所有非空的模型级 `channels`；空绑定不会取消显式限制。禁用或删除的 model/channel group 不会贡献可用凭证。

### GET `/model-groups`

输出示例：

```json
{
  "model_groups": [
    {
      "id": 1,
      "group_name": "premium-models",
      "disabled": false,
      "enabled": true,
      "created_at": "2026-05-27T10:00:00Z",
      "updated_at": "2026-05-27T10:00:00Z",
      "deleted_at": null
    }
  ]
}
```

### GET `/model-groups/:id`

返回单个 model group：

```json
{
  "model_group": {
    "id": 1,
    "group_name": "premium-models",
    "disabled": false,
    "enabled": true,
    "created_at": "2026-05-27T10:00:00Z",
    "updated_at": "2026-05-27T10:00:00Z",
    "deleted_at": null
  }
}
```

### POST `/model-groups`

创建 model group。

输入示例：

```json
{
  "group_name": "premium-models",
  "disabled": false
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `group_name` | string | 是 | Group 名称；也接受 `name`。 |
| `disabled` | boolean | 否 | 禁用状态，默认 `false`。 |
| `enabled` | boolean | 否 | `disabled` 的反向 alias；如果同时传入，二者必须一致。 |

输出：`{ "model_group": ... }`。

### PUT/PATCH `/model-groups/:id`

更新 model group。请求字段同 `POST /model-groups`，所有字段均可选。

输出：`{ "model_group": ... }`。

### DELETE `/model-groups/:id`

软删除 model group 及其 details，并在同一事务中从 API key 的 `model_groups` 中移除该 ID，包括软删除 key 中的引用。保留其他绑定、密钥身份及用户归属。移除最后一个模型组后，普通 Key 恢复原有的无模型组限制行为。专属 Key 和私有池 Key 暂停使用，直到管理员显式重新设置模型组。绑定发生变化时发布配置事件，并刷新本地运行时配置。禁用但未删除的范围不会被移除。

升级后的启动迁移也会清理历史上已软删除模型范围的残留引用，不会静默移除未知范围 ID。

输出：

```json
{ "status": "ok" }
```

### GET `/model-group-details`

列出 model group detail rows。

Query 参数：

| Query | 类型 | 说明 |
| --- | --- | --- |
| `model_group_id` | integer | 按 model group ID 过滤；也接受 `model-group-id`、`group_id`、`group-id`。 |
| `model_id` | string | 按 canonical model ID 过滤；也接受 `model-id`。匹配不区分大小写，并忽略查询值或旧存量记录末尾的请求选项 suffix。 |

输出示例：

```json
{
  "model_group_details": [
    {
      "id": 10,
      "model_group_id": 1,
      "model_id": "gpt-5.5",
      "channels": [2, 3],
      "created_at": "2026-05-27T10:00:00Z",
      "updated_at": "2026-05-27T10:00:00Z",
      "deleted_at": null
    }
  ]
}
```

### GET `/model-group-details/:id`

返回单个 detail row：

```json
{
  "model_group_detail": {
    "id": 10,
    "model_group_id": 1,
    "model_id": "gpt-5.5",
    "channels": [2, 3],
    "created_at": "2026-05-27T10:00:00Z",
    "updated_at": "2026-05-27T10:00:00Z",
    "deleted_at": null
  }
}
```

### POST `/model-group-details`

创建 model group 到 model ID 的绑定。

输入示例：

```json
{
  "model_group_id": 1,
  "model_id": "gpt-5.5",
  "channels": [2, 3]
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `model_group_id` | integer | 是 | 已存在的 model group ID。 |
| `model_id` | string | 是 | 该 group 允许的 canonical 模型 ID。写入时会移除末尾的 `(high)` 等请求选项 suffix；suffix 不属于模型身份。 |
| `channels` | array of positive integer | 否 | 允许执行该模型的 channel group IDs；ID `0` 会返回 HTTP `400`；为空或省略时继承 API key 的凭证范围。 |

输出：`{ "model_group_detail": ... }`。

### PUT/PATCH `/model-group-details/:id`

更新 detail row。

输入示例：

```json
{
  "model_group_id": 2,
  "model_id": "gpt-5.5-mini",
  "channels": [4]
}
```

所有字段均可选；如果传入 `model_group_id`，必须大于 `0`。传入 `channels: []` 会移除模型级凭证限制，恢复继承行为。

输出：`{ "model_group_detail": ... }`。

### DELETE `/model-group-details/:id`

软删除 detail row。

输出：

```json
{ "status": "ok" }
```

## OAuth 模型规则

### `/config/oauth/excluded-models`

`GET` 直接返回按 provider 索引的对象。`PUT` 替换整个对象；`PATCH` 合并 provider，但整体替换提交的各 provider 列表。请求体形如：

```json
{ "claude": ["claude-opus-4.5"], "codex": ["*-preview"], "acp": ["agy/*-preview"] }
```

`PUT /config/oauth/excluded-models/claude` 接收原始字符串数组。`DELETE /config/oauth/excluded-models/claude` 只删除该 provider；删除 `/config/oauth/excluded-models` 则移除整个映射。这些规则作用于 OAuth/文件凭证，上游 API Key 分组使用自己的 `excluded-models`。配置了非空凭证级 `excluded_models` 的凭证使用自己的规则而不是这里的全局规则；其余凭证在配置重新加载后即生效，无需改写凭证。

`acp` 项同时控制所有 ACP 插件的模型目录和本地调度，对所有客户端 API key 生效。匹配规则见[插件商店](#plugin-store)。

升级说明：旧版本 Home 在保存 OAuth 凭证时会把这些全局规则合并写入凭证。数据库版本 7 的启动迁移会按每个 OAuth 凭证自己的 `excluded_models` 重新生成已存储的排除规则，清除这些合并副本。已存储的非法 `excluded_models` 不会阻塞迁移：与运行时加载一致，保留合法规则，忽略非法项并记录警告。本次升级必须停机：启动新版本前先停掉所有旧版本 Home 节点，不要让新旧版本同时连接同一个数据库。仍在运行的旧节点可能把合并副本写回，而 PostgreSQL 之后不会再次执行该迁移。

### `/config/oauth/model-alias`

`GET` 直接返回按 channel 索引的对象。`PUT` 替换整个对象；`PATCH` 合并 channel 并整体替换提交的 channel 数组：

```json
{
  "claude": [
    {
      "name": "claude-sonnet-4",
      "alias": "sonnet",
      "display-name": "Team Sonnet",
      "fork": true,
      "force-mapping": true
    }
  ]
}
```

| 字段 | 类型 | 含义 |
| --- | --- | --- |
| `name` | string | 上游模型标识。 |
| `alias` | string | 客户端模型标识。 |
| `display-name` | string | 可选目录显示名，去除首尾空白；为空时保留上游显示名。 |
| `fork` | boolean | 保留原模型，同时增加别名。 |
| `force-mapping` | boolean | 响应模型字段使用映射后的上游名称。 |

修改单个 channel 时，向 `/config/oauth/model-alias/claude` 提交原始别名数组；删除时对该路径执行 `DELETE`。v8 不使用 v0 的 `items`、`channel`、`provider`、`aliases` 包装。写入成功返回 `{"status":"ok","config-version":8}`。与其他配置树接口一致，`null` 保留为值，不表示删除。

对于带命名空间的渠道（`copilot`、`devin`），排除规则与别名 `name` 均使用公开的 provider 限定源名（例如 `copilot/gpt-5.3-codex`、`devin/swe-2`），`alias` 按配置原样发布（Home 不会自动补 `copilot/` 或 `devin/` 前缀；如需发布 `copilot/friendly`，请显式配置 `alias: "copilot/friendly"`）。凭据前缀在别名之后应用：可选前缀下，显式别名与前缀副本同名时显式别名优先；开启 `force-model-prefix` 时只发布加过凭据前缀的路由。启用 `force-mapping: true` 时，响应名使用配置的原始 `alias`（保留 `alias` 中显式写入的前缀，不含凭据前缀）。

当下游请求使用了已通过别名发布的上游模型 ID 时，Home 可能在 `auth_not_found` 或 `model_not_found` 错误中附加最多三个可见的对外模型 ID，包括因缺少价格而拒绝的请求。提示覆盖 API Key 和 OAuth 别名，包含必要的凭据前缀，并遵守客户端 Key 的凭据、模型及模型专属渠道权限。禁用凭据、未发布或被排除的模型不会出现在提示中；权限查询失败时省略提示。错误码和路由规则保持不变。

## 配置字段参考

以下路径使用 v8 配置布局。`/config` 和 `/config.yaml` 支持普通设置及上游 provider 凭证；OAuth auth 文件使用 `/credentials`，客户端访问密钥使用 `/access/api-keys`。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `server.host` | string | 服务绑定 host/interface。 |
| `server.port` | integer | Home 下发的 CPA 服务监听端口；省略时默认为 `8317`。 |
| `server.allow-host` | array of string | RESP client IP allowlist；空列表表示允许所有 host。 |
| `server.tls.enable` | boolean | 启用 HTTPS。 |
| `server.tls.cert` | string | TLS certificate 路径。 |
| `server.tls.key` | string | TLS private key 路径。 |
| `server.trusted-proxies` | array of string | 允许提供转发客户端地址的明确反向代理 IP/CIDR 列表；空列表表示全部不信任，trust-all 网段会被拒绝，修改后需重启。 |
| `management.allow-remote` | boolean | 为 `true` 时允许非 localhost Management API 请求。 |
| `management.secret-key` | string | Management key；本地配置模式下明文会在启动时 hash。 |
| `management.disable-control-panel` | boolean | 禁用内嵌 panel routes：`/`、`/index.html`、`/management.html`、`/user.html`、`/assets/*`。 |
| `management.disable-auto-update-panel` | boolean | 兼容旧配置的字段；内嵌 panel assets 不会在运行时更新。 |
| `management.panel-github-repository` | string | 兼容旧配置的内嵌 panel 源仓库字段。 |
| `user-email.enabled` | boolean | 邮件配置全部有效时启用已验证邮箱注册与密码找回。 |
| `user-email.public-user-url` | string | verify/reset 链接使用的绝对公开用户面板 URL；生产环境要求 HTTPS。 |
| `user-email.from-address` | string | 不带 display name 的 SMTP envelope/header 邮箱。 |
| `user-email.from-name` | string | 用户邮件的可选安全 display name。 |
| `user-email.sender.type` | string | 邮件 sender 类型；当前仅支持 `smtp`。 |
| `user-email.sender.smtp.host` | string | SMTP host；非回环地址必须启用 STARTTLS。 |
| `user-email.sender.smtp.port` | integer | SMTP 端口；不支持 implicit TLS 的 `465` 端口。 |
| `user-email.sender.smtp.username` | string | 可选 SMTP username。 |
| `user-email.sender.smtp.password-env` | string | 保存 SMTP 密码的环境变量名；secret 不写入 config。 |
| `user-email.sender.smtp.starttls` | boolean | 要求使用 TLS 1.2 或更高版本的 STARTTLS。 |
| `user-email.verification-token-ttl` | string | 验证 token 的正数 Go duration。 |
| `user-email.reset-token-ttl` | string | 密码重置 token 的正数 Go duration。 |
| `oauth.auth-dir` | string | 凭证导入导出目录，不是 Home 运行时存储后端。 |
| `requests.proxy-url` | string | 全局出站代理 URL。 |
| `requests.tls-handshake-timeout-seconds` | integer | 以秒为单位限制 CPA 共享 uTLS 客户端的上游 TLS 握手。同时作用于 Claude Code Anthropic 传输和 Chrome ChatGPT/Codex 传输；计时从 TCP/代理连接建立返回后开始，不限制拨号或代理 CONNECT。默认 `0` 表示禁用。 |
| `multimedia.disable-image-generation` | boolean or `"chat"` / `"passthrough"` | `false` 启用图像生成；`true` 全局禁用；`"chat"` 在非图像接口禁用图像生成；`"passthrough"` 不注入也不移除这些接口的 `image_generation`，并保留专用图像接口。 |
| `routing.force-model-prefix` | boolean | 对带 prefix 的凭证要求显式模型 prefix。 |
| `observability.logs.request-log` | boolean | 启用详细 request logging。 |
| `access.api-keys` | array of string | 运行时客户端密钥表的字符串列表投影；替换会移除省略的 key。所有者、分组和限制使用 `/access/api-keys` 管理。 |
| `requests.passthrough-headers` | boolean | 将上游响应头透传给下游客户端。 |
| `requests.streaming.keepalive-seconds` | integer | SSE heartbeat 间隔秒数；`<=0` 禁用。 |
| `requests.streaming.bootstrap-retries` | integer | Streaming 首字节前重试次数；`<=0` 禁用。 |
| `requests.streaming.send-keepalive-before-ft` | boolean | 当 `keepalive-seconds > 0` 时，是否在收到首个 token 前发送 SSE heartbeat。 |
| `requests.nonstream-keepalive-interval` | integer | 非 streaming 响应的空行 keepalive 间隔秒数。 |
| `observability.logs.debug` | boolean | 启用 debug logging/features。 |
| `observability.pprof.enable` | boolean | 启用 pprof server。 |
| `observability.pprof.addr` | string | pprof listen address。 |
| `server.commercial-mode` | boolean | 高并发下减少高开销 middleware 行为。 |
| `observability.logs.logging-to-file` | boolean | 将 app logs 写入文件而非 stdout。 |
| `observability.logs.logs-max-total-size-mb` | integer | 每台 Home 和 CPA 节点各自的本地日志文件总大小上限（MB）；`0` 禁用清理。每台 Home 启动时及之后每分钟读取集群同步后的最新配置，检查自己的 `logs/` 目录，优先删除最旧的 `.log`/`.log.gz` 文件。不限制数据库记录或容器 stdout 日志。 |
| `observability.logs.error-logs-max-files` | integer | request error log 文件保留数量。 |
| `plugins.enabled` | boolean | 在 Home 和下游 CPA 节点启用受信任的进程内插件。 |
| `plugins.dir` | string | 每个节点本地插件产物目录。 |
| `plugins.store-sources` | array of string | 额外插件商店 registry URL；内置官方 registry 始终包含。 |
| `plugins.configs` | object | 以插件 ID 为 key 的单插件配置。插件商店安装会在插件条目下写入固定 `store` manifest；Home-mode CPA 节点根据该 manifest 下载产物，Home 仅在显式设置 `load-in-home: true` 时下载并加载。 |
| `observability.usage.usage-statistics-enabled` | boolean | 启用内存 usage aggregation。Home 在 v8 写入及下游 CPA 配置中将其规范化为 `true`。 |
| `observability.usage.redis-usage-queue-retention-seconds` | integer | Usage queue 保留窗口；默认 `60`，最大 `3600`。 |
| `routing.cooldown.disable-cooling` | boolean | 普通请求错误（包括 API Key 401 和 `model_not_supported`）及 429 配额错误不会触发 Home 冷却；凭证/provider 的显式设置优先于全局值。强制冷却规则仍然生效；禁用冷却不会绕过凭证刷新或重新启用已禁用的凭证。该值仅作用于 Home，会持久化并在重载时生效；发送给下游 CPA 的配置会独立强制为 `true`。 |
| `oauth.auth-auto-refresh-workers` | integer | 覆盖 auth auto-refresh worker 数量。 |
| `routing.retry.request-retry` | integer | 由 CPA 执行层使用：首轮凭证遍历因 HTTP 403、408、429、500、502、503 或 504 耗尽后允许的额外重试轮数。第 `0` 轮是首轮；第 `r` 个额外轮只允许有效 `request-retry` 至少为 `r` 的凭证。凭证/provider 的显式非负覆盖优先；未设置或负值继承全局值，显式 `0` 只允许第 `0` 轮。Home 返回的 `request_retry` 是当前候选集合的最大值，仅作为 CPA 请求级外层上限；每轮凭证资格由 Home 单独过滤。新的 CPA-to-Home RESP payload 在首轮显式携带 `retry_round: 0`，额外轮次依次递增，并排除当前轮已尝试凭证；未携带这些字段的旧 payload 为兼容旧 CPA，仍使用 count 上限。 |
| `routing.retry.max-retry-credentials` | integer | 完成轮次过滤后，每个凭证重试轮最多尝试的不同凭证数；`<=0` 表示该轮尝试所有可用凭证。因该上限跳过的凭证仍按其有效重试窗口老化，因此该设置不保证每个凭证实际获得配置的重试次数。 |
| `routing.retry.max-retry-interval` | integer | CPA 开始新一轮凭证重试前允许等待的最大剩余冷却秒数。只有至少一个合格凭证会在该阈值内恢复时才会等待；剩余冷却时间超过该阈值的凭证不会触发该轮重试。`<=0` 仅允许无需等待冷却即可立即开始的轮次。 |
| `quota-exceeded.switch-project` | boolean | Gemini quota error 时切换 project。 |
| `quota-exceeded.switch-preview-model` | boolean | Quota error 时切换到 preview model。 |
| `oauth.providers.antigravity.antigravity-credits` | boolean | Claude 最后兜底使用 Antigravity credits。 |
| `routing.strategy` | string | `round-robin`、`weighted-round-robin` 或 `fill-first`。 |
| `routing.session-affinity` | boolean | 数据库支持的会话粘性凭证路由，使用同一数据库的 Home 节点共享绑定。绑定保留至空闲过期，不因配置重载或进程重启丢失；凭证不可用时可重新选择。需升级所有 Home 节点才能保证集群一致性。 |
| `routing.session-affinity-ttl` | string | 会话与凭证绑定的空闲超时，成功派发后续期，默认 `1h`。 |
| `routing.session-affinity-subagents` | optional boolean | 控制 Home 中尚无有效绑定的子会话是否继承父凭证。普通子会话仅在同 provider、同模型内继承；Guardian 请求（`X-Openai-Subagent: guardian`，大小写不敏感）可跨模型继承父会话在合格真实 provider 上最近的有效选择，已有子绑定优先。默认 `true`；关闭 `session-affinity` 时忽略。设为 `false` 后使用普通凭证选择，不清除已有子绑定，也不禁用 fork、compaction 和消息哈希回退；不保证选中的凭证一定与父会话不同。配置重载后生效，集群需升级全部 Home 节点。原始请求头不含 fork/compaction 标记时，CPA 必须通过 `node_kind` / `X-Node-Kind` 转发。 |
| `oauth.providers.antigravity.signature-cache-enabled` | boolean pointer | 启用 Antigravity thinking signature cache validation。 |
| `oauth.providers.antigravity.signature-bypass-strict` | boolean pointer | 控制 Antigravity signature bypass 严格程度。 |
| `oauth.providers.antigravity.sensitive-words` | array of string | 在 system instructions 中进行混淆的敏感词列表。 |
| `oauth.providers.antigravity.sensitive-words-replace` | object string to string | 在 system instructions 中按目标字符串替换为字面量文本的映射（空字符串表示删除匹配短语）。 |
| `oauth.providers.antigravity.sensitive-patterns-replace` | `{pattern, replacement}` 数组 | 在 system instructions 中按顺序执行的 Go RE2 正则替换规则（`replacement` 为空字符串表示删除匹配内容）。 |
| `api-keys.gemini` | 分组数组 | 上游 gemini 分组，每组包含 `keys`；见上游 API Key 配置章节。 |
| `api-keys.interactions` | 分组数组 | 上游 interactions 分组，每组包含 `keys`；见上游 API Key 配置章节。 |
| `api-keys.codex` | 分组数组 | 上游 codex 分组，每组包含 `keys`；见上游 API Key 配置章节。 |
| `api-keys.codex[].models[].support-configuration-update` | boolean | 仅为该配置模型启用 Responses `configuration_update`；默认值为 `false`。 |
| `api-keys.xai` | 分组数组 | 上游 xai 分组，每组包含 `keys`；见上游 API Key 配置章节。 |
| `api-keys.meta` | 分组数组 | 上游 meta 分组，每组包含 `keys`；见上游 API Key 配置章节。 |
| `oauth.providers.codex.header-defaults.user-agent` | string | 默认 Codex User-Agent。 |
| `oauth.providers.codex.header-defaults.beta-features` | string | 默认 Codex websocket beta features header。 |
| `api-keys.claude` | 分组数组 | 上游 claude 分组，每组包含 `keys`；见上游 API Key 配置章节。 |
| `upstream.claude.header-defaults.user-agent` | string | 默认 Claude User-Agent。 |
| `upstream.claude.header-defaults.package-version` | string | 默认 Claude package version。 |
| `upstream.claude.header-defaults.runtime-version` | string | 默认 Claude runtime version。 |
| `upstream.claude.header-defaults.os` | string | 默认 Claude OS fingerprint。 |
| `upstream.claude.header-defaults.arch` | string | 默认 Claude architecture fingerprint。 |
| `upstream.claude.header-defaults.timeout` | string | 默认 Claude timeout header。 |
| `upstream.claude.header-defaults.stabilize-device-profile` | boolean pointer | 启用固定 Claude device profile baseline。 |
| `api-keys.openai-compatibility` | 分组数组 | 上游 openai-compatibility 分组，每组包含 `keys`；见上游 API Key 配置章节。 |
| `api-keys.vertex` | 分组数组 | 上游 vertex 分组，每组包含 `keys`；见上游 API Key 配置章节。 |
| `oauth.excluded-models` | object string to array of string | 按 provider 配置 OAuth/文件凭证的模型排除规则。`acp` 项同时过滤所有本地 ACP 插件路由。 |
| `oauth.model-alias` | object string to array of `OAuthModelAlias` | 每个 channel 的 OAuth model aliases。 |
| `oauth.model-alias.*[].force-mapping` | boolean | 为 `true` 时，响应中的 model 字段使用映射后的上游 model name。 |
| `requests.payload.default` | array of `PayloadRule` | 设置缺失的 JSON payload params。 |
| `requests.payload.default-raw` | array of `PayloadRule` | 设置缺失的 raw JSON payload params。 |
| `requests.payload.override` | array of `PayloadRule` | 覆盖 JSON payload params。 |
| `requests.payload.override-raw` | array of `PayloadRule` | 覆盖 raw JSON payload params。 |
| `requests.payload.replace` | array of `PayloadReplaceRule` | 由 CPA 按顺序对选中的消息文本或已有字符串字段执行字面量或 Go RE2 正则替换。 |
| `requests.payload.filter` | array of `PayloadFilterRule` | 移除 JSON payload paths。 |

Guardian 选择历史存入数据库，跨 Home 节点、配置重载和重启共享。只有在开启 `session-affinity-subagents` 时成功派发／并发准入才更新选择顺序；完成／usage 回报及父绑定查询不更新顺序。关闭后仍保留普通粘性绑定，但不再维护 Guardian 历史，并将本次使用的绑定从该历史中移除。重新开启后从后续成功选择继续记录，不回补关闭期间的选择。继承的凭证仍必须属于当前请求的合格候选集合。Guardian 可复用仍合格的低优先级凭证；冷启动选择仍遵循普通优先级规则。fork／compaction 不走 Guardian 跨模型继承。数据库版本 19 通过正常启动迁移新增 Guardian 字段及查询索引，并继续支持 v18 可移植快照。会过期的选择元数据及内部会话计数器记录存于现有 `session_affinity` 表内，不新增独立表（均不纳入可移植快照）；升级前的绑定在下一次成功派发时补充选择元数据。需升级全部 Home 节点后再依赖跨节点 Guardian 继承。

### v8 补充字段

下列字段补充前表。`oauth.providers` 下的设置作用于 OAuth 凭证；API Key 选项见上游分组结构。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `config-version` | integer | 规范布局版本 `8`。 |
| `management.base-url` | string | 可选公共管理基础 URL。 |
| `server.discovery.enabled` | boolean | 启用 CPA mDNS 广播，默认 `false`。 |
| `server.discovery.service-name` | string | 可选 DNS-SD 实例名称。 |
| `server.discovery.service-type` | string | DNS-SD 服务类型，默认 `_ai-gateway._tcp`。 |
| `server.discovery.subtypes` | string array | 广播的 API 协议子类型。 |
| `server.discovery.interfaces.include` / `exclude` | string array | 网络接口筛选。 |
| `server.discovery.auth-required` | optional boolean | 广播的客户端认证要求，默认 `true`。 |
| `server.discovery.advertise-management` | boolean | 是否广播管理接口，默认 `false`。 |
| `credentials.concurrency` | object | Home 并发限制生命周期和释放调优；revision 只读，见配置章节。 |
| `credentials.in-flight` | object | 观测快照、过期、大小及暂存限制。 |
| `routing.cooldown.save-cooldown-status` | boolean | CPA 兼容设置；Home 运行时冷却状态由数据库持久化。 |
| `routing.cooldown.status-code` | integer | CPA 返回冷却错误时使用的 HTTP 状态码（400–599，默认 429）。 |
| `routing.cooldown.transient-error-cooldown-seconds` | integer | 随配置携带的 CPA 临时错误冷却设置。 |
| `oauth.providers.aistudio.ws-auth` | boolean | 仅兼容保留并规范化为 `false`，不下发给 CPA；Home 模式不提供 `/v1/ws`。 |
| `oauth.request-scoped-errors` | provider 到 rule array 的对象 | OAuth 请求级错误覆盖规则。 |
| `upstream.codex.disable-codex-cloaking` | boolean | 不再强制注入 Codex OAuth 和 API Key 请求的官方身份请求头。 |
| `upstream.codex.stream-bootstrap-buffering` | boolean | 缓冲生成前帧，允许在提交流前切换凭证，默认 `false`。 |
| `upstream.codex.stream-bootstrap-timeout` | duration string | 可选启动缓冲时间上限；`0` 仅使用帧数/字节数上限。 |
| `client.codex.optimize-multi-agent-v2` | boolean | 优化官方 Codex 多代理请求。 |
| `upstream.codex.orphan-delegation-compatibility` | boolean | 兼容孤立委派输出。 |
| `upstream.codex.model-level-cooling` | boolean | 将 Codex 额度冷却限定到模型。 |
| `upstream.codex.response-steering` | boolean | 启用全双工 Codex WebSocket response steering。 |
| `oauth.providers.codex.live-media-relay.enabled` | boolean | 启用 Codex Live WebRTC 中继。 |
| `oauth.providers.codex.live-media-relay.max-sessions` | integer | 中继会话上限。 |
| `oauth.providers.codex.live-media-relay.disable-private-remote-ips` | boolean | 启用时拒绝私网远端媒体地址。 |
| `oauth.providers.codex.live-media-relay.public-ip` | string | 中继公布的地址。 |
| `oauth.providers.codex.live-media-relay.udp-port-min` / `udp-port-max` | integer | 中继 UDP 端口范围。 |
| `oauth.providers.codex.live-media-relay.ice-servers` | object array | 每项包含 `urls` 和可选 `username` / `credential`；JSON 读取隐藏后两者。 |
| `oauth.providers.devin.model-level-cooling` | boolean | 仅冷却报告日／周配额耗尽的模型。热开启时解除现有账号配额对其他模型的限制，但不清除这些模型自身的冷却。 |
| `upstream.claude.model-level-cooling` | boolean | 将 Claude 额度冷却限定到模型。 |
| `upstream.claude.tool-search` | boolean | 在 Claude Responses 路由上启用 Codex 客户端 `tool_search`（支持时使用 Anthropic 原生 tool search）；默认 `false` 保持引入 tool_search 之前的行为。 |
| `upstream.claude.disable-claude-cloak-mode` | boolean | 禁用 Claude OAuth 和显式启用 CLI 指纹的 API Key 请求的 cloaking。 |
| `upstream.claude.disable-cloaking-model-list` | boolean | 禁用 Anthropic 模型列表响应中的模型 ID cloaking。 |
| `upstream.claude.header-defaults.timezone` | string | Claude 请求头指纹的 timezone 默认值。 |
| `oauth.providers.antigravity.connection-pool.enabled` | optional boolean | 启用上游连接池，默认 `false`。 |
| `oauth.providers.antigravity.connection-pool.idle-conn-timeout` | duration string | 空闲超时，默认 `30s`，最大 `210s`。 |
| `oauth.providers.antigravity.connection-pool.max-idle-conns-per-host` | optional integer | 每凭证每 host 的空闲连接数，默认 `2`。 |
| `upstream.xai.inject-x-search` | boolean | 请求未提供时注入原生 `x_search`。 |
| `oauth.providers.devin.sensitive-words` | string array | system prompt 中匹配后整行剔除的敏感词列表。 |
| `oauth.providers.devin.sensitive-words-replace` | object string to string | system prompt 中按目标字符串替换为字面量文本的映射（空字符串表示删除匹配短语）。 |
| `oauth.providers.devin.sensitive-patterns-replace` | `{pattern, replacement}` 数组 | 在 system prompt 中按顺序执行的 Go RE2 正则替换规则（`replacement` 为空字符串表示删除匹配内容）。 |
| `oauth.model-alias.*[].display-name` | string | 可选目录显示名覆盖。 |
| `multimedia.gpt-image-2-base-model` | string | GPT Image 2 请求使用的基础模型。 |
| `multimedia.video-result-auth-cache-ttl` | duration string | 视频结果与凭证关联缓存的有效期。 |
| `plugins.auth-revision` | integer | Home 管理的插件商店认证 revision，只读。 |

`multimedia.disable-image-generation` 接受 `false`、`true`、`"chat"` 或 `"passthrough"`。`"chat"` 在非图像路由上移除/禁用图像生成，同时保留专用图像路由；`"passthrough"` 在非图像路由上保留客户端传入的 `image_generation`，也不主动注入它。

v8 已移除 `codex.identity-confuse` / `oauth.providers.codex.identity-confuse` 和 `routing.claude-code-session-affinity`，v8 写入会拒绝这些字段。迁移时移除 identity-confuse，将旧 affinity 转为 `routing.session-affinity`；新旧任一开关为 true 时保留开启状态。旧 `codex.live-media-relay.allow-private-remote-ips` 迁移为取反后的 `disable-private-remote-ips`，显式规范字段优先。

Payload 嵌套结构：

```json
{
  "PayloadRule": {
    "models": [
      { "name": "gpt-*", "protocol": "responses" }
    ],
    "params": {
      "reasoning.effort": "high"
    }
  },
  "PayloadReplaceRule": {
    "models": [{ "name": "*", "protocol": "claude", "from-protocol": "openai" }],
    "target": { "role": "user", "positions": [1, 2] },
    "replacements": [
      { "you are hero": "you are fool" },
      { "remove this phrase": "" }
    ]
  },
  "PayloadFilterRule": {
    "models": [
      { "name": "gpt-*", "protocol": "responses" }
    ],
    "params": ["metadata.debug"]
  },
  "PayloadModelRule": {
    "name": "model pattern or wildcard",
    "protocol": "translator protocol",
    "from-protocol": "source protocol",
    "headers": {
      "Header-Name": "wildcard value"
    },
    "match": [
      { "json.path": "required value" }
    ],
    "not-match": [
      { "json.path": "disallowed value" }
    ],
    "exist": ["json.path"],
    "not-exist": ["json.path"]
  }
}
```

可使用 `PUT /config/requests/payload/replace` 提交规则数组，或使用 `PATCH /config/requests/payload` 提交 `{"replace": [...]}` 并保留其他规则段。Home 只校验、保存和下发规则，不执行替换；使用正则、`system`/`developer` 角色或路径目标前，请先将下游 CPA 节点升级到 v8.0.77 或更新版本。

- **角色目标：** `target.role` 支持 `user`、`system`、`developer`。填写该角色从 1 开始的 `positions`，或使用 `all: true`，两者互斥。角色以最终上游请求为准：顶层系统指令算一条消息；如果翻译时将 developer 内容合并进 system，请选 `system`。角色目标逐个处理消息文本块，不修改图片、工具结果或思考内容。
- **路径目标：** `target.paths` 是相对于提供商请求体根节点的非空 gjson 风格路径列表，不能与 `role`、`positions` 或 `all` 一起使用。只替换已存在的字符串，不区分角色；跳过缺失或非字符串的值，不递归遍历对象或数组。同一规则中解析到的每条路径最多处理一次。
- **替换项：** 可使用区分大小写的字面量映射（例如 `{"old label":"new label"}`，源字符串不能为空），或 Go RE2 正则（例如 `{"pattern":"(item)-([0-9]+)","replacement":"${1}_${2}"}`）。替换值为空字符串时删除匹配内容。无效正则只跳过该项并由 CPA 记录警告，不影响其他替换项；结构非法的规则在写入数据库前被拒绝。

规则及其替换项均按列表顺序执行，位于 override 之后、filter 之前。模型匹配条件与其他 payload 规则一致。

`PUT /config/requests/payload/replace` 请求体示例：这条 Codex 规则选中每个函数工具的 `description`，以及 `metadata.description` 字段。它依次执行字面量替换和删除，将 `User-42` 改为 `account-42`，并删除 `<debug>...</debug>` 块（包括跨行的块）。

```json
[
  {
    "models": [{ "name": "*", "protocol": "codex" }],
    "target": {
      "paths": ["tools.#(type==\"function\")#.description", "metadata.description"]
    },
    "replacements": [
      { "old name": "new name" },
      { "remove this phrase": "" },
      { "pattern": "(?i)user-(\\d+)", "replacement": "account-${1}" },
      { "pattern": "(?s)<debug>.*?</debug>", "replacement": "" }
    ]
  }
]
```

`PayloadModelRule` 字段：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `name` | string | 目标 model name 或通配模式。 |
| `protocol` | string | 当前 translator protocol/provider format 匹配条件，例如 `openai`、`responses`、`gemini`、`claude`、`codex` 或 `antigravity`。 |
| `from-protocol` | string | 来源协议匹配条件，用于请求从其他协议转换而来的场景。 |
| `headers` | object string to string | 请求 header 匹配条件；配置的每个 header 都必须存在，且值需要匹配对应通配模式。 |
| `match` | array of object | payload JSON path/value 必须匹配的条件；path 使用与 payload params 相同的 gjson/sjson 风格路径语法。 |
| `not-match` | array of object | payload JSON path/value 必须不匹配的条件。 |
| `exist` | array of string | 指定 payload JSON path 必须存在且不是 `null`。 |
| `not-exist` | array of string | 指定 payload JSON path 必须不存在或为 `null`。 |

## 从已移除的 v0 API 迁移

下表将已移除的 `/v0/management` 相对路径映射到受支持的 `/v8/management` 相对路径。v0 列仅用于迁移参考，并非可用接口。除前文特别说明的变化外，已有业务响应结构保持不变。`/nodes`、`/topology`、`/users`、`/capabilities`、`/credentials/*` 并发操作、`/quota/*`、`/usage/*`、`/request-events`、`/request-logs`、`/billing/*`、`/proxy/*`、模型/渠道分组、`/models`、`/plugin-store-auth` 等 Home 资源在 v8 下保持原名。`/user` 和插件资源 URL 不改名。

### 业务路由映射

| v0 | v8 |
| --- | --- |
| `/api-call` | `/requests/api-call` |
| `/api-key-usage` | `/observability/usage/api-keys` |
| `/api-keys` | `/access/api-keys` |
| `/auth-files` | `/credentials` |
| `/auth-files/download` | `/credentials/download` |
| `/auth-files/fields` | `/credentials/fields` |
| `/auth-files/models` | `/credentials/models` |
| `/auth-files/model-states` | `/credentials/model-states` |
| `/auth-files/status` | `/credentials/status` |
| `/get-auth-status` | `/oauth/status` |
| `/latest-version` | `/server/latest-version` |
| `/logs` | `/observability/logs` |
| `/model-definitions/:channel` | `/routing/model-definitions/:channel` |
| `/oauth-callback` | `/oauth/callback` |
| `/plugin-store` | `/plugins/store` |
| `/plugin-store/:id/install` | `/plugins/store/:id/install` |
| `/plugin-store/:id/uninstall` | `/plugins/store/:id/uninstall` |
| `/plugins` | `/plugins` |
| `/request-error-logs` | `/observability/logs/errors` |
| `/request-error-logs/:name` | `/observability/logs/errors/:name` |
| `/request-log-by-id/:id` | `/observability/logs/requests/:id` |
| `/usage-queue` | `/observability/usage/queue` |
| `/vertex/import` | `/oauth/import?provider=vertex` |

| v0 OAuth 启动 | v8 OAuth 启动 |
| --- | --- |
| `/anthropic-auth-url` | `/oauth/auth-url?provider=claude` |
| `/codex-auth-url` | `/oauth/auth-url?provider=codex` |
| `/antigravity-auth-url` | `/oauth/auth-url?provider=antigravity` |
| `/kimi-auth-url` | `/oauth/auth-url?provider=kimi`（对应另一域名时用 `kimi-ai`） |
| `/xai-auth-url` | `/oauth/auth-url?provider=xai` |
| `/devin-auth-url` | `/oauth/auth-url?provider=devin` |
| `/meta-auth-url` | `/oauth/auth-url?provider=meta` |
| `/<plugin-provider>-auth-url` | `/oauth/auth-url?provider=<plugin-provider>` |

请将 OAuth 回调 URL 更新为 `/v8/management/oauth/callback`。v8 回调支持 GET 和 POST，通过待完成的 state 校验，不要求管理密钥；旧回调 URL 不再接受请求。

### 配置布局映射

每行表示一个旧配置字段/根节点与其规范 v8 位置。JSON 叶节点写入发送原始值，读取也直接返回值。例如旧 `{"value":true}` 在对应 v8 叶节点应改为 `true`。

| v0 | v8 |
| --- | --- |
| `allow-host` | `server.allow-host` |
| `host` | `server.host` |
| `port` | `server.port` |
| `trusted-proxies` | `server.trusted-proxies` |
| `tls` | `server.tls` |
| `commercial-mode` | `server.commercial-mode` |
| `discovery` | `server.discovery` |
| `remote-management` | `management` |
| `api-keys` | `access.api-keys` |
| `credential-concurrency` | `credentials.concurrency` |
| `credential-in-flight` | `credentials.in-flight` |
| `force-model-prefix` | `routing.force-model-prefix` |
| `request-retry` | `routing.retry.request-retry` |
| `max-retry-credentials` | `routing.retry.max-retry-credentials` |
| `max-retry-interval` | `routing.retry.max-retry-interval` |
| `disable-cooling` | `routing.cooldown.disable-cooling` |
| `save-cooldown-status` | `routing.cooldown.save-cooldown-status` |
| `transient-error-cooldown-seconds` | `routing.cooldown.transient-error-cooldown-seconds` |
| `proxy-url` | `requests.proxy-url` |
| `tls-handshake-timeout-seconds` | `requests.tls-handshake-timeout-seconds` |
| `passthrough-headers` | `requests.passthrough-headers` |
| `nonstream-keepalive-interval` | `requests.nonstream-keepalive-interval` |
| `streaming` | `requests.streaming` |
| `payload` | `requests.payload` |
| `auth-dir` | `oauth.auth-dir` |
| `auth-auto-refresh-workers` | `oauth.auth-auto-refresh-workers` |
| `oauth-model-alias` | `oauth.model-alias` |
| `oauth-excluded-models` | `oauth.excluded-models` |
| `oauth-request-scoped-errors` | `oauth.request-scoped-errors` |
| `ws-auth` | `oauth.providers.aistudio.ws-auth` |
| `codex` | `upstream.codex`（共享）、`client.codex.optimize-multi-agent-v2`、`oauth.providers.codex`（OAuth 专用） |
| `codex-header-defaults` | `oauth.providers.codex.header-defaults` |
| `claude` | `upstream.claude` |
| `claude-code` | `upstream.claude` |
| `disable-claude-cloak-mode` | `upstream.claude.disable-claude-cloak-mode` |
| `claude-header-defaults` | `upstream.claude.header-defaults` |
| `antigravity` | `oauth.providers.antigravity` |
| `antigravity-signature-cache-enabled` | `oauth.providers.antigravity.signature-cache-enabled` |
| `antigravity-signature-bypass-strict` | `oauth.providers.antigravity.signature-bypass-strict` |
| `quota-exceeded.antigravity-credits` | `oauth.providers.antigravity.antigravity-credits` |
| `xai` | `upstream.xai` |
| `devin` | `oauth.providers.devin` |
| `disable-image-generation` | `multimedia.disable-image-generation` |
| `gpt-image-2-base-model` | `multimedia.gpt-image-2-base-model` |
| `video-result-auth-cache-ttl` | `multimedia.video-result-auth-cache-ttl` |
| `debug` | `observability.logs.debug` |
| `logging-to-file` | `observability.logs.logging-to-file` |
| `logs-max-total-size-mb` | `observability.logs.logs-max-total-size-mb` |
| `request-log` | `observability.logs.request-log` |
| `error-logs-max-files` | `observability.logs.error-logs-max-files` |
| `usage-statistics-enabled` | `observability.usage.usage-statistics-enabled` |
| `redis-usage-queue-retention-seconds` | `observability.usage.redis-usage-queue-retention-seconds` |
| `pprof` | `observability.pprof` |
| `gemini-api-key` | `api-keys.gemini` |
| `interactions-api-key` | `api-keys.interactions` |
| `vertex-api-key` | `api-keys.vertex` |
| `codex-api-key` | `api-keys.codex` |
| `claude-api-key` | `api-keys.claude` |
| `xai-api-key` | `api-keys.xai` |
| `meta-api-key` | `api-keys.meta` |
| `openai-compatibility` | `api-keys.openai-compatibility` |

`plugins`、`user-email`、`routing` 下的规范 session-affinity 设置，以及 `quota-exceeded.switch-project` / `switch-preview-model` 保留原名。`quota-exceeded.antigravity-credits` 移入 Antigravity OAuth provider 子树。上游数组变为 `api-keys.<provider>` 分组列表，兼容 provider 的 `api-key-entries` 改为 `keys`。客户端 key 字符串列表从旧 `api-keys` 数组移到 `access.api-keys`，替换它仍会协调运行时 key 表；完整 key 记录使用 `/access/api-keys` 资源接口。

启动/导入解析接受旧布局和混合布局。同一字段同时出现新旧值时，显式 v8 字段优先，包括 `false`、`0` 和空集合。旧 V8 provider/client 路径和请求体作为别名接受，写入使用规范布局，未知字段仍拒绝。执行子树 PATCH/PUT 或完整替换时，保留只读 revision 和凭证 ID。

### 请求体迁移

请使用 V8 配置树路由，不再使用已移除的扁平叶节点/provider 接口。Provider 凭证使用 `api-keys.<provider>` 分组和 `keys`。V8 `PUT /config`、`PUT /config.yaml` 替换完整配置，包括省略的凭证家族；局部更新请使用子树写入。V8 配置树 PATCH 将 `null` 保留为值，删除子树请使用 DELETE。按前文约定保留只读 revision 和凭证 ID。
