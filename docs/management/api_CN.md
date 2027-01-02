# CLIProxyAPIHome 管理 API

[English](api.md) · [用户 API](../user/api_CN.md)

管理员可通过管理 API 配置 Home 集群、管理凭证与访问权限、查询用量和计费。个人授权和密钥管理请参阅[用户 API](../user/api_CN.md)。

**基础地址** `https://<host>:<port>/v8/management`。文中的相对路径均以此地址为准。示例使用 HTTPS，接入时请按 Home 或反向代理的实际配置填写协议、主机和端口。Home 的默认端口为 `8327`。

首次接入时，先[配置认证](#认证)，再通过 [GET /capabilities](#get-capabilities) 确认功能是否可用。旧客户端请先查阅 [v0 迁移指南](#从已移除的-v0-api-迁移)。

## 快速导航

| 任务 | 章节 |
| --- | --- |
| 开始接入 | [认证](#认证) · [通用响应](#通用响应) · [接口索引](#接口索引) |
| 部署与配置 | [系统信息与能力](#系统信息与能力) · [节点与证书](#节点与证书) · [配置管理](#配置管理) |
| 管理用户和凭证 | [用户管理](#用户管理) · [客户端 API Key](#客户端-api-key) · [凭证管理](#凭证管理) · [OAuth 授权](#oauth-授权) · [代理池管理](#代理池管理) |
| 调度与额度 | [并发与冷却](#并发与冷却) · [额度管理](#额度管理) · [上游 API Key 配置](#上游-api-key-配置) |
| 模型与权限 | [模型管理](#模型管理) · [渠道组](#渠道组) · [模型组](#模型组) |
| 计费与排障 | [计费管理](#计费管理) · [用量与健康状态](#用量与健康状态) · [请求事件与日志](#请求事件与日志) |
| 扩展与调用 | [插件管理](#插件管理) · [API 调用代理](#api-调用代理) |
| 参考资料 | [配置字段参考](#配置字段参考) · [从已移除的 v0 API 迁移](#从已移除的-v0-api-迁移) |

## 认证

除 OAuth 回调外，管理接口都要求提供管理密钥。任选下列一种请求头即可。`GET/POST /v8/management/oauth/callback` 通过待完成授权的 `state` 校验回调。禁用管理 API 后，回调也会停用。

**请求头**

| 请求头 | 值 |
| --- | --- |
| `Authorization` | `Bearer <MANAGEMENT_KEY>` 或原始 `<MANAGEMENT_KEY>` |
| `X-Management-Key` | `<MANAGEMENT_KEY>` |

**访问规则**

| 规则 | 行为 |
| --- | --- |
| 本地请求 | 仍需要有效管理密钥。 |
| 远程请求 | 需启用远程管理。可设置 `management.allow-remote: true` 或使用内部覆盖设置。 |
| API 未启用 | 未设置 `management.secret-key` 且未设置 `MANAGEMENT_PASSWORD` 时，管理接口通常返回 `404`。 |
| 失败封禁 | 同一客户端 IP 连续 5 次失败后封禁 30 分钟。封禁期间，即使管理密钥正确也无法访问。 |

**认证错误**

| `error` |
| --- |
| `missing management key` |
| `invalid management key` |
| `remote management disabled` |
| `remote management key not set` |
| `IP banned due to too many failed attempts. Try again in 29m59s` |

**响应头**

| 响应头 | 说明 |
| --- | --- |
| `x-cpa-home-version` | Home 构建版本。 |
| `x-cpa-home-commit` | Home 构建提交。 |
| `x-cpa-home-build-date` | Home 构建日期。 |
| `X-CPA-SUPPORT-PLUGIN` | `1` 表示当前二进制在启用 CGO 的情况下构建。否则为 `0`。语义与 CPA 管理接口一致。 |

## 通用响应

**常规写入成功**

```json
{ "status": "ok" }
```

**v8 配置写入成功**

```json
{ "status": "ok", "config-version": 8 }
```

多数数据库接口会返回错误码 `error` 和提示信息 `message`。客户端应根据 HTTP 状态码和 `error` 处理错误。

```json
{ "error": "invalid body", "message": "username is required" }
```

**其他常见错误**

| `error` | `message` |
| --- | --- |
| `invalid body` | — |
| `invalid_config` | `validation detail` |

## 接口索引

点击操作名称查看请求和响应。路径相对于 `/v8/management`。

| 方法 | 路径 | 操作 | 认证 |
| --- | --- | --- | --- |
| `GET` | `/capabilities` | [查询功能与版本](#get-capabilities) | 管理密钥 |
| `GET` | `/server/latest-version` | [查询最新版本](#get-serverlatest-version) | 管理密钥 |
| `GET` | `/nodes` | [列出在线 CPA 节点](#get-nodes) | 管理密钥 |
| `PATCH` | `/nodes/:node_id` | [设置或清除节点名称](#patch-nodesnode_id) | 管理密钥 |
| `GET` | `/topology` | [查看集群拓扑](#get-topology) | 管理密钥 |
| `POST` | `/certificates/clients` | [创建客户端证书申请](#post-certificatesclients) | 管理密钥 |
| `GET` | `/config` | [读取完整配置](#get-config) | 管理密钥 |
| `GET` | `/config/*path` | [读取配置子树](#getputpatchdelete-configpath) | 管理密钥 |
| `PUT` | `/config/*path` | [替换配置子树](#getputpatchdelete-configpath) | 管理密钥 |
| `PATCH` | `/config/*path` | [更新配置子树](#getputpatchdelete-configpath) | 管理密钥 |
| `DELETE` | `/config/*path` | [删除配置项](#getputpatchdelete-configpath) | 管理密钥 |
| `PUT` | `/config` | [替换完整配置](#putpatch-config) | 管理密钥 |
| `PATCH` | `/config` | [更新指定配置字段](#putpatch-config) | 管理密钥 |
| `GET` | `/config.yaml` | [导出 YAML 配置](#getput-configyaml) | 管理密钥 |
| `PUT` | `/config.yaml` | [用 YAML 替换配置](#getput-configyaml) | 管理密钥 |
| `GET` | `/users` | [列出用户](#get-users) | 管理密钥 |
| `GET` | `/users/:id` | [查看用户详情](#get-usersid) | 管理密钥 |
| `POST` | `/users` | [创建用户](#post-users) | 管理密钥 |
| `PUT` | `/users/:id` | [更新用户字段](#putpatch-usersid) | 管理密钥 |
| `PATCH` | `/users/:id` | [更新用户字段](#putpatch-usersid) | 管理密钥 |
| `DELETE` | `/users/:id` | [删除用户并撤销访问权限](#delete-usersid) | 管理密钥 |
| `PUT` | `/users/:id/proxy` | [迁移用户的代理绑定](#putdelete-usersidproxy) | 管理密钥 |
| `DELETE` | `/users/:id/proxy` | [解绑代理并暂停新授权](#putdelete-usersidproxy) | 管理密钥 |
| `GET` | `/users/:id/period-limits` | [查看周期限额与用量](#get-usersidperiod-limits) | 管理密钥 |
| `POST` | `/users/:id/period-limits/reset` | [重置周期计数](#post-usersidperiod-limitsreset) | 管理密钥 |
| `GET` | `/access/api-keys` | [列出客户端 Key](#get-accessapi-keys) | 管理密钥 |
| `POST` | `/access/api-keys` | [创建普通 Key](#post-accessapi-keys) | 管理密钥 |
| `PUT` | `/access/api-keys` | [替换普通 Key 列表](#put-accessapi-keys) | 管理密钥 |
| `PATCH` | `/access/api-keys` | [修改客户端 Key](#patch-accessapi-keys) | 管理密钥 |
| `DELETE` | `/access/api-keys` | [删除普通 Key](#delete-accessapi-keys) | 管理密钥 |
| `GET` | `/credentials` | [列出凭证](#get-credentials) | 管理密钥 |
| `POST` | `/credentials` | [上传凭证文件](#post-credentials) | 管理密钥 |
| `GET` | `/credentials/download` | [下载单个凭证](#get-credentialsdownload) | 管理密钥 |
| `PATCH` | `/credentials/status` | [启用或停用凭证](#patch-credentialsstatus) | 管理密钥 |
| `PATCH` | `/credentials/fields` | [修改凭证字段和并发策略](#patch-credentialsfields) | 管理密钥 |
| `POST` | `/credentials/refresh` | [刷新凭证](#post-credentialsrefresh) | 管理密钥 |
| `POST` | `/credentials/:credential_id/reauthorize` | [重新授权公共凭证](#post-credentialscredential_idreauthorize) | 管理密钥 |
| `DELETE` | `/credentials` | [删除凭证](#delete-credentials) | 管理密钥 |
| `GET` | `/credentials/:credential_id/proxy` | [查询凭证的代理绑定](#getputdelete-credentialscredential_idproxy) | 管理密钥 |
| `PUT` | `/credentials/:credential_id/proxy` | [绑定或更换代理](#getputdelete-credentialscredential_idproxy) | 管理密钥 |
| `DELETE` | `/credentials/:credential_id/proxy` | [解除代理绑定](#getputdelete-credentialscredential_idproxy) | 管理密钥 |
| `GET` | `/credentials/models` | [列出凭证支持的模型](#get-credentialsmodels) | 管理密钥 |
| `GET` | `/credentials/model-states` | [查询模型执行状态](#get-credentialsmodel-states-与-credentialscredential_idmodel-states) | 管理密钥 |
| `GET` | `/credentials/:credential_id/model-states` | [查看单个凭证的模型状态](#get-credentialsmodel-states-与-credentialscredential_idmodel-states) | 管理密钥 |
| `GET` | `/oauth/auth-url` | [发起 OAuth 授权](#get-oauthauth-url) | 管理密钥 |
| `GET` | `/oauth/callback` | [接收 OAuth 重定向](#getpost-oauthcallback) | `state` |
| `POST` | `/oauth/callback` | [提交 OAuth 回调](#getpost-oauthcallback) | `state` |
| `GET` | `/oauth/status` | [查询授权进度](#get-oauthstatus) | 管理密钥 |
| `DELETE` | `/oauth/session` | [取消授权会话](#delete-oauthsession) | 管理密钥 |
| `POST` | `/oauth/import` | [导入 Vertex 服务账号](#post-oauthimport) | 管理密钥 |
| `GET` | `/proxy/proxy-pools` | [列出代理](#get-proxyproxy-pools) | 管理密钥 |
| `POST` | `/proxy/proxy-pools` | [添加代理](#post-proxyproxy-pools) | 管理密钥 |
| `PATCH` | `/proxy/proxy-pools/:id` | [修改代理](#patch-proxyproxy-poolsid) | 管理密钥 |
| `DELETE` | `/proxy/proxy-pools/:id` | [删除代理](#delete-proxyproxy-poolsid) | 管理密钥 |
| `POST` | `/proxy/proxy-pools/:id/test` | [测试代理](#post-proxyproxy-poolsidtest) | 管理密钥 |
| `POST` | `/proxy/proxy-pools/import` | [批量导入代理](#post-proxyproxy-poolsimport) | 管理密钥 |
| `PATCH` | `/proxy/proxy-pools/batch` | [批量修改代理](#patch-proxyproxy-poolsbatch) | 管理密钥 |
| `POST` | `/proxy/proxy-pools/batch/test` | [批量测试代理](#post-proxyproxy-poolsbatchtest) | 管理密钥 |
| `GET` | `/credentials/concurrency-policies` | [列出并发策略](#凭证并发策略与准入计数) | 管理密钥 |
| `GET` | `/credentials/:credential_id/concurrency-policy` | [查看单个凭证的并发策略](#凭证并发策略与准入计数) | 管理密钥 |
| `PATCH` | `/credentials/:credential_id/concurrency-policy` | [更新并发策略](#凭证并发策略与准入计数) | 管理密钥 |
| `GET` | `/credentials/concurrency` | [查看实时准入计数](#凭证并发策略与准入计数) | 管理密钥 |
| `GET` | `/credentials/in-flight` | [查询在途请求明细](#在途请求与观测快照) | 管理密钥 |
| `GET` | `/credentials/in-flight/summary` | [查看在途请求汇总](#在途请求与观测快照) | 管理密钥 |
| `DELETE` | `/credentials/:credential_id/cooldown` | [清除额度冷却](#delete-credentialscredential_idcooldown) | 管理密钥 |
| `POST` | `/routing/cooldown/reset` | [重置调度冷却](#post-routingcooldownreset) | 管理密钥 |
| `GET` | `/routing/antigravity/tos-pause` | [查询 Antigravity 暂停状态](#get-routingantigravitytos-pause) | 管理密钥 |
| `GET` | `/quota/credentials` | [列出额度快照](#get-quotacredentials) | 管理密钥 |
| `GET` | `/quota/credentials/:credential_id` | [查看单个凭证的额度](#get-quotacredentialscredential_id) | 管理密钥 |
| `POST` | `/quota/collect` | [提交异步额度采集任务](#post-quotacollect) | 管理密钥 |
| `GET` | `/credentials/quota/providers` | [列出可用额度采集器](#get-credentialsquotaproviders) | 管理密钥 |
| `POST` | `/credentials/quota/fetch` | [获取最新额度](#post-credentialsquotafetch) | 管理密钥 |
| `POST` | `/credentials/quota/reset` | [重置插件额度](#post-credentialsquotareset) | 管理密钥 |
| `GET` | `/plugins/:id/quota` | [通过指定插件查询额度](#getpostdelete-pluginsidquota) | 管理密钥 |
| `POST` | `/plugins/:id/quota` | [通过指定插件查询额度](#getpostdelete-pluginsidquota) | 管理密钥 |
| `DELETE` | `/plugins/:id/quota` | [通过指定插件重置额度](#getpostdelete-pluginsidquota) | 管理密钥 |
| `GET` | `/models` | [查询可用或静态模型](#get-models) | 管理密钥 |
| `GET` | `/routing/model-definitions/:channel` | [按渠道查询模型定义](#get-routingmodel-definitionschannel) | 管理密钥 |
| `GET` | `/channel-groups` | [列出渠道组](#get-channel-groups) | 管理密钥 |
| `GET` | `/channel-groups/:id` | [查看渠道组](#get-channel-groupsid) | 管理密钥 |
| `POST` | `/channel-groups` | [创建渠道组](#post-channel-groups) | 管理密钥 |
| `PUT` | `/channel-groups/:id` | [修改渠道组](#putpatch-channel-groupsid) | 管理密钥 |
| `PATCH` | `/channel-groups/:id` | [修改渠道组](#putpatch-channel-groupsid) | 管理密钥 |
| `DELETE` | `/channel-groups/:id` | [删除渠道组](#delete-channel-groupsid) | 管理密钥 |
| `GET` | `/channel-group-credential-candidates` | [查找可绑定的凭证](#get-channel-group-credential-candidates) | 管理密钥 |
| `GET` | `/channel-group-details` | [列出渠道组凭证绑定](#get-channel-group-details) | 管理密钥 |
| `GET` | `/channel-group-details/:id` | [查看渠道组凭证绑定](#get-channel-group-detailsid) | 管理密钥 |
| `POST` | `/channel-group-details` | [绑定凭证到渠道组](#post-channel-group-details) | 管理密钥 |
| `PUT` | `/channel-group-details/:id` | [修改渠道组凭证绑定](#putpatch-channel-group-detailsid) | 管理密钥 |
| `PATCH` | `/channel-group-details/:id` | [修改渠道组凭证绑定](#putpatch-channel-group-detailsid) | 管理密钥 |
| `DELETE` | `/channel-group-details/:id` | [移除渠道组凭证绑定](#delete-channel-group-detailsid) | 管理密钥 |
| `GET` | `/model-groups` | [列出模型组](#get-model-groups) | 管理密钥 |
| `GET` | `/model-groups/:id` | [查看模型组](#get-model-groupsid) | 管理密钥 |
| `POST` | `/model-groups` | [创建模型组](#post-model-groups) | 管理密钥 |
| `PUT` | `/model-groups/:id` | [修改模型组](#putpatch-model-groupsid) | 管理密钥 |
| `PATCH` | `/model-groups/:id` | [修改模型组](#putpatch-model-groupsid) | 管理密钥 |
| `DELETE` | `/model-groups/:id` | [删除模型组](#delete-model-groupsid) | 管理密钥 |
| `GET` | `/model-group-details` | [列出模型组绑定](#get-model-group-details) | 管理密钥 |
| `GET` | `/model-group-details/:id` | [查看模型组绑定](#get-model-group-detailsid) | 管理密钥 |
| `POST` | `/model-group-details` | [添加模型到模型组](#post-model-group-details) | 管理密钥 |
| `PUT` | `/model-group-details/:id` | [修改模型组绑定](#putpatch-model-group-detailsid) | 管理密钥 |
| `PATCH` | `/model-group-details/:id` | [修改模型组绑定](#putpatch-model-group-detailsid) | 管理密钥 |
| `DELETE` | `/model-group-details/:id` | [移除模型组绑定](#delete-model-group-detailsid) | 管理密钥 |
| `GET` | `/billing/overview` | [查看计费概览](#get-billingoverview) | 管理密钥 |
| `GET` | `/billing/charges` | [查询扣费记录](#get-billingcharges) | 管理密钥 |
| `GET` | `/billing/balance-records` | [查询余额变动](#get-billingbalance-records) | 管理密钥 |
| `POST` | `/billing/balance-records/recharge` | [充值](#post-billingbalance-recordsrecharge) | 管理密钥 |
| `POST` | `/billing/balance-records/deduct` | [扣减余额](#post-billingbalance-recordsdeduct) | 管理密钥 |
| `GET` | `/billing/model-prices` | [列出模型价格规则](#get-billingmodel-prices) | 管理密钥 |
| `POST` | `/billing/model-prices` | [创建价格规则](#post-billingmodel-prices) | 管理密钥 |
| `PATCH` | `/billing/model-prices/:id` | [修改价格规则](#patch-billingmodel-pricesid) | 管理密钥 |
| `DELETE` | `/billing/model-prices/:id` | [删除价格规则](#delete-billingmodel-pricesid) | 管理密钥 |
| `GET` | `/billing/settings` | [读取计费设置](#get-billingsettings) | 管理密钥 |
| `PATCH` | `/billing/settings` | [修改计费设置](#patch-billingsettings) | 管理密钥 |
| `POST` | `/billing/model-prices/import/preview` | [预览价格导入](#post-billingmodel-pricesimportpreview) | 管理密钥 |
| `POST` | `/billing/model-prices/import/apply` | [确认并应用价格导入](#post-billingmodel-pricesimportapply) | 管理密钥 |
| `GET` | `/billing/model-prices/import/operations/:id` | [查询导入结果](#get-billingmodel-pricesimportoperationsid) | 管理密钥 |
| `GET` | `/billing/settings/diagnostics` | [查看服务层级统计](#get-billingsettingsdiagnostics) | 管理密钥 |
| `GET` | `/usage/overview` | [查看用量总览](#get-usageoverview) | 管理密钥 |
| `GET` | `/usage/records` | [列出用量记录](#get-usagerecords) | 管理密钥 |
| `GET` | `/usage/records/:id` | [查看单条用量记录](#get-usagerecordsid) | 管理密钥 |
| `GET` | `/usage/session-tree` | [查看会话树](#get-usagesession-tree) | 管理密钥 |
| `GET` | `/usage/aggregates` | [查询用量排行](#get-usageaggregates) | 管理密钥 |
| `GET` | `/usage/export` | [导出用量记录](#get-usageexport) | 管理密钥 |
| `GET` | `/usage/realtime` | [查看实时用量](#get-usagerealtime) | 管理密钥 |
| `GET` | `/usage/health/providers` | [查看供应商健康状态](#get-usagehealthproviders) | 管理密钥 |
| `GET` | `/usage/health/credentials` | [查看凭证健康状态](#get-usagehealthcredentials) | 管理密钥 |
| `GET` | `/observability/usage/api-keys` | [查询内存中的密钥用量](#get-observabilityusageapi-keys) | 管理密钥 |
| `GET` | `/observability/usage/queue` | [取出并移除排队的用量记录](#get-observabilityusagequeue) | 管理密钥 |
| `GET` | `/request-events` | [列出请求事件](#get-request-events) | 管理密钥 |
| `GET` | `/request-events/filter-options` | [查询事件筛选选项](#get-request-eventsfilter-options) | 管理密钥 |
| `GET` | `/request-events/:id` | [查看请求事件详情](#get-request-eventsid) | 管理密钥 |
| `GET` | `/request-events/export` | [导出请求事件](#get-request-eventsexport) | 管理密钥 |
| `GET` | `/request-logs` | [查询请求日志索引](#get-request-logs) | 管理密钥 |
| `GET` | `/observability/transaction-details` | [查看逐笔日志开关](#getput-observabilitytransaction-details) | 管理密钥 |
| `PUT` | `/observability/transaction-details` | [设置逐笔日志开关](#getput-observabilitytransaction-details) | 管理密钥 |
| `GET` | `/observability/logs` | [查询应用日志](#get-observabilitylogs) | 管理密钥 |
| `DELETE` | `/observability/logs` | [清空集群应用日志](#delete-observabilitylogs) | 管理密钥 |
| `GET` | `/observability/logs/errors` | [列出错误日志文件](#get-observabilitylogserrors) | 管理密钥 |
| `GET` | `/observability/logs/errors/:name` | [下载错误日志](#get-observabilitylogserrorsname) | 管理密钥 |
| `GET` | `/observability/logs/requests/:id` | [下载请求日志](#get-observabilitylogsrequestsid) | 管理密钥 |
| `GET` | `/plugins` | [列出已配置和已加载的插件](#get-plugins) | 管理密钥 |
| `GET` | `/plugins/store` | [浏览插件商店](#get-pluginsstore) | 管理密钥 |
| `POST` | `/plugins/store/:id/install` | [安装插件](#post-pluginsstoreidinstall) | 管理密钥 |
| `POST` | `/plugins/store/:id/uninstall` | [卸载插件](#post-pluginsstoreiduninstall) | 管理密钥 |
| `DELETE` | `/plugins/:id` | [卸载插件（别名）](#delete-pluginsid) | 管理密钥 |
| `GET` | `/plugin-store-auth` | [列出商店认证规则](#插件商店认证) | 管理密钥 |
| `POST` | `/plugin-store-auth` | [创建商店认证规则](#插件商店认证) | 管理密钥 |
| `GET` | `/plugin-store-auth/:id` | [查看商店认证规则](#插件商店认证) | 管理密钥 |
| `PATCH` | `/plugin-store-auth/:id` | [修改商店认证规则](#插件商店认证) | 管理密钥 |
| `DELETE` | `/plugin-store-auth/:id` | [删除商店认证规则](#插件商店认证) | 管理密钥 |
| `POST` | `/requests/api-call` | [通过 Home 发送 HTTP 请求](#post-requestsapi-call) | 管理密钥 |

## 系统信息与能力

### GET `/capabilities`

返回 Home 的构建信息和功能开关。管理面板可据此决定是否显示用量总览、请求明细、聚合排行、导出、实时诊断、健康归因和请求日志索引。

**响应字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `capabilities.usage` | boolean | 是否支持旧版 `GET /observability/usage/api-keys` 能力。 |
| `capabilities.antigravity_tos_pause_status` | boolean | 是否支持读取 Antigravity 凭证池当前的暂停状态。 |
| `capabilities.quota_snapshots` | boolean | 是否支持基于数据库的 `GET /quota/credentials` 额度快照列表。 |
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
| `capabilities.usage_token_breakdown_v2` | boolean | 是否所有已持久化用量行都具备规范化 Token 统计 v2 明细。可恢复的历史回填未完成时保持 `false`。 |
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
| `capabilities.oauth_usage` | boolean | OAuth 凭证和文件凭证用量归因是否可靠。 |
| `capabilities.logs` | boolean | 是否支持应用日志接口。 |
| `capabilities.request_error_logs` | boolean | 是否支持列出和下载请求错误日志。 |
| `capabilities.model_channel_bindings` | boolean | 模型组明细是否支持通过 `channels` 配置模型级渠道组绑定。 |
| `capabilities.topology` | boolean | 是否支持 `GET /topology` Home + CPA 集群拓扑接口。 |
| `capabilities.users` | boolean | 是否支持 `/users` 用户管理路由。 |
| `capabilities.access_groups` | boolean | 是否支持 `/channel-groups` 与 `/model-groups` 访问范围路由。 |
| `capabilities.channel_group_credential_candidates` | boolean | 添加凭证范围绑定时可读取轻量候选列表。 |
| `capabilities.user_period_limits` | boolean | 是否支持用户周期限额配置字段，以及 `GET /users/:id/period-limits` 和 `POST /users/:id/period-limits/reset`。 |
| `capabilities.credential_in_flight_snapshots` | boolean | 是否支持独立的 CPA 在途请求观测数据快照接口。 |
| `capabilities.credential_in_flight_snapshot_cursor` | boolean | `GET /credentials/in-flight` 是否支持数据库支持的稳定快照游标多页读取。 |
| `capabilities.credential_concurrency_limits_v2` | boolean | 是否支持凭证并发策略和实时准入计数接口。 |
| `capabilities.credential_cooldown_reset` | boolean | 是否支持通过 `DELETE /credentials/:credential_id/cooldown` 清除全部模型或指定模型的额度冷却。 |
| `server_info.home_version` | string | Home 构建版本。 |
| `server_info.home_commit` | string | Home 构建提交。 |
| `server_info.home_build_date` | string | Home 构建时间。 |

### GET `/server/latest-version`

通过 GitHub Releases API 获取 CLIProxyAPIHome 最新版本。设置了 `requests.proxy-url` 时，请求使用该代理。

无需参数。

**响应示例**

```json
{ "latest-version": "v7.0.0" }
```

**常见错误码**

| `error` | `message` |
| --- | --- |
| `request_create_failed` | `detail` |
| `request_failed` | `detail` |
| `unexpected_status` | `status 502: detail` |
| `decode_failed` | `detail` |
| `invalid_response` | `missing release version` |

### API 版本

旧版 `/v0/management` 已移除，访问时返回 `404`，不会重定向。请按[迁移指南](#从已移除的-v0-api-迁移)更新接口路径和配置请求体。

| 接口 | 基础路径 | 契约 |
| --- | --- | --- |
| 管理 API | `/v8/management` | 配置树和 Home 管理资源。 |
| 已移除的管理 API | `/v0/management` | 已移除，请使用 v8 路由和请求体。 |
| 用户 API | `/user` | 基础路径及用户令牌认证保持不变，见 [用户 API](../user/api_CN.md)。 |
| 插件资源 | `/v0/resource/plugins/...` | Home 返回的资源 URL 保留原路径。 |

v8 配置格式声明 `config-version: 8`。它与 Home 发布版本号独立，也不表示用户 API 或 RESP 协议升级到 v8。下方字段参考使用 v8 YAML/JSON 配置键路径。通过 HTTP 访问子树时，将点号换成 `/`。

### 监听地址与运行方式

Home 优先使用 `-addr`，其次使用 `cluster.yaml` 的 `node.port`。运行配置中的 `server.port` 仅下发给 CPA 节点。

Home 将管理数据存入 `cluster.yaml` 指定的数据库。未提供该文件时使用本地 SQLite。单个 SQLite 数据库仅支持一个活动 Home 进程，多实例部署请使用 PostgreSQL。

以下可选控制面板资源在构建时嵌入二进制文件，路径从站点根目录起算。

```text
GET /
GET /index.html
GET /management.html
GET /user.html
GET /assets/*
```

[返回接口索引](#接口索引)

## 节点与证书

### GET `/nodes`

列出当前连接到 Home 集群的 CPA 节点。多个 Home 实例共享数据库时，结果包含所有在线 Home 实例上报的 CPA 连接快照。

无需参数。

**响应示例**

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
| `nodes` | array | 当前活动的 CPA 节点。仅当存在配置订阅、证书指纹和 Home 实例身份均与活动的 `cpa_node_membership` 记录匹配时才返回。正在排空的快照和仅含版本信息的快照不在列表中。 |
| `plugin_report_required` | boolean | 当前 Home 配置是否期望 CPA 上报插件状态。至少一个已启用插件带有固定的商店清单时为 `true`。 |
| `plugin_report_statuses` | array | 共享数据库中保存的最新插件上报，按上报节点和上报元数据分组。单插件删除上报可以和其他插件保留的状态行同时存在。它们会一直保留到节点再次上报或被显式清理，不按 TTL 自动过期。这是 CPA 自报告的观测信息，不是强可信安装事实。 |
| `nodes[].node_id` | string | 从 Home 客户端证书得到的 CPA 节点 ID。 |
| `nodes[].node_name` | string/null | Home 管理的可选 CPA 节点名称。未命名时为 `null`。 |
| `nodes[].ip` | string | 节点 IP 地址。 |
| `nodes[].connected_time` | string | 当前活跃节点条目的首次连接时间。 |
| `nodes[].last_seen_at` | string | 所属 Home 最近一次刷新派生 `cpa_node` 快照的时间。 |
| `nodes[].last_heartbeat_at` | string | 活动成员记录最近一次持久化的心跳时间。使用旧协议时，即使没有收到 CPA 消息，Home 也可能刷新该时间。 |
| `nodes[].client_count` | integer | 当前 IP 下活跃 RESP 订阅连接数。 |
| `nodes[].healthy` | boolean | CPA 成员记录心跳与精确服务 Home 实例身份是否都健康。插件上报不影响此字段。 |
| `nodes[].home_id` | string | 当前服务此 CPA 的 Home 节点身份，格式为 `home_ip:home_port`。 |
| `nodes[].home_ip` | string | 当前服务此 CPA 的 Home 节点 IP 或集群广播身份。 |
| `nodes[].home_port` | integer | 当前服务此 CPA 的 Home 节点 RESP/cluster 端口。 |
| `nodes[].plugin_report_state` | string | 已配置插件的上报状态，可选值为 `not_required`、`missing_report`、`reported_partial`、`reported_failed` 或 `reported_ok`。当前不需要的插件上报失败不会让该状态变为失败。 |
| `nodes[].plugin_report_statuses` | array | 关联到当前活跃节点的插件上报，优先按节点 ID 匹配，缺失时按 IP 回退。 |
| `plugin_report_statuses[].node_type` | string | 上报节点类型。CPA 节点上报为 `cpa`，`home` 预留给 Home 节点上报。 |
| `plugin_report_statuses[].node_id` | string | 从 CPA Home 客户端证书得到的节点 ID。 |
| `plugin_report_statuses[].status` | string | 此上报分组的插件任务状态，当前为 `success` 或 `failed`。 |
| `plugin_report_statuses[].phase` | string | 此上报分组的任务阶段，例如 `install`、`load` 或 `delete`。 |
| `plugin_report_statuses[].ok` | boolean | 节点自报告的任务是否成功。 |
| `plugin_report_statuses[].plugins` | array | 属于此上报分组的每个插件安装/加载/删除结果。 |

### PATCH `/nodes/:node_id`

设置或清除 Home 管理的 CPA 节点名称。`node_id` 是客户端证书 ID。请求必须包含 `node_name`。字符串用于设置名称，`null` 或空字符串用于清除名称。名称会去除首尾空格，可以重复，最多 128 个 Unicode 字符且不能包含控制字符。请求体上限为 4 KiB，且必须只包含一个仅含 `node_name` 的 JSON 对象。格式错误、缺失或未知字段以及尾随 JSON 返回 `400 invalid_request`，超出上限返回 `413 invalid_request`。

**请求参数**

```json
{ "node_name": "primary-cpa" }
```

**清除名称**

```json
{ "node_name": null }
```

**响应示例**

```json
{
  "node_id": "cert-uuid",
  "node_name": "primary-cpa"
}
```

**常见错误**

| `error` | `message` |
| --- | --- |
| `invalid_request` | `detail` |
| `cpa_node_name_invalid` | `detail` |
| `cpa_node_not_found` | `detail` |

### GET `/topology`

返回共享数据库中的 Home 和 CPA 拓扑快照。活动连接的归属以 `cpa_node_membership` 为准，`cpa_node` 保存用于诊断的快照。订阅快照的证书指纹或完整的 `(HomeIP, HomePort, HomeStartedAt)` 归属信息与活动成员记录不匹配时，快照显示为 `draining`。

只有当选主进程仍然活跃且租约有效时，拓扑才会显示当前主节点。其他进程持有有效租约期间，恢复通信的 Home 以从节点身份加入。只有持有租约的进程可以续租。没有合格进程持有有效租约时，最先获得选主锁并成功提交选举事务的合格 Home 成为主节点。

无需参数。

**响应示例**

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
| `summary.stale_home_count` | integer | 数据库已知但已超过过期阈值的 Home 节点数量。 |
| `summary.unknown_home_count` | integer | 因身份或心跳数据缺失而无法判断健康状态的 Home 节点数量。 |
| `summary.cpa_count` | integer | 按证书指纹对活动和排空中快照去重后的逻辑 CPA 数。 |
| `summary.healthy_cpa_count` | integer | 成员记录心跳与精确 Home 实例身份都健康的活动 CPA 数。 |
| `summary.stale_cpa_count` | integer | 成员记录心跳或精确 Home 实例身份已已过期的活动 CPA 数。 |
| `summary.unknown_cpa_count` | integer | 无法确认精确服务 Home 实例身份的活动 CPA 数。 |
| `summary.plugin_attention_count` | integer | 插件上报为必需时，插件状态缺失、部分上报或失败的 CPA 节点数量。 |
| `summary.attention_count` | integer | 需关注的节点总数。每个状态为 `stale` 或 `unknown` 的 Home 和每个需关注的 CPA 各计一次。缺少主节点时再加一。 |
| `summary.missing_master` | boolean | 没有存活的 Home 进程持有有效主租约时为 true，即使其他 Home 健康。 |
| `summary.stale_after_seconds` | integer | 判定 Home 健康状态和校验租约所用的心跳超时时间。各 CPA 成员记录有独立的心跳超时时间。 |
| `summary.retention_after_seconds` | integer | 拓扑快照保留窗口。早于该窗口的记录不会出现在 `homes[]` 和 `cpas[]` 中。 |
| `management.home_id` | string | 当前处理管理请求的 Home 身份，格式为 `home_ip:home_port`。 |
| `management.home_ip` | string | 当前处理管理请求的 Home IP 或集群广播身份。 |
| `management.home_port` | integer | 当前处理管理请求的 Home 端口。 |
| `master` | object/null | 任期有效、租约未过期且精确匹配活动进程身份的 Home，没有符合条件的节点时为 `null`。 |
| `homes[]` | array | 集群中的 Home 节点列表。 |
| `homes[].id` | string | Home 身份，格式为 `ip:port`。 |
| `homes[].ip` | string | Home IP 或集群广播身份。 |
| `homes[].port` | integer | Home 集群的 RESP 端口。 |
| `homes[].role` | string | `master`、`follower` 或 `unknown`。 |
| `homes[].is_master` | boolean | 此 Home 是否持有当前有效的主租约。 |
| `homes[].reported_master` | boolean | 数据库中的 `cluster.is_master` 标记。租约到期后该标记仍可能为真。 |
| `homes[].lease_until` | string | 主租约到期时间，仅当前主节点返回该字段，同时见 `master.lease_until`。 |
| `homes[].health` | string | `healthy`、`stale` 或 `unknown`。 |
| `homes[].healthy` | boolean | `homes[].health` 是否为 `healthy`。 |
| `homes[].client_count` | integer | 此 Home 上报的活跃 CPA 配置订阅总数。 |
| `homes[].started_at` | string | Home 进程启动时间。 |
| `homes[].last_seen_at` | string | 共享数据库中保存的最后一次 Home 心跳时间。 |
| `homes[].cpa_count` | integer | 当前连接到此 Home 实例的活动 CPA 总数。 |
| `homes[].healthy_cpa_count` | integer | 此 Home 实例上健康的活动 CPA 数。 |
| `homes[].stale_cpa_count` | integer | 此 Home 实例上心跳已过期的活动 CPA 数。 |
| `homes[].unknown_cpa_count` | integer | 此 Home 实例上健康状态未知的活动 CPA 数。 |
| `cpas[]` | array | 活动与排空中 CPA 诊断快照。仅含版本信息的快照不会返回。 |
| `cpas[].node_id` | string | 从客户端证书得到的 CPA 节点 ID。 |
| `cpas[].node_name` | string/null | Home 管理的可选 CPA 节点名称。未命名时为 `null`。 |
| `cpas[].ip` | string | 所属 Home 观测到的 CPA 节点 IP。 |
| `cpas[].connected_time` | string | 此 CPA 快照在所属 Home 上首次观测到活跃连接的时间。 |
| `cpas[].last_seen_at` | string | 所属 Home 最近一次刷新此派生快照的时间。 |
| `cpas[].last_heartbeat_at` | string/null | 活动成员记录的含义同 `nodes[].last_heartbeat_at`。正在清理的快照（`draining`）返回 `null`。 |
| `cpas[].client_count` | integer | 此 CPA 快照代表的活跃 RESP 订阅数。 |
| `cpas[].state` | string | 订阅与当前成员记录中登记的 Home 实例匹配时为 `active`，否则为 `draining`。 |
| `cpas[].health` | string | `healthy`、`stale` 或 `unknown`。 |
| `cpas[].healthy` | boolean | `cpas[].health` 是否为 `healthy`。为保持向后兼容而保留。 |
| `cpas[].home_id` | string | 服务此 CPA 的 Home 身份，格式为 `home_ip:home_port`。 |
| `cpas[].home_ip` | string | 服务此 CPA 的 Home IP 或集群广播身份。 |
| `cpas[].home_port` | integer | 服务此 CPA 的 Home 集群的 RESP 端口。 |
| `cpas[].plugin_report_state` | string | 与 `nodes[].plugin_report_state` 语义相同。 |
| `cpas[].plugin_report_statuses` | array | 关联到此 CPA 节点的插件上报，优先按节点 ID 匹配，缺失时按 IP 回退。 |

### POST `/certificates/clients`

创建待签发的客户端证书申请记录，并返回节点完成证书注册所需的 Home JWT。

**请求参数**　可选 JSON 对象。无请求体、`{}` 或顶层 `null` 都保留旧版未命名行为。请求体上限为 4 KiB。提供对象时，它必须是唯一的 JSON 值且只能包含 `node_name`。格式错误、未知字段和尾随 JSON 返回 `400 invalid_request`。超出上限返回 `413 invalid_request`。

```json
{ "node_name": "primary-cpa" }
```

**响应示例**

```json
{
  "id": "cert-uuid",
  "home_jwt": "eyJhbGciOi...",
  "node_name": "primary-cpa"
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 待签发的客户端证书 ID。 |
| `home_jwt` | string | 用于注册的 JWT，包含目标 Home 的连接信息和注册密钥。 |
| `node_name` | string/null | Home 管理的可选 CPA 节点名称。未提供或规范化为空时为 `null`。 |

**常见错误**

| `error` | `message` |
| --- | --- |
| `invalid_request` | `detail` |
| `cluster_unavailable` | `cluster_unavailable` |
| `certificate_jwt_target_invalid` | `certificate_jwt_target_invalid` |
| `certificate_create_failed` | `detail` |
| `certificate_jwt_failed` | `detail` |
| `cpa_node_name_invalid` | `detail` |

[返回接口索引](#接口索引)

## 配置管理

使用 `/config` 读写配置树。按字段查询时，将配置键中的点号替换为 `/`。具体字段见[配置字段参考](#配置字段参考)。

### 配置写入的版本校验

成功读取 `/config`、`/config.yaml` 和 `/config/*path` 时，响应头会返回同一个强 `ETag`，代表包含供应商凭证的完整规范化 YAML 快照。修改其他字段也可能使子树的版本失效。写入成功后，响应头会返回数据库完成凭证协调后的新版本。

发送 `PUT`、`PATCH` 或 `DELETE` 时，将读取到的 `ETag` 连同双引号原样放入 `If-Match`。Home 在写入事务内校验版本。多个标签中有一个强标签匹配即可通过。空值或仅含弱标签的请求无法通过。省略该请求头时保留原有的无条件写入行为。单独使用 `*` 可匹配任意当前版本。

若返回 `412 precondition_failed`，Home 会在响应头中提供当前 `ETag`，并保留配置原状。请重新读取配置，核对差异后再提交草稿。

### GET `/config`

返回持久化 Home 配置和数据库中上游 API Key 凭证的规范化 v8 视图，包含 `config-version: 8`。这是持久化配置视图，不保证列出所有运行时默认值。未配置的可选字段可以省略。读取响应设置 `Cache-Control: no-store`。

v8 配置 GET（包括子树和 YAML）读取已提交数据，不初始化生命周期配置，也不对其加行锁。初始化和生命周期校验在启动阶段完成。生命周期记录缺失时返回 `500 config_load_failed`，不会在读取时创建默认值。

**响应节选**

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

v8 配置树可以包含 `server`、`management` 和上游密钥内容。JSON 读取（包括子树读取）仅明确隐藏 `oauth.providers.codex.live-media-relay.ice-servers[]` 中的 `username` 和 `credential`，并非通用脱敏接口。YAML 接口包含这些 TURN 凭证。

### GET/PUT/PATCH/DELETE `/config/*path`

`*path` 是用 `/` 分隔的对象键，例如 `/config/routing/retry/request-retry`。路径不支持数组下标，不能通过 `/config/api-keys/codex/0` 编辑单个分组。应读取并替换整个供应商列表。

| 方法 | 请求体 | 行为 |
| --- | --- | --- |
| `GET` | 无 | 直接返回所选值，其类型可以是对象、数组、数值、布尔值、字符串或 `null`。路径不存在时返回 `404 {"error":"not_found"}`。 |
| `PUT` | 原始 JSON 值 | 替换所选子树或叶节点，未提交的子字段被删除。可创建缺失的对象祖先节点。 |
| `PATCH` | 原始 JSON 值 | 对象递归合并，数组和标量整体替换，未提交的兄弟字段保留。`null` 保留为值，不表示删除。 |
| `DELETE` | 无 | 删除所选字段，并清理变空的祖先节点。路径不存在返回 `404`。不支持删除整个配置。 |

请求体直接发送值，不使用 v0 的 `{"value":...}`、`{"items":...}` 或重复根键包装。只有支持继承的字段才能用 `null` 表达继承，修改后的完整文档仍需通过类型校验。删除字段应使用 `DELETE`。

调用示例（每个请求都需要管理认证）。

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

**配置写入成功响应**

```json
{ "status": "ok", "config-version": 8 }
```

### PUT/PATCH `/config`

请求体必须是使用 v8 布局的 JSON 对象。`PATCH` 只修改提交的字段。`PUT` 替换完整配置，包括其中的上游凭证分组。若省略已有供应商分组，该组下的凭证会被清空。局部修改优先使用子树接口。完整替换前先读取当前文档，并保留 Home 管理的修订号字段。

每次修改在同一事务内读取数据库权威视图并应用变更，原子协调配置、生命周期设置及变化的供应商凭证，随后重载 Home 配置，必要时重载凭证。未改变的凭证保留 ID、运行时冷却状态和刷新诊断。读取时 Home 可能规范化分组名、拆分原生供应商分组。分组名称和位置不是凭证身份，编辑时应保留各 Key 返回的 `id`。

`access.api-keys` 仅投影普通客户端 Key 的值。替换 `/config/access/api-keys` 会创建或恢复指定普通 Key，保留已有归属和策略，软删除遗漏的普通 Key。删除该设置或在全量替换配置时省略该设置只会清空普通 Key。专属 Key 和私有池 Key 独立保存在数据库中。使用 `/access/api-keys` 查询三类 Key 的类型、ID、归属和分组。用户通过 `/user/api-keys` 管理自己的普通 Key。上游供应商分组位于 `/config/api-keys`。

### GET/PUT `/config.yaml`

`GET` 返回同一份持久化 v8 配置树的 YAML，响应类型为 `application/yaml; charset=utf-8`，并设置 `Cache-Control: no-store`。内容从数据库重建，不保留原始注释、排版或分组方式。

`PUT` 接收完整 v8 YAML 对象，遵循与 `PUT /config` 相同的完整替换、校验、凭证协调和只读字段规则。未注册 `PATCH /config.yaml`。旧版 v8 供应商和客户端字段作为别名接受，写入使用最新布局。其他旧字段和未知字段仍拒绝。

JSON 写入仅在新旧 ICE 服务器的 `urls` 列表内容和顺序相同时保留被省略的 TURN `username` / `credential`。显式 `""` 或 `null` 清空对应密钥字段。修改 URL 后不会继承另一服务器的密钥字段。YAML 完整替换不恢复省略的 TURN 凭证。

### 配置校验与 Home 管理的字段

| HTTP 状态码 | `error` | 含义 |
| --- | --- | --- |
| `400` | `invalid_json`、`invalid_body`、`config_must_be_object` | 请求格式错误或完整配置不是对象。 |
| `400` | `invalid_path`、`cannot_delete_config` | 路径遍历不支持，或尝试删除配置根节点。 |
| `400` | `invalid_config` | 未知字段或不支持的旧字段、不支持的版本或供应商、类型错误、分组或权重不合法。提交 `config-version` 时必须为整数 `8`。 |
| `400` | `read_only_field` | 修改或删除了 Home 管理的修订号。`field` 返回 `/` 分隔的字段路径。 |
| `404` | `not_found` | 所选配置字段不存在。 |
| `409` | `credential_identity_conflict` | 凭证身份与持久化记录冲突。 |
| `412` | `precondition_failed` | `If-Match` 未匹配当前配置版本。 |
| `422` | `invalid_config`、`invalid_credential` | 运行时配置或凭证协调校验失败。 |
| `500` | `config_load_failed`、`auth_load_failed`、`write_failed`、`reload_failed` | 数据库、读取、写入或重载失败。重载错误可能发生在提交之后，重试前应重新读取状态。 |

只读路径为 `credentials/concurrency/lifecycle-config-revision`、`credentials/concurrency/observation-barrier-revision` 和 `plugins/auth-revision`。替换包含这些字段的对象时，必须保留它们当前是否存在以及对应的值。直接设置或删除会被拒绝。

Home 将 `observability.usage.usage-statistics-enabled` 规范化为 `true`。旧的 `oauth.providers.aistudio.ws-auth` 仅为兼容保留并规范化为 `false`，不再下发。CPA 在 Home 模式下不提供 `/v1/ws`。

`routing.cooldown.disable-cooling` 仍控制 Home 本地调度冷却，下发给 CPA 的配置独立强制关闭 CPA 本地冷却。`server.port` 配置的是 CPA，运行中的 CPA 需重启才重新绑定端口。Home 监听仍使用 `-addr` 或 `cluster.yaml` 的 `node.port`。

`oauth.auth-dir` 仍是导入导出路径，不是运行时文件写入位置。

### 模型目录来源

`models` 子树持久化在数据库配置快照中，对应 `config` 表内键为 `models`、值为 JSON 对象的一行。可通过管理 API 设置，或使用 `-import` 从 `config.yaml` 导入。Home 在运行时从数据库读取。`config.yaml` 仅为导入/导出交换格式，单独修改文件不会更新运行中的 Home。

`models` 配置子树支持 `catalog`、`codex-catalog` 和 `devin-catalog`。各字段必须为 HTTP(S) URL 或绝对本地文件路径。空值保留内嵌回退目录和官方远程刷新。目录每 3 小时及来源变更时刷新。刷新失败保留最后一次有效目录，自定义来源不会回退到官方 URL。

Home 会加载全部三类目录，并将完整 `models` 子树下发给 CPA 节点，节点通过 `codex-catalog` 选择 Codex 客户端目录。Home 模式的 CPA 节点从 Home 获取通用及 Devin 模型列表，忽略节点自身的 `catalog` 和 `devin-catalog` 来源。通过现有 v8 配置或配置子树接口（例如 `/config/models`）修改这些字段。

对于 Codex OAuth 套餐，只有上游模型 ID 与 `codex-catalog` 中的模板 slug 完全匹配，且模板声明 `supports_reasoning_effort_updates: true` 时，`/models` 和 `/routing/model-definitions/:channel` 才返回 `support_configuration_update: true`，否则省略该字段。

通用目录中的旧标记不再生效。Codex API Key 模型仍使用各自的 `support-configuration-update` 配置。

### 请求参数与 OAuth 供应商设置

载荷规则使用 `/config/requests/payload`，Antigravity OAuth 配置使用 `/config/oauth/providers/antigravity`。二者都遵循配置树的读写规则，直接返回值、递归合并对象、整体替换数组并保留 `null`。

`PUT /config/requests/payload/filter` 请求体示例。

```json
[
  {
    "models": [{ "name": "*", "protocol": "responses" }],
    "params": ["metadata.debug"]
  }
]
```

`PATCH /config/oauth/providers/antigravity` 请求体示例。

```json
{
  "sensitive-words": ["API", "proxy"],
  "sensitive-words-replace": {
    "You are Codex, an agent based on GPT-5.": "You are a helpful coding assistant."
  },
  "connection-pool": { "enabled": true }
}
```

`oauth.providers` 下的设置仅作用于 OAuth。API Key 凭证使用自己的分组或密钥选项，不会隐式继承 v8 OAuth 供应商配置。

供应商共享的默认设置位于 `upstream.codex`、`upstream.claude`（含 `header-defaults` 和 `disable-cloaking-model-list`）及 `upstream.xai`。符合原有执行条件的 OAuth 和 API Key 请求都会应用这些设置，凭证上的显式设置优先。

通过 `oauth.auth-dir` 配置凭证目录，通过 `oauth.auth-auto-refresh-workers` 配置刷新并发数。客户端专属设置保留在 `client` 下，例如 `client.codex.optimize-multi-agent-v2`。

启动和导入时兼容旧版 OAuth 路径和扁平字段。只要出现规范字段，Home 就使用其值，包括显式的 `false`、`0`、空字符串和 `null`。省略规范字段时，旧版 OAuth 路径优先于扁平字段。旧版 v8 供应商和客户端的路径与请求体仍可使用，写入时采用规范名称。

Home 在存储和下发配置时保留兼容旧版的运行时字段，供当前版本的 CPA SDK 读取。

### Home 策略与 CPA 执行配置

现有配置接口也支持下列字段。所有值均持久化到数据库，并在配置读取和导入导出中保留。显式的 `false`、`0`、空集合和 `null` 会原样保留，SDK 默认值不会回写。CPA 执行字段依据 Home 当前依赖的 CPA SDK 版本校验，因此升级 SDK 通常即可支持新选项，无需改动 Home。未知字段仍被拒绝。标为 CPA 的配置仅由 Home 保存和下发，不会作用于 Home 自身的 HTTP 服务或上游连接。旧 CPA 节点可能忽略尚未支持的选项。

| 范围 | 字段 |
| --- | --- |
| Home 调度 | `routing.session-affinity-rebind-on`。`oauth.providers.antigravity.tos-pause-window`。`oauth.providers.antigravity.aicode-endpoint-mode`。`oauth.providers.antigravity.skip-refresh-on-tos-violation` |
| Home 模型目录 | `oauth.settings.<provider>[]`（`name`、可选 `alias`、`max-context-length`） |
| CPA 服务 | `server.max-request-body-bytes`、`server.response-compression.enabled/min-bytes`、`server.shutdown-timeout`、`server.github-token` |
| CPA 客户端兼容 | `client.codex.enable-apply-patch`、`client.codex.extra-user-agents`、`client.codex.web-search-result-cache.enabled/ttl/limit`、`client.claude.show-codex-commentary` |
| CPA Codex 执行 | `upstream.codex.upstream-request-compression`、`upstream.codex.upstream-request-compression-min-bytes`、`upstream.codex.websocket-compression`。`oauth.providers.codex.signin-with-chatgpt-identifier` |
| CPA Claude 执行 | `upstream.claude.server-side-fallback`、`upstream.claude.session-date-pin-days`（仅内存模式。使用 Home KV 时忽略）。`upstream.claude.header-defaults.native-entrypoints/anthropic-beta-strip/anthropic-beta-append/inject-diagnostics/client-request-id` |
| CPA 提示词策略 | `oauth.providers.antigravity.sensitive-patterns-replace`、`oauth.providers.devin.sensitive-patterns-replace`、`api-keys.claude[].keys[].cloak.sensitive-patterns-replace`。按顺序执行的 `{pattern, replacement}` Go RE2 规则 |
| 凭证执行选项 | 上游 API Key 的 `account-id`、`api-keys.vertex[].openapi`、`api-keys.vertex[].openapi-location`、`api-keys.<provider>[].connection-pool` 和 `api-keys.vertex[].stream-function-call-arguments`（组级和单 Key）、`api-keys.vertex[].keys[].interactions`（仅单 Key）、`api-keys.vertex[].models[].openapi`、`oauth.model-alias.vertex[].openapi` |

`routing.session-affinity-rebind-on` 决定已绑定凭证不可用时如何切换。`any`（默认）在任何切换时重新绑定。`quota` 在临时故障时保留原绑定，仅在配额、认证或模型支持错误时重绑。`never` 拒绝从仍有效的绑定切换。可用供应商变化不会改变会话绑定范围。禁用已绑定供应商的最后一个凭证时，`never` 会拒绝调度。

启用其他供应商也不会替换健康绑定。`routing.session-affinity-rebind-on-models` 接受规范化后的模型名称精确匹配，不支持模式或通配符。例如 `gpt-*` 不会匹配 `gpt-5`。命中时强制采用 `never`，优先于全局的 `any` 或 `quota`。

命中模型仍有有效绑定但所绑定的凭证不可用时，即使存在其他可用凭证，也会拒绝调度。过期绑定始终可以重新选择。重绑定只依据请求模型的当前故障或凭证级阻断。`quota` 下临时的并发避让或重试排除不会触发重绑。

`tos-pause-window` 在 Home 中默认 `0`（关闭）。省略或留空时显式下发 `"0"`，避免 CPA 节点回退到自身默认值。显式非空值保持不变。设置 `6h` 等正时长可启用。设为 `0`、`off`、`false`、`none` 或 `disabled` 可禁用。

带 `ErrorInfo.reason=TOS_VIOLATION` 的 Google RPC 403 `PERMISSION_DENIED` 会在该窗口内暂停整个 Antigravity 凭证池。暂停期间 Home 仅排除 Antigravity 候选，其他供应商的已有绑定保持有效，`never` 策略下也不受影响。

`oauth.providers.antigravity.aicode-endpoint-mode` 控制下发给 CPA 节点与 Home 主动配额采集器的 Antigravity 上游协议模式，支持 `v1internal`（默认）、`auto` 和 `v1alpha`。

设置为 `auto` 或 `v1alpha` 时，Home 会签发降权 `auth/aicode` 令牌并调用 `aicode.googleapis.com`（`GET /v1alpha:fetchQuotaStatus` 与 `GET /v1alpha:fetchLicenses`）。

若旧凭证缺少 `aicode` 作用域，会自动回退至 `v1internal` 并进入 30 分钟作用域冷却。运行时环境变量 `USE_AICODE=true|false` 可覆盖配置值。

`oauth.providers.antigravity.skip-refresh-on-tos-violation` 默认为 `false`（保持现有自愈刷新行为）。设为 `true` 后，Home 后台刷新调度器与下发后的 CPA 节点均会跳过处于 `403 TOS_VIOLATION` 状态的 Antigravity 凭证的周期性后台 OAuth `/token` 刷新，避免被标记账号继续经由共享代理 IP 触发刷新。健康、重新启用及非 TOS 错误凭证仍正常刷新。

`oauth.settings.<provider>[]` 覆盖 OAuth 模型的 `max-context-length`，在排除规则和别名之后、前缀之前应用。对于带命名空间的渠道（`copilot`、`devin`），`name` 同时支持裸目录 ID 和供应商限定源名（例如 `gpt-5.3-codex` 或 `copilot/gpt-5.3-codex`、`swe-2` 或 `devin/swe-2`）。

匹配 `alias` 的条目优先于匹配 `name` 的条目，凭证前缀副本会继承解析结果。不影响 API Key 模型。

`connection-pool` 需显式启用。空块 `connection-pool: {}` 使用 CPA 默认值（`idle-conn-timeout: 300s`、`max-idle-conns-per-host: 2`）。字段为 `enabled`、`idle-conn-timeout`、`max-idle-conns-per-host`。单 Key 配置覆盖组配置。缺失或 `null` 的字段继承组值，`enabled: false` 表示该 Key 禁用。有效配置随凭证下发，Home 自身不创建连接池。

八类 API Key 的 V8 回读和 YAML 导出都会保留提交时的组成员、分组连接池和单 Key 覆盖。可以区分字段缺省、`null`、`{}`、显式的 `enabled: false` 和 `max-idle-conns-per-host: 0`。旧凭证若已丢失原始分组，会保留现有表示，直到用户重新提交分组。凭证 ID、轮换后的密钥和删除状态均以数据库中的当前记录为准。

`api-keys.vertex[].models[].openapi` 和 `oauth.model-alias.vertex[].openapi` 的显式 `true`/`false` 会在凭证下发时投影到 `vertex_model_openapi` 属性。未设置或 `null` 时保留 CPA 的自动路由。凭证级规则优先于 OAuth 别名规则，别名规则不影响 API Key 凭证。删除设置后，下次派发或刷新即不再携带该投影，无需重写数据库凭证。凭证执行选项格式损坏时，合成、派发或刷新会明确失败，不会静默丢弃。

`server.github-token` 是下发给可信 CPA 节点的秘密，不是 Home 管理密钥。凭证身份、秘密和调度信息仍保存在认证记录中。凭证的原始私有配置仅保留供导出，不随凭证下发给 CPA。

### 凭证并发策略的生命周期

两个配置响应都包含 `credentials.concurrency` 对象。`lifecycle-config-revision` 和 `observation-barrier-revision` 由 Home 管理，客户端替换整个配置或该子树时必须保留这两个字段的当前值。Home 从单例记录派生它们。观测数据屏障初始为 `0`，在策略变更时单调递增，Home 始终下发当前值。不能通过 YAML 导入或管理 API 修改这两个修订号。

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `lifecycle-config-revision` | 初始化时为 `1` | Home 管理的单调递增生命周期修订号。 |
| `observation-barrier-revision` | 初始化时为 `0` | Home 管理的单调递增策略观测数据屏障修订号。 |
| `cpa-heartbeat-timeout` | `3s` | CPA 心跳超时。 |
| `cpa-cancel-bound` | `5s` | CPA 取消操作的最长等待时间。 |
| `reclaim-grace` | `5s` | 回收前的宽限期。 |
| `cleanup-interval` | `5s` | 清理任务的执行间隔。 |

所有时长必须为正数。Home 还要求 `node.heartbeat-timeout + reclaim-grace > cpa-heartbeat-timeout + cpa-cancel-bound`，时长求和溢出也会被视为无效。存在状态为 `active` 或 `canceling` 的 CPA 成员记录时，仅对 `cpa-heartbeat-timeout`、`cpa-cancel-bound`、`reclaim-grace` 或 `cleanup-interval` 的变更返回 `lifecycle configuration is in use`。

完全相同的配置会按未变更接受，非安全时序调优字段仍可更新。

Home 在下发的配置中声明 `home-heartbeat-protocol: 1`。支持该协议的 CPA 在配置订阅参数末尾追加 `home-heartbeat/1`，默认每秒发送一次 `PING home-heartbeat/1`。Home 校验成员记录并成功持久化心跳后才返回带相同载荷的 PONG。CPA 仅在收到该 PONG 后延长接收期限。配置推送、集群消息和 RTT 探测均不能为任一端续期。任一端不支持该协议时，连接沿用由 Home 定时发起的旧心跳。双方均升级后才能可靠识别静默失联的 CPA。

临时数据库超时时，Home 跳过本次 PONG。若在 `cpa-heartbeat-timeout` 内一直未能成功持久化心跳，Home 会隔离该连接对应的生命周期。计时在同步客户端数量与发送初始消息之前开始，断线或退订不会取消计时。即使数据库不可用，到期也会取消关联命令连接和本地任务。明确的成员记录失效或 Home 被隔离仍立即触发连接隔离。

[返回接口索引](#接口索引)

## 用户管理

`POST /users` 和 `PUT/PATCH /users/:id` 接受 `disabled`。禁用用户会使会话失效并停止调度。停用用户或凭证保留绑定。删除凭证释放对应名额，删除用户撤销 Key 并释放全部关联名额。删除仍有凭证或有效预占的代理返回 `409 proxy_in_use`。

### GET `/users`

列出用户。服务端只支持可选的 `proxy_id` 查询参数。按用户名查找时，在响应中匹配 `users[].username`，保存数字 `id`，以后用 `GET /users/:id` 精确查询。用户名可以修改。列表和详情均不返回用户邮箱地址。

列表和详情均包含 `disabled` 和 `proxy_binding`。汇总 `status` 可为 `""`（无分配）、`preferred`（首次授权偏好）、`bound`、`unbound`、`reserved` 或 `mixed`。`credential_count` 不含预占。预占明细省略 `credential_id`，提供 `reserved_until`。混合状态请逐项读取 `assignments`，见[私有凭证与固定代理](#私有凭证与固定代理)。

**响应示例**

```json
{
  "users": [
    {
      "id": 1,
      "username": "alice",
      "disabled": false,
      "proxy_binding": {
        "user_id": 1, "username": "alice", "status": "",
        "credential_count": 0, "assignments": [],
        "proxy_id": "", "proxy_name": "", "health_status": "", "enabled": false
      },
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

**路径参数**

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | integer | 是 | `user.id`。必须大于 `0`。 |

**响应示例**

```json
{
  "user": {
    "id": 1,
    "username": "alice",
    "disabled": false,
    "proxy_binding": {
      "user_id": 1, "username": "alice", "status": "",
      "credential_count": 0, "assignments": [],
      "proxy_id": "", "proxy_name": "", "health_status": "", "enabled": false
    },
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

用户记录中的 `period_limits_summary` 是基于用户配置生成的摘要，无需查询用量。`enabled_windows` 列出已配置限额的窗口（`5h`/`1d`/`7d`/`30d`），`zero_limit_windows` 列出限额为 `0`（立即阻断）的窗口。查询实时用量和剩余额度请调用 `GET /users/:id/period-limits`。

### POST `/users`

创建用户。

**请求示例**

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
| `username` | string | 是 | 用户名。也接受 `user_name`、`user-name`。 |
| `password` | string | 否 | 非空明文会以 bcrypt 哈希存储。已有合法 bcrypt 哈希会原样保留，便于迁移。响应不返回密码材料，只返回 `password_set`。 |
| `credits` | number | 否 | 用户积分余额，默认为 `0`。启用余额限制时，如果 Key 绑定用户的余额 `<= 0`，RESP `RPOP auth` 返回 `user_credits_insufficient`。建议通过 `/billing/balance-records/recharge` 或 `/billing/balance-records/deduct` 调整余额，便于保留变动记录。 |
| `credits_unlimited` | boolean | 否 | 为 `true` 时，调度不检查总余额，扣费也不会减少余额。周期限额仍生效。默认为 `false`。 |
| `billing_multiplier` | number 或 null | 否 | 作用于该用户标准计费请求的非负倍率（如 `0.8` 表示八折，`0` 表示免费）。`null` 表示清除，即按 `1` 计。非法值返回 `400`，代码为 `invalid_limit`。用户响应包含该值。 |
| `disabled` | boolean | 否 | 默认 `false`。更新时设为 `true` 会使现有登录失效、取消进行中的授权并停止该用户的 Key 调度。 |
| `timezone` | string | 否 | 自然日/周/月使用的 IANA 时区。默认 `Asia/Shanghai`。 |
| `limit_5h_credits` | number/null | 否 | 5 小时积分限额。`null` 清除/关闭。`0` 立即不可用。 |
| `window_mode_5h` | string | 否 | `first_use`（默认。别名 `fixed`）或 `sliding`。 |
| `limit_1d_credits` | number/null | 否 | 1 天积分限额。 |
| `window_mode_1d` | string | 否 | `first_use`、`sliding`（别名 `rolling`）或 `calendar`（默认 `first_use`）。 |
| `limit_7d_credits` | number/null | 否 | 7 天积分限额。 |
| `window_mode_7d` | string | 否 | `first_use`、`sliding`（别名 `rolling`）或 `calendar`（默认 `first_use`）。 |
| `week_reset_day` | integer | 否 | 自然周起点，`1=周一` .. `7=周日`（默认 `1`）。 |
| `week_reset_hour` | integer | 否 | 自然周起点小时 `0-23`（默认 `0`）。 |
| `limit_30d_credits` | number/null | 否 | 30 天/自然月积分限额。 |
| `window_mode_30d` | string | 否 | `first_use`、`sliding`（别名 `rolling`）或 `calendar`（默认 `first_use`）。`calendar` 为自然月。 |
| `mfa` | 任意有效的 JSON | 否 | 存入 `user.mfa`。 |
| `passkey` | 任意有效的 JSON | 否 | 存入 `user.passkey`。 |

**响应**　成功返回 `200` 和 `user` 对象。需要 `proxy_binding` 字段时请再调用 `GET /users/:id`。

语义校验失败，以及结构合法 JSON 中可定位的字段类型错误，会返回 HTTP `400` 并携带结构化的 `field_errors` 数组，客户端无需解析 `message` 字符串即可本地化并定位字段。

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

更新用户。`PUT` 和 `PATCH` 均支持局部更新，只修改请求体中出现的字段。

例如，提交 `{"disabled":true}` 停用用户并保留代理绑定。重新启用后需要重新登录。

**请求示例**

```json
{
  "username": "alice-updated",
  "password": "new-plaintext-password",
  "credits": 20,
  "mfa": { "enabled": false },
  "passkey": []
}
```

所有字段均可选。如果出现 `username`，则不能为空。`credits` 如果出现，会替换用户当前点数余额。对于计费工作流，优先使用 `/billing/balance-records/recharge` 和 `/billing/balance-records/deduct`，以便余额变更拥有分类账记录。
当用户需要无限总余额、但仍受独立周期限额约束时，将 `credits_unlimited` 设为 `true`。
请求中出现 `password` 且更新成功时，会递增用户会话版本，使此前签发的所有用户登录令牌失效。管理 API 不会签发替换用户会话。

校验失败使用与 `POST /users` 相同的 `field_errors` 契约。

**响应**　成功返回 `200` 和 `user` 对象。需要 `proxy_binding` 字段时请再调用 `GET /users/:id`。

### DELETE `/users/:id`

软删除用户，撤销相关 Key 和私有凭证并释放代理容量。

无需请求体。

**响应示例**

```json
{ "status": "ok" }
```

**常见错误**

| `error` | `message` |
| --- | --- |
| `not_found` | `record not found` |
| `invalid body` | `username is required` |

### PUT/DELETE `/users/:id/proxy`

`PUT /users/:id/proxy` 提交 `{"proxy_id":"proxy_b"}` 一次迁移该用户当前的全部私有凭证。容量只计算新增名额，容量不足时整批回滚。无凭证时仅保存首次授权偏好（`preferred`），不占名额。`DELETE /users/:id/proxy` 解除全部绑定并暂停新增授权，直至重新分配。改变用户级绑定时取消该用户进行中的授权。

用户级 `PUT/DELETE /users/:id/proxy` 成功时返回 `200 {"status":"ok"}`。用户不存在返回 `404 user_not_found`。未指定目标代理返回 `400 proxy_id_required`。代理不可用或容量不足时返回 `409 proxy_unavailable`。用户级或单凭证操作若返回 `500 reload_failed`，数据库已提交，重试前请重新查询绑定。

`GET /users?proxy_id=proxy_a` 匹配任一关联代理。`GET /users` 和 `GET /users/:id` 返回 `disabled` 与 `proxy_binding`。`assignments` 列出每个私有凭证和新增授权预占。状态为 `bound`、`unbound` 或 `reserved`。预占项包含 `reserved_until`。代理或状态不一致时汇总为 `mixed`，请以明细为准。空状态表示没有分配。

**混合绑定示例**　以下对象为用户响应的 `proxy_binding` 字段。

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

### GET `/users/:id/period-limits`

返回用户周期限额配置与当前用量。

响应包含 `timezone`、`credits`、`credits_unlimited` 和 `windows[]`。每个窗口包含下表所列字段。

| 字段 | 说明 |
| --- | --- |
| `id` | `5h`、`1d`、`7d` 或 `30d`。 |
| `enabled` | 已配置限额时为 `true`（`limit != null`）。 |
| `limit` | 窗口积分上限。`null` 表示关闭。 |
| `used` | 当前窗口已消费的积分（`SUM(billing_charge.amount)`）。 |
| `remaining` | 启用时为 `max(limit - used, 0)`。 |
| `mode` | 规范值为 `first_use`、`sliding` 或 `calendar`（`calendar` 仅 `1d`/`7d`/`30d`）。别名 `fixed`→`first_use`，`rolling`→`sliding`。 |
| `window_start` / `window_end` / `reset_at` | 活跃窗口边界。 |
| `usage_epoch` | 软重置标记。只统计该时间之后的扣费。 |

`5h` 支持 `first_use`（默认，**首次成功计费扣费**开 5h 窗。兼容别名 `fixed`）或 `sliding`（滚动 5h）。`1d`/`7d`/`30d` 支持 `first_use`（默认，首次计费起算时长。兼容别名 `fixed`）、`sliding`（滚动时长）或 `calendar`（自然日/周/月）。

派发探测不会打开 `first_use` 窗口。自然周期使用 `timezone`（默认 `Asia/Shanghai`）。自然周使用 `week_reset_day`（1=周一..7=周日）和 `week_reset_hour`。自然 `30d` 按自然月计算。

**Claude Code 与 Codex 的周期规则**
- 短周期 `5h` 默认使用 `first_use`。首次成功计费后开启 5 小时窗口，窗口限制的是累计消费的积分。
- 长窗 `7d`/`30d` 可独立叠加。两层同时生效（AND）。
- 需要自然日/周/月刷新时，对 `1d`/`7d`/`30d` 选 `calendar`。
- 需要“随时间滚动恢复”时选 `sliding`（别名 `rolling`）。

### POST `/users/:id/period-limits/reset`

软重置周期计数，不删除账单历史。

**请求体**

```json
{ "windows": ["5h", "1d"], "mode": "counter" }
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `windows` | string[] | 否 | `5h`/`1d`/`7d`/`30d` 子集。空/省略表示全部。 |
| `mode` | string | 否 | `counter`（默认）为每个选中窗口设置 `usage_epoch_* = now` 并清除对应的 `period_window_start_*`。`window_only` 清除 `period_window_start_*`。对于 `sliding` 和 `calendar` 窗口，还会更新 `usage_epoch_*` 以重置 `used`。 |

空请求体、省略 `windows`、`windows: []` 或 `windows: null` 都固定重置四个窗口，并按稳定顺序返回 `5h`、`1d`、`7d`、`30d`。即使某个窗口当前未启用或未激活，也会包含在目标集合中。

**响应**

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

`limits` 是重置后的完整状态（在同一事务内重建），结构与 `GET /users/:id/period-limits` 完全一致。客户端可直接用响应更新本地状态，无需额外读取。

校验失败和可定位的 JSON 类型错误返回 HTTP `400`，携带用户写入章节描述的 `field_errors` 契约，错误码为 `invalid_reset_mode`（字段 `mode`）与 `invalid_reset_windows`（字段 `windows`）。JSON 语法错误可能不包含 `field_errors`。

周期限额在派发时对采用标准计费的 Key 生效（`user_credits_insufficient` 与 `user_period_limit_exceeded`）。当 `credits_unlimited=true` 时跳过总余额检查，但已启用的周期窗口仍会拦截。

周期限额在请求完成并记账后更新。最后一笔或并发请求可能使已用量 `used` 超过上限 `limit`，之后的新请求会被拦截。`first_use` 从首笔实际扣费开始计时，调度探测不会启动窗口。

[返回接口索引](#接口索引)

## 客户端 API Key

- `GET /access/api-keys` 的 `key_type` 区分三类 Key。普通 Key（`public`）只访问公共池。专属 Key（`dedicated`）只访问 `auth_id` 对应的单个凭证，删除该凭证时同步撤销。私有池 Key（`private_pool`）按 `user_id` 动态选择该用户的私有凭证，空池不回退。每人可通过[用户接口](../user/api_CN.md#私有池-key)主动创建、查看、轮换或撤销一把私有池 Key。
- 两类私有 Key 均不能转移所有者或改变类型。管理端可通过 `PATCH /access/api-keys` 轮换值或设置分组。调度使用该 Key 自身的渠道组、模型组与凭证范围的交集。指定凭证、重试和会话亲和均遵守这一范围。固定代理、并发、冷却和上游额度规则继续生效。两类私有 Key 共用[私有凭证计费开关](#get-billingsettings)。

API Key 写入若显式引用已软删除的凭证范围或模型范围，会原子拒绝并返回 `400 invalid_access_group`。请刷新范围列表后重试。此规则同时适用于管理端和用户端 API Key 写入。禁用但未删除的范围仍可绑定，并保留其限制。未知 ID 保持原有的拒绝放行行为。

### GET `/access/api-keys`

响应头 `ETag` 是当前可见 API Key 集合的强校验值。客户端读取列表、修改后再整体写回时，应在 `PUT /access/api-keys` 的 `If-Match` 请求头中传入该值。

返回 Home 接受的客户端 API Key。

无需参数。

**响应示例**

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

**字段说明**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `api-keys` | 字符串数组 | 兼容旧客户端的原始 Key 列表。 |
| `items` | 数组，元素为 `APIKeyEntry` | 结构化 API Key 记录。 |
| `api_key_entries` | 数组，元素为 `APIKeyEntry` | `items` 的别名。 |
| `APIKeyEntry.id` | integer | API Key 的稳定数据库主键。 |
| `APIKeyEntry.api_key_id` | integer | `id` 的别名。 |
| `APIKeyEntry.api-key` | string | 客户端 API Key。 |
| `APIKeyEntry.api_key` | string | `api-key` 的别名。 |
| `APIKeyEntry.display_name` | string/null | 可选、可编辑的展示名称。仅作为元数据，不影响鉴权或绑定。 |
| `APIKeyEntry.user-id` | integer/null | 绑定的 `user.id`。`null` 表示未绑定。 |
| `APIKeyEntry.user_id` | integer/null | `user-id` 的别名。 |
| `APIKeyEntry.key_type` | string | 只读。`public`、`dedicated`、`private_pool` 的自动生成前缀分别为 `sk_public_`、`sk_private_`、`sk_pool_`。旧 Key 和自定义值按数据库绑定识别。 |
| `APIKeyEntry.auth_id` | string/null | 专属 Key 绑定的凭证 ID，只读。普通 Key 和私有池 Key 均为 `null`。 |
| `APIKeyEntry.channels` | 整数数组 | 绑定的渠道组 ID。空数组通常不额外限制。 |
| `APIKeyEntry.model_groups` | 整数数组 | 绑定的模型组 ID。空数组通常不额外限制。 |
| `APIKeyEntry.channels_removed`、`APIKeyEntry.model_groups_removed` | boolean | 仅专属 Key 和私有池 Key 返回。为 `true` 表示最后一个分组已删除，该 Key 暂停使用。管理员可通过 `PATCH /access/api-keys` 显式设置相应分组字段来恢复。 |

新建或更改密钥值时，使用其他类型的保留前缀会返回 `400 invalid_api_key_prefix`。改变前缀无法改变 Key 类型。

### POST `/access/api-keys`

原子创建一个客户端 API Key，不替换现有列表。

```json
{
  "api_key": "client-key-1",
  "display_name": "生产环境 key",
  "user_id": 1,
  "channels": [1],
  "model_groups": [2]
}
```

密钥字段也接受 `api-key`、`key` 或 `value`。`user-id` 和 `model-groups` 作为别名。`display_name` 可选。首尾空白会被去除，空字符串或 `null` 表示不设置展示名称。展示名称最多包含 128 个 Unicode 字符且不能包含控制字符。无效名称返回 `400 invalid_display_name`。

新的密钥值会获得新的稳定标识。如果重新添加与历史软删除记录完全相同的密钥值，则恢复原记录并复用原标识。创建已存在的活跃密钥会返回 `409 api_key_exists`。

**成功响应**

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

整体替换客户端 API Key 列表。

**字符串数组请求体**

```json
["client-key-1", "client-key-2"]
```

**或**

```json
{ "items": ["client-key-1", "client-key-2"] }
```

也接受结构化条目。包装字段可以是 `items`、`api-keys`、`api_keys` 或 `api_key_entries`。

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

**条目字段**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `api_key` | string | 条件必填 | 客户端 API Key。也接受 `api-key`、`key`、`value`。 |
| `display_name` | string/null | 否 | 可选展示名称，最多 128 个 Unicode 字符且不能包含控制字符。对未变化的 Key 省略该字段会保留原名称。传空字符串或 `null` 会清空名称。 |
| `user_id` | integer/null | 否 | 绑定的 `user.id`。也接受 `user-id`。对未变化的 Key 省略时保留原归属。传 `0` 或 `null` 清空绑定。 |
| `channels` | 整数数组 | 否 | 渠道组 ID。对未变化的 Key 省略时保留原渠道绑定。 |
| `model_groups` | 整数数组 | 否 | 模型组 ID。也接受 `model-groups`。对未变化的 Key 省略时保留原模型组绑定。 |

如果 `user_id` 引用不存在的用户，接口返回 `404 user_not_found`。

`PUT` 是普通 Key 的完整列表替换操作，以最后一次写入为准。同一 Key 重复出现时使用最后一条。对于此操作，`id` 和 `api_key_id` 仅用于响应，在结构化输入中会被忽略。未改变的密钥值保留原标识，遗漏的普通 Key 会软删除，遗漏的专属 Key 和私有池 Key 会保留，新值会获得新标识。

如果新值恢复了完全相同的软删除记录，则复用原标识。对于已有 Key 值（包括正在恢复的软删除记录），省略 `display_name`、`user_id`、`channels` 或 `model_groups` 会分别保留数据库中的值，因此原始字符串条目也保持兼容。

数据库中不存在的新 Key 对省略字段使用空默认值。

为兼容旧客户端，`If-Match` 为可选请求头。提供该请求头时，Home 会在同一事务内将一个或多个强 ETag 与当前集合 ETag 原子核对。过期、弱、通配符或格式错误的校验值返回 `412 api_keys_precondition_failed`，且不会修改任何 Key。

不提供 `If-Match` 时保留旧版无条件替换行为。显式空数组（`[]`，或任一支持的包装字段包含 `[]`）仅删除普通 Key。专属 Key 随凭证删除而撤销，私有池 Key 由用户单独撤销。`null`、null/空白/无效条目、缺少 Key 值、互相冲突的 Key 别名或同时提供多个包装字段别名都会返回 `400`，且不修改集合。

`POST`、`PUT`、`PATCH` 请求体上限为 1 MiB。超过限制返回 `413 request_body_too_large`。

**成功响应**

```json
{ "status": "ok" }
```

### PATCH `/access/api-keys`

更新一个客户端 API Key。优先使用稳定的 `id` / `api_key_id` 定位。旧的 `index`、`old/new` 和原始 Key 选择器继续作为兼容方式，后端会先将其解析到一条数据库记录，再执行定向更新。使用 `old/new` 时，如果旧值不存在，会原子创建 `new`。此接口还可以更新已有 API Key 的 `display_name`、`user_id`、`channels` 和 `model_groups`。

对 `dedicated` 和 `private_pool`，可按 ID 轮换值、修改展示名称或设置分组。更换或清空所有者返回 `409 dedicated_api_key`。`key_type`、`auth_id` 只读。

**按 ID 更新**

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

仅更新绑定时，可以按 ID 定位而不重复发送密钥值。

```json
{ "api_key_id": 1, "channels": [1] }
```

仅更新展示名称不会轮换 Key，也不会改变归属和分组绑定。

```json
{ "api_key_id": 1, "display_name": "主生产 key" }
```

传空字符串或 `null` 可以清空展示名称。

```json
{ "api_key_id": 1, "display_name": null }
```

**按下标更新**

```json
{ "index": 0, "value": "new-key" }
```

**按原值和新值更新**

```json
{ "old": "old-key", "new": "new-key" }
```

**绑定更新**

```json
{
  "api_key": "client-key-1",
  "user_id": 1,
  "channels": [1],
  "model_groups": [2]
}
```

**清空用户绑定**

```json
{ "api_key": "client-key-1", "user_id": 0 }
```

**字段说明**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | integer | 条件必填 | 推荐使用的稳定 API Key 标识。也接受 `api_key_id`、`api-key-id`。 |
| `index` | integer | 条件必填 | 从 0 开始的下标。 |
| `value` | string 或 `APIKeyEntry` | 条件必填 | 和 `id` 或 `index` 配套的新值。支持结构化条目。 |
| `old` | string | 条件必填 | 要查找的旧 Key。 |
| `new` | string | 条件必填 | 新 Key。旧值不存在时追加。 |
| `api_key` | string | 条件必填 | 旧版原始 Key 选择器。和 `id` 同时提交时必须匹配该记录。也接受 `api-key`、`key`。 |
| `display_name` | string/null | 否 | 替换展示名称，最多 128 个 Unicode 字符且不能包含控制字符。首尾空白会被去除，空字符串或 `null` 会清空名称。 |
| `user_id` | integer/null | 否 | 绑定的 `user.id`。也接受 `user-id`。传 `0` 或 `null` 清空绑定。 |
| `channels` | 整数数组 | 否 | 渠道组 ID。 |
| `model_groups` | 整数数组 | 否 | 模型组 ID。也接受 `model-groups`。 |

**成功响应**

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

仅删除普通 Key。优先按稳定 ID 定位，也支持按下标或值定位。对 `dedicated` 和 `private_pool` 均返回 `409 dedicated_api_key`。专属 Key 随凭证删除而撤销。私有池 Key 由所有者调用 `DELETE /user/private-pool/key` 撤销。

**查询参数**

| 查询参数 | 类型 | 说明 |
| --- | --- | --- |
| `id` | integer | 推荐使用的稳定 API Key 标识。也接受 `api_key_id`、`api-key-id`。 |
| `index` | integer | 删除指定从 0 开始下标的 Key。 |
| `value` | string | 删除去除首尾空白后与该值匹配的 Key。 |
| `api_key` | string | `value` 的别名。 |
| `api-key` | string | `value` 的别名。 |
| `key` | string | `value` 的别名。 |

**响应示例**

```json
{ "status": "ok" }
```

未知 ID 返回 `404 api_key_not_found`。如果同时提交的 ID 和 Key 选择器指向不同记录，接口返回 `400 invalid_api_key_selector`。

[返回接口索引](#接口索引)

## 凭证管理

这里管理 OAuth 和文件凭证。供应商的上游 API Key 见[上游 API Key 配置](#上游-api-key-配置)。通过 `ownership` 区分公共和私有凭证。

`GET /credentials?ownership=private&user_id=7&proxy_id=proxy_b&provider=codex&status=active` 支持独立筛选。`ownership` 为 `public` 或 `private`，`proxy_id` 按实际命中的池内出口筛选。私有凭证还返回 `user_id`、`username` 和 `api_key_id`。禁止任意修改私有凭证字段。

### GET `/credentials`

列出通过 OAuth 授权或文件导入的凭证。

默认同时列出公共和私有凭证。可组合使用 `ownership`（`public` 或 `private`）、`user_id`、`proxy_id`、`provider`（不区分大小写）和 `status` 筛选。结果按 `name` 升序排列，同名项保持数据库行 ID 的顺序。

下载、启停、字段更新、删除和刷新均先应用相同的查询筛选条件，再定位凭证。

- `proxy_id` 按每条凭证的 `effective_proxy_id` 筛选，包括自带或继承的代理地址命中池内记录的公共凭证。同一用户的凭证分属多个代理时，只匹配所选代理上的凭证。批量删除默认只影响公共凭证，删除私有凭证时须显式指定 `ownership=private`。
- 单条操作建议使用列表返回的 `id`。显式指定的 ID 不在筛选范围内时返回 `404`，不会再按文件名查找。筛选后名称仍匹配多条记录时返回 `409 ambiguous_credential_name`，请改用 ID。
- 支持查询参数 `index` 的接口按当前筛选结果从 0 开始计数，请携带与列表相同的筛选条件。按序号命中私有凭证但未指定 `ownership=private` 时返回 `400 private_ownership_required`。列表可能发生变化时请使用 ID。
- 归属无效、重复传入同一查询参数、同一定位字段的别名取值冲突、序号格式错误或为负数、将序号与其他定位参数混用时返回 `400`。

管理端可根据 `supports_reauthorization` 决定是否展示[重新授权](#post-credentialscredential_idreauthorize)入口。支持重新登录的公共 OAuth 凭证返回 `true`，包括 Kimi 和 Kimi AI。管理端查看私有凭证、插件或静态 Key 时，该字段为 `false`。代理可用性及供应商配置会在发起授权时检查。

**私有凭证操作一览**

| 操作 | 管理端行为 |
| --- | --- |
| 下载、刷新、删除 | 支持。推荐使用列表中的 `id`。下载内容包含敏感凭证数据。删除同步撤销专属 Key，保留私有池 Key。 |
| 启停 | 调用 `PATCH /credentials/status`，例如 `{"name":"credential-uuid","disabled":true}`。 |
| 修改并发上限 | 支持 `PATCH /credentials/:credential_id/concurrency-policy`，也可通过 `PATCH /credentials/fields` 只提交定位和并发策略字段。 |
| 编辑其他字段 | `PATCH /credentials/fields` 返回 `409 private_credential`。通过 `PUT/DELETE /credentials/:credential_id/proxy` 分配或解除代理。 |
| 查询与采集额度 | `GET /quota/credentials/:credential_id` 读取快照。`POST /credentials/quota/fetch` 仅使用内置采集器。 |
| 重置额度、直接调用额度插件 | 返回 `409 private_credential`。 |
| 重新授权 | 由所有者调用 `POST /user/credentials/:id/reauthorize`。 |

**响应示例**

```json
{
  "files": [
    {
      "id": "auth-db-id",
      "auth_index": "auth-db-id",
      "ownership": "public",
      "effective_proxy_id": "",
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

列表项会投影可编辑元数据，Management 客户端无需下载凭证 JSON 即可展示并更新当前值。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `prefix` | string | 模型命名空间前缀。未设置时为空字符串。 |
| `ownership` | string | `public` 或 `private`。私有凭证还提供 `user_id`、`username` 和 `api_key_id`。 |
| `proxy_id` | string | 凭证绑定的代理 ID。未绑定的公共凭证省略。 |
| `effective_proxy_id` | string | 实际匹配的代理池 ID，包含自带或继承的配置。没有匹配时为空。 |
| `proxy_name` | string | 匹配的代理池记录名称。公共凭证未命中代理池时省略，私有凭证未绑定时为空字符串。 |
| `proxy_url` | string | 公共凭证自带的代理地址，未设置时为空字符串。私有凭证和明确绑定代理的公共凭证省略。 |
| `priority` | integer | 凭证选择优先级。未设置时省略。 |
| `note` | string | 运维备注。为空时省略。 |
| `websockets` | boolean | 实际生效的运行时 WebSocket 标志。 |
| `http_to_websockets` | boolean | 配置过该选项时返回，表示是否允许 Codex 通过上游 WebSocket 发送 HTTP 请求。 |
| `disable-cooling` | boolean | 可选凭证级冷却覆盖。`true` 禁用冷却，`false` 显式启用。未设置时省略该字段并继承全局设置。 |
| `request-retry` | integer | 可选凭证级额外重试轮次覆盖。`0` 禁用额外轮次。未设置时省略该字段并继承全局设置。 |

仅公共凭证匹配到 Home 进程中已注册的可用额度插件时，v8 列表项才返回以下字段。私有凭证始终省略这些字段，仍可能支持内置额度采集。通过商店安装的插件只有被 Home 加载后才参与匹配，例如设置 `plugins.configs.<pluginID>.load-in-home: true`。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `supports_quota` | boolean | 匹配到额度插件时为 `true`，否则省略。 |
| `quota_provider` | string | 凭证的供应商标识。 |
| `quota_plugin_id` | string | 后端按插件宿主两轮匹配规则选出的插件 ID，可直接用于 `/plugins/:id/quota`。 |

匹配会归一化供应商标识，排除熔断插件。插件可显式支持内置供应商。仅带有 `quota_probe` 或具有 Home 内置采集器的凭证不会因此声明支持插件额度。

### POST `/credentials`

上传一个或多个凭证 JSON 载荷。

**多部分表单请求**

| 表单字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| 任意文件字段 | 文件 | 是 | 一个或多个 `.json` 凭证文件。 |

**直接提交 JSON**　请求体为凭证对象。可省略 `name`，Home 会推断文件名或根据 UUID 生成文件名。

新上传的 OAuth 凭证如包含 `weight`，必须使用 JSON 整数。小数、数字字符串或超出 CPA SDK 上限的值会返回 `400`，该凭证不会写入数据库。读取已保存的旧凭证时仍兼容可解析的整数字符串。

OAuth 凭证可通过 `model_aliases`（兼容旧名称 `model-aliases`）设置模型别名，值为对象数组或 `null`。例如，`[{"name":"upstream","alias":"public","force-mapping":true}]` 会将对 `public` 的请求派发到 `upstream`。`fork`、`force-mapping` 和 `openapi` 使用 JSON 布尔值。数组格式无效或任一条目无法解码时，Home 返回 `400`，不保存该凭证。

**响应示例**

```json
{ "status": "ok" }
```

```json
{ "status": "ok", "uploaded": 2, "files": ["a.json", "b.json"] }
```

**原始 JSON 响应**

```json
{ "status": "ok", "name": "uuid.json" }
```

### GET `/credentials/download`

按 `GET /credentials` 的筛选条件和排序下载单条凭证的 JSON 文件。

**查询参数**

| 查询参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `name` | string | 条件必填 | 文件名或显示名称。 |
| `file` | string | 条件必填 | 文件名别名。 |
| `filename` | string | 条件必填 | 文件名别名。 |
| `id` | string | 条件必填 | 数据库凭证 ID。 |
| `uuid` | string | 条件必填 | `id` 的别名。 |
| `auth_index` | string | 条件必填 | 列表返回的凭证 `id`，同 `auth_index`。 |
| `index` | integer | 条件必填 | 目标在筛选后列表中的序号，从 0 开始。 |

**响应**　`application/json; charset=utf-8` 附件。

### PATCH `/credentials/status`

启用或停用通过 OAuth 授权或文件导入的凭证。

**请求示例**

```json
{
  "name": "codex-user.json",
  "disabled": true
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `name` | string | 是 | 文件名、数据库凭证 ID、运行时凭证索引或显示名称。 |
| `disabled` | boolean | 是 | `true` 禁用，`false` 启用。 |

请求体必须包含 `name`。文件名重复时，将凭证 ID 传入 `name`。请求体中独立的 `id`、`uuid`、`auth_index` 和 `index` 字段会被忽略。查询参数支持 `GET /credentials` 的筛选条件。

**响应示例**

```json
{ "status": "ok", "disabled": true }
```

### PATCH `/credentials/fields`

更新可编辑凭证元数据。

以下元数据示例适用于公共凭证。私有凭证仅允许修改 `max_in_flight` 和 `max_in_flight_by_model`，可附带 `version`。混入 `disabled`、`proxy_url` 等其他字段时整次请求返回 `409 private_credential`。

**请求示例**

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

**选择器字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `name`, `file`, `filename` | string | 文件名或显示名称。 |
| `id`, `uuid`, `auth_index` | string | 数据库凭证 ID 选择器。 |
| 查询 `index` | integer | 目标在筛选后列表中的序号，从 0 开始。为兼容旧客户端，JSON 请求体中的 `index` 仍表示凭证 ID。 |

查询参数支持 `GET /credentials` 的筛选条件，仅修改并发上限时也会生效。查询参数和请求体应指向同一条凭证。

**可编辑字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `prefix` | string | 模型命名空间前缀。空值清空。 |
| `proxy_url` | string | 仅未绑定的公共凭证可以编辑。空值清除自带代理并继承全局设置。指定代理池出口请使用 `PUT /credentials/:credential_id/proxy`。 |
| `proxy-url` | string | `proxy_url` 的别名。 |
| `headers` | 字符串映射 | 额外上游请求头。空字符串会删除单个请求头。 |
| `priority` | integer 或数字字符串 | 凭证选择优先级。 |
| `weight` | 整数或 `null` | 上限由 CPA SDK 定义，当前为 1,000,000。非正数使该凭证退出加权轮询，`null` 恢复默认权重 1。非法权重返回 `400`，同一请求中的其他字段和并发策略也不会写入。 |
| `plan_type`、`id_token` | 字符串或 `null` | Codex 优先使用显式套餐。清空 `plan_type` 后会从 `id_token` 解析套餐。修改任一字段都会重建用于模型调度的套餐属性。 |
| `http_to_websockets`、`http-to-websockets` | 布尔值 | Codex 可将下游 HTTP 请求通过上游 WebSocket 发送。 |
| `note` | string | 操作备注。空值清空。 |
| `websockets` | boolean 或布尔字符串 | 设置凭证的 WebSocket 开关，仅适用于支持该功能的凭证。 |
| `disabled` | boolean 或布尔字符串 | 启用或停用凭证，并同步更新凭证状态。 |
| `disable-cooling` | boolean 或 `null` | 覆盖此凭证的冷却策略。`true` 禁用冷却，`false` 启用冷却，`null` 恢复继承全局设置。PATCH 请求可直接使用响应中带连字符的字段名。 |
| `request-retry` | integer 或 `null` | 凭证级额外重试轮次覆盖。`0` 禁用额外轮次。`null` 或负值继承全局设置。接受 `request-retry` 和 `request_retry`。两者同时提供时以 `request_retry` 优先。 |
| `auth_kind` | string 或 `null` | 文件凭证显式认证类型（`apikey` / `api_key` / `api-key`、`oauth` / `oauth2`，或 `null` 清空）。更新或删除 `auth_kind` 时会同步更新运行时 `auth_kind` 属性。对 Codex 凭证而言，`use_siwc: true` 始终优先识别为 `oauth`。 |
| `excluded_models`, `excluded-models` | 字符串数组或 `null` | 凭证级模型排除规则。非空时对该凭证优先于全局 OAuth 排除规则（覆盖而非合并）。`[]` 或 `null` 清除凭证级规则，使该凭证继承当前的全局 OAuth 排除规则。两种名称同时提供时以 `excluded_models` 优先。非法类型、包含非字符串元素的数组及该字段下的嵌套路径返回 `400`，不会应用任何修改。 |
| `model_aliases`, `model-aliases` | 对象数组或 `null` | 替换凭证的模型别名并立即更新派发规则。`[]` 或 `null` 清除该字段的覆盖，`models` 中的别名、插件默认别名和全局规则仍可生效。两种名称同时提供时以 `model_aliases` 优先。条目无法解码或使用嵌套路径时返回 `400`，整次修改均不生效。 |
| 其他任意嵌套路径 | 任意有效的 JSON | 可以设置任意元数据路径，例如 `token.access_token`。 |

**响应示例**

```json
{ "status": "ok" }
```

### POST `/credentials/refresh`

通过 Home 刷新协调器和数据库所有权规则，手动刷新 OAuth 或文件凭证。

| JSON 字段 / 查询参数 | 类型 | 含义 |
| --- | --- | --- |
| `name` | string | OAuth 凭证查找使用的文件名、名称或标识。 |
| `auth_index`、`id`、`uuid` | string | 凭证 ID。 |
| 查询 `index` | integer | 目标在筛选后列表中的序号，从 0 开始。 |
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

Home 在 `codex_refresh_journal` 中保存 Codex 轮换占用和完成回执，数据库备份应包含该表。另一节点可以从回执取回已完成的轮换。滚动升级期间，将 Codex 刷新任务交给已升级节点，旧版刷新工作进程会忽略回执。

### DELETE `/credentials`

删除 OAuth 或文件凭证。支持与 `GET /credentials` 相同的筛选条件。单条删除建议使用列表返回的 `id`。同时提供 ID 和文件名时，只按 ID 查找。

**查询参数**

| 查询参数 | 类型 | 说明 |
| --- | --- | --- |
| `name` | string | 文件名或显示名称。 |
| `file` | string | 文件名别名。 |
| `filename` | string | 文件名别名。 |
| `id` | string | 数据库凭证 ID。 |
| `uuid` | string | `id` 的别名。 |
| `auth_index` | string | 列表返回的凭证 `id`，同 `auth_index`。 |
| `index` | integer | 使用相同筛选条件和排序时，目标在当前列表中的序号，从 0 开始。按序号删除私有凭证须指定 `ownership=private`。 |
| `all` | `true`、`1` 或 `*` | 默认只删除匹配的公共凭证。显式指定 `ownership=private` 时只删除匹配的私有凭证。 |

例如，`DELETE /v8/management/credentials?all=true&ownership=private&user_id=7` 只删除用户 7 的私有凭证，并撤销这些凭证绑定的专属 Key。

将 `all` 与单条定位参数混用时返回 `400`。名称匹配多条凭证时返回 `409 ambiguous_credential_name`。没有匹配项时，单条删除返回 `404`，批量删除返回 `200` 且 `deleted` 为 0。

**响应示例**

```json
{ "status": "ok" }
```

**`all` 响应**

```json
{ "status": "ok", "deleted": 2 }
```

### GET/PUT/DELETE `/credentials/:credential_id/proxy`

以下单凭证接口的 `:credential_id` 使用 `GET /credentials` 返回的 OAuth 凭证 ID，或 `GET /config/api-keys/<provider>` 返回的上游 `keys[].id`。不要填入用户调用 Key 的 ID 或密钥值。

| 操作 | 行为 |
| --- | --- |
| `GET /credentials/:credential_id/proxy` | 返回 `credential_id`、`ownership`、`proxy_id`、`effective_proxy_id` 和 `proxy_name`。`proxy_id` 表示显式绑定，无绑定时为空。`effective_proxy_id` 还包括原配置命中的池内代理。响应不含代理地址。 |
| `PUT /credentials/:credential_id/proxy` | 提交 `{"proxy_id":"proxy_b"}` 分配或换绑单个公用或私有凭证。相同绑定可重复提交。换绑时仅取消该凭证进行中的重新授权。 |
| `DELETE /credentials/:credential_id/proxy` | 公共凭证恢复自带代理、全局代理或直连，原配置仍命中池内代理时照常计数。私有凭证释放名额并暂停服务，等待管理员重新分配。 |

写入成功返回 `200 {"status":"ok"}`。缺少 `proxy_id` 返回 `400 proxy_id_required`，凭证不存在返回 `404 credential_not_found`。目标代理或需恢复的池内出口满载或不可用时返回 `409 proxy_unavailable`，保留原绑定。对已分配的公用 OAuth 凭证直接修改 `proxy_url` 返回 `409 credential_proxy_assigned`。供应商配置回读、凭证下载及普通导出保留公共凭证的原配置。

统一分配与故障处理规则见[私有凭证与固定代理](#私有凭证与固定代理)。

### GET `/credentials/models`

返回指定凭证文件或凭证 ID 对应的模型。

**查询参数**

| 查询参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `name` | string | 是 | 凭证文件名、凭证 ID、显示名称或运行时索引。 |

**响应示例**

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

`models` 是凭证当前已注册的客户端可见模型 ID，已经应用排除规则、OAuth 别名和前缀。该列表用于查看实际路由模型，不应用于生成排除规则。

`exclusion_models` 是当前 Home 节点在上述转换之前保存的候选模型快照，包含已被排除的模型。条目结构与 `models` 相同，其中 `id` 是 `excluded_models` 实际匹配的 ID。即使所有候选模型都已被排除，该列表仍保留。没有候选快照时返回 `null`（例如凭证已禁用，或该供应商路径不应用凭证排除规则）。空数组表示已知的空候选列表。旧版 Home 不返回该字段。候选列表不可用时，客户端应保留手动规则编辑，不得使用 `models` 代替。

### GET `/credentials/model-states` 与 `/credentials/:credential_id/model-states`

读取**当前 Home 节点运行时**中的模型执行历史和有效阻断状态。这是只读快照，不进行凭证选取、不读取数据库完整凭证、不混合持久化状态，也不汇总其他 Home 节点。

| 查询参数 | 类型 | 说明 |
| --- | --- | --- |
| `credential_id` | string | 列表接口按精确凭证 ID 过滤。单凭证接口使用路径 ID。不支持文件名或显示名称查询。 |
| `provider` | string | 可选，按供应商过滤（如 `xai`、`codex`），不区分大小写。 |
| `model` | string | 可选，不区分大小写。支持带前缀的可见 ID、API Key 或 OAuth 别名、强制前缀下的裸别名和上游模型 ID。映射到同一上游模型的多个可见路由均可能匹配，筛选前缀和模型名的大小写不影响匹配结果。此诊断行为不改变调度的前缀匹配规则。 |

列表接口**始终**返回 `{status, source, node, observed_at, total, credentials}`，携带 `credential_id` 时也不改变结构。不匹配的凭证及无匹配模型的凭证不会返回。无结果时为 `total: 0`、`credentials: []`。

路径接口返回 `{status, source, node, observed_at, credential}`。凭证不存在、路径 ID 为空或仅含空白、供应商不匹配时返回 `404 credential_not_found`。已提供的路径 ID 不会被查询 ID 替换。模型无匹配时返回该凭证及 `models: []`。运行时凭证管理器不可用时，两个接口均返回 `503 runtime_unavailable`。

**单凭证响应示例**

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

**快照及凭证字段**

- `source` 固定为 `runtime`。`node` 标识当前查询的 Home IP/端口，`observed_at` 为阻断判断时间。
- `state_version` 是该运行时凭证最后接受的存储版本，并不是每次本地请求结果的递增版本。本地模型历史可能更新于此版本。
- `prefix`、`label`、`status_message`、凭证级 `last_error` 和凭证级 `next_retry_after` 有值时返回。
- `refresh_blocked` 标识凭证级刷新阻断。刷新阻断或禁用凭证可以在没有模型错误历史时阻断所有模型。

**模型项字段**

| 字段 | 说明 |
| --- | --- |
| `model` | 已注册的客户端可见路由 ID，或未注册的历史状态键。 |
| `upstream_model` | 复用调度的前缀与别名解析所得上游模型 ID。未注册的历史状态键不会再次做别名解析。 |
| `state_key` | 本次返回模型历史所使用的键。通常为上游 ID。旧路由状态阻断调度或上游历史不存在时，可以是旧路由键。凭证级刷新阻断或禁用不会隐藏已有模型历史。 |
| `registered` | 当前凭证是否注册了该路由。`registered: false` 的历史状态不代表路由可被调度。 |
| `display_name` | 可选，已注册模型的显示名。 |
| `status`、`status_message`、`unavailable`、`last_error`、`quota`、`updated_at` | `state_key` 的执行历史，不等于当前有效可用性。 |
| `blocked`、`block_reason` | 应用当前全局及凭证级 `disable-cooling` 策略后的凭证/模型状态阻断。原因为 `none`、`cooldown`（额度）、`disabled` 或 `other`（包括刷新与非额度错误）。 |
| `next_retry_after`、`remaining_cooldown` | 被阻断模型的未来有效重试时间和剩余时间，剩余时间向上取整到秒。未阻断或不存在未来截止时间时省略。 |

因此，499 记录没有重试截止时间时，可以同时表现为 `status: error`、`unavailable: true`、`blocked: false`。禁用冷却也会保留历史错误，但移除对应的有效阻断。旧别名状态阻断路由时，返回它的错误详情及对应有效重试时间，避免字段来自不同状态。

模型可选字段无值时省略，不序列化为 `null`。只有额度已超限或记录的恢复时间非零时返回 `quota`。模型与凭证均按 ID 排序。

**范围限制**　 `blocked: false` 不保证请求一定会选中该凭证。此快照不检查调度分片缓存、完整凭证复查、API Key 和渠道权限、权重、重试排除、并发准入或上游模型健康情况。排查节点差异时，应分别查询每个 Home 节点。

[返回接口索引](#接口索引)

## OAuth 授权

管理员在此添加公共凭证。用户为自己添加账号时，使用[用户 OAuth 接口](../user/api_CN.md#我的凭证与-oauth)。

### POST `/credentials/:credential_id/reauthorize`

访问令牌过期且刷新授权仍有效时，优先[刷新凭证](#post-credentialsrefresh)。需要重新登录时，使用 `GET /credentials` 返回的公共凭证 `id` 发起授权，无需请求体。Home 沿用原供应商和代理。私有凭证由所有者使用用户令牌调用 `POST /user/credentials/:id/reauthorize`，请求体为 `{}`。

滚动升级时，建议所有 Home 节点升级后再在客户端开放入口。旧节点会拒绝新节点发起的定向授权回调，也可能把带目标参数的 `GET /oauth/auth-url` 当作新建登录。优先使用上述 POST 接口。

```http
POST /v8/management/credentials/8c7dc270-60cd-44ba-9e30-ace4ca74a563/reauthorize
Authorization: Bearer <management-key>
```

```json
{"status":"ok","provider":"codex","target_auth_id":"8c7dc270-60cd-44ba-9e30-ace4ca74a563","state":"example-state","url":"https://example.org/authorize"}
```

1. 打开完整的 `url`，登录原账号。Codex、Claude、Antigravity、xAI、Devin 和 Google AI Ultra 走[浏览器回调](#getpost-oauthcallback)。Copilot、Meta、Kimi 和 Kimi AI 使用设备授权，按提示输入 `user_code`。返回 `expires_in` 时请在指定秒数内完成。
2. 轮询 `GET /oauth/status?state=example-state`，直到返回 `ok` 或 `error`。成功保存后会返回 `{"status":"ok","auth_id":"8c7dc270-60cd-44ba-9e30-ace4ca74a563","auth_ids":["8c7dc270-60cd-44ba-9e30-ace4ca74a563"]}`。如需取消，调用 `DELETE /oauth/session?state=example-state`。
3. 重新读取凭证确认当前是否可调度。原 ID、归属、代理绑定、配置、手动停用状态及独立冷却都会保留。Codex 重新登录更新主授权，保留独立的 SIWC 授权。

**Kimi 和 Kimi AI** 与 CPA 独立版一样，支持在原域名下重新登录。`kimi.com` 和 `kimi.ai` 不能互换。启动响应包含 `"flow":"device"`，验证码可能已包含在链接中。两者缺少稳定账号标识，Home 无法确认两次登录属于同一账号。请在设备授权页面确认所用账号，成功后新授权将替换原凭证的授权。已绑定私有凭证的授权不能用于公共凭证。

其他供应商仍须匹配原账号。Home 提交前会复核已有的身份信息、当前授权及代理。会话失败、取消、过期或已有更新的授权时，不会新建凭证或覆盖当前授权。发生冲突后请重新发起登录。

| 发起时的错误 | 含义 |
| --- | --- |
| `400 reauthorization_unsupported` | 静态 Key、插件凭证，或缺少供应商要求的身份信息。 |
| `400 provider_mismatch` 或 `400 invalid_credential_selector` | 供应商、Kimi 域名或目标不一致，或请求试图覆盖代理。 |
| `404 not_found` | 未找到对应公共凭证。指定私有凭证 ID 也返回此错误。 |
| `409 ambiguous_credential_name` | 有多个同名公共凭证，请改用 ID。 |
| `503 proxy_unavailable` | 请先修复代理绑定。 |

### GET `/oauth/auth-url`

新建授权时必填 `provider`。内置供应商名称会去除首尾空白并忽略大小写。

为兼容 CPA 客户端，传入 `target_auth_id`、`auth_id`、`auth_index` 或唯一的公共凭证 `name` 时会[重新授权原凭证](#post-credentialscredential_idreauthorize)。前三个参数都使用凭证 ID。提供 `provider` 时必须与原供应商一致。目标无效或重名会直接报错，不会发起新建授权。

重新授权 Kimi 时，通常只需传目标 ID。可选的 `domain` 或 `channel` 必须与原凭证的域名匹配。例如 `provider=kimi&domain=kimi.ai` 对应 `kimi-ai`。

| 供应商 | 流程 |
| --- | --- |
| `claude` | Anthropic OAuth。启动参数使用 `claude`，不使用旧 `anthropic-auth-url` 的拼写。 |
| `codex` | Codex OAuth。 |
| `google-ultra` | Google AI Ultra 授权码流程，使用 PKCE。需配置 `oauth.providers.google-ultra` 下的 `client-id`、`client-secret` 和 `client-version`。配置缺失或无效时返回 `400`，不发布默认模型。成功时 `expires_in` 表示授权会话的有效秒数。 |
| `antigravity` | Antigravity OAuth。 |
| `kimi` | 默认 Kimi 域名的设备授权流程。 |
| `kimi-ai` | `kimi.ai` 的设备授权流程，凭证保留 `kimi-ai` 供应商和域名。 |
| `xai` | xAI OAuth。 |
| `devin` | Devin PKCE OAuth。 |
| `meta` | Meta 设备授权流程。 |
| `copilot` | GitHub Copilot 设备授权流程。 |
| 插件 `oauth_provider` | 由 Home 已加载并注册的插件处理登录。 |

Google AI Ultra 的客户端密钥、刷新令牌和 DPoP 私钥由 Home 保管。执行节点需要支持仅凭客户端版本和访问令牌执行请求的 CPA 版本。

**通用响应**

```json
{
  "status": "ok",
  "url": "https://provider.example/oauth/authorize?...",
  "state": "oauth-state"
}
```

Home 在后台完成设备授权。Kimi 和 Kimi AI 用户直接打开返回的 `url`。Home 优先使用 `verification_uri_complete`，缺少该字段时使用 `verification_uri`，即使上游没有单独返回 `user_code` 也可继续。

Meta 用户按页面提示输入返回的 `user_code`。GitHub Copilot 用户打开 `url` 并输入返回的 `user_code`。通过 `/oauth/status?state=...` 轮询完成状态，也可调用 `DELETE /oauth/session?state=...` 取消会话。

插件需在 `/plugins` 中满足 `supports_oauth: true`、`effective_enabled: true` 且 `oauth_provider` 非空。插件供应商标识由小写字母、数字、连字符组成。v8 插件收到的回调路由为 `/v8/management/oauth/callback`。缺少供应商返回 `400 {"error":"provider is required"}`，未知或不可用供应商返回 `404 {"error":"provider_not_found"}`。

### GET/POST `/oauth/callback`

此 v8 接口不要求管理密钥，通过数据库中待完成的 OAuth 状态校验，仍受管理 API 可用性检查约束。

`GET` 接受查询参数，`POST` 接受 JSON。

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
| `state` | 是 | 待完成的 OAuth 状态。POST 可从 `redirect_url` 提取。 |
| `code` | 条件必填 | 未提供错误时的授权码。 |
| `error` | 条件必填 | 未提供授权码时的供应商错误。GET 还接受 `error_description` 作为回退。 |
| `provider` | 否 | 默认取状态对应会话的供应商。内置回调兼容 `anthropic`/`claude`、`codex`/`openai`、`antigravity`/`anti-gravity`、`xai`/`x-ai`/`x.ai`/`grok`、`devin`/`cognition`、`google-ultra`/`google_ultra`/`google-ai-ultra`。插件会话使用其 `oauth_provider`。 |
| `redirect_url` | 否，仅 POST | 完整的回调 URL，可从中提取缺失的 `state`、`code` 或 `error`。 |

Kimi、Kimi AI、Meta 和 Copilot 使用设备授权，无需提交此回调。供应商与会话不匹配时，Home 拒绝回调。`200 {"status":"ok"}` 仅表示已接收回调。内置供应商在后台用授权码换取令牌。插件回调会保存元数据，后续查询 `/oauth/status` 时，Home 会轮询插件并保存授权成功的凭证。

| HTTP 状态码 | `error` |
| --- | --- |
| `400` | `invalid body`、`invalid redirect_url`、`state is required`、`invalid state`、`code or error is required`、`unsupported provider`、`provider does not match state` |
| `404` | `unknown or expired state` |
| `409` | `oauth flow is not pending` |
| `500` | `oauth_session_failed` |

### GET `/oauth/status`

返回当前 OAuth 会话状态。

[重新授权](#post-credentialscredential_idreauthorize)时请传入启动会话返回的 `state`，并核对成功响应中的 `auth_id` 与原 `target_auth_id` 一致。

**查询参数**

| 查询参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `state` | string | 否 | OAuth 状态 Token。 |

**响应示例**

| `status` | `error` |
| --- | --- |
| `ok` | — |
| `wait` | — |
| `error` | `Authentication failed` |
| `error` | `unknown or expired state` |

未知或已过期的状态 Token 会返回错误，不再被视为已完成。已完成会话会作为短期删除标记保留，使最后一次轮询能够返回成功状态和已保存的凭证 ID。删除标记过期后，同一状态会按未知状态处理。

对于插件 OAuth 会话，Home 会轮询已加载的插件。插件返回成功后，Home 将凭证写入数据库，注册该凭证的模型，结束 OAuth 会话，并返回成功状态和已保存的凭证 ID。

登录完成后，响应包含本次保存的凭证 ID：

```json
{ "status": "ok", "auth_id": "credential-uuid", "auth_ids": ["credential-uuid"] }
```

`auth_ids` 包含本次登录保存的所有凭证 ID。仅保存一个凭证时，响应还包含 `auth_id`；插件登录保存多个凭证时省略该字段。这些 ID 可直接用作渠道组明细的 `auth_id`。Home 在保存凭证的同一数据库事务中写入结果，因此后续轮询和其他 Home 节点会返回相同的 ID，直到完成记录的一分钟有效期结束。未传 `state`、等待中或失败的登录以及旧的完成记录不返回凭证 ID。完成记录只保留凭证 ID，不保留 PKCE 或 Token 数据。

未传 `state` 时返回 `200 {"status":"ok"}`，不能据此确认登录成功。已取消的会话返回 `200 {"status":"error","error":"Authentication cancelled"}`。状态格式不合法时返回 `400`。

### DELETE `/oauth/session`

必填查询参数 `state`。取消数据库中待完成的登录会话，阻止后续回调或轮询保存该会话的凭证，包括在其他 Home 节点上完成的操作。不会删除已完成登录或已有凭证。

```json
{ "status": "ok", "cancelled": true }
```

没有修改待完成会话时返回 `200` 和 `cancelled:false`，包括未知、已完成或已取消的状态。缺失或不合法的状态返回 `400`。轮询已取消会话得到 `Authentication cancelled`，提交其回调得到 `409 oauth flow is not pending`。

### POST `/oauth/import`

必须传查询参数 `provider=vertex`。缺少供应商返回 `400`。不支持的供应商返回 `404 provider_not_found`。

上传 Vertex 服务账号 JSON 文件以创建凭证。

**请求参数**

| 表单字段 or 查询 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| 表单 `file` | 文件 | 是 | Vertex 服务账号 JSON。 |
| 表单或查询参数 `location` | string | 否 | Vertex 区域，默认为 `global`。 |

**响应示例**

```json
{
  "status": "ok",
  "auth-file": "11111111-2222-4333-8444-555555555555.json",
  "project_id": "project-id",
  "email": "service-account@example.iam.gserviceaccount.com",
  "location": "global"
}
```

Home 会把生成的凭证作为基于数据库的 OAuth 认证 records 存储，并在 `auth-file` 中返回生成的 `<uuid>.json` 名称。

[返回接口索引](#接口索引)

## 代理池管理

单个凭证的绑定见[凭证代理接口](#getputdelete-credentialscredential_idproxy)，批量迁移用户账号见[用户代理接口](#putdelete-usersidproxy)。

### 私有凭证与固定代理

以下管理操作均使用 `/v8/management` 和管理密钥。用户通过[用户接口](../user/api_CN.md#我的凭证与-oauth)添加私有凭证，可从 `GET /user/capabilities` 获取已配置的 OAuth 供应商列表。管理端代理列表沿用现有接口，含敏感代理地址，应限制管理员访问。日志不得记录请求体、授权头、回调地址或未脱敏代理列表。

通过 `POST /proxy/proxy-pools` 或 `PATCH /proxy/proxy-pools/:id` 配置以下字段，沿用已有的 `scope=global` 和 `priority`。

| 字段 | 含义 |
| --- | --- |
| `max_users` | 整数 0–1,000,000。新增或导入合法的 SOCKS5、SOCKS5H 代理时默认 4 个凭证名额。显式设为 0 停止新分配，设为 1 表示仅容纳一个凭证。降低容量保留现有绑定。 |
| `failure_threshold` | 判定故障所需的连续失败次数，1–100，默认 1。 |
| `check_interval_seconds` | 0 关闭定时检测，否则为 10–86,400 秒。协调节点通过数据库租约领取到期检测任务。 |

单条记录含 `health_status`（`untested`、`passed`、`failed`）、`consecutive_failures`、`last_tested_at`、`last_test_result` 及上述设置。首次检测前，已启用且容量为正的合法 SOCKS5 代理可以参与分配。一次检测失败即停止新分配，达到连续失败阈值后暂停已绑定凭证的调度，检测通过后恢复。检测成功不会撤销管理员的禁用操作。可先以 `max_users=0` 导入，检测通过后再提高上限。

### 分配与恢复

整个代理池共用 `scope=global`。每个凭证占一个名额，同一用户的多个私有凭证分别计数，可以分到不同代理。下游调用 Key 的数量不影响名额。例如上限为 4 的代理已有 1 个公共凭证、2 个私有凭证及 1 次新增授权预占，此时剩余名额为 0。

- 私有凭证在每次发起新增 OAuth 授权时预占一个名额。Home 比较 `(bound_users + reserved_users) / max_users`，优先选择负载率低的代理，同负载选 `priority` 数值较高者，再相同则随机选择。满载、禁用、检测失败、已删除或无效的代理不参与新分配。降容后负载率可能超过 1。重新授权沿用原凭证的代理，即使满载也不新增预占。
- 公共凭证（管理员 OAuth 和上游 API Key）沿用原有的直连、自带代理或全局代理。Home 不会自动为其分配代理。自带或继承的 SOCKS5 地址命中池内代理时也计一个名额，`socks5` 与 `socks5h` 按同一地址匹配。管理员将其显式绑定到同一代理不会重复计数。向已满或不可用的池内出口增加占用时，凭证导入、代理字段更新和供应商或全局配置保存返回 `409 proxy_unavailable`。批量配置按一次事务内的净增量检查，等量交换可正常提交。
- 预占与会话写入在同一事务中完成。PostgreSQL 使用事务级咨询锁，SQLite 先取得写锁。每次新增授权各占一个名额，会话默认 20 分钟过期。只有一个节点可领取令牌交换任务。凭证、专属 Key、绑定及授权结果一起提交，网络请求在事务外执行。失败、取消或过期释放该次预占。
- 代理故障不会触发自动换绑或私有凭证直连。管理员可以修复代理或手动换绑。私有池 Key 仍能使用其他健康出口上的可用凭证。修改代理 URL 会同步更新所有显式绑定的公私凭证，取消使用旧地址的授权并清除旧检测结果。仅地址匹配的原配置保持不变。把已绑定凭证移到已有公共凭证使用的地址时，新增占用会超限则返回 `409 proxy_unavailable`。

### GET `/proxy/proxy-pools`

列出全局代理池中的全部记录。此接口不解析查询参数。

`GET /proxy/proxy-pools` 的 `items[]` 和 `stats` 均返回 `max_users`、`credential_count`、`public_credential_count`、`private_credential_count`、`bound_users`、`reserved_users`、`remaining_users` 和 `load_ratio`。

`bound_users` 沿用旧字段名，值与 `credential_count` 相同，等于公用和私有凭证数之和。`reserved_users` 是尚未完成的新增授权数。`stats` 另含 `total`、`healthy` 和 `failed`。

`stats.healthy` 和 `stats.failed` 分别统计 `health_status` 为 `passed`、`failed` 的记录。未检测的记录计入 `total`，不计入上述两项。`remaining_users` 汇总各代理实际可分配的名额。`load_ratio` 为已绑定和预占数之和除以容量，容量为零时返回 `0`。

**响应**

```json
{
  "items": [
    {
      "id": "proxy_xxx",
      "name": "Primary proxy",
      "proxy_url": "socks5://192.0.2.1:1080",
      "enabled": true,
      "scope": "global",
      "priority": 10,
      "max_users": 4,
      "credential_count": 2,
      "bound_users": 2,
      "public_credential_count": 1,
      "private_credential_count": 1,
      "reserved_users": 1,
      "remaining_users": 1,
      "load_ratio": 0.75,
      "health_status": "passed",
      "consecutive_failures": 0,
      "failure_threshold": 2,
      "check_interval_seconds": 300,
      "last_tested_at": "2026-06-10T10:00:00Z",
      "last_test_result": "passed",
      "note": "manual entry",
      "updated_at": "2026-06-10T10:00:00Z"
    }
  ],
  "stats": {
    "total": 1, "healthy": 1, "failed": 0,
    "max_users": 4, "credential_count": 2, "bound_users": 2,
    "public_credential_count": 1, "private_credential_count": 1,
    "reserved_users": 1, "remaining_users": 1, "load_ratio": 0.75
  }
}
```

### POST `/proxy/proxy-pools`

创建代理池记录。省略 `enabled` 时默认 `true`。`scope` 仅支持 `global`。

**请求体字段**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `name` | string | 是 | 展示名称。 |
| `proxy_url` | string | 是 | 需要存储和测试的代理 URL。 |
| `max_users` | integer | 否 | 合法的 SOCKS5、SOCKS5H 代理默认容纳 4 个凭证，HTTP 和 HTTPS 代理仅支持 0。PATCH 时省略该字段保留原上限。 |
| `failure_threshold` | integer | 否 | 连续失败阈值，1–100，默认 1。 |
| `check_interval_seconds` | integer | 否 | 检测间隔，默认 0（关闭），启用时为 10–86,400 秒。 |
| `enabled` | boolean | 否 | 记录是否启用。默认 `true`。 |
| `scope` | string | 否 | 仅支持 `global`。 |
| `priority` | integer | 否 | 可用代理负载相同时，优先选择数值较大的代理。 |
| `note` | string | 否 | 操作备注。 |

**响应**

```json
{ "status": "ok", "proxy_pool": { "id": "proxy_xxx", "scope": "global", "enabled": true } }
```

### PATCH `/proxy/proxy-pools/:id`

局部更新代理池记录，并保留未指定字段。

**请求体**　`POST /proxy/proxy-pools` 字段的任意子集。

**响应**

```json
{ "status": "ok", "proxy_pool": { "id": "proxy_xxx", "enabled": false } }
```

**记录不存在**

```json
{ "error": "proxy_pool_not_found", "message": "record not found" }
```

### DELETE `/proxy/proxy-pools/:id`

删除无关联的代理。存在绑定或有效预占时返回 `409 proxy_in_use`。

无需请求体。

**响应**

```json
{ "status": "ok" }
```

缺失记录返回 `proxy_pool_not_found`。

### POST `/proxy/proxy-pools/:id/test`

测试已存储的代理池记录。当条目存在且测试完成时，接口返回 `200`，`result` 为 `"passed"` 或 `"failed"`，并更新该记录的 `last_tested_at` 和 `last_test_result`。

无需请求体。

**响应**

```json
{
  "status": "ok",
  "result": "passed",
  "message": "Proxy test returned HTTP 204"
}
```

**记录不存在**

```json
{ "error": "proxy_pool_not_found", "message": "record not found" }
```

### POST `/proxy/proxy-pools/import`

`POST /proxy/proxy-pools/import` 接收 JSON 对象，必填字段 `lines` 为含 1–1,000 个字符串的数组。请求体上限为 2 MiB。控制台每行粘贴一个 SOCKS5 地址，显式提供主机与端口。认证信息中的保留字符需使用百分号编码。

`socks5` 和 `socks5h` 均由代理解析目标域名。忽略空行，检查本次导入内及已有未删除记录中的重复项，包括已禁用记录。失败明细仅包含从 1 开始的行号和安全原因码。可同时指定 `enabled`、`priority`、`max_users`、`failure_threshold` 和 `check_interval_seconds`。

**请求示例**

```json
{"lines":["socks5://user:password@192.0.2.1:1080","socks5://192.0.2.2:1080","socks5://192.0.2.2:1080","bad-line"],"max_users":20,"enabled":true,"priority":10,"failure_threshold":2,"check_interval_seconds":300}
```

**响应示例**

```json
{"imported":2,"failed":1,"duplicates":1,"errors":[{"line":3,"reason":"duplicate"},{"line":4,"reason":"invalid_socks5_url"}]}
```

`200` 时逐行检查 `errors`。重复行只计入 `duplicates`，无效地址计入 `failed`。请求体格式错误或超限返回 `400 invalid_body`，行数超限、空数组或导入失败返回 `400 proxy_import_failed`。

### PATCH `/proxy/proxy-pools/batch`

`PATCH /proxy/proxy-pools/batch` 在一个事务中修改选中记录。提供 1–1,000 个不同的 `ids` 和待修改设置。例如 `{"ids":["proxy_a","proxy_b"],"max_users":20,"enabled":true}` 返回 `{"updated":2}`。

批量修改只支持 `enabled`、`priority`、`max_users`、`failure_threshold`、`check_interval_seconds`，至少提交一项。

缺少修改项或提交名称、地址、范围、备注返回 `400 invalid_body`。ID 重复、不存在或更新失败返回 `400 proxy_update_failed`，整批回滚。

### POST `/proxy/proxy-pools/batch/test`

提供 1–1,000 个不重复的有效代理 ID。

`POST /proxy/proxy-pools/batch/test` 接收 `{"ids":["proxy_a","proxy_b"]}`，返回 `{"items":[{"id":"proxy_a","result":"passed","message":"Proxy test returned HTTP 204"},{"id":"proxy_b","result":"failed","message":"Proxy test failed"}]}`。单项、批量与定时检测共用同一检测逻辑。

ID 数量无效返回 `400 invalid_body`，重复或不存在返回 `400 invalid_proxy_selection`。`200` 时按输入顺序检查每项 `result`，其中可包含 `failed`。

### 升级与网络出口

先备份数据库，排空旧 Home 节点，统一升级后再开放自助授权。避免旧调度器读取含私有凭证的数据库。启动时 SQLite 和 PostgreSQL 自动迁移到版本 23。启用私有池 Key 之前必须更新全部 Home 节点，旧版可能将池 Key 识别为普通 Key。

SQLite 每个数据库只能运行一个 Home 进程，多节点使用 PostgreSQL。升级会保留原有密钥值和归属。新增的 `api_key.private_pool` 默认为 `false`，唯一索引限制每位用户至多一把有效私有池 Key。有效私有身份和专属 Key 关联有唯一索引。

旧用户默认启用且不自动分配代理。`auth.proxy_id` 保存每个凭证的绑定，`auth.original_proxy_url` 保存被覆盖的公共凭证配置。`user_proxy_binding` 仅保留首次授权偏好和管理员暂停状态。OAuth 会话保存用户、代理、重新授权目标和 PKCE 数据。

从没有 `max_users` 字段的旧版本迁移时，原有代理的容量初始化为 0，并沿用可用的历史检测结果。已设置的容量保持不变。

使用 `-db-export <snapshot.zip>` 和 `-db-import <snapshot.zip>` 备份和恢复私有凭证、用户归属、专属 Key、私有池 Key、正式代理绑定及并发策略。恢复时跳过 OAuth 会话和临时预占。快照包含凭证及代理认证信息，请妥善保管。

普通 `-export` 排除私有凭证、专属 Key、私有池 Key 及其并发策略。`-import` 时，省略 `credential-concurrency-policies` 保留所有原策略，提供该段则全量替换公共凭证的策略，`{}` 会清空公共限制。显式填写私有凭证 ID 会导致导入失败并回滚。私有凭证已有的总并发和模型级上限保持不变，管理员仍可通过 `PATCH /credentials/:credential_id/concurrency-policy` 修改。

本地浏览器使用用户网络。Home 使用该凭证绑定的 SOCKS5 代理进行私有凭证授权、令牌刷新及受支持的额度采集，绑定缺失或故障时拒绝执行。现有 RESP/mTLS 响应携带凭证级 `ProxyURL`。CPA v8.1.39（`3fd0027da`）可能优先使用请求级代理，HTTP 代理构建失败时可能沿用上下文或默认传输，WebSocket 遇到非法配置时可能保留环境代理或默认连接路径。

Home 无法收回已下发的结果或控制已建立的连接。建议将 Home 和 CPA 的网络出口限制到批准的代理地址和必要内部服务，限制可信调用方的代理覆盖能力，并在实际部署验证 HTTP、SSE 和 WebSocket。协议本身不能保证绝对防直连。

对未经改动的 CPA v8.1.39（`3fd0027da`）做了本地回环测试，覆盖 Codex HTTP、SSE、WebSocket 及流式 WebSocket。每条路径测试三种代理配置，每种发送两次请求，共 24 次。代理正常时两次请求均经过指定 SOCKS5。

使用合法地址但端口关闭时请求失败，模拟上游未收到直连请求。直接给执行器传入不支持的代理协议时，四条路径都通过默认网络到达了模拟上游。Home 在调度前拒绝此类地址。CPA 保留的 WebSocket 会话可能复用已选凭证，要求即时撤销时应同时排空这些会话。测试只使用本地模拟服务，生产出口策略仍需单独验证。

[返回接口索引](#接口索引)

## 并发与冷却

排查并发限制时，先看调度器的准入计数，再查看 CPA 上报的在途请求。观测快照可能滞后。

<a id="credential-concurrency-policy-和-limiter-路由"></a>

### 凭证并发策略与准入计数

| 接口 | 用途 |
| --- | --- |
| `GET /credentials/concurrency-policies` | 列出已保存的凭证并发策略。 |
| `GET /credentials/:credential_id/concurrency-policy` | 读取单个凭证的策略和版本。 |
| `PATCH /credentials/:credential_id/concurrency-policy` | 仅更新指定字段。也可通过 `PATCH /credentials/fields` 兼容写入。 |
| `GET /credentials/concurrency` | 查看策略和调度器的实时准入计数。 |

**启用条件**

- 单个 SQLite 数据库只能运行一个 Home。多个活动实例必须使用 PostgreSQL，即使关闭所有限制也一样。
- 每个 Home 和 CPA 节点使用独立的 mTLS 证书和私钥。替换节点时请分配新身份。
- 升级期间关闭全部限制。旧进程停止后，确认所有活动 CPA 的协议版本为 `1`，且每个 Home 的 `GET /capabilities` 均返回 `capabilities.credential_concurrency_limits_v2: true`。
- 启用或保留策略前，将旧节点或缺少能力的节点移出服务，移除或隔离其成员记录和实例身份。请勿直接修改数据库绕过检查。

**请求参数**

PATCH 请求体必须是 JSON 对象，至少包含 `max_in_flight` 或 `max_in_flight_by_model` 之一。总上限和各模型上限允许为 `0`（删除该限制），或 `1` 至 `credentials.concurrency.max-limit` 的整数。模型标识必须有效，规范化后必须唯一。传 `null` 会清除对应的总上限或整个模型上限映射。可选的 `version` 用于乐观并发控制。版本过期时先读取最新策略，再重新提交。

```json
{"max_in_flight":4,"max_in_flight_by_model":{"example-model":2},"version":3}
```

**响应与错误**

调度器按 `admitted_in_flight` 判断并发占用。`GET /credentials/concurrency` 不合并快照，始终返回 `observed: null` 和 `fully_enforced: "unknown"`。`GET /credentials` 同时保留 `in_flight`、`max_in_flight`、`max_in_flight_by_model`、`remaining`、`total_saturated`、`saturated_model_count`、`admitted_in_flight`、`observed` 和 `limiter`。

缺少观测数据时仍可读取准入计数。

请按 HTTP 状态码和 `error` 判断错误。`message` 中的解码和数据库错误详情可能变化。

| 条件 | HTTP 状态码 | `error` | `message` |
| --- | --- | --- | --- |
| PATCH 请求体不是有效的 JSON 或无法解码 | `400` | `invalid body` | JSON 解码错误详情。 |
| PATCH 未提供 `max_in_flight` 和 `max_in_flight_by_model` | `400` | `no fields to update` | `no fields to update` |
| 提供的上限或模型无效，或规范化模型标识冲突 | `400` | `invalid_concurrency_policy` | 校验详情，例如 `invalid credential concurrency limit`、`invalid credential concurrency model` 或 `duplicate credential concurrency model: <model>`。 |
| 凭证不存在 | `404` | `not_found` | `credential concurrency policy credential not found` |
| 提交的 `version` 已过期 | `409` | `concurrency_policy_version_conflict` | `credential concurrency policy version conflict` |
| 处理 `PATCH /credentials/fields` 期间凭证已刷新或被另一个请求修改，请重新读取后重试 | `409` | `credential_version_conflict` | `credential version conflict` |
| 存在旧版 CPA、缺少所需功能的 Home，或多个 Home 共用一个 SQLite 数据库，导致策略无法启用 | `500` | `concurrency_policy_write_failed` | 依次为 `legacy CPA membership is active`、`active Home lacks credential concurrency limiter capability` 或 `active concurrency limits require a single SQLite Home`。 |
| 无法加载策略列表或 PATCH 后的策略 | `500` | `concurrency_policy_load_failed` | 数据库错误详情。 |
| 无法加载权威限流器状态 | `500` | `concurrency_state_load_failed` | 数据库错误详情。 |
| 发生其他策略写入失败 | `500` | `concurrency_policy_write_failed` | 底层写入错误详情。 |

### 在途请求与观测快照

**查询明细**

`GET /credentials/in-flight` 返回最新完整 CPA 快照中的请求。支持按 `credential_id` 和 `model` 精确筛选。`limit` 默认 100，范围 1–1000。`offset` 默认 0。

每条记录包含 `request_id`、`credential_id`、规范化的上游 `model`、`request_kind` 和 `started_at`。即使 `request_id` 相同也要保留每条记录。有策略时可同时读取 `limiter`。响应不包含 CPA 身份、请求头、请求体、密钥、令牌或证书材料。

**稳定分页**

1. 确认 `capabilities.credential_in_flight_snapshot_cursor=true` 后，第一页传 `stable_snapshot=true`。有下一页时，响应返回 `snapshot_cursor`、`snapshot_cursor_read_at` 和 `snapshot_expires_at`。否则三者均为 `null`。
2. 后续请求沿用相同的筛选条件和游标，将 `offset` 设为上一页的 `next_offset`。可调整 `limit`。如有更多记录，`next_offset` 等于本页偏移加本页记录数。到达 `total` 后返回 `null`。
3. 检查所有页面的 `total` 和 `snapshot_expires_at` 与首页一致。游标在共享同一数据库的 Home 实例间通用，有效期 2 分钟。每页的读取时间与过期时间均为数据库时钟的 RFC 3339 时间，两者之差为剩余有效期。
4. 游标固定记录和限流状态。观测有效期仍从原始快照入库时计算，过期后返回 `stale=true` 和 `coverage_complete=false`。

| HTTP | `error` | 处理方式 |
| --- | --- | --- |
| 409 | `in_flight_snapshot_cursor_expired` | 游标无效、过期、格式不兼容或筛选条件改变。丢弃已读页面，从偏移 0 开始。 |
| 500 | `in_flight_snapshot_cursor_store_failed` | 首页快照保存失败。可改为一次普通的限量查询。 |
| 500 | `in_flight_snapshot_cursor_load_failed` | 已保存的数据缺失或不一致。 |

**汇总与覆盖范围**

`GET /credentials/in-flight/summary` 汇总观测值，采用最终一致性。`in_flight` 来自快照。`observed` 区分已计入和未计入准入计数的请求。有策略时，`limiter` 同时返回 `max_in_flight`、已准入计数、剩余容量和饱和状态。没有策略时，相应字段保持 `null` 或 `false`。

明细和汇总都包含 `observed_at`、`stale`、`coverage_complete`、`aggregates_complete`、`protocol_coverage_complete`、`minimum_processed_barrier_revision` 和 `details_truncated`。只显示分片齐全的快照。截断明细不影响汇总完整性。连接正在取消、连接实例不匹配、存在未完成或更新的上报、活动连接未使用 v1 协议时，诊断可能不完整。

`GET /credentials` 使用凭证 UUID（`id` 或 `auth_index`）关联观测与限流状态。缺少对应观测时 `in_flight` 和 `observed` 为 `null`。两者独立查询，限流状态不可用时仍返回观测值和 `limiter: null`。`PATCH /credentials/fields` 在同一事务中写入允许修改的元数据与策略，策略字段独立于凭证 JSON。

`fully_enforced` 只用于诊断。当前活动连接可见快照中的最小已处理屏障版本达到策略要求时，才算确认策略生效。

| `fully_enforced` | 条件 |
| --- | --- |
| `"unknown"` | 观测缺失、过期、取消中、不完整、协议不匹配或尚未确认策略屏障。 |
| `"false"` | 已确认覆盖范围与屏障，但仍有未计入准入计数的请求。 |
| `"true"` | 已确认覆盖范围与屏障，且所有观测到的请求均已计入。 |

<details>
<summary>观测配置、游标存储与清理</summary>

`credential_in_flight_snapshots`、`credential_in_flight_snapshot_cursor` 和 `credential_concurrency_limits_v2` 分别表示支持快照、稳定分页和并发策略。观测或清理失败不会阻止请求准入和释放。

Home 通过数据库保存 `credentials.in-flight` 配置。`snapshot-interval` 默认 `2s`，`stale-after` 默认 `10s` 且至少为三个快照间隔。`max-part-bytes`、`max-part-count`、`max-revision-bytes`、`max-aggregate-groups`、`max-details` 和 `max-string-bytes` 默认值依次为 `262144`、`64`、`16777216`、`100000`、`10000` 和 `256`。

`staging-retention` 默认 `1m`。清理使用数据库时间，并按指纹和 `membership_connected_at` 精确识别已关闭连接。清理过期分片时保留活动和取消中连接的水位及最高版本分片。

游标按元数据、请求、凭证观测、限流状态和模型分批存储。读取时仅加载指定页和对应凭证的数据。创建游标会分批清理过期记录，读取过期游标不会触发清理。游标表自动迁移，数据库快照不包含游标数据。旧版 `in_flight_lease` 表保留，确认没有旧部署依赖后再单独清理。

</details>

### DELETE `/credentials/:credential_id/cooldown`

清除 Home 管理的单个凭证的执行配额冷却。省略模型时，清除该凭证所有模型的配额冷却。指定 `?model=<model>` 时，Home 使用与请求调度相同的规则解析完整模型名。对于 Copilot 和 Devin，若已发布完整别名 `public(high)`，则优先匹配该别名，其次才考虑基础路由 `public`。Home 从解析得到的上游模型名中移除请求选项后缀，再按大小写不敏感的方式查找状态。重置范围包括账户级冷却下的模型配额层，以及该上游模型对应的历史兼容键。

CPA 反馈可以限制单个模型或整把凭证。指定模型时只清除该模型自身的配额冷却，省略模型时会清除账户配额和所有模型的配额冷却。两种操作都会保留独立的非配额冷却，包括被账户级 429 覆盖的模型 403。账户级冷却变更不会推进模型自身的执行时间戳。重置会拦截旧配额报告，会保留其他故障。迟到的模型 403 或账号停用反馈，只要比同一作用域的上一次结果更新，仍会生效。

冷却前已发出的请求即使稍后成功，也不会解除仍在生效的账号冷却。后续 `state_only` 补报只更新凭证状态，不写入用量表、不增加请求次数、不触发计费或用量插件投递，也不会重复扣减复用选择的调度权重。缺少规范化模型的 CPA 执行结果不会进入冷却状态机。

有效策略优先采用凭证或供应商的显式 `disable-cooling`，未设置时继承全局值。`true` 会让受覆盖的请求错误及 429 结果保持可调度，并在重新加载凭证时清除已有且受覆盖的请求错误和额度冷却。`false` 会显式启用冷却。

启用冷却时，配额型 429 采用 CPA 上报的重试延迟，包括超过 60 天的供应商重置窗口。没有供应商提示时，使用 CPA 的指数退避。对于普通 API Key 的模型级错误，Home 与独立运行的 CPA 行为一致。启用冷却时，401 暂停该模型 30 分钟，`model_not_supported` 默认暂停 12 小时。

禁用冷却时，两者都不会触发冷却。

该操作是幂等的，只清除额度耗尽或 HTTP 429 产生的冷却状态，包括额度标记、重试截止时间和退避级别。它不会启用人工已禁用的凭证，不会清除模型级 401/403/404/5xx 状态，不会改变刷新调度、修改供应商额度快照，也不会消费供应商重置次数。

**示例**

```http
DELETE /credentials/credential-db-id/cooldown
DELETE /credentials/credential-db-id/cooldown?model=gpt-5
```

**指定模型的响应示例**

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

全模型请求的 `scope` 为 `all`，且不返回 `model`。凭证存在但目标范围当前没有额度冷却时，`cleared` 为 `false`。未知凭证返回 HTTP `404` 和 `error: "credential_not_found"`。显式提供空 `model` 返回 HTTP `400` 和 `error: "model_required"`。原子状态后端不可用时返回 HTTP `503` 和 `error: "cooldown_reset_unavailable"`。

### POST `/routing/cooldown/reset`

清除所选凭证在 Home 中的调度冷却，包括模型冷却。不会重置上游账号额度，也不会删除持久化额度快照。仅清理某个模型时，使用已有的 `DELETE /credentials/:credential_id/cooldown`。

```json
{ "auth_index": "credential-uuid" }
```

**成功响应**

```json
{ "status": "ok", "auth_index": "credential-uuid", "models": ["model-a"] }
```

`auth_index` 必填，直接用于 Home 权威凭证查找，应使用凭证 ID。输入错误返回 `400`，凭证不存在返回 `404 cooldown_reset_failed`，核心凭证管理器不可用返回 `503`。其他清理失败使用 `cooldown_reset_failed`。

### GET `/routing/antigravity/tos-pause`

Home 读取调度器使用的 Antigravity 共享暂停截止时间。截止时间晚于观测时间时，整个池处于暂停状态。窗口已关闭、截止时间缺失或已过期时，返回 `"paused": false, "resume_at": null`。`observed_at` 为服务端观测时间，`resume_at` 为预计恢复时间，两者均使用 UTC（RFC 3339）。

运行时不可用或截止时间读取失败时返回 `503 antigravity_tos_pause_unavailable`。响应使用 `Cache-Control: no-store`。

```json
{ "paused": true, "resume_at": "2026-11-20T04:30:00Z", "observed_at": "2026-11-20T04:25:00Z" }
```

[返回接口索引](#接口索引)

## 额度管理

| 目标 | 接口 |
| --- | --- |
| 查看已保存的额度 | [列表](#get-quotacredentials) · [详情](#get-quotacredentialscredential_id) |
| 请求异步采集 | [POST /quota/collect](#post-quotacollect) |
| 尝试插件或内置采集器 | [POST /credentials/quota/fetch](#post-credentialsquotafetch) |
| 重置公共凭证额度 | [POST /credentials/quota/reset](#post-credentialsquotareset) |
| 按插件 ID 操作 | [插件额度](#getpostdelete-pluginsidquota) |

### 额度快照与窗口字段

额度快照接口是纯只读数据库视图。读取不会请求上游供应商、刷新 OAuth 令牌、改变调度优先级或消费队列。凭证存在但从未产生快照且从未尝试采集时返回 `quota_status=unknown`、`freshness=never`、空窗口和 HTTP `200`。如果第一次采集在获得任何可用额度事实前失败，则返回 `quota_status=error`、`freshness=never` 和 `collection_status=failed`。

供应商明确不在当前采集规划内时返回 `unsupported`。凭证删除后不再可见，对应额度表记录同时删除。凭证供应商或凭证类型发生变化时，也会清除旧身份的额度快照。

所有时间为 RFC3339 UTC 或 `null`。比例为 `[0,1]`。数量字段允许 `null`。无限额度使用 `is_unlimited=true`。不同供应商周期始终保留为独立窗口。快照尚未过期时，单独到期的合并窗口会从当前结果中移除且不再参与状态和来源的汇总。快照整体过期后，详情仍保留最后已知窗口用于诊断。`earliest_reset_at` 是该凭证项所代表的完整内部窗口集合中，全部非空 `reset_at` 的最小值。已过期的最后已知数据可能返回过去时间。

**凭证字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `credential_id` | string | Home 稳定认证 UUID，也是详情路径 ID。 |
| `auth_index` | string/null | 当前运行时凭证索引。 |
| `provider` | string | 规范化供应商 ID。 |
| `credential_type` | string | `oauth`、`provider_api_key`、`file_auth`、`vertex` 或 `unknown`。 |
| `label` | string | 安全展示标签，无标签时提供稳定回退。 |
| `account`、`project` | string/null | 已脱敏的账号和项目展示元数据。搜索使用同一展示值。 |
| `credential_status` | string | `enabled`、`disabled`、`unavailable`、`cooldown` 或 `unknown`。 |
| `quota_status` | string | `healthy`、`low`、`exhausted`、`unknown`、`error` 或 `unsupported`。 |
| `freshness` | string | `fresh`、`stale` 或 `never`。当前时间达到 `expires_at` 后动态变为 `stale`，旧数据存在观测时间但缺少有效期时也视为 `stale`。 |
| `collection_status` | string | `idle`、`collecting`、`success`、`partial`、`failed` 或 `unsupported`。 |
| `source` | string/null | `response_header`、`active_probe`、`mixed` 或 `null`。 |
| `observed_at`、`expires_at` | string/null | 最近有效观测与新鲜度截止时间。 |
| `earliest_reset_at` | string/null | 全部有效窗口中的最早重置时间，包含未进入 `primary_windows` 的窗口。已过期的最后已知值可能是过去时间。 |
| `last_attempt_at`、`last_success_at`、`next_probe_at` | string/null | 采集调度元数据。 |
| `consecutive_failures` | integer | 连续采集失败次数。 |
| `primary_windows` | array | 按供应商规则稳定选出的最多两个当前窗口。Codex 在存在对应分组时，分别返回默认 account 与 `codex_bengalfox` 的一个最长周期代表窗口。 |
| `window_count` | integer | 全部当前窗口数。 |
| `error` | object/null | 已脱敏采集错误，错误消息最多 500 字节。 |
| `runtime` | object/null | Home 和 CPA 归属元数据。 |
| `plan` | object/null | 采集器推导的供应商订阅套餐元数据，例如 Codex `Pro 20x` 或 xAI `SuperGrok`。结构为 `{"name": "Pro 20x", "premium": true}`。可选 `expires_at` 为上游报告的订阅到期时间（RFC3339 UTC），与额度重置时间及快照有效期分开记录。可选订阅元数据不可用时保留上次套餐。权威响应确认免费档位时，将旧付费套餐替换为 `Free`。 |

**额度窗口字段**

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
| `period_unit`、`period_value` | mixed | 结构化展示周期。单位为 `minute`、`hour`、`day`、`week`、`month` 或 `unknown`。已知周期单位时 `period_value` 为正整数，`unknown` 时为 `null`。 |
| `source` | string | 窗口采集来源。 |
| `observed_at` | string | 窗口实际观测时间。 |

### GET `/quota/credentials`

返回筛选、分页后的当前凭证额度快照。

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `limit` | integer | `50` | 1 到 200。 |
| `offset` | integer | `0` | 非负偏移。 |
| `search` | string | 无 | 对标签、账号、项目、凭证索引和供应商做不区分大小写包含匹配。 |
| `ids` | string/CSV | 无 | 按凭证 ID 精确匹配，区分大小写。多个 ID 用逗号分隔。只加载指定凭证的额度窗口，`global_summary` 仍统计全部可见凭证。 |
| `provider` | string/CSV | 无 | 一个或多个供应商。 |
| `quota_status` | string/CSV | 无 | 一个或多个额度状态。 |
| `freshness` | string/CSV | 无 | `fresh`、`stale`、`never`。 |
| `source` | string/CSV | 无 | `response_header`、`active_probe`、`mixed` 或 `none`。 |
| `credential_status` | string/CSV | 无 | 一个或多个凭证状态。 |
| `collection_status` | string/CSV | 无 | 一个或多个采集状态。 |
| `sort` | string | `risk_desc` | `risk_desc`、`observed_at_desc`、`observed_at_asc`、`reset_at_asc`、`provider_asc`、`label_asc`。`reset_at_asc` 使用响应中的 `earliest_reset_at`，`null` 排在最后。 |

`summary` 和 `facets` 基于完整筛选结果计算，不受分页影响。`global_summary` 统计全部可见凭证，不受筛选条件影响。`needs_attention` 统计状态非 `healthy`、快照非 `fresh`、采集不完整或失败的凭证，同一凭证只计一次。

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

返回与列表相同的凭证核心对象、全部当前窗口、可选的供应商专用只读详情元数据、采集元数据和 `generated_at`。当前凭证状态为 `unknown` 或 `unsupported` 时返回 HTTP `200`。不存在、已删除或不可见凭证返回 `404`。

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

供应商未报告该能力或没有可靠观测时，`reset_credits` 为 `null`。该字段只在详情响应中提供，不包含在 `GET /quota/credentials` 列表项里。`available_count` 是供应商最近一次报告的当前可用次数，`observed_at` 是该次重置额度观测时间，`credits` 是经过数量限制并按过期时间排序的当前可用 Codex 限流重置次数列表。

用量汇总提供正数次数、但独立详情请求失败时，`available_count` 保持本次最新值，`credits` 为空且 `collection_status=partial`。旧数量和已过期详情不会继续表现为当前数据。重置额度条目只暴露状态和时间元数据，不返回供应商的重置额度标识。

该接口只读，不会消费重置次数。

定时额度采集器每 1 分钟扫描一次。通常，只有 Home 在最近 30 分钟内收到过该凭证的用量，且这批用量晚于上次主动探测已消费的活动水位时，才会主动探测该凭证。恰好 30 分钟未使用视为不活跃。Devin 凭证在配额冷却期间仍需探测。即使没有流量，Home 也会每小时复查。

只有新探测确认日、周余额均为正，才会提前解除对应范围的配额冷却。余额缺失或为零不会放行。Home 使用精确接收时间记录活动。获取租约时只捕获具备资格的活动水位，不立即消费。只有成功或失败的探测结果完成入库后才消费该水位，因此其他 Home 可以接管已放弃且过期的租约，探测期间收到的新用量也会继续保持待处理。

新的用量不会绕过快照新鲜度、`next_probe_at`、已有数据库租约或额度重试退避，只会让凭证在其他调度条件到期后具备下一次定时探测资格。活动水位属于内部运行时状态，不通过这些 API 暴露。

用量活动归属于通过 `auth_index` 解析出的当前数据库凭证，因此受委托的执行器上报的供应商不会阻止定时采集。供应商专用的被动观测仍要求上报供应商与凭证供应商一致。定时扫描发现已过期的 `collecting` 租约且没有可恢复的近期活动水位时，会清除租约并把采集状态恢复为 `idle`，不会再次请求上游。

### POST `/quota/collect`

启动一轮异步额度采集。响应中的数量表示本次加入本地队列的凭证数。按需任务与定时任务共用进程内按供应商设置的并发上限。同一凭证在本地排队或采集期间不会重复入队。

请求体中的字段均可省略。发送空请求体时，采集全部符合条件的凭证。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `credential_ids` | 字符串数组 | 仅采集这些凭证 ID。 |
| `providers` | 字符串数组 | 支持 `claude`、`antigravity`、`codex`、`devin`、`kimi`、`xai`、`meta`。`grok` 代表 `xai`，`muse` 代表 `meta`。忽略空值，其他值返回 `400`。若同时指定 `credential_ids`，只采集满足两个条件的凭证。 |

**响应 `202`**

```json
{
  "accepted": 2,
  "running": true
}
```

`accepted` 表示本次新入队的凭证数。仅当 `accepted > 0` 时，`running` 才为 `true`。这两个值只描述本次请求。已禁用、采集器不支持或已在本地按需队列中等待或执行的凭证都会跳过。

任务取得并发名额后申请数据库探测租约。已有的有效租约优先。按需任务可以跳过定时采集的近期用量、快照有效期、`next_probe_at` 和重试退避检查。普通执行冷却不会阻止采集，也不会因采集自动解除。Devin 额度冷却的恢复条件见[额度详情](#get-quotacredentialscredential_id)。

采集在后台运行，完成后通过 `GET /quota/credentials` 读取更新的快照。运行时未接入额度采集器时，接口返回 `404 QUOTA_RECOLLECT_UNSUPPORTED`，且 `capabilities.quota_recollect` 为 `false`。

**额度参数校验错误**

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

非法筛选、排序或分页返回 `400`。凭证不存在返回 `404`。临时数据库/上下文不可用返回 `503`。其他数据库读取失败返回 `500`。

### GET `/credentials/quota/providers`

列出 Home 插件宿主注册的额度供应商以及可用的内置采集器，先按 `provider`、再按 `plugin_id` 排序。

```json
{
  "providers": [
    { "plugin_id": "", "provider": "codex", "supported_providers": ["codex"], "supports_reset": false },
    { "plugin_id": "example-plugin", "provider": "example", "display_name": "Example", "supported_providers": ["example"], "supports_reset": true }
  ]
}
```

`display_name` 和 `supported_providers` 可省略。仅在 Home 配置了采集触发器时列出内置条目。当前内置供应商标识为 `claude`、`antigravity`、`codex`、`devin`、`kimi`、`xai`、`meta`。插件是否支持重置由 `supports_reset` 表示。

### POST `/credentials/quota/fetch`

**请求体**

```json
{ "auth_index": "credential-uuid", "plugin_id": "", "provider": "" }
```

`auth_index` 填写凭证列表返回的 `id`，也接受 `authIndex`、`AuthIndex`，按此顺序取首个非空值。`provider` 默认取凭证的供应商。公共凭证可用 `plugin_id` 指定优先尝试的插件。

私有凭证即使指定了 `plugin_id` 也会跳过插件，仅尝试内置采集。没有可用的内置采集器时返回 `501`。私有凭证及显式绑定代理的公共凭证若未通过代理可用性检查，返回 `503 credential_unavailable`。

公共凭证优先尝试插件。插件接管并成功时返回 `200` 和规范化额度对象。进入内置采集流程且凭证实际供应商受支持时，Home 异步采集并返回 `202`。

```json
{ "accepted": 1, "running": true, "credential_id": "credential-uuid" }
```

`accepted` 可以为 `0`。`running` 精确表示 `accepted > 0`，不是全局采集器运行状态。异步采集后通过 `/quota/credentials/:credential_id` 读取持久化快照。即使显式指定插件，该插件未接管时仍可回退到内置采集器。

**插件同步响应示例**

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

插件额度所有顶层字段都可省略。`subscription` 包含 `plan`、`tierName`、`tierId`。汇总指标包含 `key`、`label`、数值 `value`，可选 `unit`、`format`（`number` 或 `currency`）、`currency`。

分组可包含 `displayName` 和 `buckets`。分项始终输出数值 `remainingFraction`，可包含 `window`、`resetTime`、`description`。插件额度对象与 Home 数据库快照响应结构不同。

| 状态码 | 含义 |
| --- | --- |
| `400` | JSON 错误或缺少凭证索引。 |
| `404` | `auth not found`。 |
| `501` | `no quota provider available for credential`。 |
| `502` | 插件接管请求，但额度获取失败。 |
| `500` | 凭证查询或异步采集触发失败。 |

### POST `/credentials/quota/reset`

仅支持公共凭证。私有凭证返回 `409 private_credential`。显式绑定的代理不可用时返回 `503 credential_unavailable`。

使用与 `/credentials/quota/fetch` 相同的 JSON 选择器。该操作要求插件实现额度重置，不回退到内置采集器。上游重置成功后，Home 同时清除该凭证的调度冷却。

```json
{ "status": "ok", "auth_index": "credential-uuid", "message": "Reset completed" }
```

`message` 可省略。输入错误返回 `400`。凭证不存在或指定插件没有额度供应商返回 `404`。插件宿主不可用或没有匹配的额度供应商返回 `501`。插件失败、拒绝或供应商未接管重置返回 `502`。若上游已成功重置、但 Home 无法清除调度冷却，则返回 `500`，重试前应重新读取状态。

### GET/POST/DELETE `/plugins/:id/quota`

仅支持公共凭证。私有凭证返回 `409 private_credential`。显式绑定的代理不可用时返回 `503 credential_unavailable`。

通过路径选择插件，不回退到 Home 内置采集器。

| 方法 | 凭证选择器 | 结果 |
| --- | --- | --- |
| `GET` | 查询参数 `auth_index` 或 `authIndex` | 主动获取上游插件额度，以 `200` 返回规范化对象，不是缓存读取。 |
| `POST` | JSON `auth_index`、`authIndex` 或 `AuthIndex` | 与 GET 相同的获取行为。 |
| `DELETE` | 查询参数 `auth_index`/`authIndex`，或查询缺省时的 JSON 选择器别名 | 重置插件额度并清除 Home 调度冷却，返回 `status`、`auth_index` 和可选 `message`。 |

由路径 `:id` 决定插件，JSON `plugin_id` 和 `provider` 不覆盖它。缺少凭证索引返回 `400`。凭证或插件额度供应商不存在、请求未接管返回 `404`。插件失败或拒绝重置返回 `502`。数据库或本地冷却重置失败返回 `500`。

### 供应商差异与采集规则

| 供应商 | 客户端应关注的差异 |
| --- | --- |
| Codex | 默认模型和 Spark 各保留一个代表窗口。重置次数与明细可能分别缺失。 |
| Claude | 用量、套餐与重置次数分别采集。部分失败时仍可展示已有窗口。 |
| Antigravity | 按 Gemini 和第三方模型分组。优先展示 5 小时窗口。 |
| Devin | 日、周窗口可以独立更新。 |
| Kimi | 列表优先展示具体限额窗口。 |
| xAI | 周额度和月度支出分别展示。 |
| Meta | 支持内置主动采集。 |

以下细节供排查额度差异、数据延迟和旧快照迁移时参考。

<details>
<summary>采集目标、超时与重试</summary>

Home 同时为 Claude、Antigravity、Codex、Devin、Kimi、xAI、Meta 的 OAuth 或文件凭证运行固定目标主动采集器。

无法使用这些 OAuth 采集器的供应商 API Key 凭证返回 `unsupported`。

采集器直接读取数据库中的最新凭证和访问令牌，使用固定目标。管理客户端无法传入目标 URL。携带凭证的请求仅允许同协议、同主机和同有效端口的重定向。凭证代理优先于当前全局代理。刷新令牌由独立任务负责。

- 单次超时 20 秒。PostgreSQL 每个供应商最多同时采集 3 个凭证，SQLite 全局最多 1 个。单个凭证使用数据库租约。
- 定时重试从 5 分钟开始，采用带随机偏移的指数退避，上限约 1 小时。`Retry-After` 可延后下次尝试。手动采集可以跳过 `next_probe_at` 限制。
- 已停用或因 OAuth 刷新失败而无法调度的凭证会被跳过。模型执行冷却不影响采集。刷新阻断解除后，历史不可用或错误状态不会阻止恢复探测。
- 成功快照默认有效 30 分钟。失败时保留上次可用窗口，仅保存结构化脱敏错误。

</details>

<details>
<summary>Codex 主动采集与重置次数</summary>

Codex 读取官方用量接口，使用 `metered_feature` 作为额外限额的稳定身份，并推导规范化套餐元数据。无论用量汇总是否包含 `rate_limit_reset_credits`，采集器都会独立查询重置额度详情接口。详情请求失败且用量汇总报告了正数当前次数时，采集返回 `partial`，保存本次最新次数和空详情列表，不再沿用旧数量或已过期重置额度。

两个接口都没有提供可靠重置额度信息时，会清除旧重置额度数据，但不影响仍然可用的额度窗口。Codex `primary_windows` 会分别保留默认账号组与 `codex_bengalfox` 分组的一个代表窗口，并在每个分组内优先最长周期（通常为每周），因此默认 5 小时窗口或 code-review 上限不会挤掉 Spark。

使用位置型 `*-primary`/`*-secondary` ID 的 Codex v1 旧快照会在下一次满足活动门控的定时扫描中触发立即 v2 主动重采集，即使新鲜度或 `next_probe_at` 原本会推迟采集。升级尝试会在发起请求前记录，失败后恢复正常重试退避，不会持续绕过退避。

旧原始窗口仍保留用于诊断，但成功升级前 API 表现为 `unknown`/`stale`，升级失败后表现为 `error`/`stale`。v2 成功后原子替换旧 ID，后续被动请求头观测也不能降低快照版本。管理 API 不提供消费重置次数的操作。

</details>

<details>
<summary>Codex 响应头与窗口合并</summary>

Home 从 CPA 用量事件的 `response_headers` 提取 `quota_headers`。只保留允许的 Codex `X-Codex-*` 额度响应头和通过格式检查且不含敏感特征的上游请求 ID。写入数据库前移除原始响应头。

Home 按活动凭证 UUID、运行时索引、ID 的顺序解析 `auth_index`，记录稳定 UUID、供应商、凭证类型和身份版本。身份版本将并发删除或替换的凭证分开。额度在用量和计费提交后单独写入，采集失败不影响账单。比接收时间超前五分钟以上的观测按接收时间计，迟到事件不能覆盖较新的数据。

被动采集按限额标识和周期合并，保留有效窗口和主动采集的元数据，不改变探测租约、下次探测时间或失败退避。只有 `X-Codex-Active-Limit` 有效时才接收无前缀的 Primary/Secondary 窗口。标识 `codex`、`premium` 归入默认账号组，`codex_bengalfox` 归入 Spark，其他有效标识分别归组。

若标识缺失或非法，仍保留明确分组的窗口。同组、同限额、同周期的记录合并时，无前缀观测提供额度值，分组观测可补充标签。重复的 Primary/Secondary 窗口会合并。过期窗口不影响新快照的汇总状态。

</details>

<details>
<summary>Claude</summary>

Claude 查询用量和个人资料，额度成功但个人资料元数据失败时返回 `partial`。

Claude 的套餐信息来自 `/api/oauth/profile`。资料请求失败或未识别出套餐时，保留上次已知套餐。重置次数通过独立的 `GET /api/oauth/usage?cedar_ember=1&skip_spend=1` 读取。账号符合资格且授权记录列表有效时，`reset_credits.available_count` 汇总已开始、未过期且未暂停的授权记录剩余重置次数。

它表示剩余次数，不代表当前使用量下可以立即执行重置。Claude 的授权记录可包含多次重置，不等同于 Codex 的单次重置额度，因此 `credits` 数组为空。上游未报告或账号不符合资格时返回 `reset_credits: null`。重置请求失败或数据格式无效时，清除旧的重置观测并将采集状态标记为 `partial`，保留成功采集的窗口和套餐信息。

Home 仅查询这些信息，不会消费重置授权记录。

</details>

<details>
<summary>Antigravity</summary>

Antigravity 携带凭证 `project_id` 请求分组额度汇总接口，只将 `gemini-5h`、`gemini-weekly`、`3p-5h` 和 `3p-weekly` 映射到稳定的 `gemini` 与 `third-party` 模型范围，并请求 `loadCodeAssist`（`{"metadata":{"ideType":"ANTIGRAVITY"}}`）推导订阅套餐元数据（优先读取 `paidTier`，其次回退 `currentTier`，将 `g1-ultra-tier`、`g1-ultra-lite-tier`、`g1-pro-tier`、`free-tier` 分别映射为 `Ultra`、`Ultra Lite`、`Pro`、`Free`。

订阅读取失败或畸形时标记为 `partial` 并保留最后已知套餐）。数字、数字字符串和百分数字符串形式的比例都可解析。已禁用、未知或畸形分项会被逐项忽略。只有两个每周分项都有效时，响应才可以替换最后已知快照。两个 5 小时分项分别可选，不要求成对出现。`primary_windows` 每个稳定范围保留一个窗口，并在存在时优先该范围的 5 小时窗口。

使用旧模型 ID 的 Antigravity v1 快照会在下一次满足活动门控的定时扫描中触发立即主动重采集。升级期间 API 返回 `unknown`/`stale`，失败后返回 `error`/`stale` 并遵循正常重试退避，成功后原子替换旧模型窗口。

</details>

<details>
<summary>Devin</summary>

Devin 使用 Connect-RPC JSON 调用 `https://server.codeium.com/exa.seat_management_pb.SeatManagementService/GetUserStatus`，将数据库中的 `api_key` 或 `session_token` 放入 `metadata.apiKey`。

从 `userStatus.planStatus` 生成稳定的 `devin-daily` 和 `devin-weekly` 账号窗口，分别记录日／周剩余比例、周期以及 Unix 秒重置时间。`planInfo.planName` 和 `planEnd` 提供套餐名称与可选订阅到期时间。

可选套餐字段异常不影响有效额度。套餐缺失或格式异常时保留上次套餐，零值或非法到期时间不输出。接受数值字符串。缺失或非法余量保持未知，不补成零。只持久化包含有效剩余额度数值的周期。部分响应标记 `partial`，与仍有效的旧周期合并，未观测周期保留原数值、采集时间与有效期。

完全没有有效剩余额度数值（包括仅有重置时间）的响应按采集失败处理并保留旧快照。已提供的重置时间过期时忽略该周期。各窗口分别使用其采集有效期与自身重置时间中的较早者，即使重置时刻恰好发生在解析与持久化之间。某个周期重置不会使其他周期提前失效。快照与定时重采集采用有效窗口中最早的有效期。

部分合并时也包含保留的旧窗口，并遵守上游要求的最早重试时间。采集不触发凭证刷新。额度探测收到 HTTP `426` 时记录 `UPSTREAM_CLIENT_OUTDATED`，与授权失败分开表示。

</details>

<details>
<summary>Kimi</summary>

Kimi 查询编程用量，保留账号用量汇总和每个上限窗口，并兼容数字或字符串形式的数值字段。Kimi 的供应商上限优先进入 `primary_windows`，避免聚合汇总挤掉周限额或时长限额。

</details>

<details>
<summary>xAI</summary>

xAI 在单次探测超时内并行查询的三个 Grok CLI 接口分别为计费接口、其 `format=credits` 变体以及 `/v1/user?include=subscription`。所有请求携带 CLI 令牌认证、Grok CLI `1.0.70` 客户端版本号、与终端环境匹配的 User-Agent 和可选的用户 ID 请求头。支持 camelCase/snake_case 账单字段，以及 `{ "val": ... }`、数字或字符串形式的美分金额。

- 套餐资格与账单数值分别判断。订阅档位明确为 null、空字符串、`Free` 或 `None` 时记录为 `Free`，忽略所有周额度及产品用量窗口，即使 credits 响应包含周期或百分比。已确认免费且月度响应有效但没有额度时，采集成功，清除旧付费额度，返回空窗口与 `quota_status=unknown`。
- 已识别付费档位包括 `SuperGrok`、`SuperGrokPlus`、`SuperGrokPro`、`SuperGrokHeavy`、`XPremiumPlus`。兼容大小写、分隔符和 `SUBSCRIPTION_TIER_` 前缀。个人资料套餐优先于月度上限推导（15,000 美分对应 SuperGrok，150,000 美分对应 SuperGrok Heavy）。订阅字段缺失、畸形、查询失败或未知档位都不能确认付费资格。未知字符串保留为套餐名称。个人资料无法提供套餐时，月度上限推导仅在主动采集的快照锁内补充缺失套餐，不能覆盖已有套餐名称、高级套餐标识或订阅到期时间。后续明确的个人资料结果可以更新这些历史元数据。
- 有效的显式 `creditUsagePercent`（0–100）生成 `xai-weekly-usage`，以当前周期结束时间作为重置时间。无论数值显式返回还是按省略字段推导，已提供的周周期元数据必须有效且相互一致。结束时间过期或非法、开始时间在未来、周期类型错误或别名冲突时，忽略整个周额度及产品用量观测。显式有效数值缺少重置元数据时，重置时间保持未知。每个月度、周额度及产品窗口的有效期均不超过自身已观测重置时间，即使采集完成时已经跨过该时刻。采集有效期从窗口自身的观测时间起算。快照有效期取各窗口有效期的最早值。仅当本次个人资料确认已识别付费档位、响应明确为周周期且结束时间在未来、可选开始时间有效且不在未来、产品用量不与零值矛盾时，省略的百分比才按零用量处理。显式 null、非法或越界数值、冲突的别名字段、非法周期均不能推导出剩余 100%。产品数值缺失或非法时保持未知，不补成零。产品百分比表示同一额度的用量明细，不是独立配额。它们仍可在详情中展示，但不会独立决定凭证的额度汇总状态，部分采集后保留的历史产品用量也不参与该判定。
- `monthlyLimit` 为正数时才生成月度 USD 窗口 `xai-monthly-spend`。零值或缺失不表示耗尽。正数 `onDemandCap` 生成 `xai-on-demand`，优先使用显式或推导出的用量，无法确定时保持未知。上限缺失或为零时不输出该窗口。
- 任一组件查询失败或数据不完整时，保留其他可用数值并返回 `partial`。至少一个组件提供有效数值时，月度／按量付费与周额度／产品明细两组分别更新。失败的分组保留仍有效的旧窗口、原数值、采集时间及有效期，未知新数值不能覆盖仍有效的旧数值。成功组可以清除已关闭的上限或已移除的条目。已确认免费时清除周额度及产品明细。已过期保留窗口会被清理，后续完整响应正常替换旧值。完全没有有效用量数值的失败或不完整采集保留旧快照、套餐及采集时间，并遵循正常重试退避。客户端需升级、授权失败及限流错误优先于笼统的解析错误。部分成功和整次失败均遵守所有失败组件中最长的 `Retry-After`，不受展示哪条错误影响。它只延后定时采集，不延长额度有效期。后续采集成功时清除错误及失败计数。已确认免费且额度为空的成功快照按上述规则替换旧值。
- 低于 v3 的 xAI 快照在下一次满足活动门控的定时扫描中触发重采集，即使旧快照仍在有效期内。升级尝试在请求前记录，失败后遵循正常退避。成功时原子替换旧额度。

</details>

[返回接口索引](#接口索引)

## 上游 API Key 配置

上游供应商标识通过 v8 配置树管理，与 `/access/api-keys` 管理的客户端 API Key不同。

| 配置路径 | 凭证供应商 |
| --- | --- |
| `/config/api-keys/gemini` | `gemini` |
| `/config/api-keys/interactions` | `gemini-interactions`（Google 原生 Interactions） |
| `/config/api-keys/vertex` | `vertex`（API Key） |
| `/config/api-keys/codex` | `codex` |
| `/config/api-keys/claude` | `claude` |
| `/config/api-keys/xai` | `xai` |
| `/config/api-keys/meta` | `meta` |
| `/config/api-keys/openai-compatibility` | `openai-compatible-<小写组名>`（例如 `openai-compatible-copilot`） |

所有路径支持 `GET`、`PUT`、`PATCH` 和 `DELETE`。`GET` 直接返回分组数组。`PUT` 和 `PATCH` 都替换该家族的整个数组，不追加元素，也不按下标修改单个 Key。`DELETE` 移除家族并清空该供应商的密钥记录。也可提交 `[]` 清空列表。删除单个 Key 时，需提交保留其他 Key 及其 `id` 的完整家族列表。成功响应为 `{"status":"ok","config-version":8}`。

JSON 读取会为每个 Key 附加只读的 `auth_index`，值等于该 Key 的凭证 `id`。无 Key 的 `openai-compatibility` 分组则附加在分组上。它就是 `/requests/api-call` 接受的 `auth_index` 选择器，与 CPA 的 v8 配置读取一致。`GET /config.yaml` 不包含该字段。写入时会从分组和 Key 上移除 `auth_index` 与 `auth-index`，因此读取结果可以原样写回。

### 原生供应商分组

`PUT /config/api-keys/codex` 请求体示例。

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

原生供应商的分组接受 `name`、`base-url`、`keys` 及下列共享字段。`base-url` 必须放在分组上，放入 Key 会被拒绝。`keys` 必须存在且是对象数组。供应商专属选项应放在各 Key 上，不能放在分组上。字段是否支持仍以对应供应商的凭证类型为准。

| 共享字段 | 类型 | 含义 |
| --- | --- | --- |
| `priority` | integer | 优先选择可用且优先级更高的凭证。 |
| `prefix` | string | 可选模型命名空间。 |
| `proxy-url` | string | 出站代理。`direct` 显式绕过已配置代理。 |
| `headers` | string 对象 | 完整上游请求头映射。 |
| `models` | array | 供应商对应的模型定义和别名。 |
| `excluded-models` | 字符串数组 | 模型排除模式。 |
| `disable-cooling` | boolean | 显式 `true` / `false` 覆盖 Home 全局冷却策略。 |
| `request-retry` | integer | 额外重试轮次。`0` 禁止额外轮次，负值回退到全局配置。 |
| `request-scoped-errors` | 规则数组 | Gemini/Interactions、Claude、Codex、xAI、Meta 的凭证级错误规则。Vertex API Key 不支持该字段。 |

Key 上缺省或为 `null` 的共享字段继承分组值，再使用该字段的运行时默认行为。支持的字段中，显式 `false`、`0`、`""`、`[]`、`{}` 会覆盖继承值。对象和数组整体替换，Key 的请求头不与分组请求头合并。Home 持久化的是有效凭证配置，因此读回时可能展开继承并为每个原生凭证生成单独分组。不要依赖分组名、顺序或原始 `null` 写法在保存后不变。

`api-key` 是上游密钥字段。`id` 是读取和导出返回的不可变凭证 UUID。`uuid` 仅作为输入兼容别名，规范化为 `id`。修改路由属性或密钥字段时保留 `id`，以延续凭证身份。原生 Key 的配置结构不接受运行时 `disabled` 字段。`/credentials/status` 作用于 OAuth 或文件凭证，OpenAI 兼容分组则支持自己的 `disabled` 开关。

### 权重和加权调度

将 `routing.strategy` 设为 `weighted-round-robin` 启用加权凭证选择。仍支持 `round-robin` 和 `fill-first`。权重在路由、优先级、可用性筛选之后作用于候选凭证，不覆盖模型限制、并发限制或冷却。

每个 Key 可设置整数 `weight`，缺省为 `1`，最大 `1000000`。非正数仅在启用加权调度时排除该凭证。权重属于 Key，不能放在分组上。配置 Key 列表中的显式 `null`、字符串和小数均不合法。OAuth 或文件凭证可在上传的认证 JSON 顶层携带数值 `weight`。

开启 `routing.session-affinity` 后，粘性命中（包括继承父会话绑定）的请求也会消耗权重额度，但不会为了均衡迁移已有绑定。新建或重新选择的会话优先分配给低于目标份额的凭证。不同优先级层、允许列表、重试排除和冷却子集按实际候选凭证集合隔离额度，回到原候选池时继续使用保留额度。粘性请求只与绑定凭证同优先级层的可用凭证记账，固定凭证请求在固定凭证所属优先级层内按固定前的合格候选池记账，低优先级绑定不会改变高优先级凭证之间的比例。

结算后的额度限制在候选池总权重的 ±32 倍，因此请求比例是近似目标而非严格保证。粘性请求的完整额度增量无法放入上限时，保留绑定但不预留、不记账。新会话继续赚取额度和偿还欠额，避免超额粘性流量饿死小权重凭证。并发选择能看到未提交的预留。存在未结算预留时，已提交余额可暂时超出上限，抵消额度保留至整个池结算完毕，最后一个预留回滚也会触发裁剪。绑定提交及并发准入成功后确认预留，失败或重试时释放，不消耗已提交额度。

额度保存在各 Home 进程内，进程重启、选择器替换或有界候选池缓存淘汰后重置。权重变化会重置对应池额度并使该池的旧预留失效。数据库共享绑定不变。

### 各供应商的密钥选项

| 字段 | 供应商 | 含义 |
| --- | --- | --- |
| `disable-codex-cloaking` | Codex | 可选布尔值，控制该 API Key 凭证的 Codex 身份请求头。 |
| `http-to-websockets` | Codex | 将 HTTP 请求转到上游 WebSocket，默认关闭。 |
| `websockets` | Codex、xAI | 启用 Responses WebSocket 传输。 |
| `alpha-search` | Codex | 允许 `/v1/alpha/search` 通过配置的上游 `/alpha/search` 执行。 |
| `cloak` | Claude | 包含 `mode`、`strict-mode`、`sensitive-words`、`sensitive-words-replace`、`sensitive-patterns-replace`、`cache-user-id` 的对象。 |
| `experimental-cch-signing` | Claude | 兼容保留。支持的直连上游已自动签名。 |
| `rebuild-mid-system-message` | Claude | 重建会话正文中间的系统消息。 |
| `native-tool-search` | Claude | 信任自定义基础地址支持 Anthropic 原生工具搜索（`defer_loading` + `tool_reference`），用于 Codex `tool_search`。官方 `api.anthropic.com` 凭证自动启用。需设置 `upstream.claude.tool-search: true`。 |
| `fingerprint-profile` | Claude | 可选指纹配置，如 `claude-code-cli`。空值由调用方控制。 |
| `request-scoped-errors` | Gemini/Interactions、Claude、Codex、xAI、Meta | 覆盖继承的请求级错误规则。 |

Gemini/Interactions 接受 API Key 或非空分组 base URL。Vertex 将 `api-key` 作为 `x-goog-api-key` 发送。原生 xAI 要求 base URL，通常为 `https://api.x.ai/v1`。其用量以 `provider=xai` 出现在用量、聚合、计费和 `/observability/usage/api-keys` 中。

### OpenAI 兼容分组

`api-keys.openai-compatibility[]` 保留兼容供应商的结构，用 `keys` 替代旧 `api-key-entries`。分组字段包括 `name`、`base-url`、`priority`、`disabled`、`prefix`、`models`、`headers`、`disable-cooling`、`request-retry`、`request-scoped-errors` 和 `support-prompt-cache-key`。

每个 Key 仅接受 `id` / 输入兼容 `uuid`、`api-key`、`proxy-url` 和 `weight`，不支持原生供应商的 Key 级共享字段覆盖。`keys` 为空数组时保留已有的无 Key 回退凭证行为，其身份由分组 `id` 表示。

配置中仍使用原组名。路由、分发和模型计费目标使用带前缀的供应商键。已有的 `openai-compatible-` 前缀不会重复添加。空名称或保留名 `openai-compatibility` 使用 `openai-compatibility`。共享数据库升级到版本 21 前，请先停止所有旧版 Home，避免旧节点写回裸键。迁移保留凭证 ID 和模型别名。请核对使用裸组名的价格规则，它们不会自动改绑到兼容组。

`PUT /config/api-keys/openai-compatibility` 请求体示例。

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
| `display-name`、`force-mapping` | 所有家族 | 目录显示名。可选将响应模型字段改为映射后的上游名称。 |
| `thinking` | 所有家族 | 可显式声明的推理能力包括 `min`、`max`、`zero-allowed`、`dynamic-allowed`、`levels`、`modes`。配置树 JSON 同样使用 YAML 风格的连字符键。业务模型 JSON 则使用 `zero_allowed` / `dynamic_allowed`。 |
| `max-context-length` | 所有家族 | 正数表示配置的上下文上限，对外作为模型 `context_length` 返回。 |
| `is-compat` | Vertex 之外的家族 | 执行器兼容选项，用于保留签名为空的推理块。不属于模型目录响应字段。 |
| `support-configuration-update` | Codex | 为该配置模型启用 Responses `configuration_update`，默认 `false`。 |
| `image` | OpenAI 兼容分组 | 标记图像模型，目录类型为 `openai-image`。 |
| `input-modalities`、`output-modalities` | OpenAI 兼容分组 | 模型目录公布的显式模态列表。 |
| `use-max-completion-tokens` | OpenAI 兼容分组 | 使用上游 `max_completion_tokens` 参数。 |

`thinking.levels` 和 `thinking.modes` 分别去除首尾空白、转小写并去重。`levels` 中的 `none` 启用零预算支持，`auto` 启用动态预算支持。`modes` 声明 `ultra`、`persistent` 等客户端工作模式，不参与推理强度排序。Home 在模型列表和调度元数据中传递这些声明，由 CPA 处理客户端兼容性和请求校验。

显式 `thinking` 和正数上下文上限在凭证持久化后保留，并进入模型/调度元数据。OpenAI 兼容非图像模型在省略 thinking 时仍默认 `low`、`medium`、`high`。图像模型不自动获得该默认值。

请求级错误规则必须使用准确字段名 `match-regexr`。

```json
[
  { "status": 400, "match": ["invalid request"], "action": "stop" },
  { "status": 429, "match-regexr": ["rate.*limit"], "action": "continue-and-cooldown" }
]
```

支持的操作为 `stop`、`stop-and-cooldown`、`continue` 和 `continue-and-cooldown`。API Key 使用分组或密钥的 `request-scoped-errors`，OAuth 使用 `/config/oauth/request-scoped-errors` 下按供应商索引的映射。

[返回接口索引](#接口索引)

## 模型管理

### GET `/models`

从当前运行时注册表或静态模型目录返回模型定义。

**查询参数**

| 查询参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `scope` | string | 否 | `available` 返回当前活动凭证已注册的模型。`static` 返回静态模型定义。默认为 `available`。也接受 `source`、`mode`、`type`。 |
| `channel` | string | 否 | 仅用于静态模型，筛选单个渠道。也接受 `provider`。 |

**支持的 `scope` 别名**

| 值 | 行为 |
| --- | --- |
| `available`, `active`, `current` | 返回当前运行时可用模型。 |
| `static`, `all-static`, `definitions` | 返回静态模型定义。 |

可用模型包含 `route_source`。凭证注册的路由使用 `credential`，已启用的 ACP 插件发布的路由使用 `acp`。ACP 模型的 `id` 是公开 ID，唯一的 `billing_models` 项给出插件 ID 和完整注册模型 ID。同名凭证别名优先，即使计费身份也相同，该路由仍返回 `route_source: "credential"`。静态目录省略该字段。

可用模型在 v8 响应中额外包含 `billing_models`，元素为 `{"provider": "z-ai", "model": "glm-5.3-flash"}`。这些计价身份按凭证使用实际调度解析器生成，去重后按供应商和模型排序。公开 `id`（例如 `team/MY-MODEL`）可能对应多个上游模型，同一供应商下也可能存在多个映射。模型价格编辑器应使用这些组合，不能把公开别名或合并后的 `name` 当作计价模型。空数组表示未解析到可靠身份，不应回退猜测。

Copilot 和 Devin 的 v8 静态目录也返回 `billing_models`。例如，Copilot 的静态 `id` 为 `claude-fable-5`，对应的计价组合为 `{"provider":"copilot","model":"copilot/claude-fable-5"}`。

Devin 的 `swe-2` 对应 `devin/swe-2`。价格编辑器按计价组合合并静态目录和可用路由。旧版 Home 省略该字段时，编辑器可为这两家的静态原生 ID 补上供应商前缀。其他静态模型沿用 `(providers[], id)`。此元数据不会修改已有价格规则或历史账单。

`providers` 列出 `usage.provider` 和计费规则采用的供应商标识。按每个 `(provider, model)` 组合生成一个候选项。请勿从 `type`、`owned_by` 或静态目录分组名称推断计费供应商。缺少 `providers` 或数组为空时，跳过该记录。

供应商必须将所有可能写入 `usage.provider` 的执行器标识按相同规则规范化并注册。新增或重命名执行器标识时，需同步更新模型注册表映射和接口文档。

**可用模型响应示例**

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

**静态模型响应示例**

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

可用模型元数据会反映凭证持久化后的 `display-name`、正数 `max-context-length` 和显式 `thinking`。OpenAI 兼容模型还会公布配置的输入/输出模态，`image` 为 true 时类型为 `openai-image`。

OAuth 别名的 `display-name` 覆盖也会进入运行时目录。Home 会规范化推理级别，业务模型 JSON 仍使用 `zero_allowed` / `dynamic_allowed`，不同于配置树的连字符键名。静态查询描述内置目录，不应用各凭证的覆盖值。

### GET `/routing/model-definitions/:channel`

返回指定渠道的静态模型元数据。对于 `antigravity` 以及启用了 OAuth 插件动态模型发现的渠道，还会将活跃凭证动态发现的排除前原生候选模型与静态或插件声明条目合并，并保留已有静态元数据。
返回的模型记录同样包含上文所述的权威 `providers` 字段。
对于 `copilot` 和 `devin`，返回的模型 `id` 会带有命名空间前缀（`copilot/<id>`、`devin/<id>`），与 OAuth 排除规则和别名规则（应用别名与凭证前缀前）保持一致。

**支持的渠道**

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

**路径或查询参数**

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `channel` | string | 是 | 渠道名称。`x-ai` 和 `grok` 是 `xai` 的别名，`muse` 是 `meta` 的别名。`kimi-ai` 使用 Kimi 目录并保留独立供应商身份。 |

**响应示例**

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

**未知渠道的响应**

```json
{ "error": "unknown channel", "channel": "bad-channel" }
```

### OAuth 模型规则

通过配置子树维护 OAuth 模型排除项和别名。读取与写入方法见[配置接口](#getputpatchdelete-configpath)。

#### `/config/oauth/excluded-models`

`GET` 直接返回按供应商索引的对象。`PUT` 替换整个对象。`PATCH` 合并供应商，但整体替换提交的各供应商列表。请求体形如。

```json
{ "claude": ["claude-opus-4.5"], "codex": ["*-preview"], "acp": ["agy/*-preview"] }
```

`PUT /config/oauth/excluded-models/claude` 接收原始字符串数组。`DELETE /config/oauth/excluded-models/claude` 只删除该供应商。删除 `/config/oauth/excluded-models` 则移除整个映射。

这些规则作用于 OAuth 或文件凭证，上游 API Key 分组使用自己的 `excluded-models`。配置了非空凭证级 `excluded_models` 的凭证使用自己的规则而不是这里的全局规则。其余凭证在配置重新加载后即生效，无需改写凭证。

`acp` 项同时控制所有 ACP 插件的模型目录和本地调度，对所有客户端 API Key 生效。匹配规则见[插件商店](#plugin-store)。

**升级说明**　旧版本 Home 在保存 OAuth 凭证时会把这些全局规则合并写入凭证。数据库版本 7 的启动迁移会按每个 OAuth 凭证自己的 `excluded_models` 重新生成已存储的排除规则，清除这些合并副本。已存储的非法 `excluded_models` 不会阻塞迁移。迁移时与运行时加载一致，保留合法规则，忽略非法项并记录警告。本次升级需要停机，请在启动新版本前停掉所有旧版本 Home 节点，不要让新旧版本同时连接同一个数据库。仍在运行的旧节点可能把合并副本写回，而 PostgreSQL 之后不会再次执行该迁移。

#### `/config/oauth/model-alias`

`GET` 直接返回按渠道索引的对象。`PUT` 替换整个对象。`PATCH` 合并渠道并整体替换提交的渠道数组。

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
| `display-name` | string | 可选目录显示名，去除首尾空白。为空时保留上游显示名。 |
| `fork` | boolean | 保留原模型，同时增加别名。 |
| `force-mapping` | boolean | 响应模型字段使用映射后的上游名称。 |

修改单个渠道时，向 `/config/oauth/model-alias/claude` 提交原始别名数组。删除时对该路径执行 `DELETE`。v8 不使用 v0 的 `items`、`channel`、`provider`、`aliases` 包装。写入成功返回 `{"status":"ok","config-version":8}`。与其他配置树接口一致，`null` 保留为值，不表示删除。

对于带命名空间的渠道（`copilot`、`devin`），排除规则与别名 `name` 均使用公开的供应商限定源名（例如 `copilot/gpt-5.3-codex`、`devin/swe-2`），`alias` 按配置原样发布（Home 不会自动补 `copilot/` 或 `devin/` 前缀。

如需发布 `copilot/friendly`，请显式配置 `alias: "copilot/friendly"`）。凭证前缀在别名之后应用。可选前缀下，显式别名与前缀副本同名时显式别名优先。开启 `force-model-prefix` 时只发布加过凭证前缀的路由。

启用 `force-mapping: true` 时，响应名使用配置的原始 `alias`（保留 `alias` 中显式写入的前缀，不含凭证前缀）。

当下游请求使用了已通过别名发布的上游模型 ID 时，Home 可能在 `auth_not_found` 或 `model_not_found` 错误中附加最多三个可见的对外模型 ID，包括因缺少价格而拒绝的请求。提示覆盖 API Key 和 OAuth 别名，包含必要的凭证前缀，并遵守客户端 Key 的凭证、模型及模型专属渠道权限。禁用凭证、未发布或被排除的模型不会出现在提示中。权限查询失败时省略提示。错误码和路由规则保持不变。

[返回接口索引](#接口索引)

## 渠道组

渠道组限制客户端 API Key 可以使用的凭证。空 `channels` 数组通常不增加限制。专属 Key 始终只绑定原凭证，私有池 Key 仅限同一用户的私有凭证。两者在最后一个渠道组被删除时都会暂停使用。

客户端通过 CPA 使用 API Key 获取模型列表时，只展示该 Key 的凭证范围和模型范围内、由已启用凭证注册的模型，并应用模型明细的专属渠道绑定。两类范围取交集。受限范围内没有匹配凭证或模型时，Home 返回空模型目录，不会回退到完整列表。CPA 收到 Home 的合法空模型目录时，按客户端协议返回 HTTP 200 和空列表。

鉴权失败、权限查询失败和目录响应格式异常仍返回错误，不会转换成空列表。权限查询失败时返回错误。过滤先于模型去重和能力汇总，短暂冷却或并发占满不会使原本有权访问的模型从列表中消失。管理端模型目录保持不变。

### GET `/channel-groups`

**响应示例**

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

**响应示例**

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

创建渠道组。

**请求示例**

```json
{
  "channel_name": "team-a",
  "disabled": false
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `channel_name` | string | 是 | 分组名称。也接受 `name`。 |
| `disabled` | boolean | 否 | 禁用状态，默认 `false`。 |
| `enabled` | boolean | 否 | `disabled` 的反向别名。如果同时传入，二者必须一致。 |

**响应**　`{ "channel_group": ... }`。

### PUT/PATCH `/channel-groups/:id`

更新渠道组。请求字段同 `POST /channel-groups`，所有字段均可选。

**响应**　`{ "channel_group": ... }`。

### DELETE `/channel-groups/:id`

Home 在同一事务中软删除渠道组及其明细，并从 API Key 和模型明细的 `channels` 移除该组 ID。普通 Key 在最后一个渠道被删除后恢复继承。专属 Key 或私有池 Key 的最后一个渠道被删除后，该 Key 暂停使用。模型明细的最后一个渠道被删除时，该明细的 `channels_removed` 为 `true`，无法再为专属 Key 或私有池 Key 放行该模型。管理员可显式重新设置相应渠道来恢复。保留其他绑定和禁用的分组。绑定变更会发布配置事件并刷新本地运行时配置。

升级后的启动迁移也会清理历史上已软删除凭证范围的残留引用，不会静默移除未知范围 ID。

**响应**

```json
{ "status": "ok" }
```

### GET `/channel-group-credential-candidates`

列出可供绑定编辑器展示的 OAuth 凭证和供应商 API 密钥。每项具有可直接作为绑定 `auth_id` 提交的规范 ID、显示名称、可选的 `provider` 和 `state`。已删除的凭证和身份不一致的旧记录会被排除。已禁用或暂不可用的凭证带有状态，可用于解释为何无法选择。

```json
{ "credential_candidates": [{ "auth_id": "auth-db-id", "display_name": "Team A", "provider": "codex" }] }
```

### GET `/channel-group-details`

列出渠道组明细记录。

**查询参数**

| 查询参数 | 类型 | 说明 |
| --- | --- | --- |
| `channel_group_id` | integer | 按分组 ID 过滤。也接受 `channel-group-id`、`group_id`、`group-id`。 |
| `auth_id` | string | 按凭证 ID 过滤。也接受 `auth-id`。 |
| `include` | string | 传入 `credential` 时附带每条绑定的凭证摘要。 |

**响应示例**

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

带上 `include=credential` 时，每行增加 `credential`，对象字段与候选列表相同。仅当绑定的原始 `auth_id` 与凭证表的 `uuid`、`id` 和 `index` 完全一致时才解析。名称优先取凭证标签，其次为兼容供应商名称，邮箱标签会脱敏，缺少名称时显示原始 ID。状态按优先级为 `deleted`、`disabled`、`unavailable`，未设置表示没有这些标记。调度还取决于请求与运行时策略。凭证的删除状态独立于绑定行的 `deleted_at`。

已完成查询但无法确认身份时，`credential` 为 `null`。若摘要查询出错，仍返回绑定行，同时省略各行的 `credential` 并在响应顶层设置 `credential_metadata_unavailable: true`。未请求摘要或旧版服务忽略该参数时，响应沿用基础格式。

### GET `/channel-group-details/:id`

支持与列表接口相同的 `include=credential` 参数和摘要状态。

**响应示例**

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

创建渠道组与凭证的绑定。

**请求示例**

```json
{
  "channel_group_id": 1,
  "auth_id": "auth-db-id"
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `channel_group_id` | integer | 是 | 已存在的渠道组 ID。 |
| `auth_id` | string | 是 | 凭证记录 ID。 |

**响应**　`{ "channel_group_detail": ... }`。

### PUT/PATCH `/channel-group-details/:id`

更新明细记录。

**请求示例**

```json
{
  "channel_group_id": 2,
  "auth_id": "other-auth-id"
}
```

所有字段均可选。如果传入 `channel_group_id`，必须大于 `0`。

**响应**　`{ "channel_group_detail": ... }`。

### DELETE `/channel-group-details/:id`

软删除明细记录。

**响应**

```json
{ "status": "ok" }
```

[返回接口索引](#接口索引)

## 模型组

模型组限制客户端 API Key 可以使用的模型。空 `model_groups` 数组通常不增加模型限制。`model_groups_removed` 为 `true` 的专属 Key 和私有池 Key 仍暂停使用。

每条模型组明细还可以通过 `channels` 指定允许执行该模型的渠道组 ID。`channels` 为空或省略时继承客户端 API Key 原有的凭证范围，保持旧行为不变。非空时，Home 会解析这些渠道组中已启用的凭证，并按凭证 ID 与 API Key 自身的 `channels` 凭证范围取交集。如果 API Key 不限制凭证，则直接应用模型级范围。最终凭证集合为空时调度会拒绝请求，不会回退为无限制凭证。

同一模型出现在一个 API Key 选中的多个模型组中时，Home 会合并所有非空的模型级 `channels`。空绑定不会取消显式限制。禁用或删除的模型组或渠道组不会贡献可用凭证。

### GET `/model-groups`

**响应示例**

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

**响应示例**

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

创建模型组。

**请求示例**

```json
{
  "group_name": "premium-models",
  "disabled": false
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `group_name` | string | 是 | 分组名称。也接受 `name`。 |
| `disabled` | boolean | 否 | 禁用状态，默认 `false`。 |
| `enabled` | boolean | 否 | `disabled` 的反向别名。如果同时传入，二者必须一致。 |

**响应**　`{ "model_group": ... }`。

### PUT/PATCH `/model-groups/:id`

更新模型组。请求字段同 `POST /model-groups`，所有字段均可选。

**响应**　`{ "model_group": ... }`。

### DELETE `/model-groups/:id`

软删除模型组及其明细，并在同一事务中从 API Key 的 `model_groups` 中移除该 ID，包括软删除 Key 中的引用。保留其他绑定、密钥身份及用户归属。移除最后一个模型组后，普通 Key 恢复原有的无模型组限制行为。专属 Key 和私有池 Key 暂停使用，直到管理员显式重新设置模型组。绑定发生变化时发布配置事件，并刷新本地运行时配置。禁用但未删除的范围不会被移除。

升级后的启动迁移也会清理历史上已软删除模型范围的残留引用，不会静默移除未知范围 ID。

**响应**

```json
{ "status": "ok" }
```

### GET `/model-group-details`

列出模型组明细记录。

**查询参数**

| 查询参数 | 类型 | 说明 |
| --- | --- | --- |
| `model_group_id` | integer | 按模型组 ID 过滤。也接受 `model-group-id`、`group_id`、`group-id`。 |
| `model_id` | string | 按规范化模型 ID 过滤。也接受 `model-id`。匹配不区分大小写，并忽略查询值或旧存量记录末尾的请求选项后缀。 |

**响应示例**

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

**响应示例**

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

创建模型组到模型 ID 的绑定。

**请求示例**

```json
{
  "model_group_id": 1,
  "model_id": "gpt-5.5",
  "channels": [2, 3]
}
```

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `model_group_id` | integer | 是 | 已存在的模型组 ID。 |
| `model_id` | string | 是 | 该分组允许的规范化模型 ID。写入时会移除末尾的 `(high)` 等请求选项后缀。后缀不属于模型身份。 |
| `channels` | 数组，元素为正整数 | 否 | 允许执行该模型的渠道组 ID。ID `0` 会返回 HTTP `400`。为空或省略时继承 API Key 的凭证范围。 |

**响应**　`{ "model_group_detail": ... }`。

### PUT/PATCH `/model-group-details/:id`

更新明细记录。

**请求示例**

```json
{
  "model_group_id": 2,
  "model_id": "gpt-5.5-mini",
  "channels": [4]
}
```

所有字段均可选。如果传入 `model_group_id`，必须大于 `0`。传入 `channels: []` 会移除模型级凭证限制，恢复继承行为。

**响应**　`{ "model_group_detail": ... }`。

### DELETE `/model-group-details/:id`

软删除明细记录。

**响应**

```json
{ "status": "ok" }
```

[返回接口索引](#接口索引)

## 计费管理

这些接口使用管理密钥。查询个人消费记录请使用[用户计费接口](../user/api_CN.md#计费与消费记录)。

只有 `/billing/overview`、`/billing/charges` 和 `/billing/balance-records` 会将 `from` 和 `to` 解析为 `YYYY-MM-DD`、RFC3339 或 Unix 秒。三个路由统一使用半开区间 `[from,to)`，包含 `from`，不包含 `to`。

可选的 `timezone` 参数是报表时区覆盖，并且必须是 IANA 时区名称。未提供时，路由使用 `/billing/settings.report_timezone`，该设置默认为 `UTC`。纯日期值使用实际报表时区中的日历日期，纯日期形式的 `to` 会规范化为下一个本地零点，因此即使跨越 DST，也会完整包含结束日期。

显式时间戳是精确的排他上界，不会因报表时区被移动或扩展。`/billing/overview` 还使用实际报表时区生成 `range` 日历日期和 `daily_trend` 分桶，因此一个自然日不会在 UTC 午夜被拆成两天。报表时区只控制查询边界和报表分组，不会重新计算不可变扣费记录、修改价格快照或改变用户余额。

分页参数 `limit` 和 `offset` 仅适用于 `/billing/charges` 和 `/billing/balance-records`。这些路由的 `limit` 默认值为 `50`，最大值为 `200`，负数 `offset` 会规范化为 `0`。

`/billing/model-prices` 仅支持 `provider`、`model` 和 `enabled` 查询参数。

不支持的时区名称返回 `400 invalid_timezone`。`from` 晚于 `to` 时返回 `400 invalid_time_range`。

### GET `/billing/overview`

返回管理员计费摘要。

**查询参数**

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `from` | string | 可选的开始时间，支持 `YYYY-MM-DD`、RFC3339 或 Unix 秒。 |
| `to` | string | 可选排他结束时间。纯日期通过使用下一个本地零点，完整包含 `timezone` 中的结束日期。 |
| `timezone` | string | 可选的 IANA 报表时区覆盖，用于纯日期边界、响应范围日期和每日趋势分桶。默认使用 `/billing/settings.report_timezone`。 |
| `user` | string | 可选用户名、用户文本或用户 ID 过滤。也接受 `user_text`、`username`。 |
| `user_id` | integer | 可选精确用户 ID 过滤。也接受 `uid`。 |
| `provider` | string | 可选供应商过滤。 |
| `model` | string | 可选模型过滤。 |

**响应字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `range` | object | 实际使用的日历 `from`/`to`、精确 UTC `from_at`/`to_at_exclusive` 和 `timezone`。未传对应查询边界时，精确边界为 `null`。 |
| `total_charge_amount` | number | 标准计费金额，排除独立统计的私有用量。每日趋势和排行金额采用相同口径。 |
| `total_usage_amount` | number | 全部用量金额，包括独立统计的私有用量。 |
| `private_usage_amount` | number | 专属 Key 和私有池 Key 的用量金额，含开启计费时的用量。 |
| `public_usage_amount` | number | 其余用量金额，包含未记录 Key 类型的历史数据。 |
| `debited_amount` | number | 请求实际扣减的余额，不含手工调整。 |
| `total_recharge_amount` | number | 总充值金额。 |
| `total_deduct_amount` | number | 总手工扣减金额。 |
| `total_balance` | number | 当前用户总余额。 |
| `request_count` | integer | 计量请求数量，含独立统计的私有用量。 |
| `input_tokens` | integer | 输入 Token 总数。 |
| `output_tokens` | integer | 输出 Token 总数。 |
| `cache_tokens` | integer | cache Token 总数。 |
| `active_user_count` | integer | 范围内有扣费记录的用户数量。 |
| `daily_trend[]` | array | 按 `range.timezone` 分组的每日扣费金额和请求数量。 |
| `top_users[]` | array | 用户排行，字段为 `id`、`label`、`amount`、`request_count`。 |
| `top_models[]` | array | 模型排行，字段为 `id`、`label`、`amount`、`request_count`。 |
| `top_providers[]` | array | 供应商排行，字段为 `id`、`label`、`amount`、`request_count`。 |

### GET `/billing/charges`

列出扣费记录。管理员可查看用户 ID、脱敏的 API Key 信息、价格快照、匹配的价格规则、请求 ID、接口及扣费前后的余额（`balance_before` 和 `balance_after`）。响应不包含原始 API Key。

**查询参数**

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `from` | string | 可选的开始时间，支持 `YYYY-MM-DD`、RFC3339 或 Unix 秒。 |
| `to` | string | 可选排他结束时间。纯日期通过使用下一个本地零点，完整包含 `timezone` 中的结束日期。 |
| `timezone` | string | 可选的 IANA 报表时区覆盖，用于纯日期边界。默认使用 `/billing/settings.report_timezone`。 |
| `user` | string | 可选用户名、用户文本或用户 ID 过滤。也接受 `user_text`、`username`。 |
| `user_id` | integer | 可选精确用户 ID 过滤。也接受 `uid`。 |
| `provider` | string | 可选供应商过滤。 |
| `model` | string | 可选模型过滤。 |
| `cost_diagnostic` | string | 可选的零费用筛选条件。可传 `unpriced_model`、`zero_price`，或 `any` 表示所有被标记的扣费记录。 |
| `auth_index` | string | 可选的服务凭证精确过滤。 |
| `limit` | integer | 可选分页大小。默认 `50`，最大 `200`。 |
| `offset` | integer | 可选分页偏移。负数会规范化为 `0`。 |

**Token 统计口径**

查询扣费记录时，Home 统一计算 `input_tokens` 与 `output_tokens`。如果关联用量采用 v2 统计且质量为 `complete`，则输入包含未缓存输入、缓存读取与缓存写入，输出包含普通输出与推理 Token。尚未回填、非完整或缺失用量的记录保留扣费快照原值。此转换不改写数据库，不改变扣费金额、价格快照、余额或价格档位选择。`/billing/overview` 的输入与输出合计按每条扣费记录使用相同规则求和。`cache_tokens` 保持不变。

当关联用量采用 v2 统计且质量为 `complete` 时，`cache_read_tokens` 和 `cache_write_tokens` 分别返回缓存读取和写入的 Token 数，可能为零。其他情况下两者为 `null`。任一项为 `null` 时，客户端应显示合计值 `cache_tokens`。

**扣费明细**

| 字段 | 含义 |
| --- | --- |
| `billed_cache_read_tokens`、`billed_cache_write_tokens`、`billed_reasoning_tokens` | 扣费时计价的缓存读取、缓存写入和推理 Token 数。完整的 v2 记录保留当时的数值，旧记录为 `null`。 |
| `key_type` | `public`、`dedicated`、`private_pool`，历史记录或无法归属时为空字符串。 |
| `billing_scope` | `standard` 表示标准计费或升级前的账单，`private` 表示独立统计。结算时保存，后续切换开关或删除 Key 不会更改。 |
| `debited_amount` | 实际扣减的余额。独立统计或无限余额时为零。 |
| `base_amount`、`billing_multiplier`、`amount` | 应用价格规则后的原价、生效倍率和用量金额。独立统计时倍率为 1。金额按 `round(base_amount * billing_multiplier, 8)` 计算。 |
| `auth_index` | 提供服务的凭证。按凭证汇总 `base_amount` 可排除用户折扣的影响。 |
| `cost_breakdown` | 包含请求费 `request`、分项 `items`（Token 数 `tokens`、每百万单价 `price_per_million`、费用 `cost`）、`base_total`、`billing_multiplier`、`reasoning_effort_multiplier` 和 `total`。金额、余额及其变动按 8 位小数存储，`total` 等于 `amount`。 |
| `cost_diagnostic` | 正常时为空。未命中启用的价格规则且按零费用记账时为 `unpriced_model`，命中规则但费用为零时为 `zero_price`。价格快照的 `price_snapshot.cost_diagnostic` 保留相同的值。 |

失败请求仅在上游报告实际消耗 Token 时计费，例如上游处理提示词后客户端取消的 `499` 流式请求。此类请求不收取 `request_price` 和按单位计收的附加费。价格快照使用 `price_snapshot.failed_request: true` 与 `fail_status_code` 标明失败。对 `/images/generations` 和 `/images/edits`，CPA 未上报 `image_count` 时，按 `image_price_per_image` 至少计一张图。

旧扣费记录的诊断为空、`matched_price_rule` 为 `default:zero` 且金额为零时，管理列表返回 `cost_diagnostic: unpriced_model` 和 `cost_diagnostic_inferred: true`。筛选和总数包含这些记录，原始快照与账本保持不变。

**响应**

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

**查询参数**

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `from` | string | 可选的开始时间，支持 `YYYY-MM-DD`、RFC3339 或 Unix 秒。 |
| `to` | string | 可选排他结束时间。纯日期通过使用下一个本地零点，完整包含 `timezone` 中的结束日期。 |
| `timezone` | string | 可选的 IANA 报表时区覆盖，用于纯日期边界。默认使用 `/billing/settings.report_timezone`。 |
| `user` | string | 可选用户名、用户文本或用户 ID 过滤。也接受 `user_text`、`username`。 |
| `user_id` | integer | 可选精确用户 ID 过滤。也接受 `uid`。 |
| `limit` | integer | 可选分页大小。默认 `50`，最大 `200`。 |
| `offset` | integer | 可选分页偏移。负数会规范化为 `0`。 |

**响应**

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

**请求体**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `user_id` | integer | 是 | 目标用户 ID。 |
| `amount` | number | 是 | 正数充值金额。 |
| `note` | string | 否 | 可选操作备注。 |

管理密钥操作当前的 `operator` 为 `admin`。

**响应**

```json
{ "status": "ok", "balance_record": { "id": "balance_xxx", "type": "recharge" } }
```

### POST `/billing/balance-records/deduct`

新增扣减分类账记录，并更新用户 `credits`。

**请求体**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `user_id` | integer | 是 | 目标用户 ID。 |
| `amount` | number | 是 | 正数扣减金额。 |
| `note` | string | 是 | 扣减原因，必填。 |

管理密钥操作当前的 `operator` 为 `admin`。

**响应**

```json
{ "status": "ok", "balance_record": { "id": "balance_xxx", "type": "deduct" } }
```

### GET `/billing/model-prices`

列出模型价格规则。

响应始终包含 `price_rule_schema_version: 2`，即使 `items` 为空。规则先匹配规范化后的精确服务层级，再回退到兼容通配符 `*`，然后选择不大于用量完整提示上下文（未缓存输入 + 缓存读取 + 缓存写入 Token）的最大 `min_input_tokens`。

规则的 `provider` 可以为 `*` 以匹配所有供应商，`model` 可以以单个 `*` 结尾进行不区分大小写的前缀匹配（如 `gemini-3.5-*`，或 `*` 匹配所有模型）。`*` 出现在其他位置会返回 `400 invalid_body`。模型比较不区分大小写。

查价按特异性从高到低逐级尝试实际执行的 `model` 和客户端请求的 `alias`。匹配顺序为精确供应商 + 精确模型、精确供应商 + 最长匹配模式、`*` 供应商 + 精确模型、`*` 供应商 + 最长匹配模式。因此精确别名优先于模型通配。全部未命中时扣费使用 `default:zero`。

`price_snapshot.price_match` 记录命中级别（`exact`、`model_pattern`、`any_provider`、`any_provider_model_pattern`）。未配价调度拦截同样接受精确与通配规则。

**查询参数**

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `provider` | string | 可选供应商过滤。 |
| `model` | string | 可选模型过滤。 |
| `enabled` | boolean | 可选已启用过滤。 |

**模型价格字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 模型价格记录 ID。 |
| `provider` | string | 供应商名称。 |
| `model` | string | 模型名称。 |
| `service_tier` | string | 规范化后的服务层级，或兼容通配符 `*`。 |
| `min_input_tokens` | integer | 上下文分段的包含式下界。 |
| `input_price_per_million` | number | 每百万输入 Token 的价格。 |
| `output_price_per_million` | number | 每百万输出 Token 的价格。 |
| `cache_read_price_per_million` | number | 缓存读取 Token 价格。 |
| `cache_write_price_per_million` | number | 缓存写入 Token 价格。 |
| `request_price` | number | 每请求价格。 |
| `cache_write_30m_price_per_million` | number 或 null | 30 分钟缓存写入单价。`null` 回退到缓存写入单价（其为 0 时回退到输入单价）。 |
| `cache_write_1h_price_per_million` | number 或 null | 1 小时缓存写入单价。`null` 回退到 30 分钟缓存写入单价。 |
| `cache_write_12h_price_per_million` | number 或 null | 12 小时缓存写入单价。`null` 回退到 1 小时缓存写入单价。 |
| `reasoning_price_per_million` | number 或 null | 思考输出 Token 单价。`null` 按输出单价计费。 |
| `image_input_price_per_million` | number 或 null | 图片输入 Token 单价。`null` 回退到输入单价。 |
| `image_output_price_per_million` | number 或 null | 图片输出 Token 单价。`null` 回退到输出单价。 |
| `audio_input_price_per_million` | number 或 null | 音频输入 Token 单价。`null` 回退到输入单价。 |
| `audio_output_price_per_million` | number 或 null | 音频输出 Token 单价。`null` 回退到输出单价。 |
| `web_search_price_per_call` | number 或 null | 每次联网搜索的美元价格。`null` 表示不收费。 |
| `image_price_per_image` | number 或 null | 每张生成图片的美元价格。`null` 表示不收费。 |
| `reasoning_effort_multipliers` | object 或 null | 规范化后的推理强度到 Token 费用倍率的映射。用量的 `reasoning_effort` 不在映射中时不乘倍率。 |
| `source` | string | 价格来源。 |
| `enabled` | boolean | 规则是否启用。 |
| `note` | string | 操作备注。 |
| `created_at` | string | 创建时间。 |
| `updated_at` | string | 最近更新时间。 |
| `revision` | integer | 用于导入并发冲突检测的单调递增规则版本。 |

可选维度单价作用于从 v2 规范桶中拆出的子桶，因此总 Token 数不变。`cache_write_30m`/`cache_write_1h`/`cache_write_12h` 来自缓存写入桶，`image_input`/`audio_input` 来自未缓存输入，`reasoning` 来自输出，`image_output`/`audio_output` 来自非思考输出。

Home 从用量的 `tokens` 对象或顶层结构化字段读取可选计数 `cache_creation_30m_tokens`（别名 `cache_write_30m_tokens` 或 `cache_details.ephemeral_30m_input_tokens`）、`cache_creation_1h_tokens`（别名 `cache_write_1h_tokens` 或 `cache_details.ephemeral_1h_input_tokens`）、`cache_creation_12h_tokens`（别名 `cache_write_12h_tokens` 或 `cache_details.ephemeral_12h_input_tokens`）、`image_input_tokens`、`image_output_tokens`、`audio_input_tokens`、`audio_output_tokens`，并将每项截断到其父桶。

当未显式上报分档计数且 `cache_details.ttl` 为 `30m`、`1h` 或 `12h` 时，缓存写入会归入对应 TTL 档位。CPA 未上报某计数时该子桶为空，按父桶单价计费。显式 `0` 表示该子桶免费。`null` 不会导致少收。

按次附加费使用 `web_search_requests`（回退 `tool_usage_details.web_search_calls`）与 `image_count`（回退 `tool_usage_details.image_generation_calls`）计数，读取自用量的 `tokens` 对象或载荷顶层，在 `cost_breakdown` 中以 `count * 单价` 记为 `web_search_calls`、`images` 项，与 `request_price` 一样直接累加，不乘 `reasoning_effort_multipliers`。

未配置单价时不收费。

### 价格表达式

`pricing_expr`（string，可选）设置后会替代该规则的全部价格列，包括 `request_price` 和可选维度单价。空字符串表示清除。规则匹配（供应商、模型、服务层级、`min_input_tokens`）不变。`reasoning_effort_multipliers` 和用户 `billing_multiplier` 仍作用于计算结果。

表达式按每百万 Token 的美元价格计算。每个 Token 变量乘以 `$/1M` 系数，例如 `p * 3 + c * 15` 表示未缓存输入 $3/M、输出 $15/M。`usd(x)` 表示固定美元金额，例如 `req * usd(0.01)` 为每请求收费。

| 名称 | 含义 |
| --- | --- |
| `p` | 未缓存文本输入 Token。 |
| `c` | 非思考文本输出 Token。 |
| `r` | 思考输出 Token。 |
| `cr` | 缓存读取 Token。 |
| `cc`、`cc30m`、`cc1h`、`cc12h` | 5 分钟、30 分钟、1 小时、12 小时缓存写入 Token。 |
| `img`、`imgo`（`img_o`）、`ai`、`ao`、`vi`、`vo`、`fi` | 图片输入、图片输出、音频输入、音频输出、视频输入、视频输出、文件/文档输入 Token。 |
| `img_cr`、`acr`（`ai_cr`）、`ct`、`apred`、`rpred` | 图片缓存读取、音频缓存读取、文本缓存读取、采纳预测、拒绝预测 Token。 |
| `len`、`total` | 完整提示上下文（未缓存 + 缓存读 + 缓存写）及总 Token（输入 + 输出），用于条件判断。 |
| `req` | 成功请求为 `1`，失败请求为 `0`。 |
| `ws`、`wsq`、`wf`、`xs`、`ce`（`ci`）、`fs`、`ds`、`mcp`、`maps`、`src`、`st` | `tool_usage_details` 服务端工具计数，包括联网搜索调用/查询、网页抓取、X 搜索、代码执行、文件/集合搜索、文档搜索、MCP 调用、Google Maps 接地块数、引用源数、服务端工具总调用数。表达式未引用 `ws` 时，仍按规则 `web_search_price_per_call` 收费。 |
| `imgn`（`image_count`）、`pmedia`、`cmedia`、`paudio`、`asec`、`upcost` | 生成图片张数、提示/输出媒体数、提示音频数（`media_counts`）、音视频秒数（`media_counts.audio_seconds`）、上游上报美元成本（`cost_details`）。表达式未引用 `imgn`/`image_count` 时，仍按规则 `image_price_per_image` 收费。 |
| `tier`、`upstream_tier`、`speed`、`geo`、`cache_ttl`、`img_size`、`img_res`、`img_quality`、`img_ratio`、`img_tier`、`byok`、`response_model`、`effort`、`model`、`provider`、`endpoint` | 生效服务层级、上游返回服务层级、推理速度、推理地域、缓存 TTL/retention、图片尺寸/分辨率/质量/宽高比/归一化尺寸档位（`1k`/`2k`/`4k`）、BYOK 标记、上游实际响应模型、推理强度、实际模型、供应商、接口字符串。字符串 `==`/`!=` 不区分大小写。 |
| `hour(tz)`、`minute(tz)`、`weekday(tz)`、`month(tz)`、`day(tz)` | 用量时间在 IANA 时区字面量下的值（默认 `UTC`）。`weekday` 中周日为 `0`。 |
| `tier(name, expr)`、`fixed(x)`、`usd(x)`、`u(path)`、`s(path)`（`param(path)`）、`min(...)`、`max(...)`、`abs(x)`、`ceil(x)`、`floor(x)`、`round(x)`、`contains(s, sub)`（`has(s, sub)`） | 辅助函数。`tier(name, expr)` 会在 `cost_breakdown` 中记录 `matched_tier`。`fixed(x)` 按 `req * usd(x)` 计费。`u(path)` 与 `s(path)` 动态读取用量 JSON 数值与字符串字段。兼容可选 `v1:` 前缀。 |

支持 `+ - * /`、比较运算、`&& || !` 以及 `cond ? a : b`。例如 `len > 200000 ? p * 6 + c * 22.5 + cr * 0.6 : p * 3 + c * 15 + cr * 0.3`。按峰谷时段计费时可使用 `(hour('Asia/Shanghai') >= 9 && hour('Asia/Shanghai') < 18 ? 1 : 0.5) * (p * 2 + c * 8)`。

文本缓存 `ct` 从缓存读取桶拆出，并限制在扣除图片/音频缓存读取后的剩余 Token 数内，避免重复计费。表达式未引用的 Token 桶会在求值前并入父桶，以免漏计。具体规则为 `ct` 并入 `cr`，`cc12h` 并入 `cc1h`（或 `cc`），`cc1h` 并入 `cc`，`cc`、`cr`、`img`、`ai` 并入 `p`，`imgo`、`ao`、`r` 并入 `c`。

如需某桶免费，需显式引用，例如 `cr * 0`。保存时会校验语法、变量与函数名、时区字面量，并用样例数据求值，结果必须为有限非负数，否则返回 `400 invalid_body`。扣费时若求值失败（如除零），Home 改用规则价格列计费并标记 `cost_diagnostic: pricing_expr_error`，错误写入 `cost_breakdown.expression_error`。

成功的扣费会记录 `price_snapshot.pricing_expr`、`cost_breakdown.pricing_expr`、并桶后的 Token 数（`expr:<name>` 项）以及结果（`expression` 项）。用户价格阶梯在使用表达式的档位上返回 `pricing_expr`。

### POST `/billing/model-prices`

创建模型价格规则。省略的价格字段默认为 `0`，`enabled` 默认为 `true`。

**请求体字段**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `provider` | string | 是 | 供应商名称。 |
| `model` | string | 是 | 模型名称。 |
| `service_tier` | string | 否 | 精确层级或 `*`，默认 `*`。`auto`、`default` 和 `standard` 都归一为本地 `standard` 层级。 |
| `min_input_tokens` | integer | 否 | 非负、包含式上下文分段下界，默认 `0`。 |
| `input_price_per_million` | number | 否 | 非负的输入 Token 单价。 |
| `output_price_per_million` | number | 否 | 非负的输出 Token 单价。 |
| `cache_read_price_per_million` | number | 否 | 非负缓存读取 Token 价格。 |
| `cache_write_price_per_million` | number | 否 | 非负缓存写入 Token 价格。 |
| `request_price` | number | 否 | 非负每请求价格。 |
| `cache_write_30m_price_per_million` | number 或 null | 否 | 可选非负 30 分钟缓存写入单价。`PATCH` 时 `null` 表示清除。 |
| `cache_write_1h_price_per_million` | number 或 null | 否 | 可选非负 1 小时缓存写入单价。`PATCH` 时 `null` 表示清除。 |
| `cache_write_12h_price_per_million` | number 或 null | 否 | 可选非负 12 小时缓存写入单价。`PATCH` 时 `null` 表示清除。 |
| `reasoning_price_per_million` | number 或 null | 否 | 可选非负思考输出单价。`PATCH` 时 `null` 表示清除。 |
| `image_input_price_per_million` | number 或 null | 否 | 可选非负图片输入单价。`PATCH` 时 `null` 表示清除。 |
| `image_output_price_per_million` | number 或 null | 否 | 可选非负图片输出单价。`PATCH` 时 `null` 表示清除。 |
| `audio_input_price_per_million` | number 或 null | 否 | 可选非负音频输入单价。`PATCH` 时 `null` 表示清除。 |
| `audio_output_price_per_million` | number 或 null | 否 | 可选非负音频输出单价。`PATCH` 时 `null` 表示清除。 |
| `web_search_price_per_call` | number 或 null | 否 | 可选非负每次联网搜索美元价格。`PATCH` 时 `null` 表示清除。 |
| `image_price_per_image` | number 或 null | 否 | 可选非负每张图片美元价格。`PATCH` 时 `null` 表示清除。 |
| `reasoning_effort_multipliers` | object | 否 | 可选的推理强度（不区分大小写，如 `xhigh`）到非负 Token 费用倍率的映射，不作用于每请求价格。`PATCH` 时 `{}` 表示清除。 |
| `pricing_expr` | string | 否 | 可选价格表达式，替代价格列，详见“价格表达式”。`PATCH` 时 `""` 表示清除。 |
| `source` | string | 否 | 价格来源，例如 `manual`。 |
| `enabled` | boolean | 否 | 规则是否启用。默认 `true`。 |
| `note` | string | 否 | 操作备注。 |

**响应**

```json
{ "status": "ok", "model_price": { "id": "price_xxx", "provider": "openai", "model": "gpt-4.1-mini" } }
```

### PATCH `/billing/model-prices/:id`

局部更新模型价格规则，并保留未指定字段。请求体接受与 `POST /billing/model-prices` 相同的字段。

**响应**

```json
{ "status": "ok", "model_price": { "id": "price_xxx", "enabled": false } }
```

### DELETE `/billing/model-prices/:id`

软删除模型价格规则。

无需请求体。

**响应**

```json
{ "status": "ok" }
```

### GET `/billing/settings`

`charge_private_credentials`（布尔值）统一控制专属 Key 和私有池 Key。新装或升级时缺少此字段均默认 `false`。

- `false` 时，正常启用的用户在余额为零或公共消费限额用尽后仍可使用自己的凭证。按模型原价统计，忽略用户折扣，不扣余额，不启动 `first_use` 窗口，也不占用 5 小时、1 天、7 天和 30 天的消费限额。未定价模型允许调用，按零金额记录。
- `true` 时，余额检查、周期限额、未定价模型策略和用户计费倍率与公共 Key 相同。切回独立统计后，已有扣费继续占用原来的消费窗口。

延迟上报的用量按照 CPA 上报的请求时间匹配当时的开关状态。请保持节点时钟同步。两种模式均保留凭证归属、访问权限和代理健康检查。

返回数据库中保存的计费设置。`model_source` 决定匹配价格规则时的模型顺序。默认 `request` 优先使用请求侧模型，未命中时再尝试 `response_model`。`response` 将顺序反过来。

`service_tier_source` 默认为 `request`，也可设为 `response`。两种模式的取值顺序见[服务层级与价格快照](#服务层级与价格快照)。

`report_timezone` 必须是受支持的 IANA 时区，默认为 `UTC`。管理端报表请求省略 `timezone` 时使用该值。修改时区仅影响后续报表的日期边界和分组，历史扣费、价格快照和余额保持不变。

`allow_unpriced_models` 默认为 `true`，从未执行该限制的旧版本升级后也保持允许。通过 PATCH 设为 `false` 后，采用标准计费的用户 API Key 调度时会跳过未定价的路由（包括 ACP 插件）。每条候选路由须有匹配其供应商和上游模型或请求别名的启用价格规则，不区分服务层级或上下文分段。

查价时统一去除模型 ID 和别名的思考后缀。未定价路由不参与冷却时间和重试时机的计算。持久化计费配置损坏时返回错误，不回退到默认值。若所有候选均未定价，调度返回 `model_not_found`（`model <id> has no configured price`）。

价格全为 0 的规则也算已配置，因此显式免费的模型仍可调用。未绑定用户的 API Key 不受此限制。设为 `true` 时可调用未定价模型，扣费按 $0 记录并标记 `cost_diagnostic: unpriced_model`。字段含义见[扣费明细](#get-billingcharges)。

```json
{ "model_source": "request", "service_tier_source": "request", "report_timezone": "UTC", "allow_unpriced_models": true, "charge_private_credentials": false, "public_model_pricing": false }
```

### PATCH `/billing/settings`

局部更新计费设置。所有字段都可省略。传入 `charge_private_credentials: false` 恢复独立统计。并发修改可能返回 `409 billing_settings_conflict`，请重新读取设置后再试。`service_tier_source` 无效或时区不受支持时返回 `400 invalid_body`。

```json
{ "charge_private_credentials": true }
```

OpenAI 规定未传 `service_tier` 时为 `auto`。`auto` 是 Home 的内部表示，不能作为字面量直接发给 Codex 后端。参见 [OpenAI 定价页](https://developers.openai.com/api/docs/pricing) 和 [Responses Create 参考](https://developers.openai.com/api/reference/resources/responses/methods/create)。

#### 服务层级与价格快照

Home 保存客户端请求的 `service_tier`、CPA 应用配置后发往上游的 `effective_service_tier` 和上游返回的 `response_service_tier`（如有）。切换计费来源无需重新采集用量。

| `service_tier_source` | 取值顺序 |
| --- | --- |
| `request`（默认） | 优先使用 CPA 上报的 `effective_service_tier`。缺失时使用客户端的 `service_tier`。 |
| `response` | 优先使用 `response_service_tier`。缺失时按 `request` 的顺序取值，并在价格快照中记录 `response_tier_fallback`。 |

快照用 `outbound_service_tier` 保存 CPA 实际发出的服务层级。若 CPA 将请求升级为 `priority`，在 `request` 模式下就按 `priority` 计费。降级时按降级后的层级计费。

`auto`、`default` 和 `standard` 都映射到本地 Standard 规则。使用 `flex` 或 `priority` 时请配置相应规则。

扣费 `price_snapshot` 审计数据包含 `requested_service_tier`、可选的 `response_service_tier`、`service_tier_source`、`effective_service_tier`、`response_tier_fallback`、`matched_service_tier`、`min_input_tokens`、`context_input_tokens` 和 `price_model_source`（`model` 或 `alias`，未命中规则时省略）。

上下文分段使用 `context_input_tokens`，即包含缓存读取和缓存写入的完整提示上下文，因此缓存命中率高的 Anthropic 用量与等长未缓存请求会命中同一分段。在 OpenAI Responses 协议中，`input_tokens` 已包含缓存读取和缓存写入 Token。

Home 会先从普通输入中扣除缓存读取 Token，再应用缓存读取价格。当 `cache_write_price_per_million` 大于零时，也会先从普通输入中扣除缓存写入 Token，再应用独立的缓存写入价格。价格为零或未提供时，这些缓存写入 Token 仍按普通输入计费。

在 Anthropic Messages 协议中，`input_tokens`、`cache_read_input_tokens` 和 `cache_creation_input_tokens` 是相互独立的分项，因此 Home 会分别计费，不会从输入中扣除任何缓存分项。

缓存字段兼容回填只更新用量计数。已有不可变 `billing_charge` 快照和余额不会自动重算，历史修正需要显式、可审计的余额调整。

### POST `/billing/model-prices/import/preview`

OpenRouter 时段定价表达式的每个分支均保留图片/音频、思考及缓存写入 TTL Token 单价。可选 Token 单价未设置时使用父桶单价，显式为零时保持免费。即使其他分支配置了同一细分维度，也不会漏计。

创建服务端的不可变模型价格导入预览，支持 `source` 为 `"models.dev"`、`"openrouter"`、`"litellm"` 或 `"auto"`。服务端拉取并固定来源快照，也可以直接解析请求中的 `catalog_json`。客户端可提供 `targets` 或设置 `auto_discover: true`。

自动发现会合并已有用量与价格规则、Copilot 和 Devin 静态目录、按凭证解析出的计价 ID（含 Devin 插件路由和旧版注册路由），以及已发布的 ACP 路由。ACP 计价目标使用插件 ID 作为供应商，模型名使用完整注册 ID，首次调用前即可导入。客户端还可指定匹配策略、别名、行倍率及来源匹配覆盖。

客户端可控的输入无效时返回 `422 invalid_import_preview`，目录拉取失败时返回 `502 models_dev_fetch_failed`，内部预览持久化失败时返回 `500 billing_import_preview_failed`。成功响应包含 `preview_id`、`preview_revision`、来源信息、`generated_at`、`expires_at`、明确的 `atomic: true`、行和精确汇总。

可选的 `policy.include_cache_prices` 默认为 `true`。设为 `false` 时，预览保留 `official` 原价，最终缓存读写单价为零，应用时清除 30m、1h、12h 分时覆盖。与手动规则相同，缓存写入单价为零时按普通输入计费。全零规则仍遵循 `include_zero_cost`。含计价表达式的行需复核（`cache_exclusion_with_expression`），排除缓存价格时不可导入。内联目录格式不匹配返回 `422 invalid_import_catalog`。

自动发现合并各来源后最多接受 10,000 个不同的目标。超出上限时，Home 会在拉取定价目录前返回 `422 import_target_limit_exceeded`，不创建预览。此时可显式提供 `targets` 分批导入。

当前预览目标只描述通配符 base 规则（`service_tier: "*"`、`min_input_tokens: 0`）。其他目标范围会被拒绝，不会被静默改写。已匹配行会包含官方价格、倍率后的最终价格、精确的 `write_rule`、带 `revision` 的完整可选 `existing_rule` 快照，以及机器可读的原因。

models.dev 上下文分段会生成不同包含式下界的通配符行。`row_multipliers` 按返回的精确记录 Key 生效，包含上下文分段行。缓存读取和缓存写入价格从固定的目录快照导入。当费用对象包含输入价格但省略 `cache_read` 或 `cache_write` 时，Home 分别按 `input * 0.1` 或 `input * 1.25` 派生缺失价格。

显式值（包括零）保持不变。出现不支持的价格维度、格式错误或无效的价格/分段、重复分段，或层级缺少 base 已配置价格维度时，整个目标都不可应用。服务端不会导入可能低估计费的子集。

`policy.overwrite_mode` 可为 `missing`、`sync` 或 `all`。`missing` 只创建缺失规则，`sync` 可更新已有 `source=sync` 规则，`all` 还可覆盖手动创建的规则和默认规则。`overwrite` 行在应用时必须确认。

### POST `/billing/model-prices/import/apply`

在一个数据库事务中应用预览的选中行。请求体包含 `preview_id`、`preview_revision`、非空且唯一的 `selected_keys`、`confirm_overwrite` 和 `idempotency_key`。相同 Key 也可放在 `Idempotency-Key` 请求头中，两者同时存在时必须一致。

预览过期返回 `410`，预览版本不符返回 `412`，已有规则已变化（包括同一身份被并发创建）返回 `409`。无效选择、未确认覆盖或用不同请求复用幂等 Key 返回 `422`。相同 Key 的等价重放返回原始不可变操作，且不会再次写入。成功时同步返回 `200`，包含 `operation_id`、`preview_id`、`status: "applied"`、`atomic: true`、`applied_at`、汇总和每个选中行的结果。

每个成功行都包含非空 `resource_id`。过期预览最多保留 24 小时用于诊断，完成的操作最多保留 30 天。后续创建预览时会清理它们。

### GET `/billing/model-prices/import/operations/:id`

返回已经保存且不可更改的导入结果。操作 ID 不存在时返回 `404`。导入同步执行，完成后的状态为 `applied`，不会返回 `pending` 或 `running`。

### GET `/billing/settings/diagnostics`

根据已存用量返回服务层级的统计信息，包括 `supported`、`window_start`、`window_end`、`eligible_requests`、`response_tier_requests`、`fallback_requests` 和可选的 `last_response_tier_at`。符合条件的请求指近期带请求服务层级的记录。回退请求指其中没有响应服务层级的记录。该接口只报告实际观测到的载荷数据，不推断响应服务层级的覆盖率。

[返回接口索引](#接口索引)

## 用量与健康状态

### 用量统计与查询约定

这些接口读取持久化 `usage`、`billing_charge`、`api_key`、`user` 和 `auth` 数据。响应不会返回客户端 API Key原文、供应商 API Key、OAuth 令牌、Cookie、Authorization 请求头、完整载荷或完整失败请求体。允许返回 `api_key_masked`、脱敏 `body_preview` 和载荷汇总。

只有 `capabilities.usage_token_breakdown_v2=true` 时，客户端才能消费规范化 Token 统计。客户端必须读取该显式能力，不能通过探测用量路由推断支持，也不能使用旧 Token 字段自行拼装明细。能力为 `false` 时，服务端可能已经为新归一化记录返回 `token_breakdown`，但所选范围仍可能包含等待回填的历史记录。

旧的 `input_tokens`、`output_tokens`、`reasoning_tokens`、`cached_tokens`、`cache_read_tokens`、`cache_creation_tokens` 和 `total_tokens` 继续用于诊断与向后兼容。

这些字段并非互斥，不能直接堆叠求和。

`input_tokens` 与 `output_tokens` 在以下接口使用相同的统计口径，包括 `/usage/overview`（`totals`、`trend[]`、`model_efficiency[]` 与 `top`）、`/usage/records`、`/usage/records/:id`、`/usage/export`、`/usage/aggregates`、`/usage/realtime`（`current_usage[]`）、`/usage/session-tree`，以及 `/request-events` 的列表、详情和导出。

该口径与 `/billing/charges`、`/billing/overview` 一致。用量记录为 Token 统计 v2 且质量为 `complete` 时，`input_tokens` 包含未缓存输入、缓存读取和缓存写入，`output_tokens` 包含普通输出与推理 Token。

等待回填以及 `unclassified`、`inconsistent` 记录保留原始计数。聚合结果按该逐条口径求和。`reasoning_tokens`、`cached_tokens`、`cache_read_tokens`、`cache_creation_tokens`、`total_tokens` 和 `token_breakdown` 不变。

请求事件和用量记录（含导出）的 `performance.tps` 为显示的 `output_tokens` 除以请求总耗时（秒），不扣除 TTFT。耗时或显示输出量非正时，TPS 返回 `null`。该转换只在读取时进行，不改写已存储的用量记录。

能力启用后，`totals`、每个 `trend[]` 桶、每条用量记录和每个聚合项都包含以下结构。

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

所有数值都必须非负，各桶互斥。必须同时满足 `input.total_tokens = uncached_tokens + cache_read_tokens + cache_write_tokens`、`output.total_tokens = non_reasoning_tokens + reasoning_tokens`、`total_tokens = input.total_tokens + output.total_tokens + unclassified_tokens`。

`quality` 取值为 `complete`、`unclassified` 或 `inconsistent`。上游总量互相矛盾时，Home 将权威总量写入 `unclassified_tokens`，质量标记为 `inconsistent`。已知协议族的旧记录会在写入时或可恢复的后台回填中归一化。

无法确认供应商语义的记录保持 `unclassified`。回填使用持久化高水位游标和 PostgreSQL 咨询锁，在混合版本运行期间会重新检查后写入的 pre-v2 记录，不修改历史扣费记录，且只有不存在 pre-v2 记录后才启用该功能。

汇总范围参数适用于 `/usage/overview`、`/usage/aggregates`、`/usage/realtime`、`/usage/health/providers`、`/usage/health/credentials`，也作为 `/usage/records` 和 `/usage/export` 的基础范围。

所有用量范围统一采用半开区间 `[from,to)`，包含 `from`，不包含 `to`。仅日期形式的 `to` 会归一化为下一个本地午夜，因此即使跨越 DST，也会完整包含所选日历日。`/usage/overview` 和 `/usage/aggregates` 在缺少 `from` 或 `to` 时会自动补齐最近 24 小时窗口。

`/usage/records` 和 `/usage/export` 不自动补齐时间范围。

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `from` | string | `/usage/overview` 和 `/usage/aggregates` 默认为 `to - 24h`。其他接口无 | 起始时间，支持 `YYYY-MM-DD`、RFC3339 或 Unix 秒。只有日期时按 `timezone` 解释为当天 00:00:00。 |
| `to` | string | `/usage/overview` 和 `/usage/aggregates` 默认为当前时间。其他接口无 | 不包含的结束时间，支持 `YYYY-MM-DD`、RFC3339 或 Unix 秒。只有日期时使用下一个本地午夜作为排他边界，从而按 `timezone` 完整包含当天。 |
| `timezone` | string | `UTC` | 用于日期型 `from`/`to` 和 `day`/`week` 趋势桶的统计时区。 |
| `provider` | string | 无 | 供应商精确筛选。 |
| `model` | string | 无 | 模型模糊筛选。 |
| `credential_type` | string | 无 | 执行凭证类型，可选值为 `provider_api_key`、`oauth`、`file_auth`、`vertex`、`unknown`。 |
| `home_ip` | string | 无 | Home 节点 IP。 |
| `endpoint` | string | 无 | 接口模糊筛选。 |

金额字段使用当前 Home 计费系统中的积分单位。启用计费且用量可归因到 `billing_charge` 时，`amount` 或 `total_amount` 返回数值，`currency` 返回 `credits`，`billing_basis` 返回 `billing_charge`。无法可靠归因时金额返回 `null`，不会伪造估算金额。

`UsageRecordSummary` 关键字段。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `account_id` | string/null | 上游 API Key 配置的逻辑账号标识。 |
| `upstream_origin` | string/null | CPA 观测到的上游源地址，不含用户信息。 |
| `upstream_endpoint` | string/null | 上游请求方法和路径（WebSocket 仅路径），不含查询字符串。 |
| `upstream_transport` | string/null | `http`, `websocket`, `websocket_relay`. |
| `upstream_request_id` | string/null | 载荷中可解析到的上游请求 ID。 |
| `session_id` | string/null | 该轮对话关联的会话标识。 |
| `parent_session_id` | string/null | 派生自父级 Agent/任务时的父会话标识。 |
| `root_session_id` | string/null | 顶层根会话标识，用于跨 Agent/多轮对话全流程贯通。 |
| `event_type` | string/null | 事件类型，来自载荷字段或由接口派生。 |
| `upstream_status_code` | integer/null | 从结构化用量列或载荷字段解析出的上游状态码。 |
| `source` | string/null | CPA 上报的来源。来源为空时返回 `null`，与本次请求的 `api_key` 相同时按 `client.api_key_masked` 的格式脱敏。 |
| `service_tier` | string/null | 用量载荷的服务层级。 |
| `reasoning_effort` | string/null | 用量记录中的推理强度。 |
| `token_breakdown` | object | Token 统计 v2 的互斥输入、输出和未分类 Token 桶。仅在 `capabilities.usage_token_breakdown_v2=true` 时消费。 |
| `client.client_ip` | string/null | 载荷中可关联的调用方 IP。不会被当作 CPA 节点 IP。 |
| `client.user_agent` | string/null | 载荷中上报的调用方 User-Agent。 |
| `credential.api_key_preview` | string/null | 仅供应商 API Key 可用时返回脱敏预览。不会返回原始 Key。 |
| `billing.balance_before` / `billing.balance_after` | number/null | 关联 `billing_charge` 时的扣款前后余额。 |
| `runtime.home_ip` / `runtime.home_port` | string/integer/null | 写入用量的 Home 节点标识。 |
| `runtime.cpa_node_id` / `runtime.cpa_ip` / `runtime.cpa_port` / `runtime.cpa_label` | mixed | CPA 归属信息。CPA 载荷未上报时，Home 会从可信 RESP/mTLS 运行时身份补齐 CPA 节点 ID/IP。 |
| `runtime.request_log_available` | boolean | 请求日志是否已存在于本地，或可通过已配置的集群转发下载。远端可用表示路由可达，不保证远端文件一定存在。 |
| `runtime.log_home_ip_required` | boolean | 下载请求日志时是否必须带上 Home IP。 |

### GET `/usage/overview`

返回指定时间范围内的用量总览，包括短期实时快照、用量总计、趋势、默认分组排行和分时段活动统计。

**其他查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `interval` | string | `auto` | `minute`、`hour`、`day`、`week` 或 `auto`。`day` 和 `week` 会按 `timezone` 切桶，响应时间仍为 UTC RFC3339。响应最多包含 10,000 个趋势桶。`auto` 会在需要时自动提升粒度，指定的时间粒度超出限制时返回 `400 invalid_interval_range`。 |

**响应顶层字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `range` | object | 应用后的时间范围、时区和时间粒度。 |
| `live` | object | 最近短窗口 RPM、TPM、错误率和延迟。 |
| `totals` | object | 请求数、成功/失败数、Token、`token_breakdown`、金额、延迟和活跃主体数量。 |
| `trend` | array | 与已应用半开区间相交的连续 `interval` 趋势桶，包含请求数为零的时间桶。每个桶都包含 `token_breakdown`，首尾桶可能是不完整桶。 |
| `cost_breakdown` | array | 当前不伪造不可拆分的费用明细，无法可靠拆分时为空数组。 |
| `model_efficiency` | array | 按总 Token 排序的模型效率列表。 |
| `top` | object | `users`、`client_keys`、`credentials`、`providers`、`models`、`endpoints` 和 `errors`。 |
| `activity` | array | 与连续趋势桶一一对齐的健康活动序列。请求数为零时 `status` 为 `empty`。错误率低于 5% 为 `healthy`。5%（含）至 50%（不含）为 `degraded`。达到 50% 为 `unavailable`。 |

### GET `/usage/records`

返回请求明细表，服务端分页、筛选和排序。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `limit` | integer | `50` | 最大 `200`。 |
| `offset` | integer | `0` | 分页偏移量。 |
| `sort` | string | `timestamp_desc` | 支持 `timestamp_desc`、`timestamp_asc`、`tokens_desc`、`tokens_asc`、`cost_desc`、`cost_asc`、`latency_desc`、`latency_asc`、`failed_first`。 |
| `search` | string | 无 | 请求 ID、供应商、模型、接口、Home IP、CPA 节点 ID、IP 或标签、用户名、脱敏后的 Key、凭证标签的宽松搜索。 |
| `status` | string | 无 | `success` 或 `failed`。 |
| `status_code` | integer | 无 | HTTP/失败状态码。2xx/3xx 会匹配成功请求，其他值匹配 `fail_status_code`。 |
| `request_id` | string | 无 | 输入 8 位时按请求 ID 字面后缀筛选，其他长度精确匹配。返回所有匹配记录并保留完整 `request_id`。`%` 和 `_` 不作为通配符。 |
| `session_id` / `parent_session_id` / `root_session_id` | string | 无 | 会话层级筛选（支持原始会话名与确定性规范化 UUIDv8 双向容错匹配）。 |
| `event_type` | string | 无 | 事件类型筛选，常见值为 `completion`、`response`、`message`、`embedding`、`stream`。 |
| `cpa_node` | string | 无 | 按结构化 CPA 节点 ID、CPA IP、CPA 标签、CPA 端口做模糊筛选。 |
| `user` / `user_id` | string / integer | 无 | 用户名或用户 ID。 |
| `client_key` / `client_key_id` | string / integer | 无 | 客户端 API Key的脱敏值、标签或 ID 筛选。 |
| `credential_id` / `auth_index` | string | 无 | 执行凭证筛选。 |
| `executor_type` | string | 无 | 按执行器类型精确筛选。 |
| `min_latency_ms` / `max_latency_ms` | integer | 无 | 延迟范围。 |
| `min_amount` / `max_amount` | number | 无 | 计费金额范围。 |

响应包含 `items`、`total`、`limit`、`offset`、`sort` 和 `sortable_fields`。`items[]` 为脱敏后的请求摘要，包含旧版 `tokens`、规范化 `token_breakdown`、`performance`、`client`、`credential`、`billing`、`runtime` 和可选 `error`。

### GET `/usage/records/:id`

返回单条用量详情。`id` 为用量 ID。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `include_payload` | boolean | `false` | 返回脱敏载荷汇总。 |
| `include_logs` | boolean | `false` | 找到本地请求日志时返回最多 20 行脱敏日志片段。远端节点或文件不存在时返回空数组。 |

响应包含 `record`、`payload_summary`、`log_excerpt` 和 `related`。`payload_summary` 只包含 `method`、`stream`、`message_count`、`tool_count`，不会返回原始载荷。`related.request_log` 包含 `request_id`、`home_ip`、`home_port`、`available` 和 `download_url`，本地文件与远端转发的可用性语义与请求事件接口一致。

### GET `/usage/session-tree`

根据会话 ID、根会话 ID 或请求 ID 获取会话树及各分支的时间线。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `session_id` / `root_session_id` / `request_id` / `id` | string | 无 | 待检索的会话或请求标识（支持原始名称、带前缀标识或规范化 UUIDv8）。传入子任务、具体请求 ID 或 `id` 别名时会自动解析顶层根会话并返回全量层级树。 |

响应包含 `root_session_id`、`total_sessions`、`total_requests`、`total_tokens` 和 `tree[]`。每个树节点包含该分支的累计 Token 统计（`input_tokens` 与 `output_tokens` 使用用量显示口径）、起止时间、报错次数、可选子代理节点元数据（`node_kind`、`is_fork`、`is_compaction`）、子分支列表（`children[]`）与请求轮次时间线（`timeline[]`）。

### GET `/usage/aggregates`

返回服务端全量排序后的聚合排行。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `group_by` | string | 必填 | `user`、`client_key`、`credential`、`provider`、`model`、`endpoint`、`home_ip`、`executor_type`、`status_code`。 |
| `metric` | string | `request_count` | `request_count`、`total_tokens`、`total_amount`、`failed_count`、`avg_latency_ms`、`p95_latency_ms`。 |
| `direction` | string | `desc` | `desc` 或 `asc`。 |
| `limit` | integer | `20` | 最大 `100`。 |
| `offset` | integer | `0` | 分页偏移量。 |

响应包含 `group_by`、`metric`、`direction`、`items`、`total`、`limit`、`offset` 和 `sortable_metrics`。每个 `items[]` 除旧 Token 字段外还包含规范化 `token_breakdown`。

### GET `/usage/export`

按当前记录筛选条件导出脱敏后的请求记录。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `format` | string | `csv` | `csv` 或 `jsonl`。 |
| 记录筛选条件 | mixed | 无 | 与 `GET /usage/records` 相同。未显式传 `limit` 时默认最多导出 `10000` 条。显式 `limit` 也最多 `10000` 条。 |

响应以附件形式返回。CSV 使用 `text/csv; charset=utf-8`，JSONL 使用 `application/x-ndjson`。

导出字段是展平后的脱敏摘要，除 records 响应中的核心字段外，还包含 `error_status_code`、`error_message`、`error_body_preview`、`request_log_available` 和 `log_home_ip_required`。

Token 统计 v2 使用 `token_breakdown_schema_version`、`token_breakdown_quality`、`token_breakdown_total_tokens`、四个 `token_breakdown_input_*` 字段、三个 `token_breakdown_output_*` 字段和 `token_breakdown_unclassified_tokens` 展平导出。

### GET `/usage/realtime`

返回短窗口实时快照，适合管理面板短轮询。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `window_seconds` | integer | `900` | 统计窗口。 |
| `bucket_seconds` | integer | `60` | 速率统计的时间粒度。 |
| `group_by` | string | `model` | `model`、`provider`、`client_key`、`credential`。 |

除上述参数外支持汇总范围参数。响应包含 `velocity`、`latency_distribution` 和按 `group_by` 聚合的 `current_usage`。

### GET `/usage/health/providers`

返回供应商维度最近窗口健康状态。支持 `window_seconds` 和汇总范围参数。

`items[]` 包含 `id`、`label`、`status`、`provider`、`recent_success_count`、`recent_failed_count`、`recent_error_rate`、`last_error_at`、`last_error_status`、`last_error_message`、`next_retry_at`、`avg_latency_ms` 和 `p95_latency_ms`。

`next_retry_at` 来自执行凭证的重试和冷却元数据，无法归因时为 `null`。`status` 为 `healthy`、`degraded`、`unavailable` 或 `unknown`。

### GET `/usage/health/credentials`

返回执行凭证维度最近窗口健康状态。参数与供应商健康状态接口相同，响应 `subject` 为 `credential`，`items[].credential_type` 来自用量和凭证元数据。凭证元数据标记为 `disabled` 或 `unavailable` 时，`status` 优先返回该状态。

### GET `/observability/usage/api-keys`

返回内存中的 API Key 用量，按供应商和 `<base_url>|<api_key>` 分组。即使文件凭证和插件凭证声明了 API Key，也不会在这里返回。

无需参数。

**响应示例**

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

### GET `/observability/usage/queue`

按入队顺序取出用量记录。读取后，这些记录会从队列中移除。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `count` | 正整数 | `1` | 要弹出的记录数量。 |

**响应示例**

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

[返回接口索引](#接口索引)

## 请求事件与日志

### GET `/request-events`

从数据库中查询已保存的用量记录，返回请求事件列表。此接口只读，不会读取或移除 `/observability/usage/queue` 中的记录。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `from` / `to` / `timezone` | string | 无 / `UTC` | 与 `/usage/records` 相同。 |
| `limit` / `offset` | integer | `50` / `0` | 服务端分页，`limit` 最大 `200`。 |
| `sort` | string | `timestamp_desc` | 支持 `timestamp_desc`、`timestamp_asc`、`latency_desc`、`latency_asc`、`tokens_desc`、`tokens_asc`、`cost_desc`、`cost_asc`、`failed_first`。 |
| `search` | string | 无 | 请求 ID、供应商、模型、接口、Home IP、用户名、脱敏后的 Key、凭证标签的宽松搜索。 |
| `request_id` | string | 无 | 输入 8 位时按请求 ID 字面后缀筛选，其他长度精确匹配。即使末 8 位相同，也会保留各请求的独立记录和完整 ID。 |
| `session_id` / `parent_session_id` / `root_session_id` | string | 无 | 会话层级筛选（支持原始会话名与确定性规范化 UUIDv8 双向容错匹配）。 |
| `event_type` | string | 无 | 事件类型筛选。当前由载荷中的 `event_type`/`type` 或接口派生，常见值为 `completion`、`response`、`message`、`embedding`、`stream`。 |
| `status` / `status_code` | string / integer | 无 | `success`、`failed` 或状态码筛选。 |
| `provider` / `model` | string | 无 | 供应商精确筛选，模型模糊筛选。 |
| `home_ip` | string | 无 | Home 节点筛选。 |
| `cpa_node` | string | 无 | 按结构化 CPA 节点 ID、CPA IP、CPA 标签、CPA 端口做模糊筛选。CPA 载荷未上报时，Home 会尽量从可信 RESP/mTLS 运行时身份补齐。 |
| `credential_id` / `auth_index` | string | 无 | 执行凭证筛选。 |
| `user` | string | 无 | 用户名或用户 ID 搜索。 |
| `client_key` | string | 无 | 客户端 API Key的脱敏值、标签或 ID 搜索。 |
| `min_latency_ms` / `max_latency_ms` | integer | 无 | 延迟范围。 |

响应包含 `items`、`total`、`limit`、`offset` 和 `sort`。下表列出 `items[]` 中每个请求事件的主要字段。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 稳定事件 ID，格式为 `evt_<usage_id>`。 |
| `session_id` / `parent_session_id` / `root_session_id` | string/null | 会话层级标识字段，用于追踪多轮对话与子 Agent 链路。 |
| `event_type` | string | 事件类型，优先来自载荷，缺失时由接口派生。 |
| `status` / `failed` / `status_code` / `upstream_status_code` | mixed | 请求成功/失败和 HTTP 状态。成功请求默认 `status_code=200`。 |
| `provider` / `model` / `original_model` / `model_alias` / `endpoint` | mixed | 模型和路由信息。 |
| `runtime.home_ip` / `runtime.home_port` / `runtime.home_id` | mixed | 写入用量的 Home 节点。有端口时 `home_id` 为 `home_ip:home_port`。 |
| `runtime.cpa_node_id` / `runtime.cpa_ip` / `runtime.cpa_port` / `runtime.cpa_label` | mixed | CPA 归属信息。CPA 载荷未上报时，Home 会从可信 RESP/mTLS 运行时身份补齐 CPA 节点 ID/IP。 |
| `source` | string/null | CPA 上报的来源，与 `/usage/records` 相同。 |
| `credential` | object | 执行凭证类型、ID、凭证索引、供应商、标签、来源和脱敏 `api_key_preview`。 |
| `client` | object | 用户、客户端 Key ID 和标签、脱敏 `client_key_masked` 和客户端 IP。 |
| `error` | object | 脱敏错误状态、上游状态、原因、消息和请求体预览。 |
| `tokens` / `performance` / `billing` | object | Token、延迟、首个 Token 耗时（TTFT）、每秒 Token 数（TPS）和计费关联信息。`tokens.input_tokens` 与 `tokens.output_tokens` 使用[用量统计与查询约定](#用量统计与查询约定)中的显示口径。列表、详情和导出返回相同数值。 |
| `token_breakdown` | object | 规范化 v2 互斥的输入、输出和未分类 Token 分组，与 `/usage/records` 返回的对象相同。仅当 `capabilities.usage_token_breakdown_v2=true` 时消费。否则读取旧版 `tokens` 计数器。 |
| `related.request_log` | object | 请求日志关联信息。可用时包含 `home_ip` 和 `home_port`。本地根据实际文件判断可用性。远端 Home 已配置集群转发时，`available=true` 和 `download_url` 表示可尝试下载。 |

### GET `/request-events/filter-options`

返回请求事件筛选 UI 所需的紧凑选项列表。该接口接受与 `GET /request-events` 相同的筛选参数，忽略分页参数，并从筛选后的结果集中返回去重值。

**响应字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `event_types` | array | 去重后的事件类型。 |
| `providers` | array | 去重后的供应商。 |
| `models` | array | 去重后的模型。 |
| `home_ips` | array | 去重后的 Home IP。 |
| `cpa_nodes` | array | 去重后的 CPA 标签、节点 ID 或 IP。 |
| `status_codes` | array | 去重后的 HTTP/上游状态码，以字符串返回，便于前端下拉框使用。 |

### GET `/request-events/:id`

返回单条请求事件详情。`id` 接受 `evt_<usage_id>` 或原始用量 ID。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `include_payload` | boolean | `false` | 返回脱敏载荷汇总。不会返回原始载荷。 |
| `include_logs` | boolean | `false` | 找到本地请求日志时返回最多 20 行脱敏日志片段。 |
| `include_related` | boolean | `false` | 兼容参数。事件对象始终包含 `related`。 |

响应包含 `event`、`payload_summary` 和 `log_excerpt`。`event` 与列表项同形。`payload_summary.body_preview` 当前固定为 `null`，避免暴露请求体。日志片段只读取本地文件。远端日志应通过 `related.request_log.download_url` 下载。

### GET `/request-events/export`

按当前筛选条件导出请求事件。支持 `format=csv` 和 `format=jsonl`，响应以附件形式返回，文件名分别为 `request-events.csv` 或 `request-events.jsonl`。

该接口接受与 `GET /request-events` 相同的筛选和排序参数，但忽略分页参数，最多导出 `10000` 条。导出字段是列表事件对象的展平脱敏摘要，包含 Home/CPA、凭证、客户端、错误、Token、性能、计费和请求日志关联字段。

### GET `/request-logs`

返回请求日志索引。索引基于用量记录生成。本地记录在当前 Home 文件系统中检查，远端记录在集群转发已配置时标记为可路由。

**查询参数**

| 查询参数 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `request_id` | string | 无 | 输入 8 位时按请求 ID 字面后缀筛选，其他长度精确匹配。下载日志前应从候选记录中选择完整 `request_id`。 |
| `home_ip` | string | 无 | Home 节点筛选。 |
| `from` / `to` | string | 无 | 时间范围。 |
| `provider` / `model` | string | 无 | 按供应商或模型筛选。 |
| `status` / `status_code` | string / integer | 无 | 状态筛选。 |
| `limit` / `offset` | integer | `50` / `0` | 分页。 |
| `search` | string | 无 | 对请求 ID、模型、供应商和状态做数据库侧宽松搜索。纯数字时间戳或 `.log` 文件名搜索会在最多 `10000` 条基础记录内匹配本地文件名。 |

`items[]` 包含 `id`、`request_id`、`timestamp`、`home_ip`、`home_port`、`file_name`、`size_bytes`、`available`、`provider`、`model`、`status` 和 `download_url`。

本地文件会返回精确的可用性、文件名和大小。远端记录在集群转发已配置时返回 `available=true` 和非空 `download_url`。当前 Home 不读取远端文件系统，因此 `file_name` 和 `size_bytes` 可以为 `null`。实际下载使用 `GET /observability/logs/requests/:id`，有 `home_port` 时 URL 会同时携带 `home_ip` 和 `home_port`。

文件是否可用以下载结果为准。远端文件已删除时可返回 `404`，目标 Home 不可用时可返回 `502`。

### GET/PUT `/observability/transaction-details`

GET 查询集群逐笔事务日志开关。PUT `{"enabled":true,"duration":600}` 临时开启，时长为 1–86400 秒，默认 600 秒。PUT `{"enabled":false}` 关闭。其他节点在下一次集群事件轮询时同步，节点重启不会重置集群到期时间。

两个接口均返回 `{"enabled":true,"effective":false,"expires_at":"2026-12-19T04:00:00Z"}`。`enabled` 表示集群开关是否仍在有效期内，`effective` 表示响应节点是否实际输出明细，只有全局 Debug 开启时才会生效。接口不会修改 Debug。关闭或到期时 `expires_at` 为 null。汇总及告警策略不变。

### GET `/observability/logs`

返回数据库 `log` 表中的应用日志记录。

返回的 `request_id` 为存储 ID 的末 8 位，不足 8 位时保持原样，因此现有运行日志界面无需修改前端即可显示短 ID。数据库和用量接口仍保留完整请求 ID。不同日志记录可以有相同的显示 ID，列表行应使用各记录的 `id` 区分。

**查询参数**

| 查询参数 | 类型 | 说明 |
| --- | --- | --- |
| `home_ip` | string | 可选 Home 节点 IP 过滤条件。 |
| `client_ip` | string | 可选 CPA 客户端 IP 过滤条件。 |
| `request_id` | string | 对存储 ID 的可选筛选。输入 8 位时按字面后缀筛选，其他长度精确匹配。返回所有匹配日志，响应中使用短显示 ID。`%` 和 `_` 不作为通配符。 |
| `level` | string | 可选日志级别过滤条件。 |
| `search` | string | 可选日志内容过滤条件，对 `line` 内容做大小写不敏感的包含匹配。设置后响应中会回显 `search` 字段，便于客户端识别后端是否支持。 |
| `after` | integer 或 RFC3339 | 可选 timestamp 下界。 |
| `before` | integer 或 RFC3339 | 可选 timestamp 上界。 |
| `anchor_id` | 正整数 | 可选入库 ID 上界（包含，`id <= anchor_id`）。历史翻页时沿用服务端返回的值。该上界独立于日志时间顺序。 |
| `before_id` | 正整数 | 可选向前翻旧游标记录 ID（不包含，按 `(timestamp DESC, id DESC)` 顺序获取更早日志）。 |
| `after_id` | 正整数 | 可选向后追新游标记录 ID（不包含，按 `(timestamp DESC, id DESC)` 顺序获取更新日志）。 |
| `limit` | integer | 最大返回记录数。默认 `100`，最大 `1000`。 |
| `offset` | integer | 分页偏移量。默认 `0`。 |

游标分页仅适用于 v8 路由。不传 `anchor_id` 时，服务端读取日志表当前最大 ID，并通过 `anchor_id` 返回（整个日志表为空时省略）。该 ID 对应的记录可能不在当前过滤条件或当前页内，不能用返回的首条日志 ID 推算。历史翻页时将其与 `offset`，或 `before_id` 加 `offset=0` 一起传回，即可排除之后分配的新 ID，包括时间较早的迟到日志。

所有过滤条件和游标边界取交集，结果始终按 `(timestamp DESC, id DESC)` 排序。`before_id`、`after_id` 表示不含边界的时间排序位置，不是单纯比较入库 ID。`total` 是应用全部条件后、应用 `limit` 和 `offset` 前的记录数，因此带 `before_id` 的响应表示剩余旧日志数，不是原列表总数。

传入的 `before_id`、`after_id` 会在响应中回显。

单次请求的上界、总数、游标时间和记录使用同一数据库读取快照。ID 上界仅用于限定记录范围，不能跨请求保留同一数据库快照。删除日志、恢复数据库，以及 PostgreSQL 中已分配较小 ID 但稍后才提交的事务，仍可能改变范围内的数据。时间游标用于按时间顺序导航，单独使用 `after_id` 不保证获取时间更早的迟到日志。

游标 ID 必须处于数据库有符号 64 位 ID 范围内，同时不能超过服务端 `uint` 范围。非法值返回 HTTP `400`，错误码为 `invalid_anchor_id`、`invalid_before_id` 或 `invalid_after_id`。`before_id` 或 `after_id` 对应的记录不存在时，返回 HTTP `409` 和 `log_cursor_expired`。

客户端应刷新列表并重新开始分页，不应反复重试原游标。数据库读取失败返回 HTTP `500` 和 `log_load_failed`。即使对应记录被删除，`anchor_id` 仍可作为 ID 上界使用。

**响应示例**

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

无需参数。

**响应示例**

```json
{
  "success": true,
  "message": "Logs cleared successfully",
  "removed": 3
}
```

### GET `/observability/logs/errors`

关闭详细请求日志时，列出 `error-*.log` 文件。启用详细请求日志时，返回空列表。

无需参数。

**响应示例**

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

下载请求错误日志文件。

**路径参数**

| 路径 | 类型 | 说明 |
| --- | --- | --- |
| `name` | string | 文件名必须以 `error-` 开头并以 `.log` 结尾。不允许包含斜杠。 |

**响应**　文件附件。

### GET `/observability/logs/requests/:id`

从对应 Home 本机 `logs` 目录下载请求日志文件。`home_ip` 用来指明文件属于哪台 Home，可选 `home_port` 用于区分共享同一 IP 的多个 Home 节点。当目标不是当前 Home 时，当前 Home 会通过内部 mTLS-only cluster 接口转发到目标 Home。文件按请求 ID 匹配，文件系统仍是事实来源，所以文件已被删除时返回 `404`。

存储和用量关联仍使用完整请求 ID。下载时，完整 ID 和短显示 ID 统一以 `<id>.log` 作为文件名的字面后缀匹配。多个文件匹配时，Home 返回修改时间最新的文件。

**路径参数**

| 路径 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 存储的完整请求 ID 或 8 位显示 ID。不允许包含斜杠。 |

**查询参数**

| 查询参数 | 类型 | 说明 |
| --- | --- | --- |
| `home_ip` | string | 必填请求日志所属 Home 节点 IP。 |
| `home_port` | integer | 可选 Home 节点端口。多个 Home 可能共享同一 IP 时建议传入。 |

**响应**　文件附件。

[返回接口索引](#接口索引)

## 插件管理

### GET `/plugins`

列出 Home 进程可见的插件条目。响应包含 Home 配置中的插件条目，以及 Home 进程已经加载并完成运行时注册的插件。通过商店安装的插件只有在配置中显式允许 Home 加载时才会在 Home 注册，例如 `plugins.configs.<pluginID>.load-in-home: true`。

无需参数。

**响应示例**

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
| `plugins[].registered` | boolean | Home 进程是否已经加载该插件并收到运行时注册。 |
| `plugins[].effective_enabled` | boolean | 仅当全局插件开关和该插件均已启用，且已完成运行时注册时为 `true`。 |
| `plugins[].supports_oauth` | boolean | 运行时注册中是否包含认证供应商登录能力。 |
| `plugins[].oauth_provider` | string | OAuth UI 和 `GET /<provider>-auth-url` 使用的供应商标识。 |
| `plugins[].menus` | array | 预留给插件资源菜单。Home 当前不会暴露插件资源路由，因此这里返回空列表。 |
| `plugins[].metadata` | object | 运行时注册返回的插件元数据，包括展示字段和配置字段描述。 |

<a id="plugin-store"></a>

### 插件商店

插件商店接口用于列出注册表中的插件，并把选中的插件写入数据库驱动的 Home 配置。安装接口将固定版本的清单写入 `plugins.configs.<pluginID>.store`。GitHub Release 安装固定仓库、版本和发布标签。直接安装固定版本、来源注册表 URL 以及各平台的文件地址和 SHA-256。

如果旧版直接清单只保存了版本和来源地址，CPA 请求同步时，Home 会从该来源解析固定版本，并返回对应平台的文件。通过商店安装的供应商插件或认证插件若需在 Home 运行时执行，使用 `plugins.configs.<pluginID>.load-in-home: true`。

ACP 目录读取使用短生命周期的子进程。

已启用的 ACP 插件在安装版本存在目录时，会在可用模型列表中发布 `acp/<完整注册 ID>`。所有 CPA 使用 Home 解析出的同一份目录。同名凭证模型和显式别名优先。多个 ACP 插件注册相同 ID 时，选择 `priority` 最大的插件，同值按插件 ID 升序选择。收到请求的 CPA 使用本机账号状态执行选定插件，传入插件注册的完整模型 ID。

要为所有 ACP 插件和客户端 API Key 排除模型，可向 `PUT /config/oauth/excluded-models/acp` 提交 JSON 数组，例如 `["agy/*-preview", "acp/team/experimental"]`。Home 对插件注册 ID 和完整公开 ID 都做匹配，忽略大小写，支持通配符 `*`。

命中的插件路由从模型列表中移除，直接请求会返回 `model_not_found`。如果同名公开 ID 由凭证路由占用，该路由仍遵循自身的访问规则。提交 `[]` 或删除这个配置项即可清除 ACP 过滤。

Home 通过插件的静态模型接口，从商店固定版本的插件包读取模型定义和注册 ID。发布 ACP 模型要求商店条目带有 `ACP` 标签。插件需要在无登录账号时返回静态目录，并提供适用于 Home 平台的原生产物。通过 `PATCH /config/plugins/configs/<插件ID>` 修改插件配置。停用插件会撤回路由并保留固定版本的目录文件。升级或卸载插件后，Home 会在目录读取结束后清理本机平台已过期的目录文件。

Home 会为每个目录子进程设置 `CLIPROXY_PLUGIN_MODE=catalog`。支持此模式的插件在注册时向当前工作目录的 `catalog-v1.ready` 写入单个字符 `1`，末尾不加换行。第一个子进程读取插件在 `Metadata.ConfigFields` 中声明的字段名，第二个子进程收到这些字段对应的配置值，再读取静态模型。两个子进程各用一个新的工作目录，插件需要分别写入回执。没有回执的插件仅在配置中只有宿主字段时才能发布默认目录。Home 独立加载各插件，目录就绪后即可发布其中的模型。

### GET `/plugins/store`

列出内置官方注册表和 `plugins.store-sources` 配置的额外注册表。

无需参数。

**响应示例**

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
| `sources` | array | 本次查询使用的插件注册表来源。 |
| `source_errors` | array | 部分注册表查询失败时的来源级错误。 |
| `plugins[].install_type` | string | 注册表安装类型，目前为 `github-release` 或 `direct`。 |
| `plugins[].auth_required` | boolean | 注册表声明该插件来源可能需要认证。 |
| `plugins[].platforms` | array | 直接注册表条目声明的可用平台。GitHub Release 条目为空。 |
| `plugins[].installed` | boolean | 当前配置中是否存在该插件的商店清单。 |
| `plugins[].installed_version` | string | 当前配置清单固定的版本。 |
| `plugins[].enabled` | boolean | `plugins.configs.<id>.enabled` 值。 |
| `plugins[].effective_enabled` | boolean | 仅当全局插件开关和该插件均已启用时为 `true`。 |
| `plugins[].update_available` | boolean | 注册表版本高于当前清单版本时为 true。 |

**常见错误**

| `error` | `message` |
| --- | --- |
| `plugin_store_source_invalid` | `detail` |
| `plugin_store_registry_failed` | `detail` |

### POST `/plugins/store/:id/install`

从注册表条目安装插件配置清单。如果多个来源包含同一插件 ID，传入 `?source=<source_id>` 指定来源。`github-release` 条目默认安装 GitHub 最新发布版本。传入 `version` 可固定安装指定发布标签，例如 `1.0.3` 或 `v1.0.3`。`direct` 条目将所选版本的各平台文件写入 v2 清单。传入的 `version` 必须匹配注册表条目的顶层版本或 `versions[]` 中的某个版本。

请求体可省略。提供时使用 JSON 格式。

```json
{ "version": "1.0.3" }
```

**查询**

| 查询参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `source` | string | 否 | 插件 ID 在多个注册表中有歧义时指定来源 ID。 |
| `version` | string | 否 | 要安装的插件版本。支持带或不带前导 `v`。 |

**响应示例**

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

**常见错误**

| `error` | `message` |
| --- | --- |
| `plugin_not_found` | `plugin not found in registry` |
| `plugin_store_source_required` | `multiple plugin store sources contain this plugin id; specify source` |
| `plugin_release_failed` | `detail` |
| `plugin_release_invalid` | `detail` |
| `plugin_manifest_invalid` | `detail` |
| `invalid_config` | `detail` |

### POST `/plugins/store/:id/uninstall`

从整个 Home/CPA 集群卸载插件。接口会从共享 Home 配置中移除该插件的商店清单，并为所有 CPA 节点创建删除任务。活跃 Home 节点在应用配置变化时也会删除本机当前平台的插件文件。

无需请求体或查询参数。

**响应示例**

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

**常见错误**

| `error` | `message` |
| --- | --- |
| `invalid_plugin_id` | `invalid plugin id` |
| `plugin_task_create_failed` | `detail` |
| `invalid_config` | `detail` |

### DELETE `/plugins/:id`

这是 `POST /plugins/store/:id/uninstall` 的别名。Home 删除固定版本的插件配置，并在数据库中创建集群删除任务。响应沿用卸载接口的 `status:"uninstalled"`、任务和重启相关字段。

### 插件商店认证

Home 将插件商店凭证加密保存在共享数据库中。密钥为只写字段，响应中不包含明文凭证或密文。创建、实际更新或删除规则会记录集群事件，供后续下游同步使用。规则按数据库创建顺序匹配，第一条匹配规则生效。`match` 必须是绝对 HTTPS URL，不能包含用户信息、查询参数或片段。

请求体上限为 64 KiB，必须只包含一个 JSON 对象，并且不允许未知字段。超出上限返回 `413`，格式错误返回 `400`。

**接口**

- `GET /plugin-store-auth` 返回 `200` 和 `{ "items": [...] }`。
- `POST /plugin-store-auth` 创建规则并返回 `201`。
- `GET /plugin-store-auth/:id` 返回单条规则和 `200`。
- `PATCH /plugin-store-auth/:id` 部分更新并返回 `200`。省略或设为 `null` 的密钥字段保留原值。
- `DELETE /plugin-store-auth/:id` 返回 `200` 和 `{ "status": "ok" }`。

**请求示例**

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
| `apply_to` | 否 | 可包含 `registry`、`metadata`、`artifact`。空数组表示适用于全部请求类型。 |
| `auth_type` | 否 | `none`（默认）、`bearer`、`basic`、`header` 或 `github-token`。 |
| `token` | 按类型 | `bearer` 和 `github-token` 必填。 |
| `username`、`password` | 按类型 | `basic` 必须同时提供。 |
| `header_name`、`header_value` | 按类型 | `header` 必须同时提供，且名称和值必须是合法 HTTP 请求头数据。 |
| `enabled` | 否 | 默认为 `true`。 |

响应包含 `id`、`name`、`match`、`apply_to`、`auth_type`、可选的 `header_name`、`enabled`、`version` 和 `credentials_configured`。常见错误包括 `400 invalid_request`、`404 plugin_store_auth_*_failed`、更新冲突时的 `409 plugin_store_auth_*_failed`、`413 invalid_request` 和 `422 plugin_store_auth_invalid`。

[返回接口索引](#接口索引)

## API 调用代理

### POST `/requests/api-call`

选用 Antigravity Unified OAuth 凭证时，Home 仅为可信 Cloud Code `v1internal` 目标自动添加 `X-Aicode-Account-Track`。显式设置的值优先。重定向至非可信目标时移除自动添加的请求头。

通过 Home 服务器发送 HTTP 请求。调用此接口需要管理密钥。

**请求示例**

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
| `auth_index`, `authIndex`, `AuthIndex` | string | 否 | 来自 `GET /credentials` 或上游 API Key 接口的凭证索引，用于选择代理和替换 `$TOKEN$`。 |
| `method` | string | 是 | HTTP 方法。会转成大写。 |
| `url` | string | 是 | 带协议和主机的绝对 URL。 |
| `header` | 字符串映射 | 否 | 请求头。Home 将请求头值中的 `$TOKEN$` 替换为所选凭证的令牌。可设置 `Host` 覆盖目标主机名。 |
| `data` | string | 否 | 原始请求体字符串。Home 将 `$TOKEN$` 替换为所选凭证的令牌，并对 JSON 字符串值进行安全转义。 |

替换 `$TOKEN$` 的请求仅跟随同源重定向（相同协议、主机与有效端口）。不安全重定向返回 HTTP `502`，不会继续转发凭证。

当请求头或请求体中包含 `$TOKEN$` 时，`auth_index` 必须能匹配数据库或运行时中的凭证。找不到凭证时，Home 返回以下错误。

```json
{ "error": "auth not found" }
```

**代理优先级**

1. 所选凭证的代理。
2. 全局 `requests.proxy-url`。
3. 直接连接，忽略环境变量中的代理设置。

**响应示例**

```json
{
  "status_code": 200,
  "header": {
    "Content-Type": ["application/json"]
  },
  "body": "{\"ok\":true}"
}
```

## 配置字段参考

以下路径使用 v8 配置布局。`/config` 和 `/config.yaml` 支持普通设置及上游供应商凭证。OAuth 认证文件使用 `/credentials`，客户端 API Key使用 `/access/api-keys`。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `server.host` | string | 服务监听的主机地址或网络接口。 |
| `server.port` | integer | Home 下发的 CPA 服务监听端口。省略时默认为 `8317`。 |
| `server.allow-host` | 字符串数组 | RESP 客户端 IP 允许列表。空列表表示允许所有主机。 |
| `server.tls.enable` | boolean | 启用 HTTPS。 |
| `server.tls.cert` | string | TLS 证书路径。 |
| `server.tls.key` | string | TLS 私钥路径。 |
| `server.trusted-proxies` | 字符串数组 | 允许提供转发客户端地址的明确反向代理 IP/CIDR 列表。空列表表示全部不信任，信任所有来源的网段会被拒绝，修改后需重启。 |
| `management.allow-remote` | boolean | 为 `true` 时允许远程访问管理 API。 |
| `management.secret-key` | string | 管理密钥。本地配置模式下明文会在启动时哈希。 |
| `management.disable-control-panel` | boolean | 禁用以下内嵌控制面板路径，包括 `/`、`/index.html`、`/management.html`、`/user.html`、`/assets/*`。 |
| `management.disable-auto-update-panel` | boolean | 兼容旧配置的字段。内嵌控制面板资源不会在运行时更新。 |
| `management.panel-github-repository` | string | 兼容旧配置的内嵌控制面板源仓库字段。 |
| `user-email.enabled` | boolean | 邮件配置全部有效时启用已验证邮箱注册与密码找回。 |
| `user-email.public-user-url` | string | 邮箱验证和密码重置链接所用的用户面板公开地址，须为绝对 URL。生产环境要求 HTTPS。 |
| `user-email.from-address` | string | SMTP 信封与邮件头使用的发件地址，不含显示名称。 |
| `user-email.from-name` | string | 用户邮件的可选安全显示名称。 |
| `user-email.sender.type` | string | 邮件发送方式。当前仅支持 `smtp`。 |
| `user-email.sender.smtp.host` | string | SMTP 主机。非回环地址必须启用 STARTTLS。 |
| `user-email.sender.smtp.port` | integer | SMTP 端口。暂不支持使用隐式 TLS 的 `465` 端口。 |
| `user-email.sender.smtp.username` | string | 可选的 SMTP 用户名。 |
| `user-email.sender.smtp.password-env` | string | 保存 SMTP 密码的环境变量名。密钥不写入配置。 |
| `user-email.sender.smtp.starttls` | boolean | 要求使用 TLS 1.2 或更高版本的 STARTTLS。 |
| `user-email.verification-token-ttl` | string | 验证令牌的正数 Go 时长。 |
| `user-email.reset-token-ttl` | string | 密码重置令牌的正数 Go 时长。 |
| `oauth.auth-dir` | string | 凭证导入导出目录，不是 Home 运行时存储后端。 |
| `requests.proxy-url` | string | 全局出站代理 URL。 |
| `requests.tls-handshake-timeout-seconds` | integer | 以秒为单位限制 CPA 共享 uTLS 客户端的上游 TLS 握手。同时作用于 Claude Code Anthropic 传输和 Chrome ChatGPT/Codex 传输。计时从 TCP/代理连接建立返回后开始，不限制拨号或代理 CONNECT。默认 `0` 表示禁用。 |
| `multimedia.disable-image-generation` | boolean 或 `"chat"` / `"passthrough"` | `false` 启用图像生成。`true` 全局禁用。`"chat"` 在非图像接口禁用图像生成。`"passthrough"` 不注入也不移除这些接口的 `image_generation`，并保留专用图像接口。 |
| `routing.force-model-prefix` | boolean | 对带前缀的凭证要求显式模型前缀。 |
| `observability.logs.request-log` | boolean | 启用详细请求日志。 |
| `access.api-keys` | 字符串数组 | 仅包含普通 Key 的值。替换时移除遗漏的普通 Key，保留专属 Key 和私有池 Key。通过 `/access/api-keys` 管理归属和分组。 |
| `requests.passthrough-headers` | boolean | 将上游响应头透传给下游客户端。 |
| `requests.streaming.keepalive-seconds` | integer | SSE 心跳间隔秒数。`<=0` 禁用。 |
| `requests.streaming.bootstrap-retries` | integer | 流式请求收到首字节前的重试次数。`<=0` 禁用。 |
| `requests.streaming.send-keepalive-before-ft` | boolean | 当 `keepalive-seconds > 0` 时，是否在收到首个 Token 前发送 SSE 心跳。 |
| `requests.nonstream-keepalive-interval` | integer | 非流式响应发送保活空行的间隔秒数。 |
| `observability.logs.debug` | boolean | 启用调试日志及调试功能。 |
| `observability.pprof.enable` | boolean | 启用 pprof 服务。 |
| `observability.pprof.addr` | string | pprof 监听地址。 |
| `server.commercial-mode` | boolean | 在高并发下减少开销较大的中间件操作。 |
| `observability.logs.logging-to-file` | boolean | 将应用日志写入文件，关闭时输出到标准输出。 |
| `observability.logs.logs-max-total-size-mb` | integer | 每台 Home 和 CPA 节点各自的本地日志文件总大小上限（MB）。`0` 禁用清理。每台 Home 启动时及之后每分钟读取集群同步后的最新配置，检查自己的 `logs/` 目录，优先删除最旧的 `.log`/`.log.gz` 文件。不限制数据库记录或容器 stdout 日志。 |
| `observability.logs.error-logs-max-files` | integer | 请求错误日志文件保留数量。 |
| `plugins.enabled` | boolean | 在 Home 和下游 CPA 节点启用受信任的进程内插件。 |
| `plugins.dir` | string | 每个节点本地插件产物目录。 |
| `plugins.store-sources` | 字符串数组 | 额外插件商店注册表 URL。内置官方注册表始终包含。 |
| `plugins.configs` | object | 以插件 ID 为 Key 的单插件配置。插件商店安装会在插件条目下写入固定 `store` 清单。连接到 Home 的 CPA 节点根据该清单下载产物，Home 仅在显式设置 `load-in-home: true` 时下载并加载。 |
| `observability.usage.usage-statistics-enabled` | boolean | 启用内存中的用量聚合。Home 在 v8 写入及下游 CPA 配置中将其规范化为 `true`。 |
| `observability.usage.redis-usage-queue-retention-seconds` | integer | 用量队列保留窗口。默认 `60`，最大 `3600`。 |
| `routing.cooldown.disable-cooling` | boolean | 普通请求错误（包括 API Key 401 和 `model_not_supported`）及 429 配额错误不会触发 Home 冷却。凭证或供应商的显式设置优先于全局值。强制冷却规则仍然生效。禁用冷却不会绕过凭证刷新或重新启用已禁用的凭证。该值仅作用于 Home，会持久化并在重载时生效。发送给下游 CPA 的配置会独立强制为 `true`。 |
| `oauth.auth-auto-refresh-workers` | integer | 设置凭证自动刷新任务的并发数。 |
| `routing.retry.request-retry` | integer | 当首轮凭证遍历因 HTTP 403、408、429、500、502、503 或 504 耗尽候选凭证时，此字段指定 CPA 可额外重试的轮数。第 `0` 轮是首轮。第 `r` 个额外轮只允许有效 `request-retry` 至少为 `r` 的凭证。凭证或供应商的显式非负覆盖优先。未设置或负值继承全局值，显式 `0` 只允许第 `0` 轮。Home 返回的 `request_retry` 是当前候选集合的最大值，仅作为 CPA 请求级外层上限。每轮凭证资格由 Home 单独过滤。新版 CPA 发给 Home 的 RESP 请求在首轮显式携带 `retry_round: 0`，额外轮次依次递增，并排除当前轮已尝试凭证。未携带这些字段的旧载荷为兼容旧 CPA，仍使用次数上限。 |
| `routing.retry.max-retry-credentials` | integer | 完成轮次过滤后，每个凭证重试轮最多尝试的不同凭证数。`<=0` 表示该轮尝试所有可用凭证。因该上限跳过的凭证仍按其有效重试窗口老化，因此该设置不保证每个凭证实际获得配置的重试次数。 |
| `routing.retry.max-retry-interval` | integer | CPA 开始新一轮凭证重试前允许等待的最大剩余冷却秒数。只有至少一个合格凭证会在该阈值内恢复时才会等待。剩余冷却时间超过该阈值的凭证不会触发该轮重试。`<=0` 仅允许无需等待冷却即可立即开始的轮次。 |
| `quota-exceeded.switch-project` | boolean | Gemini 额度不足时切换项目。 |
| `quota-exceeded.switch-preview-model` | boolean | 额度不足时切换到预览模型。 |
| `oauth.providers.antigravity.antigravity-credits` | boolean | Claude 最后兜底使用 Antigravity 积分。 |
| `routing.strategy` | string | `round-robin`、`weighted-round-robin` 或 `fill-first`。 |
| `routing.session-affinity` | boolean | 数据库支持的会话粘性凭证路由，使用同一数据库的 Home 节点共享绑定。绑定保留至空闲过期，不因配置重载或进程重启丢失。凭证不可用时可重新选择。需升级所有 Home 节点才能保证集群一致性。 |
| `routing.session-affinity-ttl` | string | 会话与凭证绑定的空闲超时，成功派发后续期，默认 `1h`。 |
| `routing.session-affinity-subagents` | 可选 boolean | 控制 Home 中尚无有效绑定的子会话是否继承父凭证。普通子会话仅在同供应商、同模型内继承。Guardian 请求（`X-Openai-Subagent: guardian`，大小写不敏感）可跨模型继承父会话在合格真实供应商上最近的有效选择，已有子绑定优先。默认 `true`。关闭 `session-affinity` 时忽略。设为 `false` 后使用普通凭证选择，不清除已有子绑定，也不禁用 fork、compaction 和消息哈希回退。不保证选中的凭证一定与父会话不同。配置重载后生效，集群需升级全部 Home 节点。原始请求头不含 fork/compaction 标记时，CPA 必须通过 `node_kind` / `X-Node-Kind` 转发。 |
| `oauth.providers.antigravity.signature-cache-enabled` | 可空 boolean | 启用 Antigravity 推理签名的缓存校验。 |
| `oauth.providers.antigravity.signature-bypass-strict` | 可空 boolean | 控制 Antigravity 跳过签名校验时的严格程度。 |
| `oauth.providers.antigravity.sensitive-words` | 字符串数组 | 在系统指令中进行混淆的敏感词列表。 |
| `oauth.providers.antigravity.sensitive-words-replace` | 字符串映射 | 在系统指令中按目标字符串替换为字面量文本的映射（空字符串表示删除匹配短语）。 |
| `oauth.providers.antigravity.sensitive-patterns-replace` | `{pattern, replacement}` 数组 | 在系统指令中按顺序执行的 Go RE2 正则替换规则（`replacement` 为空字符串表示删除匹配内容）。 |
| `api-keys.gemini` | 分组数组 | 上游 Gemini 分组，每组包含 `keys`。见上游 API Key 配置章节。 |
| `api-keys.interactions` | 分组数组 | 上游 Gemini Interactions 分组，每组包含 `keys`。见上游 API Key 配置章节。 |
| `api-keys.codex` | 分组数组 | 上游 Codex 分组，每组包含 `keys`。见上游 API Key 配置章节。 |
| `api-keys.codex[].models[].support-configuration-update` | boolean | 仅为该配置模型启用 Responses `configuration_update`。默认值为 `false`。 |
| `api-keys.xai` | 分组数组 | 上游 xAI 分组，每组包含 `keys`。见上游 API Key 配置章节。 |
| `api-keys.meta` | 分组数组 | 上游 Meta 分组，每组包含 `keys`。见上游 API Key 配置章节。 |
| `oauth.providers.codex.header-defaults.user-agent` | string | 默认 Codex User-Agent。 |
| `oauth.providers.codex.header-defaults.beta-features` | string | 默认 Codex WebSocket 测试功能请求头。 |
| `api-keys.claude` | 分组数组 | 上游 Claude 分组，每组包含 `keys`。见上游 API Key 配置章节。 |
| `upstream.claude.header-defaults.user-agent` | string | 默认 Claude User-Agent。 |
| `upstream.claude.header-defaults.package-version` | string | 默认 Claude 软件包版本。 |
| `upstream.claude.header-defaults.runtime-version` | string | 默认 Claude 运行时版本。 |
| `upstream.claude.header-defaults.os` | string | 默认 Claude 操作系统指纹。 |
| `upstream.claude.header-defaults.arch` | string | 默认 Claude 架构指纹。 |
| `upstream.claude.header-defaults.timeout` | string | 默认 Claude 超时请求头。 |
| `upstream.claude.header-defaults.stabilize-device-profile` | 可空 boolean | 使用固定的 Claude 设备配置基线。 |
| `api-keys.openai-compatibility` | 分组数组 | 上游 OpenAI 兼容分组，每组包含 `keys`。见上游 API Key 配置章节。 |
| `api-keys.vertex` | 分组数组 | 上游 Vertex 分组，每组包含 `keys`。见上游 API Key 配置章节。 |
| `oauth.excluded-models` | object string to 字符串数组 | 按供应商配置 OAuth 或文件凭证的模型排除规则。`acp` 项同时过滤所有本地 ACP 插件路由。 |
| `oauth.model-alias` | object string to 数组，元素为 `OAuthModelAlias` | 每个渠道的 OAuth 模型别名。 |
| `oauth.model-alias.*[].force-mapping` | boolean | 为 `true` 时，响应中的模型字段使用映射后的上游模型名称。 |
| `requests.payload.default` | 数组，元素为 `PayloadRule` | 设置缺失的 JSON 载荷参数。 |
| `requests.payload.default-raw` | 数组，元素为 `PayloadRule` | 设置缺失的原始 JSON 载荷参数。 |
| `requests.payload.override` | 数组，元素为 `PayloadRule` | 覆盖 JSON 载荷参数。 |
| `requests.payload.override-raw` | 数组，元素为 `PayloadRule` | 覆盖原始 JSON 载荷参数。 |
| `requests.payload.replace` | 数组，元素为 `PayloadReplaceRule` | 由 CPA 按顺序对选中的消息文本或已有字符串字段执行字面量或 Go RE2 正则替换。 |
| `requests.payload.filter` | 数组，元素为 `PayloadFilterRule` | 移除 JSON 载荷中的指定路径。 |

Guardian 选择历史存入数据库，跨 Home 节点、配置重载和重启共享。只有在开启 `session-affinity-subagents` 时成功派发／并发准入才更新选择顺序。完成／用量回报及父绑定查询不更新顺序。关闭后仍保留普通粘性绑定，但不再维护 Guardian 历史，并将本次使用的绑定从该历史中移除。

重新开启后从后续成功选择继续记录，不回补关闭期间的选择。继承的凭证仍必须属于当前请求的合格候选集合。Guardian 可复用仍合格的低优先级凭证。冷启动选择仍遵循普通优先级规则。fork／compaction 不走 Guardian 跨模型继承。数据库版本 19 通过正常启动迁移新增 Guardian 字段及查询索引，并继续支持 v18 可移植快照。

会过期的选择元数据及内部会话计数器记录存于现有 `session_affinity` 表内，不新增独立表（均不纳入可移植快照）。升级前的绑定在下一次成功派发时补充选择元数据。需升级全部 Home 节点后再依赖跨节点 Guardian 继承。

### v8 补充字段

下列字段补充前表。`oauth.providers` 下的设置作用于 OAuth 凭证。API Key 选项见上游分组结构。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `config-version` | integer | 规范布局版本 `8`。 |
| `management.base-url` | string | 可选公共管理基础 URL。 |
| `server.discovery.enabled` | boolean | 启用 CPA mDNS 广播，默认 `false`。 |
| `server.discovery.service-name` | string | 可选 DNS-SD 实例名称。 |
| `server.discovery.service-type` | string | DNS-SD 服务类型，默认 `_ai-gateway._tcp`。 |
| `server.discovery.subtypes` | 字符串数组 | 广播的 API 协议子类型。 |
| `server.discovery.interfaces.include` / `exclude` | 字符串数组 | 网络接口筛选。 |
| `server.discovery.auth-required` | 可选 boolean | 广播的客户端认证要求，默认 `true`。 |
| `server.discovery.advertise-management` | boolean | 是否广播管理接口，默认 `false`。 |
| `credentials.concurrency` | object | Home 并发限制生命周期和释放调优。修订号只读，见配置章节。 |
| `credentials.in-flight` | object | 观测快照、过期、大小及暂存限制。 |
| `routing.cooldown.save-cooldown-status` | boolean | CPA 兼容设置。Home 运行时冷却状态由数据库持久化。 |
| `routing.cooldown.status-code` | integer | CPA 返回冷却错误时使用的 HTTP 状态码（400–599，默认 429）。 |
| `routing.cooldown.transient-error-cooldown-seconds` | integer | 随配置携带的 CPA 临时错误冷却设置。 |
| `oauth.providers.aistudio.ws-auth` | boolean | 仅兼容保留并规范化为 `false`，不下发给 CPA。Home 模式不提供 `/v1/ws`。 |
| `oauth.request-scoped-errors` | 供应商到规则数组的对象 | OAuth 请求级错误覆盖规则。 |
| `upstream.codex.disable-codex-cloaking` | boolean | 不再强制注入 Codex OAuth 和 API Key 请求的官方身份请求头。 |
| `upstream.codex.stream-bootstrap-buffering` | boolean | 缓冲生成前帧，允许在提交流前切换凭证，默认 `false`。 |
| `upstream.codex.stream-bootstrap-timeout` | 时长 string | 可选启动缓冲时间上限。`0` 仅使用帧数/字节数上限。 |
| `client.codex.optimize-multi-agent-v2` | boolean | 优化官方 Codex 多代理请求。 |
| `upstream.codex.orphan-delegation-compatibility` | boolean | 兼容孤立委派输出。 |
| `upstream.codex.model-level-cooling` | boolean | 将 Codex 额度冷却限定到模型。 |
| `upstream.codex.response-steering` | boolean | 启用全双工 Codex WebSocket 响应引导（steering）。 |
| `oauth.providers.codex.live-media-relay.enabled` | boolean | 启用 Codex Live WebRTC 中继。 |
| `oauth.providers.codex.live-media-relay.max-sessions` | integer | 中继会话上限。 |
| `oauth.providers.codex.live-media-relay.disable-private-remote-ips` | boolean | 启用时拒绝私网远端媒体地址。 |
| `oauth.providers.codex.live-media-relay.public-ip` | string | 中继公布的地址。 |
| `oauth.providers.codex.live-media-relay.udp-port-min` / `udp-port-max` | integer | 中继 UDP 端口范围。 |
| `oauth.providers.codex.live-media-relay.ice-servers` | object array | 每项包含 `urls` 和可选 `username` / `credential`。JSON 读取隐藏后两者。 |
| `oauth.providers.devin.model-level-cooling` | boolean | 仅冷却报告日／周配额耗尽的模型。热开启时解除现有账号配额对其他模型的限制，但不清除这些模型自身的冷却。 |
| `upstream.claude.model-level-cooling` | boolean | 将 Claude 额度冷却限定到模型。 |
| `upstream.claude.tool-search` | boolean | 在 Claude Responses 路由上启用 Codex 客户端 `tool_search`（支持时使用 Anthropic 原生工具搜索）。默认 `false` 保持引入 tool_search 之前的行为。 |
| `upstream.claude.disable-claude-cloak-mode` | boolean | 禁用 Claude OAuth 和显式启用 CLI 指纹的 API Key 请求的伪装功能。 |
| `upstream.claude.disable-cloaking-model-list` | boolean | 禁用 Anthropic 模型列表响应中的模型 ID 伪装。 |
| `upstream.claude.header-defaults.timezone` | string | Claude 请求头指纹的 timezone 默认值。 |
| `oauth.providers.antigravity.connection-pool.enabled` | 可选 boolean | 启用上游连接池，默认 `false`。 |
| `oauth.providers.antigravity.connection-pool.idle-conn-timeout` | 时长 string | 空闲超时，默认 `30s`，最大 `210s`。 |
| `oauth.providers.antigravity.connection-pool.max-idle-conns-per-host` | 可选 integer | 每凭证每主机的空闲连接数，默认 `2`。 |
| `upstream.xai.inject-x-search` | boolean | 请求未提供时注入原生 `x_search`。 |
| `oauth.providers.devin.sensitive-words` | 字符串数组 | 系统提示词中匹配后整行剔除的敏感词列表。 |
| `oauth.providers.devin.sensitive-words-replace` | 字符串映射 | 系统提示词中按目标字符串替换为字面量文本的映射（空字符串表示删除匹配短语）。 |
| `oauth.providers.devin.sensitive-patterns-replace` | `{pattern, replacement}` 数组 | 在系统提示词中按顺序执行的 Go RE2 正则替换规则（`replacement` 为空字符串表示删除匹配内容）。 |
| `oauth.model-alias.*[].display-name` | string | 可选目录显示名覆盖。 |
| `multimedia.gpt-image-2-base-model` | string | GPT Image 2 请求使用的基础模型。 |
| `multimedia.video-result-auth-cache-ttl` | 时长 string | 视频结果与凭证关联缓存的有效期。 |
| `plugins.auth-revision` | integer | Home 管理的插件商店认证修订号，只读。 |

`multimedia.disable-image-generation` 接受 `false`、`true`、`"chat"` 或 `"passthrough"`。`"chat"` 在非图像路由上移除/禁用图像生成，同时保留专用图像路由。`"passthrough"` 在非图像路由上保留客户端传入的 `image_generation`，也不主动注入它。

v8 已移除 `codex.identity-confuse` / `oauth.providers.codex.identity-confuse` 和 `routing.claude-code-session-affinity`，v8 写入会拒绝这些字段。迁移时移除 identity-confuse，将旧 affinity 转为 `routing.session-affinity`。

新旧任一开关为 true 时保留开启状态。旧 `codex.live-media-relay.allow-private-remote-ips` 迁移为取反后的 `disable-private-remote-ips`，显式规范字段优先。

**载荷嵌套结构**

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

可使用 `PUT /config/requests/payload/replace` 提交规则数组，或使用 `PATCH /config/requests/payload` 提交 `{"replace": [...]}` 并保留其他规则段。Home 只校验、保存和下发规则，不执行替换。使用正则、`system`/`developer` 角色或路径目标前，请先将下游 CPA 节点升级到 v8.0.77 或更新版本。

- **角色目标**　 `target.role` 支持 `user`、`system`、`developer`。填写该角色从 1 开始的 `positions`，或使用 `all: true`，两者互斥。角色以最终上游请求为准，顶层系统指令算一条消息。如果翻译时将 developer 内容合并进系统，请选 `system`。角色目标逐个处理消息文本块，不修改图片、工具结果或思考内容。
- **路径目标**　 `target.paths` 是相对于供应商请求体根节点的非空 gjson 风格路径列表，不能与 `role`、`positions` 或 `all` 一起使用。只替换已存在的字符串，不区分角色。跳过缺失或非字符串的值，不递归遍历对象或数组。同一规则中解析到的每条路径最多处理一次。
- **替换项**　 可使用区分大小写的字面量映射（例如 `{"old label":"new label"}`，源字符串不能为空），或 Go RE2 正则（例如 `{"pattern":"(item)-([0-9]+)","replacement":"${1}_${2}"}`）。替换值为空字符串时删除匹配内容。无效正则只跳过该项并由 CPA 记录警告，不影响其他替换项。结构非法的规则在写入数据库前被拒绝。

规则及其替换项均按列表顺序执行，位于覆盖设置之后、筛选条件之前。模型匹配条件与其他载荷规则一致。

`PUT /config/requests/payload/replace` 请求体示例中的 Codex 规则选中每个函数工具的 `description`，以及 `metadata.description` 字段。它依次执行字面量替换和删除，将 `User-42` 改为 `account-42`，并删除 `<debug>...</debug>` 块（包括跨行的块）。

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

`PayloadModelRule` 字段。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `name` | string | 目标模型名称或通配模式。 |
| `protocol` | string | 当前协议转换器使用的协议或供应商格式，例如 `openai`、`responses`、`gemini`、`claude`、`codex` 或 `antigravity`。 |
| `from-protocol` | string | 来源协议匹配条件，用于请求从其他协议转换而来的场景。 |
| `headers` | 字符串映射 | 请求头匹配条件。配置的每个请求头都必须存在，且值需要匹配对应通配模式。 |
| `match` | 对象数组 | 请求体中 JSON 路径和值必须匹配的条件。路径使用与载荷参数相同的 gjson/sjson 风格路径语法。 |
| `not-match` | 对象数组 | 请求体中 JSON 路径和值必须不匹配的条件。 |
| `exist` | 字符串数组 | 指定载荷 JSON path 必须存在且不是 `null`。 |
| `not-exist` | 字符串数组 | 指定载荷 JSON path 必须不存在或为 `null`。 |

## 从已移除的 v0 API 迁移

下表将已移除的 `/v0/management` 相对路径映射到受支持的 `/v8/management` 相对路径。v0 列仅用于迁移参考，并非可用接口。除前文特别说明的变化外，已有业务响应结构保持不变。`/nodes`、`/topology`、`/users`、`/capabilities`、`/credentials/*` 并发操作、`/quota/*`、`/usage/*`、`/request-events`、`/request-logs`、`/billing/*`、`/proxy/*`、模型/渠道分组、`/models`、`/plugin-store-auth` 等 Home 资源在 v8 下保持原名。

`/user` 和插件资源 URL 不改名。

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

请将 OAuth 回调 URL 更新为 `/v8/management/oauth/callback`。v8 回调支持 GET 和 POST，通过待完成的状态校验，不要求管理密钥。旧回调 URL 不再接受请求。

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

`plugins`、`user-email`、`routing` 下的规范 session-affinity 设置，以及 `quota-exceeded.switch-project` / `switch-preview-model` 保留原名。`quota-exceeded.antigravity-credits` 移入 Antigravity OAuth 供应商子树。

上游数组变为 `api-keys.<provider>` 分组列表，兼容供应商的 `api-key-entries` 改为 `keys`。客户端 Key 字符串列表从旧 `api-keys` 数组移到 `access.api-keys`，替换它仍会协调运行时 Key 表。

完整 Key 记录使用 `/access/api-keys` 资源接口。

启动/导入解析接受旧布局和混合布局。同一字段同时出现新旧值时，显式 v8 字段优先，包括 `false`、`0` 和空集合。旧版 v8 供应商和客户端路径和请求体作为别名接受，写入使用规范布局，未知字段仍拒绝。执行子树 PATCH/PUT 或完整替换时，保留只读修订号和凭证 ID。

### 请求体迁移

请使用 v8 配置树路由，不再使用已移除的扁平叶节点/provider 接口。供应商凭证使用 `api-keys.<provider>` 分组和 `keys`。V8 `PUT /config`、`PUT /config.yaml` 替换完整配置，包括省略的凭证家族。局部更新请使用子树写入。V8 配置树 PATCH 将 `null` 保留为值，删除子树请使用 DELETE。按前文约定保留只读修订号和凭证 ID。

[返回接口索引](#接口索引)
