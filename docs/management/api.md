# CLIProxyAPIHome Cluster Management API

This document describes the current DB-backed Management API exposed by CLIProxyAPIHome. Home startup initializes a runtime database and registers the database-backed management route set used by the Home runtime.

Base URL:

```text
http://<host>:<port>/v8/management
```

Optional management panel:

```text
GET /
GET /index.html
GET /management.html
GET /user.html
GET /assets/*
```

The panel assets are embedded into the binary at build time.

Home examples usually use port `8327`. An explicit `-addr` takes precedence; otherwise Home uses `node.port` from `cluster.yaml`. The runtime config `server.port` is distributed to CPA nodes and does not configure the Home listener.

## API Versions

This reference uses the v8 Management API. `/v0/management` has been removed; retired endpoints return `404` without redirects. Migrate clients to `/v8/management` using the route and configuration mappings below: configuration bodies and several resource paths changed, so changing the prefix alone is insufficient.

| Interface | Base path | Contract |
| --- | --- | --- |
| Management API | `/v8/management` | Configuration tree plus Home management resources. |
| Retired Management API | `/v0/management` | Removed; use the v8 routes and request bodies. |
| User API | `/user` | Unchanged base path and user-token authentication; see [User API](../user/api.md). |
| Plugin assets | `/v0/resource/plugins/...` | Asset URLs returned by Home keep their existing path. |

The v8 configuration format declares `config-version: 8`. This is independent of Home's release tag and does not version the User API or the RESP protocol. The field reference below uses v8 YAML/JSON key paths; replace dots with slashes to address a config subtree through HTTP.

## Runtime Model

Home management state is stored in the database-backed cluster repository. When `cluster.yaml` is present, the repository uses the configured backend, such as PostgreSQL or SQLite. When no cluster config is present, Home still opens a local SQLite runtime database and uses the same DB-backed management handlers.

The route list below is the database-backed route set registered by `cmd/home` through `WithDatabaseManagement`.

## Authentication

Management routes under `/v8/management/*` require a management key. The exception is `GET/POST /v8/management/oauth/callback`: it validates a pending OAuth `state` without the management-key middleware. Availability checks still apply, so a disabled Management API also disables the v8 callback.

Supported request headers:

| Header | Value |
| --- | --- |
| `Authorization` | `Bearer <MANAGEMENT_KEY>` or raw `<MANAGEMENT_KEY>` |
| `X-Management-Key` | `<MANAGEMENT_KEY>` |

Access rules:

| Rule | Behavior |
| --- | --- |
| Local requests | Still require a valid management key. |
| Remote requests | Require remote management to be enabled, such as `management.allow-remote: true`, or an internal override. |
| API disabled | If neither `management.secret-key` nor `MANAGEMENT_PASSWORD` is set, Management API routes normally return `404`. |
| Failed-auth ban | The same client IP is banned for 30 minutes after 5 consecutive failed attempts. During the ban, a correct key still fails. |

Common auth errors:

```json
{ "error": "missing management key" }
{ "error": "invalid management key" }
{ "error": "remote management disabled" }
{ "error": "remote management key not set" }
{ "error": "IP banned due to too many failed attempts. Try again in 29m59s" }
```

Home also adds these response headers on management routes:

| Header | Description |
| --- | --- |
| `x-cpa-home-version` | Home build version. |
| `x-cpa-home-commit` | Home build commit. |
| `x-cpa-home-build-date` | Home build date. |
| `X-CPA-SUPPORT-PLUGIN` | `1` when the current binary was built with CGO enabled; `0` otherwise. Same semantics as CPA management API. |

## Response Conventions

Most successful write operations return:

```json
{ "status": "ok" }
```

v8 config writes return:

```json
{ "status": "ok", "config-version": 8 }
```

DB-backed handlers usually return both a machine-readable `error` code and a human-readable `message`:

```json
{ "error": "invalid body", "message": "username is required" }
```

Other common error shapes:

```json
{ "error": "invalid body" }
{ "error": "invalid_config", "message": "validation detail" }
```

## Registered Routes

The following v8 routes are derived from `internal/managementhttp/routes_v8.go` and the OAuth callback registration in `server.go`. All paths in this reference are relative to `/v8/management` unless explicitly qualified. `*path` is a slash-separated configuration key path. OAuth callbacks are the authentication exception described above.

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
| `GET` | `/credentials/model-states` |
| `GET` | `/credentials/:credential_id/model-states` |
| `GET` | `/credentials/models` |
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

## Configuration Endpoints

### GET `/config`

Returns the normalized v8 view of persisted Home configuration and DB-backed upstream API-key credentials, with `config-version: 8`. This is a persisted configuration view, not a dump of every effective runtime default. Optional absent fields can be omitted. Reads set `Cache-Control: no-store`.

V8 configuration GETs (including subtrees and YAML) read committed data without initializing or taking row locks on lifecycle configuration. Initialization and lifecycle validation happen at startup; a missing lifecycle row returns `500 config_load_failed` rather than creating defaults during a read.

Example response excerpt:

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

The v8 tree can include `server`, `management`, and upstream key material. Only the `username` and `credential` fields inside `oauth.providers.codex.live-media-relay.ice-servers[]` are explicitly redacted from JSON reads, including subtree reads. This endpoint is not a general secret-redaction API. The YAML endpoint includes those TURN secrets.

### GET/PUT/PATCH/DELETE `/config/*path`

`*path` consists of mapping keys separated by `/`, for example `/config/routing/retry/request-retry`. It does not address array indexes: `/config/api-keys/codex/0` cannot edit one group. Read and replace the complete provider list instead.

| Method | Body | Behavior |
| --- | --- | --- |
| `GET` | None | Returns the selected value directly: object, array, number, boolean, string, or `null`. Missing paths return `404 {"error":"not_found"}`. |
| `PUT` | Raw JSON value | Replaces the selected subtree or leaf; omitted children are removed. Missing mapping ancestors can be created. |
| `PATCH` | Raw JSON value | Recursively merges objects; arrays and scalars replace the previous value. Omitted siblings are preserved. `null` is retained and does not delete the field. |
| `DELETE` | None | Removes the selected field and prunes empty ancestors. Missing paths return `404`. Deleting the complete config is not supported. |

Send the value itself, without v0 wrappers such as `{"value":...}`, `{"items":...}`, or a repeated root name. `null` supports inheritance only on fields that allow it; the resulting whole document must still pass schema validation. Use `DELETE` for removal.

Examples (management authentication is required on each request):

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

Successful config writes return:

```json
{ "status": "ok", "config-version": 8 }
```

### PUT/PATCH `/config`

The body must be a JSON object using the v8 layout. `PATCH` updates only submitted fields. `PUT` replaces the full configuration, including the represented upstream credential families: a previously present family omitted from a full replacement is cleared. Prefer a subtree write for a limited change. For full replacement, first read the current document and preserve Home-owned revision fields.

Each mutation reads the authoritative DB view and applies the edit in one transaction. Configuration, lifecycle settings, and changed provider credentials are reconciled atomically, then Home reloads configuration and, when needed, credentials. Unchanged credentials keep their IDs, runtime cooldown state, and refresh diagnostics. Home may normalize group names and split native-provider groups during readback; group position/name is not a credential identity. Preserve each key's returned `id` when editing.

`access.api-keys` projects ordinary client keys only. Replacing `/config/access/api-keys` creates or restores the supplied ordinary keys, keeps existing ownership and policy metadata, and soft-deletes omitted ordinary keys. Removing or omitting this setting in a full replacement clears only ordinary keys. Dedicated and private pool keys remain in the database. Use `/access/api-keys` for all three types, IDs, ownership and groups. Users manage their ordinary keys at `/user/api-keys`. Upstream provider groups are under `/config/api-keys`.

### GET/PUT `/config.yaml`

`GET` returns the same persisted v8 tree as YAML with content type `application/yaml; charset=utf-8` and `Cache-Control: no-store`. It reconstructs configuration from the database; original comments, formatting, and grouping are not preserved.

`PUT` accepts a complete v8 YAML mapping and uses the same full-replacement, validation, credential reconciliation, and read-only-field rules as `PUT /config`. `PATCH /config.yaml` is not registered. Historical v8 provider/client fields are accepted as aliases and writes use the latest layout; other legacy fields and unknown fields remain rejected.

JSON writes preserve omitted TURN `username`/`credential` values only when the new ICE-server entry has the same ordered `urls` list as a previous entry. Explicit `""` or `null` clears a secret. Changed URLs do not inherit another server's secrets. YAML replacement does not restore omitted TURN secrets.

### Validation and Home-owned Settings

| Status | Error | Meaning |
| --- | --- | --- |
| `400` | `invalid_json`, `invalid_body`, `config_must_be_object` | Malformed request or a non-object full config. |
| `400` | `invalid_path`, `cannot_delete_config` | Unsupported traversal or attempt to delete the config root. |
| `400` | `invalid_config` | Unknown or unsupported legacy fields, unsupported version/provider, wrong types, invalid groups, or invalid weights. A supplied `config-version` must be integer `8`. |
| `400` | `read_only_field` | A Home-owned revision was changed or removed; `field` contains its slash-separated path. |
| `404` | `not_found` | Selected config field does not exist. |
| `409` | `credential_identity_conflict` | Credential identity conflicts with persisted state. |
| `422` | `invalid_config`, `invalid_credential` | Runtime config or credential reconciliation validation failed. |
| `500` | `config_load_failed`, `auth_load_failed`, `write_failed`, `reload_failed` | Database/load/write/reload failure. A reload error can occur after commit; reread state before retrying. |

The read-only paths are `credentials/concurrency/lifecycle-config-revision`, `credentials/concurrency/observation-barrier-revision`, and `plugins/auth-revision`. Preserve their current presence and value when replacing a containing object. Setting or removing them directly is rejected.

Home normalizes `observability.usage.usage-statistics-enabled` to `true`. The legacy `oauth.providers.aistudio.ws-auth` switch is normalized to `false` for compatibility but is not distributed: CPA does not expose `/v1/ws` in Home mode. `routing.cooldown.disable-cooling` remains Home's local scheduling policy; downstream CPA configuration independently forces local CPA cooling off. `server.port` configures CPA, and running CPA processes need a restart to rebind; Home's listener still uses `-addr` or `cluster.yaml` / `node.port`. `oauth.auth-dir` remains an import/export path, not a runtime file-write destination.

### Model Catalog Sources

The `models` subtree is persisted in the database config snapshot as a `config` table row with key `models` and a JSON object value. Set it through the Management API or import it from `config.yaml` with `-import`; Home reads it from the database at runtime. `config.yaml` is only an import/export exchange format, so editing the file alone does not update a running Home.

The `models` configuration subtree accepts `catalog`, `codex-catalog`, and `devin-catalog`. Each value must be an HTTP(S) URL or an absolute local file path; an empty value keeps the embedded fallback and official remote refresh. Sources refresh every 3 hours and on source changes. Failed refreshes retain the last valid catalog, and custom sources never fall back to official URLs.

All three catalogs are loaded by Home. The complete `models` subtree is also distributed to CPA nodes, where `codex-catalog` selects the Codex client catalog. Home-mode CPA nodes obtain their general and Devin model lists from Home and ignore their `catalog` and `devin-catalog` sources. Update these fields through the existing v8 config or config-subtree endpoints (for example, `/config/models`).

For Codex OAuth plans, `/models` and `/routing/model-definitions/:channel` report `support_configuration_update: true` only when the exact upstream model ID matches a `codex-catalog` template with `supports_reasoning_effort_updates: true`. Otherwise the field is omitted. This overrides legacy flags in the general catalog. Codex API-key models still use their own `support-configuration-update` setting.

### Payload and OAuth Provider Subtrees

Use `/config/requests/payload` for payload rules and `/config/oauth/providers/antigravity` for Antigravity OAuth options. Both follow the tree rules above, including raw responses, recursive object patching, whole-list replacement, and retained `null` values.

Example `PUT /config/requests/payload/filter` body:

```json
[
  {
    "models": [{ "name": "*", "protocol": "responses" }],
    "params": ["metadata.debug"]
  }
]
```

Example `PATCH /config/oauth/providers/antigravity` body:

```json
{
  "sensitive-words": ["API", "proxy"],
  "sensitive-words-replace": {
    "You are Codex, an agent based on GPT-5.": "You are a helpful coding assistant."
  },
  "connection-pool": { "enabled": true }
}
```

Settings under `oauth.providers` are OAuth-scoped. API-key credentials use their own group/key options; the v8 OAuth provider settings do not implicitly configure API-key credentials.

Shared provider defaults use the top-level `upstream` section: `upstream.codex`,
`upstream.claude` (including `header-defaults` and `disable-cloaking-model-list`),
and `upstream.xai`. They apply to OAuth and API-key requests under the existing
execution conditions; explicit credential options retain their precedence.
Credential storage and refresh settings use `oauth.auth-dir` and
`oauth.auth-auto-refresh-workers`. `client` retains client-specific
configuration such as `client.codex.optimize-multi-agent-v2`.

Startup/import accepts the historical OAuth and flat spellings. Canonical fields
win by presence, including `false`, `0`, empty strings, and `null`; historical
OAuth fields otherwise precede flat fields. v8 reads and successful mutations
use canonical names. Home persists and publishes a compatible legacy runtime
projection so the bundled CPA SDK can consume the shared values.

#### Home policies and CPA execution settings

The config endpoints also accept the fields below. All values are database-backed and round-trip through config reads and import/export. Explicit `false`, `0`, empty collections, and `null` are preserved; SDK defaults are not written back. CPA execution fields are validated against the CPA SDK version pinned in Home, so an SDK update normally exposes new options without Home changes; unknown fields are still rejected. CPA-only settings are stored and distributed by Home but never applied to Home's own HTTP server or upstream connections, and older CPA nodes may ignore options they do not support.

| Scope | Fields |
| --- | --- |
| Home scheduling | `routing.session-affinity-rebind-on`; `oauth.providers.antigravity.tos-pause-window`; `oauth.providers.antigravity.aicode-endpoint-mode`; `oauth.providers.antigravity.skip-refresh-on-tos-violation` |
| Home model catalog | `oauth.settings.<provider>[]` (`name`, optional `alias`, `max-context-length`) |
| CPA server | `server.max-request-body-bytes`, `server.response-compression.enabled/min-bytes`, `server.shutdown-timeout`, `server.github-token` |
| CPA client compatibility | `client.codex.enable-apply-patch`, `client.codex.extra-user-agents`, `client.codex.web-search-result-cache.enabled/ttl/limit`, `client.claude.show-codex-commentary` |
| CPA Codex execution | `upstream.codex.upstream-request-compression`, `upstream.codex.upstream-request-compression-min-bytes`, `upstream.codex.websocket-compression`; `oauth.providers.codex.signin-with-chatgpt-identifier` |
| CPA Claude execution | `upstream.claude.server-side-fallback`, `upstream.claude.session-date-pin-days` (in-memory mode only; ignored with Home KV); `upstream.claude.header-defaults.native-entrypoints/anthropic-beta-strip/anthropic-beta-append/inject-diagnostics/client-request-id` |
| CPA prompt policies | `oauth.providers.antigravity.sensitive-patterns-replace`, `oauth.providers.devin.sensitive-patterns-replace`, `api-keys.claude[].keys[].cloak.sensitive-patterns-replace`; ordered `{pattern, replacement}` Go RE2 rules |
| Credential execution options | `account-id` on upstream API keys, `api-keys.vertex[].openapi`, `api-keys.vertex[].openapi-location`, `api-keys.<provider>[].connection-pool` and `api-keys.vertex[].stream-function-call-arguments` (group and per-key), `api-keys.vertex[].keys[].interactions` (per-key only), `api-keys.vertex[].models[].openapi`, `oauth.model-alias.vertex[].openapi` |

`routing.session-affinity-rebind-on` controls failover when a bound credential is unavailable: `any` (default) rebinds on any failover; `quota` keeps the binding through transient failures and rebinds only for quota, authentication, or model-support failures; `never` refuses to fail over from a live binding. Changes to available providers do not change the session binding scope: disabling the bound provider's last credential rejects dispatch under `never`, while enabling another provider does not replace a healthy binding. `routing.session-affinity-rebind-on-models` accepts exact normalized model names, not patterns or wildcards, and overrides this setting with `never` for those models even when the global mode is `any` or `quota`. For example, `gpt-*` does not match `gpt-5`. A matching model with a live binding rejects dispatch if its bound credential is unavailable, even if another credential is ready. Expired bindings are always eligible for reselection. Only current failures for the requested model, or a credential-wide fence, count; temporary concurrency or retry exclusions do not trigger a rebind under `quota`.

`tos-pause-window` defaults to `0` (disabled) in Home. Omitted or blank values are explicitly distributed as `"0"` so CPA nodes do not fall back to their own default; explicit non-blank values are preserved. Set a positive duration such as `6h` to enable it; `0`, `off`, `false`, `none`, or `disabled` turns it off. A Google RPC 403 `PERMISSION_DENIED` with `ErrorInfo.reason=TOS_VIOLATION` pauses the whole Antigravity pool for the window. During the pause Home excludes only Antigravity candidates; bindings to other providers stay valid, including under `never`.

`oauth.providers.antigravity.aicode-endpoint-mode` selects the Antigravity upstream protocol mode (`v1internal` default, `auto`, or `v1alpha`) for both downstream CPA nodes and Home's active quota collector. When set to `auto` or `v1alpha`, Home mints downscoped `auth/aicode` tokens and queries `aicode.googleapis.com` (`GET /v1alpha:fetchQuotaStatus` and `GET /v1alpha:fetchLicenses`), automatically falling back to `v1internal` with a 30-minute scope cooldown if a credential lacks the `aicode` scope. The `USE_AICODE=true|false` environment variable overrides the configured mode at runtime.

`oauth.providers.antigravity.skip-refresh-on-tos-violation` defaults to `false` (preserving self-healing refresh behavior). When set to `true`, both Home's background refresh scheduler and downstream CPA nodes skip periodic background OAuth `/token` refreshes for Antigravity credentials in a `403 TOS_VIOLATION` state while continuing to refresh healthy, re-enabled, and non-TOS credentials normally.

`oauth.settings.<provider>[]` overrides `max-context-length` for OAuth models and is applied after exclusions and aliases, before prefixes. For namespaced channels (`copilot`, `devin`), `name` matches either the bare catalog ID or the provider-qualified source ID (for example `gpt-5.3-codex` or `copilot/gpt-5.3-codex`, `swe-2` or `devin/swe-2`). An entry matching an `alias` takes precedence over one matching `name`, and credential-prefixed copies inherit the resolved setting. API-key models are not affected.

`connection-pool` is opt-in: an empty `connection-pool: {}` enables CPA defaults (`idle-conn-timeout: 300s`, `max-idle-conns-per-host: 2`). Fields are `enabled`, `idle-conn-timeout`, and `max-idle-conns-per-host`. Per-key values override the group; omitted or `null` fields inherit, and `enabled: false` opts a key out. The effective options travel with each dispatched credential; Home itself never opens these pools.

For all eight API-key families, V8 reads and YAML exports preserve the submitted group membership, pool defaults and individual overrides. A read after a write distinguishes an omitted block, `null`, `{}`, and explicit fields such as `enabled: false` or `max-idle-conns-per-host: 0`. Older credentials whose original grouping was already flattened keep their existing representation until an operator explicitly submits their groups. Credential IDs, rotated keys and deletions follow the current database records.

Explicit `true`/`false` values of `api-keys.vertex[].models[].openapi` and `oauth.model-alias.vertex[].openapi` are projected into the dispatched credential's `vertex_model_openapi` attribute; omitted or `null` keeps CPA's automatic routing. Credential-level rules take precedence over OAuth alias rules, and alias rules do not affect API-key credentials. Removing a setting drops the projection on the next dispatch or refresh without rewriting stored credentials. Malformed credential execution options fail synthesis, dispatch, or refresh instead of being silently dropped.

`server.github-token` is a secret distributed to trusted CPA nodes, not a Home management key. Credential identity, secrets, and scheduling stay on auth records; private original credential configuration is retained for export but excluded from CPA payloads.

#### Credential concurrency lifecycle fields

The `credentials.concurrency` object is included in both config responses. Home owns `lifecycle-config-revision` and `observation-barrier-revision`: clients must preserve their current values when replacing this subtree or the full config; Home derives both values from singleton records. The observation barrier starts at `0`, increases monotonically when policies change, and Home publishes its current value. Neither revision can be changed through YAML import or Management API updates.

| Field | Default | Description |
| --- | --- | --- |
| `lifecycle-config-revision` | `1` on initialization | Home-owned monotonic lifecycle revision. |
| `observation-barrier-revision` | `0` on initialization | Home-owned monotonic policy observation barrier revision. |
| `cpa-heartbeat-timeout` | `3s` | CPA heartbeat timeout. |
| `cpa-cancel-bound` | `5s` | Maximum CPA cancellation bound. |
| `reclaim-grace` | `5s` | Grace period before reclaim. |
| `cleanup-interval` | `5s` | Lifecycle cleanup interval. |

All durations must be positive. Home also requires `node.heartbeat-timeout + reclaim-grace > cpa-heartbeat-timeout + cpa-cancel-bound`, rejecting duration-sum overflow as invalid. While any CPA membership is `active` or `canceling`, changes to `cpa-heartbeat-timeout`, `cpa-cancel-bound`, `reclaim-grace`, or `cleanup-interval` are rejected with `lifecycle configuration is in use`. An identical configuration is accepted as unchanged, and non-safety tuning fields may still be updated.

Home advertises `home-heartbeat-protocol: 1` in the downstream config. A compatible CPA appends `home-heartbeat/1` to its config subscription and sends `PING home-heartbeat/1` once per second by default. Home validates the membership and persists its heartbeat before echoing the payload in a PONG. Only this PONG extends CPA's receive deadline. Config updates, cluster messages and RTT probes do not renew either deadline. If either peer lacks support, the connection uses the legacy Home-driven heartbeat. Upgrade both peers to detect silent CPA connections reliably.

A transient database timeout withholds PONG. Home fences the exact connection lifetime if persistence fails to advance within `cpa-heartbeat-timeout`. The deadline starts before client-count synchronization and initial delivery, survives disconnect or unsubscribe, and cancels associated command connections and local tasks even during a database outage. Invalid membership or Home fencing still causes immediate isolation.

## Nodes, Version, and Certificates

### GET `/nodes`

Lists CPA nodes currently connected to the Home cluster. When multiple Home nodes share a database, the route returns CPA connection snapshots reported by every live Home node instead of only the in-process connections on the Home node handling the request.

Input: none.

Example response:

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

| Field | Type | Description |
| --- | --- | --- |
| `nodes` | array | Authoritative active CPA list. A snapshot is returned only when it has a config subscription and its certificate fingerprint and complete Home incarnation match an active `cpa_node_membership` owner. Draining and revision-only snapshots are excluded. |
| `plugin_report_required` | boolean | Whether the current Home config expects CPA plugin reports because at least one enabled plugin has a pinned store manifest. |
| `plugin_report_statuses` | array | Latest plugin reports stored in the shared database, grouped by reporting node and report metadata. Delete reports for one plugin can coexist with preserved status rows for other plugins. These are retained until the node reports again or is explicitly cleaned up; they do not expire by TTL and are self-reported observations, not authoritative install proof. |
| `nodes[].node_id` | string | CPA node ID derived from the Home client certificate when available. |
| `nodes[].node_name` | string/null | Optional Home-managed CPA node name. `null` means the node has not been named. |
| `nodes[].ip` | string | Node IP address. |
| `nodes[].connected_time` | string | First connection time for the active node entry. |
| `nodes[].last_seen_at` | string | Time when the serving Home last refreshed the derived `cpa_node` snapshot. |
| `nodes[].last_heartbeat_at` | string | Last persisted heartbeat for the active membership. On legacy connections Home can refresh it without receiving CPA traffic. |
| `nodes[].client_count` | integer | Active RESP subscription connection count from this IP. |
| `nodes[].healthy` | boolean | Whether the CPA membership heartbeat and its exact serving Home incarnation are both healthy. Plugin reports do not affect this field. |
| `nodes[].home_id` | string | Home node identity serving this CPA node, formatted as `home_ip:home_port`. |
| `nodes[].home_ip` | string | Home node IP or advertised cluster identity serving this CPA node. |
| `nodes[].home_port` | integer | Home node RESP/cluster port serving this CPA node. |
| `nodes[].plugin_report_state` | string | Current configured plugin observation state: `not_required`, `missing_report`, `reported_partial`, `reported_failed`, or `reported_ok`. Failed reports for plugins that are not currently required do not make this state failed. |
| `nodes[].plugin_report_statuses` | array | Plugin reports associated with this active node, matched by node ID when possible and IP as a fallback. |
| `plugin_report_statuses[].node_type` | string | Reporting node type, currently `cpa` for CPA node reports and reserved for `home` reports. |
| `plugin_report_statuses[].node_id` | string | CPA node ID derived from its Home client certificate. |
| `plugin_report_statuses[].status` | string | Reported plugin task status for this report group, currently `success` or `failed`. |
| `plugin_report_statuses[].phase` | string | Reported task phase for this report group, such as `install`, `load`, or `delete`. |
| `plugin_report_statuses[].ok` | boolean | Whether the node reported the task as successful. |
| `plugin_report_statuses[].plugins` | array | Per-plugin install/load/delete results belonging to this report group. |

### GET `/topology`

Returns a Home and CPA topology snapshot from the shared database. Active ownership comes from `cpa_node_membership`. The `cpa_node` table holds diagnostic snapshots. A subscription snapshot is `draining` if its fingerprint or full `(HomeIP, HomePort, HomeStartedAt)` owner differs from the active membership.

The topology reports the elected master only while its process is active and its lease is valid. A returning Home joins as a follower while another process holds a valid lease. Only the lease holder can renew its lease. When no eligible process holds a valid lease, the first eligible Home to acquire the election lock and commit the election becomes master.

Input: none.

Example response:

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

| Field | Type | Description |
| --- | --- | --- |
| `summary.home_count` | integer | Number of known Home nodes in the shared cluster table. |
| `summary.healthy_home_count` | integer | Home nodes whose `last_seen_at` is within `stale_after_seconds`. |
| `summary.stale_home_count` | integer | Home nodes known to the database but past the stale cutoff. |
| `summary.unknown_home_count` | integer | Home nodes whose health cannot be determined because required identity or heartbeat data is missing. |
| `summary.cpa_count` | integer | Logical CPA count, deduplicated by certificate fingerprint across active and draining snapshots. |
| `summary.healthy_cpa_count` | integer | Active CPAs whose membership heartbeat and exact Home incarnation are healthy. |
| `summary.stale_cpa_count` | integer | Active CPAs whose membership heartbeat or exact Home incarnation is stale. |
| `summary.unknown_cpa_count` | integer | Active CPAs whose exact serving Home incarnation cannot be determined. |
| `summary.plugin_attention_count` | integer | CPA nodes with missing, partial, or failed plugin reports when plugin reports are required. |
| `summary.attention_count` | integer | Combined operational attention count: stale/unknown Home nodes, CPA nodes needing attention counted once each, plus missing master. |
| `summary.missing_master` | boolean | True when no live Home process holds a valid master lease, even if other Homes are healthy. |
| `summary.stale_after_seconds` | integer | Home heartbeat timeout used for health and lease validation. Each CPA membership has its own heartbeat timeout. |
| `summary.retention_after_seconds` | integer | Topology snapshot retention window. Records older than this are omitted from `homes[]` and `cpas[]`. |
| `management.home_id` | string | Current Management runtime Home identity, formatted as `home_ip:home_port`. |
| `management.home_ip` | string | Current Management runtime Home IP or advertised cluster identity. |
| `management.home_port` | integer | Current Management runtime Home port. |
| `master` | object/null | Home with a valid term, unexpired lease and matching active process identity, or `null` if none qualifies. |
| `homes[]` | array | Home nodes as first-class topology resources. |
| `homes[].id` | string | Home identity formatted as `ip:port`. |
| `homes[].ip` | string | Home IP or advertised cluster identity. |
| `homes[].port` | integer | Home cluster/RESP port. |
| `homes[].role` | string | `master`, `follower`, or `unknown`. |
| `homes[].is_master` | boolean | Whether this Home holds the current valid master lease. |
| `homes[].reported_master` | boolean | Stored `cluster.is_master` flag. This flag alone can outlive the lease. |
| `homes[].lease_until` | string | Lease expiry, present only on the current master and also returned as `master.lease_until`. |
| `homes[].health` | string | `healthy`, `stale`, or `unknown`. |
| `homes[].healthy` | boolean | Whether `homes[].health` is `healthy`. |
| `homes[].client_count` | integer | Total active CPA config subscriptions reported by that Home. |
| `homes[].started_at` | string | Home process start time. |
| `homes[].last_seen_at` | string | Last Home heartbeat stored in the shared database. |
| `homes[].cpa_count` | integer | Active CPA count owned by this exact Home incarnation. |
| `homes[].healthy_cpa_count` | integer | Healthy active CPAs owned by this Home incarnation. |
| `homes[].stale_cpa_count` | integer | Stale active CPAs owned by this Home incarnation. |
| `homes[].unknown_cpa_count` | integer | Unknown-health active CPAs owned by this Home incarnation. |
| `cpas[]` | array | Active and draining CPA diagnostic snapshots. Revision-only snapshots are omitted. |
| `cpas[].node_id` | string | CPA node ID derived from the client certificate when available. |
| `cpas[].node_name` | string/null | Optional Home-managed CPA node name. `null` means the node has not been named. |
| `cpas[].ip` | string | CPA node IP address observed by its serving Home. |
| `cpas[].connected_time` | string | First observed active connection time for this CPA snapshot on its serving Home. |
| `cpas[].last_seen_at` | string | Last time the serving Home refreshed this derived snapshot. |
| `cpas[].last_heartbeat_at` | string/null | Same as `nodes[].last_heartbeat_at` for an active membership. A draining snapshot returns `null`. |
| `cpas[].client_count` | integer | Active RESP subscription count represented by this CPA snapshot. |
| `cpas[].state` | string | `active` when the subscription and authoritative membership owner match; otherwise `draining`. |
| `cpas[].health` | string | `healthy`, `stale`, or `unknown`. |
| `cpas[].healthy` | boolean | Whether `cpas[].health` is `healthy`; retained for backward compatibility. |
| `cpas[].home_id` | string | Serving Home identity, formatted as `home_ip:home_port`. |
| `cpas[].home_ip` | string | Serving Home IP or advertised cluster identity. |
| `cpas[].home_port` | integer | Serving Home cluster/RESP port. |
| `cpas[].plugin_report_state` | string | Same semantics as `nodes[].plugin_report_state`. |
| `cpas[].plugin_report_statuses` | array | Plugin reports associated with this CPA node, matched by node ID when possible and IP as a fallback. |

### GET `/server/latest-version`

Fetches the latest CLIProxyAPIHome release from GitHub. If `requests.proxy-url` is configured, the request uses that proxy.

Input: none.

Example response:

```json
{ "latest-version": "v7.0.0" }
```

Common error codes:

```json
{ "error": "request_create_failed", "message": "detail" }
{ "error": "request_failed", "message": "detail" }
{ "error": "unexpected_status", "message": "status 502: detail" }
{ "error": "decode_failed", "message": "detail" }
{ "error": "invalid_response", "message": "missing release version" }
```

## Plugin Management

### GET `/plugins`

Lists plugin entries visible to the Home process. The response includes configured plugin entries and plugins currently registered by Home-loaded runtime plugins. Store-installed plugins only become registered in Home when their config explicitly enables Home loading, such as `plugins.configs.<pluginID>.load-in-home: true`.

Input: none.

Example response:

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

| Field | Type | Description |
| --- | --- | --- |
| `plugins_enabled` | boolean | Current global `plugins.enabled` value. |
| `plugins_dir` | string | Local plugin artifact directory configured for Home and CPA nodes. |
| `plugins[].configured` | boolean | True when `plugins.configs.<id>` exists in the Home config. |
| `plugins[].registered` | boolean | True when the Home process has loaded the plugin and received its runtime registration. |
| `plugins[].effective_enabled` | boolean | True only when global plugins, per-plugin enabled, and runtime registration are all active. |
| `plugins[].supports_oauth` | boolean | True when the runtime plugin registration includes an auth provider login capability. |
| `plugins[].oauth_provider` | string | Provider key used by OAuth UI and `GET /<provider>-auth-url`. |
| `plugins[].menus` | array | Reserved for plugin resource menus. Home currently returns an empty list because plugin resource routes are not exposed by Home. |
| `plugins[].metadata` | object | Plugin metadata returned by runtime registration, including display fields and config field descriptors. |

## Plugin Store

Plugin store routes list registry entries and install a selected plugin into the DB-backed Home config. Install writes a pinned manifest at `plugins.configs.<pluginID>.store`. GitHub-release installs pin the repository, version, and exact release tag. Direct installs pin the version, registry URL, and platform artifact URLs and SHA-256 checksums. For older direct manifests that contain only a version and registry URL, Home resolves that exact version when a CPA requests its platform's artifact. Running store-installed provider/auth plugins in the Home runtime requires `plugins.configs.<pluginID>.load-in-home: true`. ACP catalog reads use a short-lived subprocess.

An enabled ACP plugin with a catalog for its installed version publishes `acp/<registered-model-id>` in the available model lists. Home resolves the same public IDs for every CPA. A credential model or explicit alias has precedence over the same public ID. Among ACP plugins registering the same ID, the greatest configured `priority` wins, with plugin ID in ascending order as the tie-breaker. The serving CPA executes the selected plugin using the original registered model ID and its own local account state.

To exclude models across all ACP plugins and API keys, use `PUT /config/oauth/excluded-models/acp` with a JSON array such as `["agy/*-preview", "acp/team/experimental"]`. Home matches each pattern against both the registered ID and the full public ID, ignoring case and supporting `*` as a wildcard. Matching plugin routes disappear from model lists and direct requests for them return `model_not_found`. A credential route that owns the same public ID keeps its own access rules. Send `[]` or delete this config path to clear the ACP filter.

Home reads the model definitions and registered IDs from the pinned plugin artifact using its static model API. Publishing ACP models requires the store entry to carry the `ACP` tag. The plugin must return a static catalog without a logged-in account and provide a native artifact for Home's platform. Use `PATCH /config/plugins/configs/<pluginID>` to update plugin settings. Disabling the plugin withdraws its routes and retains its pinned catalog artifact. Upgrading or uninstalling the plugin removes obsolete catalog artifacts for Home's platform after their readers finish.

Home sets `CLIPROXY_PLUGIN_MODE=catalog` in each catalog worker. During registration, a plugin that supports this mode writes the single byte `1` to `catalog-v1.ready` in the worker's current directory, with no trailing newline. The first worker probes the plugin's `Metadata.ConfigFields`. A second worker receives the configured values for the declared field names and reads the static models. Each worker uses a fresh directory and needs its own receipt. A plugin without a receipt can publish its default catalog only when its configuration contains host settings alone. Home loads plugins independently and publishes each catalog as it becomes available.

### GET `/plugins/store`

Lists plugin entries from the built-in official registry plus any configured `plugins.store-sources`.

Input: none.

Example response:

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

| Field | Type | Description |
| --- | --- | --- |
| `plugins_enabled` | boolean | Current global `plugins.enabled` value. |
| `plugins_dir` | string | Local plugin artifact directory configured for each node. |
| `sources` | array | Plugin store registry sources queried for the response. |
| `source_errors` | array | Per-source registry fetch errors when some sources fail. |
| `plugins[].install_type` | string | Registry install type, currently `github-release` or `direct`. |
| `plugins[].auth_required` | boolean | Registry-declared hint that this plugin source may need authentication. |
| `plugins[].platforms` | array | Platforms declared by a direct registry entry. Empty for GitHub-release entries. |
| `plugins[].installed` | boolean | True when config contains a store manifest for this plugin ID. |
| `plugins[].installed_version` | string | Version pinned in the configured manifest. |
| `plugins[].enabled` | boolean | Per-plugin `plugins.configs.<id>.enabled` value. |
| `plugins[].effective_enabled` | boolean | True only when both global plugins and this plugin are enabled. |
| `plugins[].update_available` | boolean | True when the registry version is newer than the configured manifest version. |

Common errors:

```json
{ "error": "plugin_store_source_invalid", "message": "detail" }
{ "error": "plugin_store_registry_failed", "message": "detail" }
```

### POST `/plugins/store/:id/install`

Installs a plugin config manifest from a registry entry. If multiple configured sources contain the same plugin ID, pass `?source=<source_id>`. GitHub-release entries use the latest release by default. Pass `version` to pin a tag such as `1.0.3` or `v1.0.3`. Direct entries write a v2 manifest with the selected version's artifacts. A supplied `version` must match the registry entry version or an item in `versions[]`.

Input body: optional JSON.

```json
{ "version": "1.0.3" }
```

Query:

| Query | Type | Required | Description |
| --- | --- | --- | --- |
| `source` | string | no | Registry source ID when the plugin ID is ambiguous across sources. |
| `version` | string | no | Plugin version to install. Values with or without a leading `v` are accepted. |

Example response:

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

Common errors:

```json
{ "error": "plugin_not_found", "message": "plugin not found in registry" }
{ "error": "plugin_store_source_required", "message": "multiple plugin store sources contain this plugin id; specify source" }
{ "error": "plugin_release_failed", "message": "detail" }
{ "error": "plugin_release_invalid", "message": "detail" }
{ "error": "plugin_manifest_invalid", "message": "detail" }
{ "error": "invalid_config", "message": "detail" }
```

### POST `/plugins/store/:id/uninstall`

Uninstalls a plugin from the whole Home/CPA cluster. The route removes the plugin store manifest from the shared Home config and creates a delete task for all CPA nodes; active Home nodes also delete their local current-platform artifact when they apply the config change.

Input body/query: none.

Example response:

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

Common errors:

```json
{ "error": "invalid_plugin_id", "message": "invalid plugin id" }
{ "error": "plugin_task_create_failed", "message": "detail" }
{ "error": "invalid_config", "message": "detail" }
```

### Plugin store credential routes

Home stores plugin store credentials encrypted in the shared database. Secrets are write-only: responses never include plaintext credentials or encrypted payloads. Creating, materially updating, or deleting a rule records a cluster event for downstream synchronization. Rules are evaluated in database creation order; the first matching rule wins. Matches must be absolute HTTPS URLs without user information, query, or fragment.

Request bodies are limited to 64 KiB, must contain exactly one JSON object, and reject unknown fields. Oversized bodies return `413`; malformed bodies return `400`.

Routes:

- `GET /plugin-store-auth` returns `200` with `{ "items": [...] }`.
- `POST /plugin-store-auth` creates a rule and returns it with `201`.
- `GET /plugin-store-auth/:id` returns one rule with `200`.
- `PATCH /plugin-store-auth/:id` partially updates a rule and returns it with `200`. Omitted or `null` secret fields retain their current value.
- `DELETE /plugin-store-auth/:id` returns `{ "status": "ok" }` with `200`.

Create example:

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

| Field | Required | Description |
| --- | --- | --- |
| `name` | yes | Non-empty display name. |
| `match` | yes | Absolute HTTPS match prefix. |
| `apply_to` | no | Any of `registry`, `metadata`, and `artifact`; empty applies to all request kinds. |
| `auth_type` | no | `none` (default), `bearer`, `basic`, `header`, or `github-token`. |
| `token` | by type | Required by `bearer` and `github-token`. |
| `username`, `password` | by type | Both required by `basic`. |
| `header_name`, `header_value` | by type | Both required by `header`; the name and value must be valid HTTP header data. |
| `enabled` | no | Defaults to `true`. |

Responses include `id`, `name`, `match`, `apply_to`, `auth_type`, optional `header_name`, `enabled`, `version`, and `credentials_configured`. Common errors are `400 invalid_request`, `404 plugin_store_auth_*_failed`, `409 plugin_store_auth_*_failed` for an update conflict, `413 invalid_request`, and `422 plugin_store_auth_invalid`.

### POST `/certificates/clients`

Creates a pending client certificate enrollment record and returns a Home JWT that a node can use to finish client-certificate enrollment.

Input: optional JSON object. Requests with no body, `{}`, or top-level `null` preserve the legacy unnamed behavior. The body is limited to 4 KiB; when an object is supplied, it must be the only JSON value and may contain only `node_name`. Malformed input, unknown fields, and trailing JSON return `400 invalid_request`; oversized bodies return `413 invalid_request`.

```json
{ "node_name": "primary-cpa" }
```

Example response:

```json
{
  "id": "cert-uuid",
  "home_jwt": "eyJhbGciOi...",
  "node_name": "primary-cpa"
}
```

| Field | Type | Description |
| --- | --- | --- |
| `id` | string | Pending client certificate ID. |
| `home_jwt` | string | Enrollment JWT containing Home target information and enrollment secret. |
| `node_name` | string/null | Optional Home-managed CPA node name. `null` when not supplied or normalized to empty. |

Common errors:

```json
{ "error": "invalid_request", "message": "detail" }
{ "error": "cluster_unavailable", "message": "cluster_unavailable" }
{ "error": "certificate_jwt_target_invalid", "message": "certificate_jwt_target_invalid" }
{ "error": "certificate_create_failed", "message": "detail" }
{ "error": "certificate_jwt_failed", "message": "detail" }
{ "error": "cpa_node_name_invalid", "message": "detail" }
```

### PATCH `/nodes/:node_id`

Sets or clears the Home-managed name for a CPA node. The `node_id` is the client certificate ID. The request must contain `node_name`; a string sets the name, while `null` or an empty string clears it. Names are trimmed, may be duplicated, and are limited to 128 Unicode characters without control characters. The body is limited to 4 KiB and must contain exactly one JSON object with only `node_name`; malformed input, a missing or unknown field, and trailing JSON return `400 invalid_request`, while oversized bodies return `413 invalid_request`.

Input:

```json
{ "node_name": "primary-cpa" }
```

Clear the name:

```json
{ "node_name": null }
```

Example response:

```json
{
  "node_id": "cert-uuid",
  "node_name": "primary-cpa"
}
```

Common errors:

```json
{ "error": "invalid_request", "message": "detail" }
{ "error": "cpa_node_name_invalid", "message": "detail" }
{ "error": "cpa_node_not_found", "message": "detail" }
```

## Private credentials and fixed proxies

These operations require a management key under `/v8/management`. Users connect private accounts through the [User API](../user/api.md#my-credentials-and-oauth). `GET /user/capabilities` lists configured OAuth providers. Keep management endpoints and the proxy list behind administrator authentication. The existing list includes sensitive proxy URLs. Do not log request bodies, authorization headers, redirects or the unredacted proxy list.

### Provision capacity

Use `POST /proxy/proxy-pools` or `PATCH /proxy/proxy-pools/:id` to set these additional fields. Existing fields, including `scope=global` and `priority`, are preserved.

| Field | Meaning |
| --- | --- |
| `max_users` | Integer from 0 to 1,000,000. Valid SOCKS5 and SOCKS5H proxies default to four credential slots on creation or import. Set 0 to stop new assignments or 1 for a single credential. Lowering capacity preserves existing bindings. |
| `failure_threshold` | Consecutive failures before suspending assigned credentials, 1–100, default 1. |
| `check_interval_seconds` | 0 disables scheduled checks. Otherwise use 10–86,400 seconds. The coordinator claims due checks with a database lease. |

`POST /proxy/proxy-pools/import` accepts 1–1,000 lines as a JSON array. Paste one SOCKS5 URL per line in the console. Supply an explicit host and port. Percent-encode reserved characters in authentication fields. Both `socks5` and `socks5h` use remote destination resolution. Blank lines are skipped. Duplicate detection covers the request and active pool rows, including disabled rows. Messages contain one-based line numbers and safe reason codes. The optional common settings are `enabled`, `priority`, `max_users`, `failure_threshold` and `check_interval_seconds`.

```json
{"lines":["socks5://user:password@192.0.2.1:1080","socks5://192.0.2.2:1080","socks5://192.0.2.2:1080","bad-line"],"max_users":20,"enabled":true,"priority":10,"failure_threshold":2,"check_interval_seconds":300}
```

```json
{"imported":2,"failed":1,"duplicates":1,"errors":[{"line":3,"reason":"duplicate"},{"line":4,"reason":"invalid_socks5_url"}]}
```

`PATCH /proxy/proxy-pools/batch` updates a selection atomically. Provide 1–1,000 distinct `ids` and one or more common settings. For example, `{"ids":["proxy_a","proxy_b"],"max_users":20,"enabled":true}` returns `{"updated":2}`. `POST /proxy/proxy-pools/batch/test` accepts `{"ids":["proxy_a","proxy_b"]}` and returns `{"items":[{"id":"proxy_a","result":"passed","message":"Proxy test returned HTTP 204"},{"id":"proxy_b","result":"failed","message":"Proxy test failed"}]}`. The same test runs for manual, batch and scheduled checks.

`GET /proxy/proxy-pools` reports `max_users`, `credential_count`, `public_credential_count`, `private_credential_count`, `bound_users`, `reserved_users`, `remaining_users` and `load_ratio` in both `items[]` and `stats`. The legacy field `bound_users` equals `credential_count`, the sum of public and private credentials. `reserved_users` counts pending new authorizations. `stats` also includes `total`, `healthy` and `failed`.

Each item includes `health_status` (`untested`, `passed` or `failed`), `consecutive_failures`, `last_tested_at`, `last_test_result` and the settings above. Enabled SOCKS5 proxies with positive capacity can receive assignments before their first check. One failed check blocks new assignments. Reaching the failure threshold suspends assigned traffic until a passing result. A successful check cannot reverse a manual disable. To test before use, import with `max_users=0` and raise the limit after a successful check.

### Allocation and recovery

All credentials use one pool with `scope=global`. Each credential occupies one slot. One user’s credentials can use different exits. The number of client API keys has no effect on capacity. For example, one public credential, two private credentials and one pending new login fill a four-slot proxy.

- Each new private OAuth login reserves a slot. Home chooses the lowest `(bound_users + reserved_users) / max_users`, prefers higher numeric `priority` on a tie and randomly selects among equal ties. Full, disabled, failed, deleted or invalid exits cannot receive new assignments. Load may exceed 1 after a capacity reduction. Renewal reuses the credential’s exit even at capacity.
- Public credentials (administrator OAuth accounts and upstream API keys) keep their existing direct, credential-specific or global routing until an administrator assigns an exit. An explicit or inherited SOCKS5 URL matching a pool entry also consumes one slot. Matching treats `socks5` and `socks5h` as equivalent. Assigning that same exit counts the credential only once. Credential imports, URL edits and provider or global configuration writes return `409 proxy_unavailable` if they add load to a full or unavailable exit. Batch configuration writes check the net increase in one transaction, so equal exchanges can succeed.
- Home writes each reservation and session together under a PostgreSQL transaction advisory lock or SQLite writer lock. The default login lifetime is 20 minutes. Only one node can claim an exchange. Home commits the credential, its dedicated key, the binding and the completed session together. Network calls occur outside the transaction. Failure, cancellation or expiry releases that login’s reservation.
- An exit failure suspends affected bindings until recovery or manual reassignment. Private credentials never switch exits or fall back to direct routing automatically. Private pool keys can still use eligible credentials on other exits. Changing a pool URL updates all explicitly assigned public and private credentials, cancels affected logins and resets previous checks. Independent configured URLs stay unchanged. Moving assigned credentials to an address with existing public traffic returns `409 proxy_unavailable` if the added load would exceed capacity.

### Manage a user and their credentials

Use an OAuth credential ID from `GET /credentials` or an upstream `keys[].id` from `GET /config/api-keys/<provider>` for `:credential_id`. Client API key IDs and secret values are invalid here.

| Operation | Behavior |
| --- | --- |
| `GET /credentials/:credential_id/proxy` | Returns `credential_id`, `ownership`, `proxy_id`, `effective_proxy_id` and `proxy_name` without the URL. `proxy_id` is empty when there is no explicit binding. `effective_proxy_id` also covers a pool exit matched by the existing configuration. |
| `PUT /credentials/:credential_id/proxy` | Send `{"proxy_id":"proxy_b"}` to assign or move one public or private credential. Repeating the assignment is idempotent. A move cancels only that credential’s in-progress renewal. |
| `DELETE /credentials/:credential_id/proxy` | A public credential returns to its configured, inherited or direct route. A matching configured route still counts. A private credential releases its slot and remains suspended until reassigned. |

Successful mutations return `200 {"status":"ok"}`. Missing `proxy_id` returns `400 proxy_id_required`. A missing credential returns `404 credential_not_found`. A full or unavailable destination, including a restored route to a different pool entry, returns `409 proxy_unavailable` and preserves the binding. Editing `proxy_url` directly on an assigned public OAuth credential returns `409 credential_proxy_assigned`. Provider configuration reads, credential downloads and ordinary file exports preserve the source public configuration.

- `GET /credentials?ownership=private&user_id=7&proxy_id=proxy_b&provider=codex&status=active` supports independent filters. `ownership` is `public` or `private`. `proxy_id` matches the effective pool exit. Private entries also include `user_id`, `username` and `api_key_id`. Arbitrary field changes are rejected for private credentials.
- `GET /users?proxy_id=proxy_a` matches any associated exit. `GET /users` and `GET /users/:id` include `disabled` and `proxy_binding`. Its `assignments` list shows each private credential or reservation as `bound`, `unbound` or `reserved`. Reservations include `reserved_until`. If exits or statuses differ, the summary reads `mixed`. An empty status means no assignment.
- `PUT /users/:id/proxy` with `{"proxy_id":"proxy_b"}` moves all current private credentials atomically. Only additional slots are required. Insufficient capacity rolls back the whole move. With no credentials it sets a first-login preference (`preferred`) without consuming capacity. `DELETE /users/:id/proxy` releases all bindings and suspends new logins until reassignment. A user-wide change cancels pending logins for that user.
- `POST /users` and `PUT/PATCH /users/:id` accept `disabled`. Disabling a user invalidates sessions and stops dispatch. Disabled users and credentials retain bindings. Deleting a credential frees its slot. Deleting a user revokes keys and releases all associated slots. Attempting to delete a proxy in use or reserved returns `409 proxy_in_use`.
- `GET /access/api-keys` identifies the scope with `key_type`. Ordinary keys (`public`) use the public pool. Dedicated keys (`dedicated`) select only the linked `auth_id` and are revoked when that credential is deleted. A private pool key (`private_pool`) dynamically selects the private credentials of its `user_id`, with no fallback when empty. Each user can create, read, rotate and revoke one pool key through the [User API](../user/api.md#private-pool-key).
- Both types of private key have an immutable owner and type. Administrators can rotate their values or set groups with `PATCH /access/api-keys`. Home intersects each key's credential scope with its own channel and model groups. Pinning, retries and session affinity respect that intersection. Existing fixed proxy, billing, concurrency, cooldown and quota rules still apply.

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

### Upgrade and egress policy

Back up the database, drain older Home nodes and update them together before enabling self-service. Do not run older schedulers against private rows. Startup migrates SQLite and PostgreSQL to schema 23. Upgrade every Home node before issuing pool keys. Older versions may treat pool keys as ordinary keys. Use one Home process per SQLite database and PostgreSQL for concurrent nodes. Existing keys retain their secrets and bindings. The new `api_key.private_pool` flag defaults to `false`. A partial unique index permits one active pool key per owner. Active private identities and dedicated key links have unique indexes. Existing users default to enabled without an assignment. Each credential stores its binding in `auth.proxy_id` and any overridden public route in `auth.original_proxy_url`. `user_proxy_binding` retains only first-login preferences and administrative holds. OAuth sessions store the owner, proxy, renewal target and PKCE data. Proxies migrated from schemas without `max_users` start at zero capacity and inherit their last test result when available. Existing limits stay unchanged.

Use `-db-export <snapshot.zip>` and `-db-import <snapshot.zip>` to preserve private credentials, ownership, dedicated keys, private pool keys, confirmed bindings and concurrency policies. A restore skips OAuth sessions and temporary reservations. Protect the archive as it contains credentials and proxy authentication data.

Ordinary `-export` omits private credentials, dedicated keys, private pool keys and their concurrency policies. On `-import`, omitting `credential-concurrency-policies` preserves all policies. Supplying it replaces the public set, so `{}` clears public limits. Home rejects an explicit private ID in this section and rolls back the import. Existing private total and per-model limits remain intact. Administrators can still change them with `PATCH /credentials/:credential_id/concurrency-policy`.

The browser uses the user's network. Home uses the assigned SOCKS5 exit for private authorization, token refresh and supported quota checks. It rejects missing or unhealthy exits. The existing RESP/mTLS response carries the credential's `ProxyURL`. CPA v8.1.39 (`3fd0027da`) can prefer a request-specific proxy over the credential. Its HTTP client can fall back to the context or default transport on proxy construction errors. Its WebSocket dialer can retain the environment/default path on invalid configuration. Home cannot retract a response already issued or control a live connection. Limit Home and CPA egress to approved proxy destinations plus required internal services, restrict trusted proxy overrides, and verify HTTP, SSE and WebSocket routes in the target deployment. The protocol alone cannot guarantee that all direct egress is blocked.

A loopback test with unmodified CPA v8.1.39 (`3fd0027da`) exercised Codex HTTP, SSE, WebSocket and streaming WebSocket execution. The test covered three proxy configurations with two requests per transport and configuration, for 24 requests in total. With a working proxy, both requests used the selected SOCKS5 server. A valid URL pointing at a closed port failed without contacting the upstream. An unsupported URL scheme supplied directly to the executor reached the mock upstream through the default network path. Home rejects that URL before dispatch. A retained CPA WebSocket session may reuse a previously selected credential. Drain retained sessions when immediate revocation is required. These checks used a mock upstream and do not establish how the production network is configured.

## Users

User records are stored in the cluster repository.

### GET `/users`

Lists users. The only supported filter is the optional `proxy_id` query parameter. To look up a username, match `users[].username` in the response and save the numeric `id` for `GET /users/:id`. Usernames can change. Neither endpoint returns the user’s email address.

Example response:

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

Reads one user by numeric ID.

Path parameters:

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | yes | `user.id`; must be greater than `0`. |

Example response:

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

User records include `period_limits_summary`, a lightweight overview derived from the record itself (no usage queries): `enabled_windows` lists the windows whose limit is configured (`5h`/`1d`/`7d`/`30d`), and `zero_limit_windows` lists enabled windows with a `0` limit (immediately blocking). Use `GET /users/:id/period-limits` for live used/remaining data.

### POST `/users`

Creates a user.

Example request:

```json
{
  "username": "alice",
  "password": "plaintext-password",
  "credits": 10.5,
  "mfa": { "enabled": true },
  "passkey": [{ "id": "credential-id" }]
}
```

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `username` | string | yes | Username. Aliases: `user_name`, `user-name`. |
| `password` | string | no | Non-empty plaintext is stored as a bcrypt hash. Existing valid bcrypt hashes are preserved for migration. Responses do not return password material; they return `password_set`. |
| `credits` | number | no | User credit balance. Defaults to `0`. When a client API key is bound to this user and credits are `<= 0`, RESP `RPOP auth` returns `user_credits_insufficient`. For billing workflows, prefer `/billing/balance-records/recharge` and `/billing/balance-records/deduct` so balance changes have ledger records. |
| `credits_unlimited` | boolean | no | When `true`, dispatch ignores the total `credits` balance and billing charges do not deduct it. Period limits still apply. Defaults to `false`. |
| `billing_multiplier` | number or null | no | Non-negative multiplier applied to every charge for the user's API keys (for example `0.8` for a 20% discount, `0` for free). `null` clears it, which means `1`. Invalid values return `400` with code `invalid_limit`. User responses include the stored value. |
| `timezone` | string | no | IANA timezone for calendar windows; default `Asia/Shanghai`. |
| `limit_5h_credits` | number/null | no | 5-hour credits limit. `null` clears/disables. `0` blocks immediately. |
| `window_mode_5h` | string | no | `first_use` (default; alias `fixed`) or `sliding`. |
| `limit_1d_credits` | number/null | no | 1-day credits limit. |
| `window_mode_1d` | string | no | `first_use`, `sliding` (alias `rolling`), or `calendar` (default `first_use`). |
| `limit_7d_credits` | number/null | no | 7-day credits limit. |
| `window_mode_7d` | string | no | `first_use`, `sliding` (alias `rolling`), or `calendar` (default `first_use`). |
| `week_reset_day` | integer | no | Calendar week start day, `1=Mon` .. `7=Sun` (default `1`). |
| `week_reset_hour` | integer | no | Calendar week start hour `0-23` (default `0`). |
| `limit_30d_credits` | number/null | no | 30-day / month credits limit. |
| `window_mode_30d` | string | no | `first_use`, `sliding` (alias `rolling`), or `calendar` (default `first_use`). Calendar uses calendar months. |
| `mfa` | any valid JSON | no | Stored in `user.mfa`. |
| `passkey` | any valid JSON | no | Stored in `user.passkey`. |

Response: same shape as `GET /users/:id`.

Semantic validation failures and identifiable type mismatches in structurally valid JSON return HTTP `400` with a structured `field_errors` array so clients can localize and anchor errors without parsing message strings:

```json
{
  "error": "invalid body",
  "message": "window_mode_5h: window mode must be \"first_use\" or \"sliding\"",
  "field_errors": [{ "field": "window_mode_5h", "code": "invalid_window_mode" }]
}
```

| `field_errors[].code` | `field_errors[].field` | Meaning |
| --- | --- | --- |
| `required` | `username` | Username is missing or empty. |
| `invalid_type` | `credits_unlimited` | Value is not a boolean or `null`. |
| `invalid_timezone` | `timezone` | Invalid IANA timezone, or a value whose type is not string/`null`. |
| `invalid_limit` | `limit_5h_credits`, `limit_1d_credits`, `limit_7d_credits`, `limit_30d_credits` | Limit is negative, not finite, or not a number/`null`. |
| `invalid_window_mode` | `window_mode_5h`, `window_mode_1d`, `window_mode_7d`, `window_mode_30d` | Unsupported mode or a value other than a string/`null` (`calendar` is rejected for `5h`). |
| `invalid_week_reset_day` | `week_reset_day` | Outside `1`–`7` or not an integer/`null`. |
| `invalid_week_reset_hour` | `week_reset_hour` | Outside `0`–`23` or not an integer/`null`. |

Malformed JSON, or JSON that cannot be decoded far enough to identify a specific field, still returns `400` with `error: "invalid body"` but may omit `field_errors`.

### PUT/PATCH `/users/:id`

Updates a user. `PUT` and `PATCH` currently have the same partial-update behavior: only fields present in the body are modified.

Example request:

```json
{
  "username": "alice-updated",
  "password": "new-plaintext-password",
  "credits": 20,
  "mfa": { "enabled": false },
  "passkey": []
}
```

All request fields are optional, but `username`, if present, must not be empty. `credits`, if present, replaces the user's current credit balance. For billing workflows, prefer `/billing/balance-records/recharge` and `/billing/balance-records/deduct` so balance changes have ledger records.
Set `credits_unlimited` to `true` when the user should have unlimited total balance but still be constrained by configured period limits.
When `password` is present, a successful update increments the user's session version and invalidates all previously issued User API bearer tokens. The Management API does not issue a replacement user session.

Validation failures use the same `field_errors` contract as `POST /users`.

Response: same shape as `GET /users/:id`.


### GET `/users/:id/period-limits`

Returns the user's period-limit configuration and current usage.

Response fields include `timezone`, `credits`, `credits_unlimited`, and `windows[]` with:

| Field | Description |
| --- | --- |
| `id` | `5h`, `1d`, `7d`, or `30d`. |
| `enabled` | `true` when the limit is configured (`limit != null`). |
| `limit` | Credits limit for the window; `null` means disabled. |
| `used` | Credits spent in the current window (`SUM(billing_charge.amount)`). |
| `remaining` | `max(limit - used, 0)` when enabled. |
| `mode` | `first_use`, `sliding`, or `calendar` (`calendar` only for `1d`/`7d`/`30d`). |
| `window_start` / `window_end` / `reset_at` | Current window bounds when active. |
| `usage_epoch` | Soft-reset marker; usage only counts charges at/after this time. |

`5h` supports `first_use` (default, **first billable charge** opens a 5h window; legacy alias `fixed`) or `sliding` (rolling 5h). `1d`/`7d`/`30d` support `first_use` (default, first-charge duration; legacy alias `fixed`), `sliding` (rolling duration), or `calendar` (natural day/week/month). Dispatch probes do not open `first_use` windows. Calendar mode uses `timezone` (default `Asia/Shanghai`). Calendar `7d` uses `week_reset_day` (1=Mon..7=Sun) and `week_reset_hour`. Calendar `30d` is a calendar month, not a rolling 30-day span.

Product alignment (Claude Code / Codex):
- Short window `5h` defaults to `first_use`: the first billable charge opens a 5-hour session; the limit is a credits budget inside that window, not five hours of continuous work.
- Longer windows (`7d` / `30d`) stack independently; all enabled windows are enforced with AND.
- Use `calendar` on `1d` / `7d` / `30d` for natural day / week / month resets.
- Use `sliding` (alias `rolling`) when usage should recover continuously as older spend ages out.

### POST `/users/:id/period-limits/reset`

Soft-resets period counters without deleting billing history.

Request body:

```json
{ "windows": ["5h", "1d"], "mode": "counter" }
```

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `windows` | string[] | no | Subset of `5h`/`1d`/`7d`/`30d`. Empty/omitted resets all windows. |
| `mode` | string | no | `counter` (default): for each selected window set `usage_epoch_* = now` and clear the matching `period_window_start_*`. `window_only`: clear `period_window_start_*`; for `sliding`/`calendar` also set `usage_epoch_*` so used actually resets. |

An empty request body, omitted `windows`, `windows: []`, or `windows: null` always targets all four windows in stable order (`5h`, `1d`, `7d`, `30d`), including windows that are currently disabled or inactive.

Response:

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

`limits` is the complete post-reset status, rebuilt inside the same transaction; it is identical in shape to `GET /users/:id/period-limits`, so clients can update their local state directly from the response without an extra read.

Validation and identifiable JSON type failures return HTTP `400` with the `field_errors` contract described in the user write sections, using codes `invalid_reset_mode` (field `mode`) and `invalid_reset_windows` (field `windows`). Malformed JSON may omit `field_errors`.

Period limits are enforced at dispatch for every API key owned by the user (`user_credits_insufficient` and `user_period_limit_exceeded`). When `credits_unlimited=true`, the total-balance check is skipped, but enabled period windows are still enforced.

Enforcement is a **soft limit**: cost is known only after the request, so a final/in-flight request may push `used` past `limit`; the next dispatch is blocked. `first_use` opens on the first **billable charge**, not on dispatch probes.

### DELETE `/users/:id`

Soft-deletes the user, revokes their keys and private credentials and releases the associated proxy slots.

Input: no body.

Example response:

```json
{ "status": "ok" }
```

Common errors:

```json
{ "error": "not_found", "message": "record not found" }
{ "error": "invalid body", "message": "username is required" }
```

## Client API Keys

API key writes that explicitly reference a soft-deleted channel or model group are rejected atomically with `400 invalid_access_group`; refresh the group list before retrying. This applies to both management and user API key writes. Disabled groups remain valid bindings and retain their restrictions. Unknown IDs retain their legacy fail-closed behavior.

### GET `/access/api-keys`

The response includes a strong `ETag` header for the complete visible API key collection. Clients that perform a read-modify-write replacement should send this value back in `If-Match` on `PUT /access/api-keys`.

Returns client API keys accepted by Home.

Input: none.

Example response:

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
      "display_name": "Production key",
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
      "display_name": "Production key",
      "user-id": 1,
      "user_id": 1,
      "channels": [1],
      "model_groups": [2]
    }
  ]
}
```

Fields:

| Field | Type | Description |
| --- | --- | --- |
| `api-keys` | array of string | Compatibility list of raw client keys. |
| `items` | array of `APIKeyEntry` | Structured API key records. |
| `api_key_entries` | array of `APIKeyEntry` | Alias of `items`. |
| `APIKeyEntry.id` | integer | Stable database primary key of the API key. |
| `APIKeyEntry.api_key_id` | integer | Alias of `id`. |
| `APIKeyEntry.api-key` | string | Client API key. |
| `APIKeyEntry.api_key` | string | Alias of `api-key`. |
| `APIKeyEntry.display_name` | string or null | Optional editable display name. It is metadata only and does not affect authentication or bindings. |
| `APIKeyEntry.user-id` | integer or null | Bound `user.id`; `null` means unbound. |
| `APIKeyEntry.user_id` | integer or null | Alias of `user-id`. |
| `APIKeyEntry.key_type` | string | Read-only. `public`, `dedicated` and `private_pool` use generated prefixes `sk_public_`, `sk_private_` and `sk_pool_` respectively. The stored binding determines the type for legacy and custom values. |
| `APIKeyEntry.auth_id` | string or null | Read-only credential ID for a dedicated key. Ordinary and private pool keys have `null`. |
| `APIKeyEntry.channels` | array of integer | Bound channel group IDs. An empty array normally adds no restriction. |
| `APIKeyEntry.model_groups` | array of integer | Bound model group IDs. An empty array normally adds no restriction. |
| `APIKeyEntry.channels_removed`, `APIKeyEntry.model_groups_removed` | boolean | Dedicated and private pool keys only. A true value means the last group was deleted and the key is blocked. Explicitly set the affected field using `PATCH /access/api-keys` to reset it. |

Creating or changing a key value with a prefix reserved for another type returns `400 invalid_api_key_prefix`. The prefix cannot change the type.

### POST `/access/api-keys`

Atomically creates one client API key without replacing the existing list.

```json
{
  "api_key": "client-key-1",
  "display_name": "Production key",
  "user_id": 1,
  "channels": [1],
  "model_groups": [2]
}
```

The request also accepts `api-key`, `key`, or `value` as the key field. `user-id` and `model-groups` are accepted as aliases. `display_name` is optional; surrounding whitespace is trimmed, and an empty string or `null` stores no display name. A display name may contain at most 128 Unicode characters and must not contain control characters. Invalid names return `400 invalid_display_name`.

A new key value receives a new stable identifier. Re-adding an identical soft-deleted key restores the previous record and reuses its identifier. Creating an active duplicate returns `409 api_key_exists`.

Successful response:

```json
{
  "api_key": {
    "id": 1,
    "api_key_id": 1,
    "key_type": "public",
    "auth_id": null,
    "api-key": "client-key-1",
    "api_key": "client-key-1",
    "display_name": "Production key",
    "user-id": 1,
    "user_id": 1,
    "channels": [1],
    "model_groups": [2]
  }
}
```

### PUT `/access/api-keys`

Replaces the complete client API key list.

Input can be a raw string array:

```json
["client-key-1", "client-key-2"]
```

or:

```json
{ "items": ["client-key-1", "client-key-2"] }
```

Structured entries are also accepted. Wrapper keys can be `items`, `api-keys`, `api_keys`, or `api_key_entries`:

```json
{
  "api_key_entries": [
    {
      "api_key": "client-key-1",
      "display_name": "Production key",
      "user_id": 1,
      "channels": [1],
      "model_groups": [2]
    }
  ]
}
```

Entry fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `api_key` | string | conditionally | Client API key. Aliases: `api-key`, `key`, `value`. |
| `display_name` | string or null | no | Optional display name, up to 128 Unicode characters with no control characters. Omit it to preserve the name of an unchanged key; send an empty string or `null` to clear it. |
| `user_id` | integer or null | no | Bound `user.id`. Alias: `user-id`. Omit it to preserve an unchanged key's owner; send `0` or `null` to clear the binding. |
| `channels` | array of integer | no | Channel group IDs. Omit it to preserve an unchanged key's channel bindings. |
| `model_groups` | array of integer | no | Model group IDs. Alias: `model-groups`. Omit it to preserve an unchanged key's model-group bindings. |

If `user_id` references a missing user, the API returns `404 user_not_found`.

`PUT` is a replacement of the ordinary key list with last-write-wins semantics. When the same key appears more than once, the last entry is used. `id` and `api_key_id` are response-only for this operation and are ignored in structured input. Unchanged key values preserve their identifiers, omitted ordinary keys are soft-deleted, omitted dedicated and private pool keys are retained, and new values receive new identifiers unless they restore an identical soft-deleted value. For an existing key value, including a soft-deleted record being restored, omitting `display_name`, `user_id`, `channels`, or `model_groups` preserves the corresponding stored value; this also keeps raw string entries backward compatible. A key value with no existing record uses empty defaults for omitted fields.

`If-Match` is optional for backward compatibility. When supplied, Home verifies one or more strong ETags atomically against the current collection ETag; a stale, weak, wildcard, or malformed validator returns `412 api_keys_precondition_failed` without changing any key. Omitting `If-Match` retains the legacy unconditional replacement behavior. An explicit empty array (`[]`, or one supported wrapper containing `[]`) deletes only ordinary keys. Dedicated keys are revoked with their credentials. Users revoke pool keys separately. `null`, null/blank/invalid entries, missing key values, conflicting key aliases, or multiple wrapper aliases return `400` without changing the collection. `POST`, `PUT`, and `PATCH` request bodies are limited to 1 MiB; oversized requests return `413 request_body_too_large`.

Successful response:

```json
{ "status": "ok" }
```

### PATCH `/access/api-keys`

Updates one client API key. Stable `id` / `api_key_id` selection is preferred. Legacy `index`, `old/new`, and raw-key selectors remain available for compatibility and are resolved to one database record before the update is applied. When `old/new` is used and the old value does not exist, `new` is created atomically. This route can also update `display_name`, `user_id`, `channels`, and `model_groups` for an existing API key.

ID update:

```json
{
  "id": 1,
  "value": {
    "api_key": "new-key",
    "display_name": "Production key",
    "user_id": 1,
    "channels": [1],
    "model_groups": [2]
  }
}
```

Binding-only updates can select the record by ID without resending the key value:

```json
{ "api_key_id": 1, "channels": [1] }
```

Display-name-only updates do not rotate the key or change its ownership and group bindings:

```json
{ "api_key_id": 1, "display_name": "Primary production key" }
```

Send an empty string or `null` to clear the display name:

```json
{ "api_key_id": 1, "display_name": null }
```

Index update:

```json
{ "index": 0, "value": "new-key" }
```

Old/new update:

```json
{ "old": "old-key", "new": "new-key" }
```

Binding update:

```json
{
  "api_key": "client-key-1",
  "user_id": 1,
  "channels": [1],
  "model_groups": [2]
}
```

Clear user binding:

```json
{ "api_key": "client-key-1", "user_id": 0 }
```

Fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | conditionally | Preferred stable API key identifier. Alias: `api_key_id`, `api-key-id`. |
| `index` | integer | conditionally | Zero-based index. |
| `value` | string or `APIKeyEntry` | conditionally | New value paired with `id` or `index`. Structured entries are accepted. |
| `old` | string | conditionally | Old key to find. |
| `new` | string | conditionally | New key; appended when `old` is not found. |
| `api_key` | string | conditionally | Legacy raw-key target. When supplied with `id`, it must match the selected record. Aliases: `api-key`, `key`. |
| `display_name` | string or null | no | Replacement display name, up to 128 Unicode characters with no control characters. Surrounding whitespace is trimmed; an empty string or `null` clears it. |
| `user_id` | integer or null | no | Bound `user.id`. Alias: `user-id`; `0` or `null` clears the binding. |
| `channels` | array of integer | no | Channel group IDs. |
| `model_groups` | array of integer | no | Model group IDs. Alias: `model-groups`. |

Successful response:

```json
{
  "api_key": {
    "id": 1,
    "api_key_id": 1,
    "key_type": "public",
    "auth_id": null,
    "api-key": "client-key-1",
    "api_key": "client-key-1",
    "display_name": "Primary production key",
    "user-id": 1,
    "user_id": 1,
    "channels": [1],
    "model_groups": [2]
  }
}
```

### DELETE `/access/api-keys`

Deletes one client API key. Stable ID selection is preferred; index and value selectors remain available for compatibility.

Query parameters:

| Query | Type | Description |
| --- | --- | --- |
| `id` | integer | Preferred stable API key identifier. Aliases: `api_key_id`, `api-key-id`. |
| `index` | integer | Delete the key at this zero-based index. |
| `value` | string | Delete the key whose trimmed value matches. |
| `api_key` | string | Alias of `value`. |
| `api-key` | string | Alias of `value`. |
| `key` | string | Alias of `value`. |

Example response:

```json
{ "status": "ok" }
```

Unknown IDs return `404 api_key_not_found`. If an ID and key selector are both supplied but identify different records, the API returns `400 invalid_api_key_selector`.

## Billing

All paths in this section are relative to the Management API base URL, for example `/v8/management/billing/overview` or `/v8/management/proxy/proxy-pools`. They are not `/user` routes and require the management key.

Only `/billing/overview`, `/billing/charges`, and `/billing/balance-records` parse `from` and `to` as `YYYY-MM-DD`, RFC3339, or Unix seconds. All three routes use the half-open interval `[from,to)`: `from` is included and `to` is excluded. The optional `timezone` parameter is a reporting-timezone override and must be an IANA timezone name. When omitted, the routes use `/billing/settings.report_timezone`, which defaults to `UTC`. Date-only values use calendar dates in the applied reporting timezone, and a date-only `to` is normalized to the next local midnight so the whole ending day remains included across DST transitions. Explicit timestamps are exact exclusive boundaries and are not shifted or expanded by the reporting timezone. `/billing/overview` also uses the applied reporting timezone for `range` calendar dates and `daily_trend` buckets, so one natural day is not split at UTC midnight. The reporting timezone only controls query boundaries and report grouping; it never reprices immutable charges, changes price snapshots, or mutates user balances. Pagination with `limit` and `offset` applies only to `/billing/charges` and `/billing/balance-records`; those routes use `limit` default `50`, max `200`, and normalize negative `offset` values to `0`. `/billing/model-prices` supports only `provider`, `model`, and `enabled` query parameters. `/proxy/proxy-pools` currently does not parse query parameters.

Unsupported timezone names return `400 invalid_timezone`. A `from` value after `to` returns `400 invalid_time_range`.

### GET `/billing/overview`

Returns an administrator billing summary.

Query parameters:

| Parameter | Type | Description |
| --- | --- | --- |
| `from` | string | Optional start time: `YYYY-MM-DD`, RFC3339, or Unix seconds. |
| `to` | string | Optional exclusive end time. Date-only values include the full ending day in `timezone` by using the next local midnight. |
| `timezone` | string | Optional IANA reporting-timezone override for date-only boundaries, response range dates, and daily trend buckets. Defaults to `/billing/settings.report_timezone`. |
| `user` | string | Optional username, user text, or user ID filter. Aliases: `user_text`, `username`. |
| `user_id` | integer | Optional exact user ID filter. Alias: `uid`. |
| `provider` | string | Optional provider filter. |
| `model` | string | Optional model filter. |

Response fields:

| Field | Type | Description |
| --- | --- | --- |
| `range` | object | Applied calendar `from`/`to`, exact UTC `from_at`/`to_at_exclusive`, and `timezone`. Exact boundaries are `null` when the corresponding query boundary is omitted. |
| `total_charge_amount` | number | Total charged amount. |
| `total_recharge_amount` | number | Total recharge amount. |
| `total_deduct_amount` | number | Total manual deduction amount. |
| `total_balance` | number | Current total user balance. |
| `request_count` | integer | Number of charged requests. |
| `input_tokens` | integer | Total input tokens. |
| `output_tokens` | integer | Total output tokens. |
| `cache_tokens` | integer | Total cache tokens. |
| `active_user_count` | integer | Number of users with charges in the range. |
| `daily_trend[]` | array | Daily charge amount and request count grouped in `range.timezone`. |
| `top_users[]` | array | Top users with `id`, `label`, `amount`, and `request_count`. |
| `top_models[]` | array | Top models with `id`, `label`, `amount`, and `request_count`. |
| `top_providers[]` | array | Top providers with `id`, `label`, `amount`, and `request_count`. |

### GET `/billing/charges`

Charge queries normalize `input_tokens` and `output_tokens` at read time. When the associated usage has v2 token accounting with `complete` quality, input includes uncached input, cache reads, and cache writes; output includes non-reasoning and reasoning tokens. Pending backfills, non-complete accounting, and missing usage retain the original charge snapshot counters. This presentation conversion does not rewrite stored records or change amounts, price snapshots, balances, or price-band selection. `/billing/overview` sums input and output using the same per-charge rule; `cache_tokens` is unchanged.

Admin charge responses also include `cache_read_tokens` and `cache_write_tokens`. They carry the canonical cache read/write buckets when the associated usage has v2 token accounting with `complete` quality (zero included), and are `null` otherwise. Clients should fall back to the combined `cache_tokens` counter when either value is `null` instead of assuming a split.

Lists billing charge records with administrator context. Responses expose user ID, masked API-key metadata, price snapshot, matched price rule, request ID, endpoint, and `balance_before`/`balance_after`. Billing charge responses never expose raw API keys.

Query parameters:

| Parameter | Type | Description |
| --- | --- | --- |
| `from` | string | Optional start time: `YYYY-MM-DD`, RFC3339, or Unix seconds. |
| `to` | string | Optional exclusive end time. Date-only values include the full ending day in `timezone` by using the next local midnight. |
| `timezone` | string | Optional IANA reporting-timezone override for date-only boundaries. Defaults to `/billing/settings.report_timezone`. |
| `user` | string | Optional username, user text, or user ID filter. Aliases: `user_text`, `username`. |
| `user_id` | integer | Optional exact user ID filter. Alias: `uid`. |
| `provider` | string | Optional provider filter. |
| `model` | string | Optional model filter. |
| `cost_diagnostic` | string | Optional zero-cost diagnostic filter: `unpriced_model`, `zero_price`, or `any` for every flagged charge. |
| `auth_index` | string | Optional exact serving-credential filter. |
| `limit` | integer | Optional page size. Default `50`, max `200`. |
| `offset` | integer | Optional page offset. Negative values normalize to `0`. |

For legacy charges with an empty diagnostic, `matched_price_rule = default:zero` and a zero amount, the admin list returns `cost_diagnostic: unpriced_model` and `cost_diagnostic_inferred: true`. Filters and counts include these rows. This does not change stored snapshots or charges.

Admin charge responses also include immutable charge-time fields: `billed_cache_read_tokens`, `billed_cache_write_tokens`, and `billed_reasoning_tokens` (the canonical buckets priced for complete v2 accounting, `null` for legacy accounting), and `cost_breakdown` (`{ "request": number, "items": { "<bucket>": { "tokens", "price_per_million", "cost" } }, "total": number }`). Charge amounts, balance deltas, and balances are quantized to 8 decimal places before they are stored, so `cost_breakdown.total` equals `amount`.

Admin charge responses also include `base_amount` (the list value after rule multipliers and before the user `billing_multiplier`), `billing_multiplier`, and `auth_index` (the serving credential). `amount = round(base_amount * billing_multiplier, 8)`. Summing `base_amount` by `auth_index` values each credential's output independently of customer discounts, while `amount` is the revenue actually charged. `cost_breakdown` carries the same `base_total`, `billing_multiplier`, and the applied `reasoning_effort_multiplier`.

Failed usage is billed only when the upstream reported consumed tokens (for example a client-cancelled `499` stream after the prompt was processed); such charges exclude `request_price` and per-unit surcharges and record `price_snapshot.failed_request: true` with `fail_status_code`. Failed usage without tokens is never charged. Requests to `/images/generations` or `/images/edits` bill at least one image at `image_price_per_image` when CPA omits `image_count`.

Admin charge responses include `cost_diagnostic`. It is empty for normal charges, `unpriced_model` when billable usage matched no enabled price rule (billed at $0), and `zero_price` when it matched a rule whose prices produced $0. The same value is recorded as `price_snapshot.cost_diagnostic`.

Response shape:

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

Lists administrator recharge and deduction ledger records.

Query parameters:

| Parameter | Type | Description |
| --- | --- | --- |
| `from` | string | Optional start time: `YYYY-MM-DD`, RFC3339, or Unix seconds. |
| `to` | string | Optional exclusive end time. Date-only values include the full ending day in `timezone` by using the next local midnight. |
| `timezone` | string | Optional IANA reporting-timezone override for date-only boundaries. Defaults to `/billing/settings.report_timezone`. |
| `user` | string | Optional username, user text, or user ID filter. Aliases: `user_text`, `username`. |
| `user_id` | integer | Optional exact user ID filter. Alias: `uid`. |
| `limit` | integer | Optional page size. Default `50`, max `200`. |
| `offset` | integer | Optional page offset. Negative values normalize to `0`. |

Response shape:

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

Adds a recharge ledger record and updates the user's `credits`.

Request body:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `user_id` | integer | yes | Target user ID. |
| `amount` | number | yes | Positive recharge amount. |
| `note` | string | no | Optional operator note. |

The current operator for management-key operations is `admin`.

Response:

```json
{ "status": "ok", "balance_record": { "id": "balance_xxx", "type": "recharge" } }
```

### POST `/billing/balance-records/deduct`

Adds a deduction ledger record and updates the user's `credits`.

Request body:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `user_id` | integer | yes | Target user ID. |
| `amount` | number | yes | Positive deduction amount. |
| `note` | string | yes | Required reason for the deduction. |

The current operator for management-key operations is `admin`.

Response:

```json
{ "status": "ok", "balance_record": { "id": "balance_xxx", "type": "deduct" } }
```

### GET `/billing/model-prices`

Lists model price rules.

The response always includes `price_rule_schema_version: 2`, including when `items` is empty. Rules match exact normalized service tiers before the `*` compatibility wildcard, then select the greatest `min_input_tokens` not exceeding the usage record's full prompt context (uncached input plus cache-read and cache-write tokens). Rule `provider` may be `*` to match every provider, and rule `model` may end with a single `*` to match by case-insensitive prefix (for example `gemini-3.5-*`, or `*` for every model); a `*` anywhere else is rejected with `400 invalid_body`. Model comparison is case-insensitive. Lookup tries the executed `model` and then the client-requested `alias` at each specificity level, most specific first: exact provider and exact model, exact provider and the longest matching model pattern, `*` provider and exact model, then `*` provider and the longest matching pattern. An exact alias therefore beats a model pattern. When nothing matches, the charge uses `default:zero`. `price_snapshot.price_match` records the level (`exact`, `model_pattern`, `any_provider`, or `any_provider_model_pattern`). The unpriced-model dispatch gate accepts exact and pattern rules.

Query parameters:

| Parameter | Type | Description |
| --- | --- | --- |
| `provider` | string | Optional provider filter. |
| `model` | string | Optional model filter. |
| `enabled` | boolean | Optional enabled filter. |

Model price fields:

| Field | Type | Description |
| --- | --- | --- |
| `id` | string | Model price record ID. |
| `provider` | string | Provider name. |
| `model` | string | Model name. |
| `service_tier` | string | Normalized service tier, or `*` as a compatibility wildcard. |
| `min_input_tokens` | integer | Inclusive lower bound of the context band. |
| `input_price_per_million` | number | Input-token price. |
| `output_price_per_million` | number | Output-token price. |
| `cache_read_price_per_million` | number | Cache-read token price. |
| `cache_write_price_per_million` | number | Cache-write token price. |
| `request_price` | number | Per-request price. |
| `cache_write_30m_price_per_million` | number or null | Price for 30-minute cache writes; `null` falls back to the cache-write price (or input price when that is zero). |
| `cache_write_1h_price_per_million` | number or null | Price for 1-hour cache writes; `null` falls back to the 30-minute cache-write price. |
| `cache_write_12h_price_per_million` | number or null | Price for 12-hour cache writes; `null` falls back to the 1-hour cache-write price. |
| `reasoning_price_per_million` | number or null | Price for reasoning output tokens; `null` bills them at the output price. |
| `image_input_price_per_million` | number or null | Price for image input tokens; `null` falls back to the input price. |
| `image_output_price_per_million` | number or null | Price for image output tokens; `null` falls back to the output price. |
| `audio_input_price_per_million` | number or null | Price for audio input tokens; `null` falls back to the input price. |
| `audio_output_price_per_million` | number or null | Price for audio output tokens; `null` falls back to the output price. |
| `web_search_price_per_call` | number or null | USD per web search call; `null` bills nothing. |
| `image_price_per_image` | number or null | USD per generated image; `null` bills nothing. |
| `reasoning_effort_multipliers` | object or null | Map from normalized reasoning effort to token-cost multiplier; usage whose `reasoning_effort` is absent from the map is not multiplied. |
| `source` | string | Price source. |
| `enabled` | boolean | Whether the rule is active. |
| `note` | string | Operator note. |
| `created_at` | string | Creation time. |
| `updated_at` | string | Last update time. |
| `revision` | integer | Monotonic rule revision used by import conflict detection. |

Optional dimension prices apply to sub-buckets carved out of the canonical v2 buckets, so totals never change: `cache_write_30m`/`cache_write_1h`/`cache_write_12h` come from the cache-write bucket, `image_input`/`audio_input` from uncached input, `reasoning` from output, and `image_output`/`audio_output` from non-reasoning output. Home reads the optional counters `cache_creation_30m_tokens` (alias `cache_write_30m_tokens` or `cache_details.ephemeral_30m_input_tokens`), `cache_creation_1h_tokens` (alias `cache_write_1h_tokens` or `cache_details.ephemeral_1h_input_tokens`), `cache_creation_12h_tokens` (alias `cache_write_12h_tokens` or `cache_details.ephemeral_12h_input_tokens`), `image_input_tokens`, `image_output_tokens`, `audio_input_tokens`, and `audio_output_tokens` from the usage `tokens` object or structured payload fields and clamps each to its parent bucket. When no TTL sub-bucket is set and `cache_details.ttl` names `30m`, `1h`, or `12h`, the cache-write bucket is assigned to that TTL. When CPA does not report a counter, its bucket is empty and the parent price applies. An explicit `0` bills the bucket as free; `null` never undercharges.

Per-unit surcharges use the counters `web_search_requests` (fallback `tool_usage_details.web_search_calls`) and `image_count` (fallback `tool_usage_details.image_generation_calls`), read from the usage `tokens` object or the payload top level. They are billed as `count * unit_price` items (`web_search_calls`, `images`) in `cost_breakdown`, added like `request_price`, and not scaled by `reasoning_effort_multipliers`. With no unit price configured they bill nothing.

#### Pricing expressions

`pricing_expr` (string, optional) replaces every price column of the rule, including `request_price` and the optional dimensions. An empty string clears it. Rule matching (provider, model, service tier, and `min_input_tokens`) is unchanged; `reasoning_effort_multipliers` and the user `billing_multiplier` still apply to the result.

The expression evaluates to USD per million tokens: each token variable is multiplied by a `$/1M` coefficient, so `p * 3 + c * 15` bills $3/M uncached input and $15/M output. `usd(x)` adds a fixed USD amount, for example `req * usd(0.01)` per request.

| Name | Meaning |
| --- | --- |
| `p` | Uncached text input tokens. |
| `c` | Non-reasoning text output tokens. |
| `r` | Reasoning output tokens. |
| `cr` | Cache-read tokens. |
| `cc`, `cc30m`, `cc1h`, `cc12h` | 5-minute, 30-minute, 1-hour, and 12-hour cache-write tokens. |
| `img`, `imgo` (`img_o`), `ai`, `ao`, `vi`, `vo`, `fi` | Image input, image output, audio input, audio output, video input, video output, and file/document input tokens. |
| `img_cr`, `acr` (`ai_cr`), `ct`, `apred`, `rpred` | Image cache-read, audio cache-read, cached text, accepted prediction, and rejected prediction tokens. |
| `len`, `total` | Full prompt context (`uncached + cache read + cache write`) and total (`input + output`) tokens, for conditions. |
| `req` | `1` on succeeded requests, `0` on failed requests. |
| `ws`, `wsq`, `wf`, `xs`, `ce` (`ci`), `fs`, `ds`, `mcp`, `maps`, `src`, `st` | Server-side tool counters from `tool_usage_details`: web search calls/queries, web fetch, X search, code execution, file/collections search, document search, MCP calls, Google Maps grounding chunks, sources used, and total server-side tools used. When the expression does not reference `ws`, the rule's `web_search_price_per_call` still applies. |
| `imgn` (`image_count`), `pmedia`, `cmedia`, `paudio`, `asec`, `upcost` | Generated images, prompt/completion media counts, prompt audio count (`media_counts`), audio/video seconds (`media_counts.audio_seconds`), and upstream USD cost (`cost_details`). When the expression does not reference `imgn`/`image_count`, the rule's `image_price_per_image` still applies. |
| `tier`, `upstream_tier`, `speed`, `geo`, `cache_ttl`, `img_size`, `img_res`, `img_quality`, `img_ratio`, `img_tier`, `byok`, `response_model`, `effort`, `model`, `provider`, `endpoint` | Effective service tier, upstream service tier, inference speed, inference geography, cache TTL/retention, image size/resolution/quality/aspect ratio/normalized size tier (`1k`/`2k`/`4k`), BYOK flag, upstream response model, reasoning effort, executed model, provider, and endpoint strings. String `==` and `!=` are case-insensitive. |
| `hour(tz)`, `minute(tz)`, `weekday(tz)`, `month(tz)`, `day(tz)` | Usage time in an IANA timezone literal (default `UTC`); `weekday` is `0` for Sunday. |
| `tier(name, expr)`, `fixed(x)`, `usd(x)`, `u(path)`, `s(path)` (`param(path)`), `min(...)`, `max(...)`, `abs(x)`, `ceil(x)`, `floor(x)`, `round(x)`, `contains(s, sub)` (`has(s, sub)`) | Helpers. `tier(name, expr)` records `matched_tier` in `cost_breakdown`; `fixed(x)` bills `req * usd(x)`; `u(path)` and `s(path)` read numeric/string fields from the usage payload. Optional `v1:` prefix is accepted. |

Operators are `+ - * /`, comparisons, `&& || !`, and `cond ? a : b`. Example: `len > 200000 ? p * 6 + c * 22.5 + cr * 0.6 : p * 3 + c * 15 + cr * 0.3`. Peak pricing example: `(hour('Asia/Shanghai') >= 9 && hour('Asia/Shanghai') < 18 ? 1 : 0.5) * (p * 2 + c * 8)`.

Cached text (`ct`) is carved out of the cache-read bucket and clamped to its remaining tokens after image/audio cache reads, preventing double billing. Unreferenced token buckets fold into their parent before evaluation so no reported token is dropped: `ct` into `cr`, `cc12h` into `cc1h` (or `cc`), `cc1h` into `cc`, `cc`, `cr`, `img`, and `ai` into `p`, and `imgo`, `ao`, and `r` into `c`. To bill a bucket as free, reference it explicitly, for example `cr * 0`. Saving validates syntax, variable and function names, timezone literals, and a sample evaluation that must return a finite non-negative number; invalid expressions return `400 invalid_body`. If evaluation fails at charge time (for example division by zero), Home bills with the rule's price columns and sets `cost_diagnostic: pricing_expr_error` with `cost_breakdown.expression_error`. Successful charges record `price_snapshot.pricing_expr`, `cost_breakdown.pricing_expr`, the folded token counts as `expr:<name>` items, and the result as the `expression` item. User price ladders include `pricing_expr` on rungs that use it.

### POST `/billing/model-prices`

Creates a model price rule. Omitted price values default to `0`, and `enabled` defaults to `true`.

Request body fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `provider` | string | yes | Provider name. |
| `model` | string | yes | Model name. |
| `service_tier` | string | no | Exact tier or `*`; defaults to `*`. `auto`, `default`, and `standard` normalize to the local `standard` tier. |
| `min_input_tokens` | integer | no | Non-negative inclusive context-band lower bound; defaults to `0`. |
| `input_price_per_million` | number | no | Non-negative input-token price. |
| `output_price_per_million` | number | no | Non-negative output-token price. |
| `cache_read_price_per_million` | number | no | Non-negative cache-read token price. |
| `cache_write_price_per_million` | number | no | Non-negative cache-write token price. |
| `request_price` | number | no | Non-negative per-request price. |
| `cache_write_30m_price_per_million` | number or null | no | Optional non-negative 30-minute cache-write price. On `PATCH`, `null` clears it. |
| `cache_write_1h_price_per_million` | number or null | no | Optional non-negative 1-hour cache-write price. On `PATCH`, `null` clears it. |
| `cache_write_12h_price_per_million` | number or null | no | Optional non-negative 12-hour cache-write price. On `PATCH`, `null` clears it. |
| `reasoning_price_per_million` | number or null | no | Optional non-negative reasoning-output price. On `PATCH`, `null` clears it. |
| `image_input_price_per_million` | number or null | no | Optional non-negative image-input price. On `PATCH`, `null` clears it. |
| `image_output_price_per_million` | number or null | no | Optional non-negative image-output price. On `PATCH`, `null` clears it. |
| `audio_input_price_per_million` | number or null | no | Optional non-negative audio-input price. On `PATCH`, `null` clears it. |
| `audio_output_price_per_million` | number or null | no | Optional non-negative audio-output price. On `PATCH`, `null` clears it. |
| `web_search_price_per_call` | number or null | no | Optional non-negative USD per web search call. On `PATCH`, `null` clears it. |
| `image_price_per_image` | number or null | no | Optional non-negative USD per generated image. On `PATCH`, `null` clears it. |
| `reasoning_effort_multipliers` | object | no | Optional map from reasoning effort (case-insensitive, for example `xhigh`) to a non-negative token-cost multiplier. The request price is not multiplied. On `PATCH`, `{}` clears it. |
| `pricing_expr` | string | no | Optional pricing expression that replaces the price columns. See Pricing expressions. On `PATCH`, `""` clears it. |
| `source` | string | no | Price source such as `manual`. |
| `enabled` | boolean | no | Whether the rule is active. Defaults to `true`. |
| `note` | string | no | Operator note. |

Response:

```json
{ "status": "ok", "model_price": { "id": "price_xxx", "provider": "openai", "model": "gpt-4.1-mini" } }
```

### PATCH `/billing/model-prices/:id`

Partially updates a model price rule and preserves unspecified fields. The request body accepts the same fields as `POST /billing/model-prices`.

Response:

```json
{ "status": "ok", "model_price": { "id": "price_xxx", "enabled": false } }
```

### DELETE `/billing/model-prices/:id`

Soft-deletes a model price rule.

Input: no body.

Response:

```json
{ "status": "ok" }
```

### GET `/billing/settings`

Returns the DB-backed billing policy. `model_source` is `request` by default and may be `request` or `response` (`request` matches the requested/routed model first and falls back to `response_model`; `response` matches `response_model` first and falls back to the request model). `service_tier_source` is `request` by default and may be `request` or `response`. `report_timezone` is a supported IANA timezone and defaults to `UTC`; it is the default calendar timezone for Management Billing reports when a request does not provide a `timezone` override. Changing it affects future report boundaries and grouping only. It does not reprice historical charges, rewrite price snapshots, or change balances. In either tier-source mode, `auto`, `default`, and `standard` match the local Standard price tier.

`allow_unpriced_models` defaults to `true`, including after upgrading from a version that did not enforce the setting. PATCH it to `false` to skip unpriced routes for user-owned API keys, including ACP plugins. Each candidate must have an enabled price rule matching its provider and either the upstream model or the requested alias, regardless of service tier or context band. Price matching ignores thinking suffixes on model IDs and aliases. Unpriced routes do not contribute to cooldown or retry timing. Invalid stored billing settings cause an error rather than restoring defaults. If all candidates are unpriced, dispatch returns `model_not_found` (`model <id> has no configured price`). A rule whose prices are all zero counts as configured, so explicitly free models remain callable. API keys that are not owned by a user are not gated. Set it to `true` to allow unpriced models; their charges are recorded at $0 with `cost_diagnostic: unpriced_model`.

```json
{ "model_source": "request", "service_tier_source": "request", "report_timezone": "UTC", "allow_unpriced_models": true }
```

### PATCH `/billing/settings`

Partially updates billing settings. All fields are optional. In `response` mode, a missing response tier falls back to the request tier and records that fallback in the charge price snapshot. Invalid tier-source values or unsupported timezone names return `400 invalid_body`.

```json
{ "model_source": "request", "service_tier_source": "response", "report_timezone": "Asia/Shanghai" }
```

OpenAI defines an omitted `service_tier` as `auto`; `auto` is represented internally by Home and is not a literal Codex backend request value. See the [OpenAI pricing page](https://developers.openai.com/api/docs/pricing) and [Responses Create reference](https://developers.openai.com/api/reference/resources/responses/methods/create). Home stores the request `service_tier` and optional upstream `response_service_tier` so later billing policy can switch sources without re-ingesting usage. The default `request` source bills from the outbound tier CPA reports as `effective_service_tier` (the tier in the final upstream request after CPA config overrides) and falls back to `service_tier` (client-requested tier) when the payload omits it, so a request CPA upgraded to `priority` bills as priority and one CPA downgraded bills at the lower tier. Snapshots record it as `outbound_service_tier`. In `response` mode, Home uses `response_service_tier` when present and falls back to the request tier when the upstream omits it. `auto`, `default`, and `standard` map to the local Standard price tier; configure `flex` or `priority` rules when those tiers are used.

Charge `price_snapshot` audit data includes `requested_service_tier`, optional `response_service_tier`, `service_tier_source`, `effective_service_tier`, `response_tier_fallback`, `matched_service_tier`, `min_input_tokens`, `context_input_tokens`, and `price_model_source` (`model` or `alias`, omitted when no rule matched). Context-band selection uses `context_input_tokens`, the full prompt context including cache-read and cache-write tokens, so Anthropic usage with large cache hits selects the same band as an equivalent uncached prompt. In the OpenAI Responses protocol, `input_tokens` includes both cache-read and cache-write tokens. Home removes cache-read tokens from ordinary input before applying the cache-read price. When `cache_write_price_per_million` is positive, Home also removes cache-write tokens from ordinary input before applying that separate price; when the price is zero or omitted, those cache-write tokens remain billed as ordinary input. In the Anthropic Messages protocol, `input_tokens`, `cache_read_input_tokens`, and `cache_creation_input_tokens` are independent buckets, so Home prices them independently without subtracting either cache bucket from input. Cache-field compatibility backfills update usage counters only; existing immutable `billing_charge` snapshots and balances are not repriced automatically, so historical corrections require an explicit audited balance adjustment.

### POST `/billing/model-prices/import/preview`

OpenRouter time-based pricing expressions retain image/audio, reasoning, and cache-write TTL token prices in every branch. Optional token prices use their parent rate when unset and remain free when explicitly zero, including when another branch configures the same dimension.

Creates a server-side, immutable model-price import preview from `source` (`"models.dev"`, `"openrouter"`, `"litellm"`, or `"auto"`). The server fetches and pins the source snapshot or parses an inline `catalog_json`. Clients provide `targets` or set `auto_discover: true`. Discovery combines stored usage and price rules, Copilot and Devin static catalogs, per-credential billing identities (including Devin plugin and legacy routes), and published ACP routes. Each ACP target uses the plugin ID as its provider and the full registered model ID, even before the first request. Clients can also specify matching policy, aliases, row multipliers, and source-match overrides. Invalid request-controlled input returns `422 invalid_import_preview`, a catalog fetch failure returns `502 models_dev_fetch_failed`, and an internal preview persistence failure returns `500 billing_import_preview_failed`. A successful response contains `preview_id`, `preview_revision`, source provenance, `generated_at`, `expires_at`, explicit `atomic: true`, rows, and an exact summary.

Optional `policy.include_cache_prices` defaults to `true`. With `false` the preview keeps the original rates in `official`, sets both final cache rates to zero, and clears the 30m, 1h and 12h overrides on apply. As for manual rules, zero cache-write prices use the ordinary input rate. All-zero rows still follow `include_zero_cost`. Expression rows require review (`cache_exclusion_with_expression`) and cannot be applied with cache exclusion. Invalid inline catalog formats return `422 invalid_import_catalog`.

Auto-discovery accepts up to 10,000 distinct targets across all sources. If the combined set exceeds this limit, Home returns `422 import_target_limit_exceeded` before fetching the pricing catalog and creates no preview. Submit explicit `targets` in smaller batches instead.

Preview targets currently describe only the wildcard base rule (`service_tier: "*"`, `min_input_tokens: 0`); other target scopes are rejected rather than silently rewritten. A matched row includes official prices, final multiplied prices, the exact `write_rule`, optional complete `existing_rule` snapshot with `revision`, and a machine-readable reason. Models.dev context bands create distinct wildcard rows at their inclusive lower bounds. `row_multipliers` apply to the exact returned row key, including a context-band key. Cache-read and cache-write prices are imported from the pinned catalog snapshot. When a cost object has an input price but omits `cache_read` or `cache_write`, Home derives the missing price as `input * 0.1` or `input * 1.25`, respectively; explicit values, including zero, are preserved. Unsupported dimensions, malformed or invalid prices/bands, duplicate bands, or a tier that omits a price dimension configured by its base rule make the whole target non-applicable; the server never imports a potentially undercharged subset.

`policy.overwrite_mode` is `missing`, `sync`, or `all`. `missing` creates only absent rules, `sync` may update prior `source=sync` rules, and `all` may overwrite manual/default rules. Preview rows requiring an overwrite use action `overwrite` and require confirmation on apply.

### POST `/billing/model-prices/import/apply`

Applies selected rows from a preview in one database transaction. The body contains `preview_id`, `preview_revision`, non-empty unique `selected_keys`, `confirm_overwrite`, and `idempotency_key`; the same key may also be sent in the `Idempotency-Key` header and must match when both are present.

The server rejects an expired preview with `410`, a revision mismatch with `412`, changed existing rules (including a concurrent create of the same identity) with `409`, and invalid selections, policy confirmation, or idempotency-key reuse with a different request with `422`. Replaying an equivalent request with the same idempotency key returns the original immutable operation result without additional writes. A successful synchronous response is `200` with `operation_id`, `preview_id`, `status: "applied"`, `atomic: true`, `applied_at`, summary, and a result for every selected row. Every successful row includes its non-empty `resource_id`. Expired previews are retained for up to 24 hours for diagnostics, and completed operation results for up to 30 days; both are cleaned during later preview creation.

### GET `/billing/model-prices/import/operations/:id`

Returns the persisted immutable operation result for an import apply. Unknown operation IDs return `404`. The current implementation completes apply synchronously; therefore returned terminal status is `applied` rather than `pending` or `running`.

### GET `/billing/settings/diagnostics`

Returns bounded billing-tier evidence derived from stored usage: `supported`, `window_start`, `window_end`, `eligible_requests`, `response_tier_requests`, `fallback_requests`, and optional `last_response_tier_at`. Eligible requests are the recent records that contain a request service tier; fallback requests are eligible records without a response service tier. This endpoint reports observed payload data only; it does not infer response-tier coverage.

### GET `/proxy/proxy-pools`

Lists proxy pool records.

Only `scope=global` is supported. Positive-capacity SOCKS5 proxies are shared by public and private credentials, one slot per credential. See [private credentials and fixed proxies](#private-credentials-and-fixed-proxies) for capacity fields and batch operations.

Response:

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

Creates a proxy pool record. `enabled` defaults to `true` when omitted. `scope` is only `global`.

Request body fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | yes | Display name. |
| `proxy_url` | string | yes | Proxy URL to store and test. |
| `max_users` | integer | no | Defaults to four credentials for valid SOCKS5 and SOCKS5H proxies. HTTP and HTTPS proxies only support 0. A PATCH that omits this field keeps the current limit. |
| `enabled` | boolean | no | Whether the record is enabled. Defaults to `true`. |
| `scope` | string | no | Only `global` is supported. |
| `priority` | integer | no | When eligible proxies have equal load, higher priority wins. |
| `note` | string | no | Operator note. |

Response:

```json
{ "status": "ok", "proxy_pool": { "id": "proxy_xxx", "scope": "global", "enabled": true } }
```

### PATCH `/proxy/proxy-pools/:id`

Partially updates a proxy pool record and preserves unspecified fields.

Request body: any subset of the `POST /proxy/proxy-pools` fields.

Response:

```json
{ "status": "ok", "proxy_pool": { "id": "proxy_xxx", "enabled": false } }
```

Missing records return:

```json
{ "error": "proxy_pool_not_found", "message": "record not found" }
```

### DELETE `/proxy/proxy-pools/:id`

Deletes an unassigned proxy. Active bindings or reservations return `409 proxy_in_use`.

Input: no body.

Response:

```json
{ "status": "ok" }
```

Missing records return `proxy_pool_not_found`.

### POST `/proxy/proxy-pools/:id/test`

Tests a stored proxy pool record. When the item exists and the test completes, the endpoint returns `200` with `result: "passed"` or `result: "failed"` and updates `last_tested_at` and `last_test_result` on the record.

Input: no body.

Response:

```json
{
  "status": "ok",
  "result": "passed",
  "message": "proxy test returned HTTP 204"
}
```

Missing records return:

```json
{ "error": "proxy_pool_not_found", "message": "record not found" }
```

## Upstream API-key Configuration

Upstream provider keys are configured through the v8 config tree. They are distinct from client access keys managed by `/access/api-keys`.

| Config path | Credential provider |
| --- | --- |
| `/config/api-keys/gemini` | `gemini` |
| `/config/api-keys/interactions` | `gemini-interactions` (native Google Interactions) |
| `/config/api-keys/vertex` | `vertex` (API key) |
| `/config/api-keys/codex` | `codex` |
| `/config/api-keys/claude` | `claude` |
| `/config/api-keys/xai` | `xai` |
| `/config/api-keys/meta` | `meta` |
| `/config/api-keys/openai-compatibility` | `openai-compatible-<lowercase group name>` (e.g. `openai-compatible-copilot`) |

All paths support `GET`, `PUT`, `PATCH`, and `DELETE`. `GET` returns a raw group array. `PUT` and `PATCH` replace the entire array for that family; neither appends nor patches one key by index. `DELETE` removes that family and clears its provider-key records. Send `[]` to replace it with an empty list. Removing one key requires writing the remaining complete family list with retained `id` values. These writes return `{"status":"ok","config-version":8}`.

JSON reads add a read-only `auth_index` to every key, equal to the key's credential `id`; a keyless `openai-compatibility` group carries it on the group. It is the selector `/requests/api-call` accepts as `auth_index`, matching CPA's v8 config reads. `GET /config.yaml` omits it, and writes drop `auth_index` and `auth-index` from groups and keys, so a read can be sent back unchanged.

### Native Provider Groups

Example `PUT /config/api-keys/codex` body:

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

For native providers, a group accepts `name`, `base-url`, `keys`, and the shared fields below. `base-url` belongs to the group and is rejected inside a key. `keys` is required and must be an array of objects. Provider-specific options belong on each key, not on the group. Field support still depends on the provider's credential type.

| Shared field | Type | Meaning |
| --- | --- | --- |
| `priority` | integer | Higher-priority eligible credentials are selected first. |
| `prefix` | string | Optional model namespace. |
| `proxy-url` | string | Outbound proxy; `direct` explicitly bypasses a configured proxy. |
| `headers` | object of strings | Complete upstream header map. |
| `models` | array | Provider-specific model definitions and aliases. |
| `excluded-models` | string array | Model exclusion patterns. |
| `disable-cooling` | boolean | Explicit `true`/`false` overrides Home's global cooling policy. |
| `request-retry` | integer | Additional retry rounds; `0` disables additional rounds, negative values use the global fallback. |
| `request-scoped-errors` | rule array | Per-credential error rules for Gemini/Interactions, Claude, Codex, xAI, and Meta; not a Vertex API-key field. |

A missing or `null` per-key shared field inherits the group value, then that field's runtime fallback. Explicit `false`, `0`, `""`, `[]`, and `{}` override inheritance where supported. Maps and lists replace the inherited value as a whole; headers are not merged with group headers. Home persists effective credential settings, so readback can materialize inheritance and generate one native group per credential. Do not depend on group names, ordering, or the original `null` spelling surviving a save.

`api-key` identifies the upstream secret. `id` is the canonical immutable credential UUID returned on reads and exports; `uuid` remains an input-only alias normalized to `id`. Keep `id` when changing routing fields or secrets to preserve credential identity. Native keys do not accept the operational `disabled` field through the config schema. `/credentials/status` applies to OAuth/file credentials, while OpenAI-compatible groups support their own `disabled` flag.

### Weights and Weighted Routing

Set `routing.strategy` to `weighted-round-robin` to enable weighted credential selection. `round-robin` and `fill-first` remain supported. Weight is applied among eligible credentials after routing/priority/availability filtering; it does not override model restrictions, concurrency limits, or cooldowns.

Each key can specify integer `weight`; omission defaults to `1`, the maximum is `1000000`, and non-positive values exclude the credential only while weighted routing is active. Weight belongs to each key, not to the group. Explicit `null`, strings, and fractional values are invalid in config key lists. OAuth/file credentials can carry a top-level numeric `weight` in their uploaded auth JSON.

With `routing.session-affinity` enabled, sticky requests (including parent-session inheritance) also consume weighted credits without moving existing bindings; new or reselected sessions favor under-served credentials. Each eligible credential set keeps separate credits across priority tiers, allowlists, retry exclusions, and cooldown subsets; returning to a set resumes its retained credits. Sticky accounting uses available peers in the bound credential's priority tier, and pinned requests account against the eligible pool before pinning within the pinned credential's priority tier, so a lower-priority binding never changes the ratio among higher-priority credentials.

Settled credits are capped at ±32 times the pool's total weight, so request ratios are approximate rather than guaranteed. Sticky requests retain their binding but skip reservation/accounting when their full credit delta cannot fit the cap; new sessions continue earning credit and repaying debt so excessive sticky traffic does not starve smaller-weight peers. Concurrent selections see pending allocations. Committed balances may temporarily exceed the cap while reservations remain in flight; offsets stay intact until the pool settles, including a final rollback. Successful binding/admission confirms the reservation; failure or retry releases it without consuming committed credits.

Credits remain local to each Home process and reset on restart, selector replacement, or bounded pool-cache eviction; changing weights resets that pool's credits and invalidates its pending reservations. Shared database bindings are unchanged.

### Provider-specific Key Options

| Field | Provider | Meaning |
| --- | --- | --- |
| `disable-codex-cloaking` | Codex | Optional boolean controlling Codex identity headers for this API-key credential. |
| `http-to-websockets` | Codex | Sends HTTP requests over an upstream WebSocket. Disabled by default. |
| `websockets` | Codex, xAI | Enables Responses WebSocket transport. |
| `alpha-search` | Codex | Allows `/v1/alpha/search` through the configured upstream `/alpha/search`. |
| `cloak` | Claude | Object with `mode`, `strict-mode`, `sensitive-words`, `sensitive-words-replace`, `sensitive-patterns-replace`, and `cache-user-id`. |
| `experimental-cch-signing` | Claude | Retained for compatibility; signing is automatic on supported direct upstreams. |
| `rebuild-mid-system-message` | Claude | Rebuilds system messages found in the conversation body. |
| `native-tool-search` | Claude | Trusts a custom base URL with Anthropic native tool search (`defer_loading` + `tool_reference`) for Codex `tool_search`; official `api.anthropic.com` keys use it automatically. Requires `upstream.claude.tool-search: true`. |
| `fingerprint-profile` | Claude | Optional fingerprint profile such as `claude-code-cli`; empty leaves the caller's profile in control. |
| `request-scoped-errors` | Gemini/Interactions, Claude, Codex, xAI, Meta | Overrides inherited request-scoped error rules. |

Gemini/Interactions accepts an API key or a non-empty group base URL. Vertex sends `api-key` as `x-goog-api-key`. Native xAI requires a base URL, normally `https://api.x.ai/v1`; its usage is reported under `provider=xai` through usage, aggregates, billing, and `/observability/usage/api-keys`.

### OpenAI-compatible Groups

`api-keys.openai-compatibility[]` preserves the compatibility-provider schema, with `keys` replacing the legacy `api-key-entries`. Group fields include `name`, `base-url`, `priority`, `disabled`, `prefix`, `models`, `headers`, `disable-cooling`, `request-retry`, `request-scoped-errors`, and `support-prompt-cache-key`. Individual keys accept `id`/input-only `uuid`, `api-key`, `proxy-url`, and `weight`; native-provider shared-field overrides are not available on these individual key entries. An empty `keys` list uses the existing keyless fallback-credential behavior, whose identity is the group's `id`.

Keep the configured group name unchanged. Routing, dispatch, and model billing targets use the namespaced provider key; an existing `openai-compatible-` prefix is not repeated. The empty or reserved `openai-compatibility` name uses `openai-compatibility`. Before upgrading a shared database to version 21, stop all older Home nodes so they cannot write back bare keys. The migration preserves credential IDs and model aliases. Review price rules keyed by a bare group name: they are not automatically reassigned to the compatibility group.

Example `PUT /config/api-keys/openai-compatibility` body:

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

### Model and Error-rule Fields

| Model field | Scope | Meaning |
| --- | --- | --- |
| `name`, `alias` | All families | Upstream identifier and client-facing alias. |
| `display-name`, `force-mapping` | All families | Catalog display label; optional response model rewriting to the mapped upstream name. |
| `thinking` | All families | Explicit thinking capability: `min`, `max`, `zero-allowed`, `dynamic-allowed`, `levels`, `modes`. Config-tree JSON uses these YAML-style hyphenated names; operational model JSON uses `zero_allowed` / `dynamic_allowed`. |
| `max-context-length` | All families | Positive configured context limit, published as model `context_length`. |
| `is-compat` | All except Vertex | Executor compatibility option for retaining thinking blocks with empty signatures; not a model-catalog response field. |
| `support-configuration-update` | Codex | Enables Responses `configuration_update` for this configured model; defaults to `false`. |
| `image` | OpenAI compatibility | Marks an image model, published with type `openai-image`. |
| `input-modalities`, `output-modalities` | OpenAI compatibility | Explicit modality lists exposed by the model catalog. |
| `use-max-completion-tokens` | OpenAI compatibility | Selects the `max_completion_tokens` upstream parameter. |

`thinking.levels` and `thinking.modes` are trimmed, lowercased, and deduplicated independently. In `levels`, `none` enables zero-budget support and `auto` enables dynamic-budget support. `modes` lists client work modes such as `ultra` and `persistent`, not ranked effort levels. Home forwards the declared modes in both the model catalog and dispatch metadata; CPA handles client compatibility and request validation.

Explicit `thinking` and positive context limits survive credential persistence and appear in model/dispatch metadata. OpenAI-compatible non-image models retain the default `low`, `medium`, `high` levels when thinking is omitted; image models do not receive that default.

Request-scoped rules use the exact field spelling `match-regexr`:

```json
[
  { "status": 400, "match": ["invalid request"], "action": "stop" },
  { "status": 429, "match-regexr": ["rate.*limit"], "action": "continue-and-cooldown" }
]
```

Supported actions are `stop`, `stop-and-cooldown`, `continue`, and `continue-and-cooldown`. API keys use group/key `request-scoped-errors`; OAuth uses the provider-keyed map at `/config/oauth/request-scoped-errors`.

## Auth Files and OAuth

### GET `/credentials`

Lists OAuth/file-backed credentials.

The list includes public and private credentials by default. Combine `ownership` (`public` or `private`), `user_id`, `proxy_id`, `provider` (case-insensitive), and `status` to narrow the results. Entries are sorted by `name` in ascending order. Entries with the same name keep their database row ID order.

Download, status changes, field updates, deletion, and refresh apply the same query filters before selecting a credential.

- `proxy_id` matches each credential's `effective_proxy_id`. This includes public credentials whose configured or inherited proxy matches a pool entry. If a user has credentials on multiple proxies, only those on the selected proxy match. Use `ownership=private` for private bulk deletion. Without it, bulk deletion only affects public credentials.
- Prefer the returned `id` for a single action. An explicit ID outside the filtered list returns `404` without falling back to a filename. If a name matches multiple entries, the request returns `409 ambiguous_credential_name`. Retry with the ID.
- Where supported, query `index` is the zero-based position in the current filtered list. Use the same filters as the list request. A private target without `ownership=private` returns `400 private_ownership_required`. Use an ID if the list may have changed.
- Invalid ownership, repeated query parameters, conflicting values for aliases of the same selector, invalid indexes, and combining an index with another selector return `400`.

Example response:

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

Editable metadata is projected with each list item so management clients can display and update
the current value without downloading the credential JSON:

| Field | Type | Description |
| --- | --- | --- |
| `prefix` | string | Model namespace prefix; empty when unset. |
| `ownership` | string | `public` or `private`. Private entries also include `user_id`, `username` and `api_key_id`. |
| `proxy_id` | string | Assigned proxy ID. Omitted for unassigned public credentials. |
| `effective_proxy_id` | string | Matching pool ID, including an explicit or inherited configuration. Empty without a match. |
| `proxy_name` | string | Name of the matching pool entry. |
| `proxy_url` | string | Source proxy URL for an unassigned public credential. Empty when unset. Omitted for private credentials and assigned public credentials. |
| `priority` | integer | Credential selection priority; omitted when unset. |
| `note` | string | Operator note; omitted when empty. |
| `websockets` | boolean | Effective runtime websocket flag. |
| `http_to_websockets` | boolean | When set, indicates whether Codex can send HTTP requests over an upstream WebSocket. |
| `disable-cooling` | boolean | Optional credential cooling override. `true` disables cooling, `false` explicitly enables it, and the field is omitted when unset so the credential inherits the global setting. |
| `request-retry` | integer | Optional credential override for additional retry rounds. `0` disables additional rounds, and the field is omitted when unset so the credential inherits the global setting. |

v8 list entries additionally expose the following fields only when an active quota plugin registered in the Home process matches. Store-installed plugins are matched only when Home loads them, for example with `plugins.configs.<pluginID>.load-in-home: true`.

| Field | Type | Description |
| --- | --- | --- |
| `supports_quota` | boolean | `true` when a quota plugin matches; otherwise omitted. |
| `quota_provider` | string | The credential provider key. |
| `quota_plugin_id` | string | Plugin ID selected by the host's two-pass precedence; use it directly in `/plugins/:id/quota`. |

Matching normalizes provider keys and excludes fused plugins; plugins may explicitly support built-in providers. Declarative `quota_probe` metadata or an available Home collector alone does not advertise plugin quota support.

### GET `/credentials/models?name=<name-or-id>`

Returns models associated with an auth file or auth ID.

Query parameters:

| Query | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | yes | Auth filename, auth ID, display name, or runtime index. |

Example response:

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

`models` contains the credential's currently registered, client-visible IDs after exclusions, OAuth aliases, and prefixes. Use it to inspect effective routing, not to construct exclusion rules.

`exclusion_models` is the current Home node's candidate snapshot before those transformations, including models already excluded. Its entries use the same shape as `models`, and their `id` values are the IDs matched by `excluded_models`. The list remains available when all candidates are excluded. It is `null` when no candidate snapshot is available (for example, a disabled credential or a provider path that does not apply credential exclusions); an empty array means a known empty catalog. Older Home versions omit this field. Clients must keep manual rule editing available and must not substitute `models` when candidates are unavailable.

### GET `/credentials/model-states` and `/credentials/:credential_id/model-states`

Reads per-model execution history and effective availability from the **current Home node's runtime**. This is a read-only snapshot: it does not select credentials, read full credentials from the database, merge persisted state, or aggregate other Home nodes.

| Query | Type | Description |
| --- | --- | --- |
| `credential_id` | string | Optional exact credential ID filter on the list route. The single-credential route uses the path ID. Filename and display-name selectors are not supported. |
| `provider` | string | Optional case-insensitive provider filter, such as `xai` or `codex`. |
| `model` | string | Optional case-insensitive model filter. Supports visible prefixed IDs, configured API-key/OAuth aliases, bare aliases under forced prefixes, and upstream model IDs. Routes sharing the resolved upstream model can all match, regardless of filter prefix/model casing. This diagnostic behavior does not change Dispatch's prefix matching rules. |

The list route **always** returns `{status, source, node, observed_at, total, credentials}`, including when `credential_id` is supplied. Unmatched credentials and credentials without matching models are excluded; no matches returns `total: 0` and `credentials: []`.

The path route returns `{status, source, node, observed_at, credential}`. A missing credential, empty/whitespace-only path ID, or mismatched provider returns `404 credential_not_found`; a supplied path ID is never replaced by a query ID. A model filter without matches returns the credential with `models: []`. Both routes return `503 runtime_unavailable` if the runtime auth manager is unavailable.

Single-credential example:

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

Snapshot and credential fields:

- `source` is always `runtime`; `node` identifies the queried Home IP/port and `observed_at` is the availability evaluation time.
- `state_version` is the last accepted storage revision of the runtime credential, not a revision counter for every local execution result. Local model history may be newer.
- `prefix`, `label`, `status_message`, credential-level `last_error`, and credential-level `next_retry_after` are included when present.
- `refresh_blocked` reports a credential-level refresh gate. Such a gate, or a disabled credential, can block all models even without model error history.

Model fields:

| Field | Meaning |
| --- | --- |
| `model` | Client-visible registered route ID, or an unregistered historical state key. |
| `upstream_model` | Upstream model ID resolved through the same prefix and alias pipeline as Dispatch. Historical unregistered keys are not aliased again. |
| `state_key` | Key supplying the returned model history. Normally the upstream ID; it can be the legacy route key when that state blocks dispatch or upstream history is absent. Credential-level refresh or disabled gates do not hide existing model history. |
| `registered` | Whether this credential currently registers this route. A historical state with `registered: false` is not a dispatchable route. |
| `display_name` | Optional registered model display name. |
| `status`, `status_message`, `unavailable`, `last_error`, `quota`, `updated_at` | Recorded execution state for `state_key`, not an assertion of current availability. |
| `blocked`, `block_reason` | Effective credential/model state gate after current global and credential-level `disable-cooling` policy. Reasons: `none`, `cooldown` (quota), `disabled`, or `other` (including refresh and non-quota errors). |
| `next_retry_after`, `remaining_cooldown` | Future effective retry deadline and remaining time for a blocked model. Remaining time rounds up to whole seconds. Omitted when unblocked or no future deadline exists. |

A recorded 499 with no retry deadline can therefore have `status: error`, `unavailable: true`, and `blocked: false`. Disabling cooling also preserves recorded errors while removing covered effective gates. If a legacy alias state blocks a route, its error details and effective retry deadline are returned together.

Optional model fields are omitted rather than serialized as `null`; `quota` is included only when exceeded or when its recorded recovery time is non-zero. Models and credentials are sorted by ID.

**Scope:** `blocked: false` does not guarantee that a request will be selected. The snapshot does not inspect scheduler shard caches, full-credential rechecks, API-key/channel permissions, weights, retry exclusions, concurrency admission, or upstream model health. Query each Home node separately when diagnosing node-specific behavior.

### GET `/credentials/download`

Downloads one credential JSON using the filters and ordering of `GET /credentials`.

Query parameters:

| Query | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | conditionally | Filename or display name. |
| `file` | string | conditionally | Alias for filename. |
| `filename` | string | conditionally | Alias for filename. |
| `id` | string | conditionally | DB auth ID. |
| `uuid` | string | conditionally | Alias of `id`. |
| `auth_index` | string | conditionally | Auth ID or runtime index. |
| `index` | integer | conditionally | Zero-based position in the filtered list. |

Response: `application/json; charset=utf-8` attachment.

### POST `/credentials`

Uploads one or more credential JSON payloads.

Multipart input:

| Form field | Type | Required | Description |
| --- | --- | --- | --- |
| any file field | file | yes | One or more `.json` credential files. |

Raw JSON input: the request body is the credential JSON payload. `name` is not required; Home derives or allocates a UUID-backed filename.

If a new OAuth upload includes `weight`, use a JSON integer. Fractions, quoted numbers and values above the CPA SDK limit return `400` before the credential is stored. Existing credentials with valid integer strings remain readable.

An OAuth credential can define `model_aliases` (legacy key `model-aliases`) as an array of objects or `null`. For example, `[{"name":"upstream","alias":"public","force-mapping":true}]` maps requests for `public` to `upstream`. Use JSON booleans for `fork`, `force-mapping` and `openapi`. An invalid array or an entry that cannot be decoded returns `400` before Home stores that credential.

Example responses:

```json
{ "status": "ok" }
```

```json
{ "status": "ok", "uploaded": 2, "files": ["a.json", "b.json"] }
```

Raw JSON response:

```json
{ "status": "ok", "name": "uuid.json" }
```

### DELETE `/credentials`

Deletes OAuth/file-backed credentials. The same filters as `GET /credentials` apply. For a single deletion, prefer the `id` returned by the list. If both ID and filename are supplied, only the ID is used.

Query parameters:

| Query | Type | Description |
| --- | --- | --- |
| `name` | string | Filename or display name. |
| `file` | string | Alias for filename. |
| `filename` | string | Alias for filename. |
| `id` | string | DB auth ID. |
| `uuid` | string | Alias of `id`. |
| `auth_index` | string | Auth ID or runtime index. |
| `index` | integer | Zero-based position in the current list with the same filters and ordering. A private target requires `ownership=private`. |
| `all` | `true`, `1`, or `*` | Delete all matching public credentials by default. Set `ownership=private` explicitly to delete matching private credentials instead. |

For example, `DELETE /v8/management/credentials?all=true&ownership=private&user_id=7` deletes only user 7's private credentials and revokes their dedicated keys.

Combining `all` with a single target returns `400`. A name that still matches multiple credentials returns `409 ambiguous_credential_name`. If no credential matches, a single deletion returns `404` and a bulk deletion returns `200` with `deleted: 0`.

Example responses:

```json
{ "status": "ok" }
```

`all` response:

```json
{ "status": "ok", "deleted": 2 }
```

### PATCH `/credentials/status`

Enables or disables an OAuth/file-backed auth.

Example request:

```json
{
  "name": "codex-user.json",
  "disabled": true
}
```

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | yes | Filename, DB auth ID, runtime auth index, or display name. |
| `disabled` | boolean | yes | `true` disables the auth; `false` enables it. |

The body must contain `name`. Pass the credential ID in `name` to distinguish duplicate filenames. Separate body `id`, `uuid`, `auth_index`, and `index` fields are ignored. The query accepts the filters from `GET /credentials`.

Example response:

```json
{ "status": "ok", "disabled": true }
```

### PATCH `/credentials/fields`

Updates editable auth metadata.

Example request:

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

Selector fields:

| Field | Type | Description |
| --- | --- | --- |
| `name`, `file`, `filename` | string | Filename or display name. |
| `id`, `uuid`, `auth_index` | string | DB auth ID selector. |
| query `index` | integer | Zero-based position in the filtered list. The legacy JSON body field `index` identifies a credential by ID. |

The query accepts the filters from `GET /credentials`. This includes requests that only change concurrency limits. Specify a single target across the query and body.

Editable fields:

| Field | Type | Description |
| --- | --- | --- |
| `prefix` | string | Model namespace prefix; empty value clears it. |
| `proxy_url` | string | Editable on unassigned public credentials. An empty value restores inheritance. Use `PUT /credentials/:credential_id/proxy` for pool assignments. |
| `proxy-url` | string | Alias for `proxy_url`. |
| `headers` | object string to string | Extra upstream headers. Empty string deletes a single header. |
| `priority` | integer or numeric string | Credential selection priority. |
| `weight` | integer or `null` | The CPA SDK sets the maximum, currently 1,000,000. Non-positive values exclude the credential from weighted round robin. Use `null` to restore the default weight of 1. Invalid input returns `400` and leaves all fields and concurrency policies unchanged. |
| `plan_type`, `id_token` | string or `null` | An explicit Codex plan takes precedence. Clearing `plan_type` falls back to the ID token. Updating either field rebuilds the plan used for model selection. |
| `http_to_websockets`, `http-to-websockets` | boolean | Allows Codex to send downstream HTTP requests over an upstream WebSocket. |
| `note` | string | Operator note; empty value clears it. |
| `websockets` | boolean or string bool | Runtime websocket flag for supported auths. |
| `disabled` | boolean or string bool | Updates auth disabled state and status. |
| `disable-cooling` | boolean or `null` | Credential cooling override. `true` disables cooling, `false` enables it, and `null` clears the override so the credential inherits the global setting. The hyphenated response field is accepted directly by this PATCH route. |
| `request-retry` | integer or `null` | Additional credential retry-round override. `0` disables additional rounds; `null` or a negative value inherits the global setting. Both `request-retry` and `request_retry` are accepted; when both appear together, `request_retry` takes precedence. |
| `auth_kind` | string or `null` | Explicit credential kind for file-backed credentials (`apikey` / `api_key` / `api-key`, `oauth` / `oauth2`, or `null` to clear). Updating or clearing `auth_kind` synchronizes the runtime `auth_kind` attribute. For Codex credentials, `use_siwc: true` always takes precedence as `oauth`. |
| `excluded_models`, `excluded-models` | string array or `null` | Per-credential model exclusion patterns. A non-empty list takes priority over the global OAuth exclusions for this credential (it is not merged with them). `[]` or `null` clears the per-credential list so the credential inherits the current global OAuth exclusions. When both names are provided, `excluded_models` takes precedence. Invalid types, non-string array elements, and nested paths under this field return `400` without applying any changes. |
| `model_aliases`, `model-aliases` | object array or `null` | Replaces the credential's aliases and updates dispatch immediately. `[]` or `null` clears the override. Aliases in `models`, plugin defaults and global rules can still apply. `model_aliases` takes precedence when both keys are present. Invalid entries or nested paths return `400` without applying the patch. |
| any other nested path | any valid JSON | Sets arbitrary metadata paths such as `token.access_token`. |

Example response:

```json
{ "status": "ok" }
```

### POST `/credentials/refresh`

Manually refreshes OAuth/file-backed credentials through Home's refresh coordinator and database ownership rules.

| JSON field / query | Type | Meaning |
| --- | --- | --- |
| `name` | string | Credential filename/name or identifier used by the OAuth credential lookup. |
| `auth_index`, `id`, `uuid` | string | Credential ID. |
| query `index` | integer | Zero-based position in the filtered list. |
| `all` | boolean | Refresh matching enabled OAuth/file credentials. The query form is `all=true`. |
| `ownership`, `user_id`, `proxy_id`, `provider`, `status` | Same as the list | Apply filters to both single and bulk refreshes. Conflicting filters in the body and query return `400`. |

A JSON body is optional when selectors are supplied in the query. Body selectors take precedence over query values of the same name. Without `all`, supply a single target.

For compatibility, `all=true` in either place takes precedence over `name` and `auth_index`. Combining `all=true` with `id`, `uuid`, or query `index` returns `400`. With no filters, bulk refresh covers both public and private credentials. Use `POST /v8/management/credentials/refresh?all=true&ownership=public` for the public pool only.

File-backed credentials classified as `apikey` (including `api_key` / `api-key` aliases, except Codex credentials with `use_siwc: true`) are skipped during `all=true` bulk refresh and rejected without performing an upstream OAuth token exchange on single-credential refresh. Copilot officially supports only standard OAuth device-flow token exchange.

Single-credential success returns `{"ok":true,"auth":{...}}`, where `auth` has the `/credentials` entry shape. Private entries include ownership and proxy binding fields and omit `proxy_url`. A successful batch returns a result per attempted refresh.

```json
{
  "ok": true,
  "results": [
    { "id": "credential-uuid-a", "success": true },
    { "id": "credential-uuid-b", "success": false, "error": "refresh failed" }
  ]
}
```

Batch requests return `200` even when individual refreshes fail; inspect `results[].success`. Invalid input returns `400`, an unknown single credential returns `404`, a failed single refresh returns `500 refresh_failed`, and an unavailable coordinator returns `503`.

Codex claims the refresh grant in the shared database before submission. Only a confirmed pre-send failure releases the grant for retry. An ambiguous rotation produces `refresh_outcome_unknown`. Replace the credential or recover a completed receipt before retrying.

Concurrent Codex refresh waiters honor their own cancellation and deadlines without canceling the shared exchange or other callers. The initiating caller retains the exchange outcome, including any returned token rotation.

Home stores pending and completed Codex rotations in `codex_refresh_journal`. Database backups must include this table. Requests on another Home node can recover a completed rotation from its receipt. During a rolling upgrade, route Codex refresh work to updated Home nodes because older refresh workers ignore the journal.

### GET `/oauth/auth-url`

Creates a provider login URL or device-flow session. Required query `provider` is trimmed and case-insensitive for built-in providers.

| Provider | Flow |
| --- | --- |
| `claude` | Anthropic OAuth. The start endpoint uses `claude`, not the old `anthropic-auth-url` spelling. |
| `codex` | Codex OAuth. |
| `google-ultra` | Google AI Ultra authorization code flow with PKCE. Set `client-id`, `client-secret` and `client-version` under `oauth.providers.google-ultra`. Missing or invalid settings return `400` and disable the default catalog. The response includes the session lifetime in seconds as `expires_in`. |
| `antigravity` | Antigravity OAuth. |
| `kimi` | Kimi device flow using the default Kimi domain. |
| `kimi-ai` | Device flow using `kimi.ai`; credentials retain the `kimi-ai` provider/domain. |
| `xai` | xAI OAuth. |
| `devin` | Devin PKCE OAuth. |
| `meta` | Meta device flow. |
| `copilot` | GitHub Copilot device flow. |
| Plugin `oauth_provider` | Login handled by a registered Home-loaded plugin. |

Home keeps the Google AI Ultra client secret, refresh token and private DPoP key. Use CPA nodes that support execution with just the client version and access token.

Common response:

```json
{
  "status": "ok",
  "url": "https://provider.example/oauth/authorize?...",
  "state": "oauth-state"
}
```

Home completes device authorization in the background. For Kimi and Kimi AI, open `url` as returned. Home prefers `verification_uri_complete` and accepts `verification_uri` even when the provider omits a separate `user_code`. For Meta, enter the returned `user_code` if prompted. For GitHub Copilot, open `url` and enter the returned `user_code`. Poll `/oauth/status?state=...` to observe completion or use `DELETE /oauth/session?state=...` to cancel the session.

Plugin providers must appear in `/plugins` with `supports_oauth: true`, `effective_enabled: true`, and a non-empty `oauth_provider`. Plugin provider keys are lowercase letters, digits, or hyphens; v8 plugins receive `/v8/management/oauth/callback` as their callback route. Missing provider returns `400 {"error":"provider is required"}`; unknown/unavailable providers return `404 {"error":"provider_not_found"}`.

### DELETE `/oauth/session`

Requires query `state`. Cancels a pending DB-backed login session and prevents a subsequent callback or poll from saving its credentials, including on another Home node. Completed logins and existing credentials are not deleted.

```json
{ "status": "ok", "cancelled": true }
```

Returns `200` with `cancelled:false` when no pending session was changed, including an unknown or already completed/cancelled state. Missing or malformed state returns `400`. Polling a cancelled session reports `Authentication cancelled`; submitting its callback returns `409 oauth flow is not pending`.

### GET `/oauth/status`

Returns the current OAuth session status.

Query parameters:

| Query | Type | Required | Description |
| --- | --- | --- | --- |
| `state` | string | no | OAuth state token. |

Example responses:

```json
{ "status": "ok" }
{ "status": "wait" }
{ "status": "error", "error": "Authentication failed" }
{ "status": "error", "error": "unknown or expired state" }
```

Unknown or expired state tokens return an error instead of being treated as completed. Completed sessions remain available as short-lived tombstones so the final poll can return `{ "status": "ok" }`; after the tombstone expires, the same state is treated as unknown.

For plugin OAuth sessions, this route polls the Home-loaded plugin. When the plugin returns success, Home converts the returned auth data into DB-backed auth records, registers models for the auths, completes the OAuth session, and then returns `{ "status": "ok" }`.

A missing `state` returns `200 {"status":"ok"}` and does not verify a login. A cancelled session returns `200 {"status":"error","error":"Authentication cancelled"}`. Invalid state syntax returns `400`.

### GET/POST `/oauth/callback`

This v8 endpoint does not require a management key. It validates the pending DB-backed OAuth state and remains subject to Management API availability checks.

`GET` accepts query parameters; `POST` accepts JSON:

```json
{
  "provider": "codex",
  "redirect_url": "http://localhost/callback?code=CODE&state=STATE",
  "code": "CODE",
  "state": "STATE",
  "error": ""
}
```

| Field | Required | Description |
| --- | --- | --- |
| `state` | yes | Pending OAuth state; POST may extract it from `redirect_url`. |
| `code` | conditionally | Authorization code unless an error is supplied. |
| `error` | conditionally | Provider error when code is absent. GET also accepts `error_description` as a fallback. |
| `provider` | no | Defaults to the provider stored with the state. Built-in callback aliases include `anthropic`/`claude`, `codex`/`openai`, `antigravity`/`anti-gravity`, `xai`/`x-ai`/`x.ai`/`grok`, `devin`/`cognition`, and `google-ultra`/`google_ultra`/`google-ai-ultra`. Plugin sessions use their `oauth_provider`. |
| `redirect_url` | no; POST only | Full callback URL used to fill missing state, code, or error. |

Kimi, Kimi AI, Meta, and Copilot use device flow and are not completed by this callback. A provider inconsistent with the state is rejected. Success returns `200 {"status":"ok"}` to acknowledge acceptance; it does not prove token exchange is complete. Built-in code exchange runs in the background. Plugin callbacks save callback metadata, and `/oauth/status` polls the plugin and persists successful credentials.

| Status | Error |
| --- | --- |
| `400` | `invalid body`, `invalid redirect_url`, `state is required`, `invalid state`, `code or error is required`, `unsupported provider`, `provider does not match state` |
| `404` | `unknown or expired state` |
| `409` | `oauth flow is not pending` |
| `500` | `oauth_session_failed` |

### POST `/oauth/import?provider=vertex`

The `provider=vertex` query parameter is required. Missing provider returns `400`; unsupported providers return `404 provider_not_found`.

Uploads a Vertex service account JSON and creates a Vertex OAuth/file-backed credential.

Input:

| Form field or query | Type | Required | Description |
| --- | --- | --- | --- |
| form `file` | file | yes | Vertex service account JSON. |
| form/query `location` | string | no | Vertex location. Default: `global`. |

Example response:

```json
{
  "status": "ok",
  "auth-file": "11111111-2222-4333-8444-555555555555.json",
  "project_id": "project-id",
  "email": "service-account@example.iam.gserviceaccount.com",
  "location": "global"
}
```

Home stores the resulting credential as DB-backed OAuth auth records and returns the generated `<uuid>.json` name in `auth-file`.

## Credential Quota and Cooldown Operations

### GET `/routing/antigravity/tos-pause`

Home reads the shared Antigravity pause deadline used during dispatch. A future deadline means the entire pool is paused. When the window is disabled or the deadline is missing or expired, Home returns `"paused": false, "resume_at": null`. `observed_at` is the server observation time and `resume_at` is the scheduled resumption time, both in UTC (RFC 3339). If the runtime or its stored deadline cannot be read, the endpoint returns `503 antigravity_tos_pause_unavailable`. Responses use `Cache-Control: no-store`.

```json
{ "paused": true, "resume_at": "2026-11-20T04:30:00Z", "observed_at": "2026-11-20T04:25:00Z" }
```

### POST `/routing/cooldown/reset`

Clears Home's routing cooldown for the selected credential, including its model cooldowns. It does not reset upstream account quota or delete stored quota snapshots. For a single model, use the existing `DELETE /credentials/:credential_id/cooldown` route.

```json
{ "auth_index": "credential-uuid" }
```

Success:

```json
{ "status": "ok", "auth_index": "credential-uuid", "models": ["model-a"] }
```

`auth_index` is required and is passed to Home's authoritative credential lookup; use the credential ID. Invalid input returns `400`, a missing credential returns `404 cooldown_reset_failed`, and an unavailable core manager returns `503`. Other failures use `cooldown_reset_failed`.

### GET `/credentials/quota/providers`

Lists quota providers registered in the Home plugin host plus available built-in collectors, ordered by `provider` then `plugin_id`.

```json
{
  "providers": [
    { "plugin_id": "", "provider": "codex", "supported_providers": ["codex"], "supports_reset": false },
    { "plugin_id": "example-plugin", "provider": "example", "display_name": "Example", "supported_providers": ["example"], "supports_reset": true }
  ]
}
```

`display_name` and `supported_providers` are optional. Built-in collector entries are present only when Home has a collector trigger; the current built-in provider keys are `claude`, `antigravity`, `codex`, `devin`, `kimi`, `xai`, and `meta`. Plugin reset support is reported by `supports_reset`.

### POST `/credentials/quota/fetch`

Input:

```json
{ "auth_index": "credential-uuid-or-runtime-index", "plugin_id": "", "provider": "" }
```

`auth_index` is required; `authIndex` and `AuthIndex` are accepted aliases, checked in that order after `auth_index`. The lookup accepts the credential ID or runtime index. Optional `provider` defaults to the credential provider; optional `plugin_id` selects a specific plugin for the first fetch attempt.

Home first tries the matching plugin. A handled plugin fetch returns `200` with the normalized quota object directly. If no plugin handles it and a built-in collector supports the credential's actual provider, Home queues collection and returns `202`:

```json
{ "accepted": 1, "running": true, "credential_id": "credential-uuid" }
```

`accepted` can be `0`; `running` is exactly `accepted > 0`, not a global collector-status probe. Poll `/quota/credentials/:credential_id` for the persisted snapshot after an asynchronous collection. An explicit plugin selection does not suppress this built-in fallback if the plugin leaves the request unhandled.

Synchronous plugin response example:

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

All top-level plugin quota fields are optional. `subscription` carries `plan`, `tierName`, and `tierId`. Each summary metric has `key`, `label`, and numeric `value`, with optional `unit`, `format` (`number` or `currency`), and `currency`. Groups contain optional `displayName` and `buckets`; each bucket always emits numeric `remainingFraction` and can include `window`, `resetTime`, and `description`. The plugin quota object is a different shape from Home's DB snapshot response.

| Status | Meaning |
| --- | --- |
| `400` | Invalid JSON or missing auth index. |
| `404` | `auth not found`. |
| `501` | `no quota provider available for credential`. |
| `502` | The plugin handled the request but fetching failed. |
| `500` | Credential lookup or asynchronous collection failed. |

### POST `/credentials/quota/reset`

Uses the same JSON selector fields as fetch. This operation requires a plugin quota reset implementation; it has no built-in collector fallback. On successful upstream reset, Home also clears routing cooldown for that credential.

```json
{ "status": "ok", "auth_index": "runtime-auth-index", "message": "Reset completed" }
```

`message` is optional. Invalid input returns `400`; unknown auth or a specified plugin without a quota provider returns `404`; an unavailable plugin host or missing matching quota provider returns `501`; plugin failure, rejection, or an unhandled provider reset returns `502`. If the upstream reset succeeds but Home cannot clear routing cooldown, the response is `500`; reread state before retrying.

### GET/POST/DELETE `/plugins/:id/quota`

These operations select a plugin by path and do not fall back to Home's built-in collectors.

| Method | Credential selector | Result |
| --- | --- | --- |
| `GET` | Query `auth_index` or `authIndex` | Fetches current upstream plugin quota and returns the normalized object with `200`. This is an active fetch, not a cached read. |
| `POST` | JSON `auth_index`, `authIndex`, or `AuthIndex` | Same fetch behavior as GET. |
| `DELETE` | Query `auth_index`/`authIndex`, or the JSON selector aliases when query is absent | Resets plugin quota and clears Home routing cooldown; returns `status`, `auth_index`, and optional `message`. |

Path `:id` controls plugin selection; JSON `plugin_id` and `provider` do not override it. Missing auth index returns `400`; missing auth/plugin quota provider or an unhandled request returns `404`; plugin failures or reset rejection return `502`; database or local cooldown-reset failures return `500`.

### DELETE `/plugins/:id`

Alias of `POST /plugins/store/:id/uninstall`, using Home's DB-backed uninstall handler. It removes the pinned plugin configuration and creates the same cluster-wide deletion task, with the same `status:"uninstalled"`, task, and restart fields described in the Plugin Store section. It is not a config-tree DELETE and does not use the config-write response shape.

## API Call Proxy

### POST `/requests/api-call`

For Antigravity Unified OAuth credentials, Home automatically sets `X-Aicode-Account-Track` only for trusted Cloud Code `v1internal` targets. Explicit values take precedence. Redirects to other targets strip the automatic header.

Sends an arbitrary HTTP request from the Home server. The route itself is protected by Management API authentication.

Example request:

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

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `auth_index`, `authIndex`, `AuthIndex` | string | no | Credential index from `GET /credentials` or provider-key routes. Used for proxy selection and `$TOKEN$` replacement. |
| `method` | string | yes | HTTP method; normalized to uppercase. |
| `url` | string | yes | Absolute URL with scheme and host. |
| `header` | object string to string | no | Request headers. Header values containing `$TOKEN$` are replaced with the selected auth token. `Host` sets request host override. |
| `data` | string | no | Raw request body string. `$TOKEN$` is replaced with the selected auth token; JSON string values are escaped safely. |

Requests that substitute `$TOKEN$` only follow same-origin redirects (same scheme, host, and effective port); an unsafe redirect returns HTTP `502` without forwarding the credential.

Token replacement is strict: if any header or the request body contains `$TOKEN$`, `auth_index` must resolve to a DB auth or runtime auth. Otherwise the endpoint returns:

```json
{ "error": "auth not found" }
```

Proxy priority:

1. Selected credential proxy.
2. Global `requests.proxy-url`.
3. Direct transport with environment proxy disabled.

Example response:

```json
{
  "status_code": 200,
  "header": {
    "Content-Type": ["application/json"]
  },
  "body": "{\"ok\":true}"
}
```

## Usage and Logs

### GET `/observability/usage/api-keys`

Returns in-memory API-key usage grouped by provider and by `<base_url>|<api_key>`. File and plugin credentials are excluded, even when they declare an API key.

Input: none.

Example response:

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

Clears Home's execution quota cooldowns for one credential. Without a model, the reset covers all models. With `?model=<model>`, Home resolves the full name using the same routing rules as dispatch. For Copilot and Devin, an exact published alias such as `public(high)` takes precedence over the base route `public`. Home removes request-option suffixes from the resolved upstream model for state lookup. Matching is case-insensitive and includes model quota layers wrapped by an account cooldown. The reset also covers applicable legacy keys for that upstream model.

CPA feedback can limit a single model or the entire credential. A model reset clears that model’s own quota. A reset without a model clears the account quota and all model quotas. Both operations preserve independent non-quota cooldowns, including a 403 hidden by an account-level 429. Account cooldown changes do not advance a model's own execution timestamp. A reset rejects earlier quota reports, not independent failures: a later-delivered model 403 or account suspension still applies if it is newer than the last result in that scope. A success from a request already in flight cannot clear an active account cooldown. A late `state_only` report updates credential health only. It does not create a usage row, count another request, trigger billing or usage plugin delivery, or charge a reused selection a second time. CPA execution results without a canonical model are ignored by the cooldown state machine.

The effective policy first uses an explicit credential/provider `disable-cooling` value and otherwise inherits the global value: `true` keeps covered request failures and 429 results dispatchable and clears existing covered request-error and quota cooldowns during auth reload, while `false` explicitly enables cooling. With cooling enabled, quota 429s honor CPA’s retry delay, including provider windows longer than 60 days. Without a provider hint, CPA’s exponential backoff applies. For ordinary model-scoped API key failures, Home follows standalone CPA: with cooling enabled, a 401 pauses the model for 30 minutes and `model_not_supported` for 12 hours by default. With cooling disabled, neither failure starts a cooldown.

This operation is idempotent. It only clears cooldown state created by quota-exceeded/HTTP 429 results: quota flags, retry deadline, and backoff level. It does not enable a manually disabled credential, clear model-level 401/403/404/5xx state, change refresh scheduling, modify provider quota snapshots, or consume provider reset credits.

Examples:

```http
DELETE /credentials/credential-db-id/cooldown
DELETE /credentials/credential-db-id/cooldown?model=gpt-5
```

Example model-scoped response:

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

For an all-model request, `scope` is `all` and `model` is omitted. `cleared` is `false` when the credential exists but the requested scope has no quota cooldown. An unknown credential returns HTTP `404` with `error: "credential_not_found"`; an explicitly empty `model` returns HTTP `400` with `error: "model_required"`; an unavailable atomic state backend returns HTTP `503` with `error: "cooldown_reset_unavailable"`.

### Credential in-flight observation

`GET /credentials/in-flight` returns bounded request details derived only from the latest complete CPA snapshots. It accepts optional `credential_id` and `model` exact-match filters plus `limit` and `offset`. `limit` defaults to 100 and is bounded to 1 through 1000; `offset` defaults to 0. Each item contains `request_id`, `credential_id`, normalized upstream `model`, `request_kind`, and `started_at`. `request_id` is a display and correlation field, not a row-uniqueness guarantee; clients must preserve distinct returned rows even when request IDs repeat. A credential with a policy also includes its authoritative `limiter` state. It never exposes CPA identity, tokens, or request payloads. Every response also returns `total`, nullable `next_offset`, nullable `snapshot_cursor`, nullable `snapshot_cursor_read_at`, and nullable `snapshot_expires_at`. When `offset + returned item count < total`, `next_offset` equals that sum; otherwise `next_offset` is `null`.

Clients with `capabilities.credential_in_flight_snapshot_cursor=true` can request stable multi-page reads. Send `stable_snapshot=true` on the first page. When another page exists, Home stores the filtered observation and joined limiter states as a short-lived immutable database view, then returns an opaque `snapshot_cursor`, RFC 3339 `snapshot_cursor_read_at`, and RFC 3339 `snapshot_expires_at`. The read and expiry timestamps come from the same database clock, so clients can derive a relative remaining lifetime without comparing the database timestamp directly to the browser or Home process clock. The cursor remains valid for 2 minutes and can be read by any Home instance sharing the database. Every later page must send the same `credential_id` and `model` values plus that `snapshot_cursor`; `offset` should use the preceding `next_offset`, while `limit` may change. Clients must also keep `total` and `snapshot_expires_at` identical across all pages; `snapshot_cursor_read_at` is refreshed on each successful page read. All three cursor fields are `null` when the first response has no next page. Items and limiter values remain pinned to the stored view even if a newer CPA snapshot is ingested. Freshness diagnostics are not frozen: their deadline remains based on the original CPA snapshots' Home database ingestion timestamps, so creating a cursor never grants a new freshness interval. A page read after that deadline returns `stale=true` and `coverage_complete=false`.

An invalid, expired, schema-incompatible, or filter-mismatched cursor returns HTTP `409` with `error: "in_flight_snapshot_cursor_expired"`; clients must discard all accumulated pages and restart from offset 0. Failure to persist a first-page cursor returns HTTP `500` with `error: "in_flight_snapshot_cursor_store_failed"`. Home stores each cursor as relational header, request-item, observed-credential, limiter-state, and limiter-model rows written in bounded batches; later requests read only the requested item page and the projections for credentials on that page. The view is therefore not constrained by a single JSON payload size. Storage pressure or another database write failure still returns `in_flight_snapshot_cursor_store_failed`, so clients may fall back to one bounded non-stable request. Missing or inconsistent stored rows return HTTP `500` with `error: "in_flight_snapshot_cursor_load_failed"`. Expired cursor relations are removed opportunistically with a bounded relation-row budget when new cursors are created. Reading an expired cursor does not perform cleanup, and large expired views may require multiple later cursor creations to finish removal. All cursor tables are transient migration-only data: they are auto-migrated for runtime use but excluded from database snapshot export and import.

`GET /credentials/in-flight/summary` returns eventually consistent observed totals. For a credential with a concurrency policy, it also joins authoritative `max_in_flight`, admitted counters, remaining capacity, saturation, and a `limiter` object. The observed `in_flight` value remains snapshot-derived; `observed` keeps accounted and unaccounted snapshot totals separate from authoritative limiter state. Credentials without a policy retain the compatible `null`/`false` limiter fields.

Both responses include `observed_at`, `stale`, `coverage_complete`, `aggregates_complete`, `protocol_coverage_complete`, `minimum_processed_barrier_revision`, and `details_truncated`. The minimum barrier is the lowest processed barrier from the exact active membership lifetimes with visible snapshots. Freshness is calculated from Home database ingestion time, not CPA wall-clock time. Only complete multipart revisions are visible. Detail truncation does not make aggregates incomplete; a canceling membership, an active-lifetime mismatch, an incomplete/newer attempt, or a non-v1 active protocol makes diagnostics incomplete.

`GET /credentials` joins observations and authoritative limiter state by the stable DB credential UUID (`id`/`auth_index`). It always exposes the compatible in-flight fields: `in_flight`, `max_in_flight`, `max_in_flight_by_model`, `remaining`, `total_saturated`, `saturated_model_count`, and `admitted_in_flight`, plus `observed` and `limiter`. Credentials without a matching observation have `in_flight` and `observed` set to `null`; authoritative limiter counters remain available when a policy exists. Observation and limiter reads are independent optional joins: failure of either leaves only that projection `null` and still returns the auth files.

`GET /credentials/concurrency-policies` lists stored policies. `GET` and `PATCH /credentials/:credential_id/concurrency-policy` read or replace the presence-aware `max_in_flight` and `max_in_flight_by_model` fields. `PATCH` accepts an optional policy `version`; a stale version returns HTTP `409`. `GET /credentials/concurrency` consumes only policy and admitted-counter state; it never reads observations, always returns `observed: null`, and returns `fully_enforced: "unknown"`.

When an observation is joined to a policy in `/credentials/in-flight`, `/credentials/in-flight/summary`, or `/credentials`, `fully_enforced` is a diagnostic only: `"unknown"` for absent, stale, canceling, incomplete, non-v1-protocol, or barrier-behind observations; `"false"` when all coverage and barrier checks are known and the credential has unaccounted observed work; and `"true"` when those checks are known and unaccounted work is zero. A policy barrier is acknowledged only when the minimum processed active-lifetime observation barrier is at least the policy barrier. If the optional limiter read fails, the in-flight summary and details still return their observation with `limiter: null`.

`PATCH /credentials/fields` accepts the same limiter fields and optional `version`. Auth metadata and policy changes are one database transaction, so either both persist or neither does. Limiter fields are not written into auth JSON.

### Credential concurrency policy and limiter routes

Before activating a policy:

- Use only one active Home per SQLite database; multiple active Homes require PostgreSQL, even when all limits are disabled.
- Give each Home and CPA node its own mTLS certificate and private key. Do not share identities between nodes or reuse an identity for a replacement node.
- Keep all limits disabled while upgrading every Home and CPA. Confirm old processes are stopped, every active CPA membership uses protocol version `1`, and authenticated `GET /capabilities` on each live Home returns `capabilities.credential_concurrency_limits_v2: true`.
- Active policies are unsupported with legacy CPAs or old/capability-missing Homes. Remove those nodes from service and remove or fence their memberships/incarnations before enabling or continuing policies; never bypass these checks through direct database writes.

The policy route groups are `GET /credentials/concurrency-policies`, `GET /credentials/:credential_id/concurrency-policy` plus `PATCH /credentials/:credential_id/concurrency-policy`, and `GET /credentials/concurrency`. The first two read stored policy; the patch replaces only supplied fields; the final route reads policy plus the authoritative admitted-counter state. `PATCH /credentials/fields` is the auth-files compatibility form of the same policy patch.

A patch body must be valid JSON and supply at least one of `max_in_flight` or `max_in_flight_by_model`. A supplied total or model limit is `0` to remove that limit, or an integer from `1` through `credentials.concurrency.max-limit`; model keys must be valid canonical model keys and cannot collide after canonicalization. `null` clears a supplied total or model map. `version` is optional optimistic concurrency control: the response includes the current `version`, and a stale submitted version is rejected rather than overwriting a newer policy.

`admitted_in_flight` is the authoritative counter, not a reconstructed observation. `GET /credentials/concurrency` never joins snapshots, so every item has `observed: null` and `fully_enforced: "unknown"`. The compatible `/credentials` fields remain `in_flight`, `max_in_flight`, `max_in_flight_by_model`, `remaining`, `total_saturated`, `saturated_model_count`, `admitted_in_flight`, `observed`, and `limiter`; absent observations do not hide an available authoritative counter.

The Management capability `credential_concurrency_limits_v2` declares policy and admitted-counter support. Policy errors always use the envelope `{ "error": "<code>", "message": "<message>" }`. Clients must branch on the exact HTTP status and `error` code below; decoder and database detail in `message` is not stable.

| Condition | HTTP status | `error` code | `message` on the wire |
| --- | --- | --- | --- |
| PATCH body is not valid JSON or cannot be decoded | `400` | `invalid body` | The JSON decoder detail. |
| PATCH has neither `max_in_flight` nor `max_in_flight_by_model` | `400` | `no fields to update` | `no fields to update` |
| A supplied limit or model is invalid, or canonical model keys collide | `400` | `invalid_concurrency_policy` | The validation detail, such as `invalid credential concurrency limit`, `invalid credential concurrency model`, or `duplicate credential concurrency model: <model>`. |
| Credential does not exist | `404` | `not_found` | `credential concurrency policy credential not found` |
| Submitted `version` is stale | `409` | `concurrency_policy_version_conflict` | `credential concurrency policy version conflict` |
| A credential changed while `PATCH /credentials/fields` was in progress. Read the current credential before retrying. | `409` | `credential_version_conflict` | `credential version conflict` |
| Activating a policy is blocked by a legacy CPA, a capability-missing Home, or multiple active Homes on SQLite | `500` | `concurrency_policy_write_failed` | Respectively `legacy CPA membership is active`, `active Home lacks credential concurrency limiter capability`, or `active concurrency limits require a single SQLite Home`. |
| Policy list/read-after-patch cannot be loaded | `500` | `concurrency_policy_load_failed` | Database error detail. |
| Authoritative limiter state cannot be loaded | `500` | `concurrency_state_load_failed` | Database error detail. |
| Another policy write failure occurs | `500` | `concurrency_policy_write_failed` | Underlying write error detail. |

The `credential_in_flight_snapshots` capability is independent from `credential_concurrency_limits_v2`. The latter declares Management concurrency policy and authoritative counter support. `credential_in_flight_snapshot_cursor` independently declares the database-backed stable pagination contract for `GET /credentials/in-flight`. Snapshot availability, freshness, barrier acknowledgement, staging, overflow, and cleanup never participate in admission or release. Observation failures are best effort and do not gate traffic.

The observation configuration is database-backed for Home-managed CPA nodes. `credentials.in-flight.snapshot-interval` defaults to `2s`; `stale-after` defaults to `10s` and must be at least three snapshot intervals; `max-part-bytes`, `max-part-count`, `max-revision-bytes`, `max-aggregate-groups`, `max-details`, and `max-string-bytes` default to `262144`, `64`, `16777216`, `100000`, `10000`, and `256`; `staging-retention` defaults to `1m`. Cleanup uses Home database time. Closed lifetimes are removed with their exact fingerprint and `membership_connected_at`; stale staging never removes an active or canceling lifetime's watermark or highest-revision parts.

Request details are limited to the documented fields. Headers, bodies, credentials, API keys, tokens, and certificate material are prohibited.

Historical `in_flight_lease` tables are not used by this feature and automatic migration does not delete them. Operators may remove those legacy tables only through an explicit, separately planned maintenance procedure after confirming that no prior deployment still depends on them.

### GET `/capabilities`

Returns the frontend capability flags and build metadata exposed by the current Home Management API. The management panel uses this endpoint to decide whether to enable usage overview, request records, aggregate rankings, export, realtime diagnostics, health attribution, request events, and request log indexes.

Response fields:

| Field | Type | Description |
| --- | --- | --- |
| `capabilities.usage` | boolean | Whether the legacy `GET /observability/usage/api-keys` capability is available. |
| `capabilities.antigravity_tos_pause_status` | boolean | Whether Home reports the current Antigravity pool pause. |
| `capabilities.quota_snapshots` | boolean | Whether the DB-backed `GET /quota/credentials` snapshot list is available. |
| `capabilities.quota_snapshot_details` | boolean | Whether `GET /quota/credentials/:credential_id` is available. |
| `capabilities.quota_recollect` | boolean | Whether `POST /quota/collect` on-demand collection is available. |
| `capabilities.usage_overview` | boolean | Whether `GET /usage/overview` is available. |
| `capabilities.usage_records` | boolean | Whether `GET /usage/records` is available. |
| `capabilities.usage_record_details` | boolean | Whether `GET /usage/records/:id` is available. |
| `capabilities.usage_aggregates` | boolean | Whether `GET /usage/aggregates` is available. |
| `capabilities.usage_export` | boolean | Whether `GET /usage/export` is available. |
| `capabilities.usage_provider_health` | boolean | Whether `GET /usage/health/providers` is available. |
| `capabilities.usage_credential_health` | boolean | Whether `GET /usage/health/credentials` is available. |
| `capabilities.usage_realtime` | boolean | Whether `GET /usage/realtime` is available. |
| `capabilities.usage_token_breakdown_v2` | boolean | Whether every persisted usage row has the canonical token-accounting v2 breakdown. It remains `false` while the resumable historical backfill is pending. |
| `capabilities.billing_unpriced_dispatch` | boolean | This node enforces the unpriced-model policy during dispatch, including ACP. Check all scheduling nodes before relying on the policy. |
| `capabilities.billing_cost_diagnostics` | boolean | Charge diagnostics and server-side filtering are available. |
| `capabilities.billing_advanced_prices` | boolean | Model price rules support advanced rates, effort multipliers and pricing expressions. |
| `capabilities.billing_catalog_json` | boolean | Import previews accept inline catalogs. |
| `capabilities.billing_import_cache_prices` | boolean | Import previews honor `policy.include_cache_prices`. |
| `capabilities.transaction_details` | boolean | The temporary transaction detail log switch is available. |
| `capabilities.usage_session_tree` | boolean | Whether `GET /usage/session-tree` on-demand session hierarchy and timeline retrieval is available. |
| `capabilities.request_log_index` | boolean | Whether `GET /request-logs` is available. |
| `capabilities.request_events` / `capabilities.requestEvents` | boolean | Whether `GET /request-events` is available. |
| `capabilities.request_event_details` / `capabilities.requestEventDetails` | boolean | Whether `GET /request-events/:id` is available. |
| `capabilities.request_event_export` / `capabilities.requestEventExport` | boolean | Whether `GET /request-events/export` is available. |
| `capabilities.request_event_filters` / `capabilities.requestEventFilters` | boolean | Whether `GET /request-events/filter-options` is available. |
| `capabilities.oauth_usage` | boolean | Whether OAuth/file-backed credential usage attribution is reliable. |
| `capabilities.logs` | boolean | Whether application log APIs are available. |
| `capabilities.request_error_logs` | boolean | Whether request error log file list/download APIs are available. |
| `capabilities.model_channel_bindings` | boolean | Whether model group details support model-specific channel group bindings through `channels`. |
| `capabilities.topology` | boolean | Whether `GET /topology` is available for Home + CPA cluster topology. |
| `capabilities.users` | boolean | Whether the `/users` user-management routes are available. |
| `capabilities.access_groups` | boolean | Whether the `/channel-groups` and `/model-groups` access-scope routes are available. |
| `capabilities.channel_group_credential_candidates` | boolean | Whether the binding editor can read the lightweight credential candidate list. |
| `capabilities.user_period_limits` | boolean | Whether user period-limit configuration fields plus `GET /users/:id/period-limits` and `POST /users/:id/period-limits/reset` are available. |
| `capabilities.credential_in_flight_snapshots` | boolean | Whether the independent CPA in-flight observation snapshot APIs are available. |
| `capabilities.credential_in_flight_snapshot_cursor` | boolean | Whether `GET /credentials/in-flight` supports database-backed stable snapshot cursors for multi-page reads. |
| `capabilities.credential_concurrency_limits_v2` | boolean | Whether concurrency policy and authoritative admitted-counter APIs are available. |
| `capabilities.credential_cooldown_reset` | boolean | Whether `DELETE /credentials/:credential_id/cooldown` supports all-model and model-scoped quota cooldown resets. |
| `server_info.home_version` | string | Home build version. |
| `server_info.home_commit` | string | Home build commit. |
| `server_info.home_build_date` | string | Home build time. |

### Quota Snapshot Conventions

Devin reads `https://server.codeium.com/exa.seat_management_pb.SeatManagementService/GetUserStatus` using Connect-RPC JSON and the stored `api_key` or `session_token` in `metadata.apiKey`. It emits stable `devin-daily` and `devin-weekly` account windows from `userStatus.planStatus`, with remaining percentages, 1-day/1-week periods, and Unix-second reset times. `planInfo.planName` and `planEnd` supply plan name and optional subscription expiry. Malformed optional plan metadata cannot invalidate usable quota; an absent or malformed plan preserves the last-known plan, and zero or invalid expiry dates are omitted. Numeric strings are accepted; invalid or missing remaining values stay unknown, never zero. Only cycles with valid remaining amounts are persisted; a partial response merges those cycles with still-valid stored cycles, preserving the unobserved cycles' values, observation times, and freshness deadlines. A response without any usable remaining amount, including reset-only responses, fails and retains the previous snapshot. Cycles whose supplied reset time has passed are rejected. Each window keeps its own freshness deadline: the earlier of its observation freshness limit and its own reset, even if that reset passes between parsing and persistence. The snapshot uses the earliest effective window deadline to drive recollection; one cycle resetting never expires other cycles prematurely. Partial merges also include retained windows when computing snapshot freshness and the next scheduled probe, while respecting the upstream retry lower bound. This collector does not refresh tokens. HTTP `426` from any quota probe is reported as `UPSTREAM_CLIENT_OUTDATED`, separately from authorization failures.

Quota snapshot endpoints are read-only DB views. Reading them does not call an upstream provider, refresh OAuth tokens, change scheduler priority, or consume a queue. A credential that exists but has never produced a snapshot or collection attempt is returned with `quota_status=unknown`, `freshness=never`, an empty window list, and HTTP `200`. If its first collection attempt fails before any usable quota fact exists, it is returned as `quota_status=error`, `freshness=never`, and `collection_status=failed`. A credential whose provider is explicitly outside the current collector plan is returned as `unsupported`. Deleted credentials are not visible and their quota rows are deleted with the credential. Changing a credential's provider or credential type also discards snapshots from the previous identity.

All timestamps are RFC3339 UTC values or `null`. Ratios are numbers in `[0,1]`. Quantity fields may be `null`; unlimited quota uses `is_unlimited=true`. Different provider periods remain separate windows. While a snapshot is fresh, an individually expired merged window is omitted and no longer contributes to status/source. Once the snapshot itself is stale, the detail view retains its last-known windows for diagnosis. `earliest_reset_at` is the minimum non-null `reset_at` across the same complete internal window set represented by the credential item. It may be in the past for stale last-known data.

Current passive collection extracts a bounded `quota_headers` object from the CPA usage event `response_headers`. Home preserves only the Codex `X-Codex-*` quota allowlist plus a syntax-validated, non-secret-like upstream request ID, and removes the raw `response_headers` object before writing the usage payload. Before the core transaction starts, the reported `auth_index` is resolved concurrently against the active auth UUID, runtime index, and ID; the usage row stores the stable UUID, normalized provider/type identity, and quota-identity generation, so a concurrent delete or identity change fences the row from the replacement credential without serializing usage ingestion. After the core usage/billing transaction commits, Codex Header observations are normalized and upserted in an isolated quota transaction; invalid quota metadata or quota persistence failures cannot roll back the core usage or billing write. Timestamps more than five minutes ahead of Home's receive time are normalized to the receive time. Older observations cannot replace a newer snapshot or window, including concurrent first writes. Codex Header observations are always treated as sparse rolling updates: they merge by stable limit identity and period, retain still-valid windows and metadata learned by the authoritative active probe, do not clear an in-flight probe lease, and do not postpone the next active probe or bypass its retry backoff. Unprefixed Primary/Secondary windows are accepted only when `X-Codex-Active-Limit` contains a valid limit identity: `codex` and `premium` map to the default account family, `codex_bengalfox` maps to the Spark model family, and other valid identities remain isolated model families. Missing or invalid active-limit metadata causes only the unprefixed windows to be ignored; explicitly grouped windows remain usable. If the active family is also present as an explicit group, matching identity-and-period windows collapse to one entry, the unprefixed observation supplies the quota values, and the explicit group may supply its label. Repeated Primary/Secondary observations for the same limit period also collapse to one window. Expired windows cannot make a new snapshot appear healthy or exhausted.

Home also runs fixed-target active collectors for Claude, Antigravity, Codex, Devin, Kimi, xAI, and Meta OAuth/file credentials. Codex reads the official usage endpoint, uses `metered_feature` as the stable identity for additional limits, and derives normalized plan metadata. It queries the reset-credit detail endpoint independently of whether the usage summary contains `rate_limit_reset_credits`. If that detail request fails while the usage summary reports a positive current count, the collection is `partial` and stores the latest count with an empty detail list instead of carrying forward older quantities or expired credits. If neither endpoint provides reliable reset-credit information, older reset-credit data is cleared without degrading otherwise usable quota windows. Codex `primary_windows` keeps one representative from the default account family and one from `codex_bengalfox`, preferring the longest (normally weekly) window in each family, so the default 5-hour window or code-review limits cannot hide Spark. At the next activity-eligible scheduled scan, existing Codex v1 snapshots that use positional `*-primary`/`*-secondary` IDs trigger one immediate v2 active recollection even when freshness or `next_probe_at` would normally defer it. The upgrade attempt is recorded before the request, so a failure returns to the normal retry backoff instead of bypassing it repeatedly. Legacy raw windows remain stored for diagnosis, but the API reports them as `unknown`/`stale` before a successful upgrade and `error`/`stale` after a failed upgrade; a successful v2 probe atomically replaces the old IDs, and later passive Header observations cannot downgrade the snapshot version. No reset-credit consume operation is exposed through the Management API. Claude reads usage and profile, reporting `partial` when quota succeeds but profile metadata fails. Antigravity calls the grouped quota-summary endpoint with the credential `project_id` and maps only `gemini-5h`, `gemini-weekly`, `3p-5h`, and `3p-weekly` into stable `gemini` and `third-party` model scopes, and queries `loadCodeAssist` (`{"metadata":{"ideType":"ANTIGRAVITY"}}`) to derive subscription plan metadata (`g1-ultra-tier` -> `Ultra`, `g1-ultra-lite-tier` -> `Ultra Lite`, `g1-pro-tier` -> `Pro`, `free-tier` -> `Free`, preferring `paidTier` over `currentTier`; a failed or malformed subscription read marks the collection `partial` and retains the last-known plan). Numeric fractions, numeric strings, and percentage strings are accepted; disabled, unknown, or malformed buckets are omitted independently. Both weekly buckets are required before a response can replace the last-known snapshot, while either 5-hour bucket remains independently optional. Primary selection keeps one window per stable scope and prefers that scope's 5-hour bucket when present. At the next activity-eligible scheduled scan, existing model-ID Antigravity v1 snapshots trigger an immediate active recollection; they are reported as `unknown`/`stale` while upgrade is pending and `error`/`stale` after a failed upgrade, with normal retry backoff. A successful probe atomically replaces the legacy model windows. Kimi reads coding usage and preserves both the account usage summary and each returned limit window while accepting numeric fields encoded as numbers or strings. Kimi provider limits take primary-window priority over its aggregate summary so weekly and duration limits remain visible in list views. Provider API-key credentials that cannot use these OAuth collectors are returned as `unsupported`.

xAI queries three fixed Grok CLI endpoints concurrently within one probe timeout: billing, its `format=credits` variant, and `/v1/user?include=subscription`. All requests use CLI token-auth, Grok CLI `1.0.70` client-version, matching pager/shell user-agent, and optional user-ID headers. It accepts camelCase/snake_case billing fields and `{ "val": ... }`, numeric, or string cent values.

- Subscription eligibility is independent of billing amounts. Explicit null, empty, `Free`, or `None` subscription tiers mean `Free` and suppress all weekly/product-usage windows, even if the credits response contains a period or percentages. Confirmed free profiles with a valid empty monthly response successfully replace old paid quota with no windows and `quota_status=unknown`.
- Recognized paid tiers are `SuperGrok`, `SuperGrokPlus`, `SuperGrokPro`, `SuperGrokHeavy`, and `XPremiumPlus`; case, separators, and the `SUBSCRIPTION_TIER_` prefix are normalized. The profile plan takes precedence over the monthly-limit heuristic (`15000` cents -> SuperGrok, `150000` cents -> SuperGrok Heavy). Missing, malformed, unavailable, or unrecognized subscription tiers do not establish paid eligibility. An unrecognized string remains visible as the plan name. If the profile cannot supply a plan, the monthly-limit heuristic only fills an absent plan under the active probe's snapshot lock; it cannot replace an existing plan name, premium flag, or subscription expiry. A subsequent explicit profile result can replace that last-known metadata.
- Valid explicit `creditUsagePercent` values on a 0–100 scale produce `xai-weekly-usage`, with the current period end as reset time. Supplied weekly period metadata must be consistent and current for both explicit and inferred amounts; expired or malformed ends, future starts, wrong period types, and conflicting period aliases reject the whole weekly/product observation. Missing reset metadata stays unknown for otherwise valid explicit amounts. Each monthly, weekly, and product window expires no later than its own observed reset, including a reset that has already passed by collection completion; its freshness limit starts at the window's observation time. Snapshot freshness ends at the earliest effective window deadline. An omitted percentage means zero usage only when the current profile confirms a recognized paid tier, the response explicitly describes a weekly period ending in the future, any supplied start is valid and not in the future, and product usage does not contradict zero. Explicit null, malformed/out-of-range percentages, conflicting aliases, and invalid periods never imply 100% remaining. Product amounts that are missing or invalid remain unknown instead of becoming zero; product percentages describe shares of the same allowance, not separate quotas. They remain visible as detail but never independently determine the credential's aggregate quota status, including when an older product amount is retained after a partial collection.
- `xai-monthly-spend` is a monthly USD window only for a positive `monthlyLimit`; zero or missing limits do not imply exhaustion. Positive `onDemandCap` produces `xai-on-demand` with explicit or derived usage when available, otherwise unknown usage; missing or zero caps omit that window.
- Failure or incomplete data in one component keeps other usable amounts and reports `partial`. With usable amounts from at least one component, the monthly/on-demand and weekly/product groups are replaced independently: failed groups retain still-valid stored windows with their original values, observation times, and expiry. An unknown incoming amount cannot overwrite a still-valid numeric observation in a failed group. A successful group can remove old windows when caps are disabled or entries disappear; confirmed free profiles remove the weekly/product group. Expired retained windows are pruned, and a complete later observation replaces retained values normally. Without any observed amounts, a failed or incomplete collection retains the previous snapshot, plan, and observation time and uses normal retry backoff. Client-upgrade, authorization, and rate-limit errors take precedence over generic parsing errors. The longest `Retry-After` across failed components delays the next scheduled probe in both partial and failed collections, independently of which error is displayed, without extending quota freshness. A subsequent successful collection clears the error and failure count. Confirmed free empty snapshots follow the successful replacement rule above.
- At the next activity-eligible scheduled scan, xAI snapshots older than v3 trigger recollection even while otherwise fresh. The upgrade attempt is recorded before probing, so failures return to normal retry backoff. Successful collection replaces legacy quota atomically.

Claude plan metadata comes from `/api/oauth/profile`; failed or unrecognized profile reads retain the last known plan. Claude reset counts are read separately with `GET /api/oauth/usage?cedar_ember=1&skip_spend=1`. For an eligible account with a valid grant list, `reset_credits.available_count` sums the remaining resets in grants that have started, have not expired, and are not paused. This is a remaining count, not a guarantee that a reset can be redeemed at the current usage level. The `credits` array is empty because Claude grants may cover multiple resets rather than individual Codex-style credits. Missing or ineligible grant data produces `reset_credits: null`; a failed or malformed reset read clears the prior reset observation and marks collection `partial`, while retaining successfully collected windows and plan data. Home only observes this information and never consumes a reset grant.


Collectors read DB credentials directly and never accept a URL from HMC. Credential-bearing quota requests only follow redirects within the original scheme, host, and effective port; cross-origin redirects and HTTPS downgrades are rejected before forwarding the request. Before probing, they resolve the latest DB credential and use its currently stored access token without invoking OAuth refresh; credential refresh remains owned by the independent runtime refresh subsystem. They use the current hot-reloaded global proxy unless the credential has its own proxy. They use a 20-second request timeout, a per-provider concurrency limit of 3 on PostgreSQL and a global limit of 1 on SQLite, a per-credential DB lease, and a five-minute exponential retry backoff with per-credential jitter capped near one hour. `Retry-After` can extend the next attempt. Disabled credentials and credentials blocked by an OAuth refresh failure are not actively probed; model execution cooldowns do not prevent quota collection, and quota collection's own retry backoff (`next_probe_at`) defers scheduled scans without blocking on-demand force recollection. Persisted unavailable/error state from an expired cooldown or cleared refresh block no longer blocks recovery. Successful snapshots are fresh for 30 minutes. Failures preserve last-known windows and store only structured, redacted error metadata.

Credential fields:

| Field | Type | Description |
| --- | --- | --- |
| `credential_id` | string | Stable Home auth UUID used by the detail path. |
| `auth_index` | string/null | Current runtime auth index. |
| `provider` | string | Normalized provider ID. |
| `credential_type` | string | `oauth`, `provider_api_key`, `file_auth`, `vertex`, or `unknown`. |
| `label` | string | Safe display label with a stable fallback. |
| `account`, `project` | string/null | Masked display account/project metadata when present. Search uses these displayed values. |
| `credential_status` | string | `enabled`, `disabled`, `unavailable`, `cooldown`, or `unknown`. |
| `quota_status` | string | `healthy`, `low`, `exhausted`, `unknown`, `error`, or `unsupported`. |
| `freshness` | string | `fresh`, `stale`, or `never`. `stale` is computed when current time reaches `expires_at`; a legacy observation without an expiry is also stale. |
| `collection_status` | string | `idle`, `collecting`, `success`, `partial`, `failed`, or `unsupported`. |
| `source` | string/null | `response_header`, `active_probe`, `mixed`, or `null`. |
| `observed_at`, `expires_at` | string/null | Latest valid observation and its freshness deadline. |
| `earliest_reset_at` | string/null | Earliest reset across all effective windows, including windows omitted from `primary_windows`. Stale last-known values may be in the past. |
| `last_attempt_at`, `last_success_at`, `next_probe_at` | string/null | Collection scheduling metadata. |
| `consecutive_failures` | integer | Consecutive collection failures. |
| `primary_windows` | array | Provider-aware stable selection of at most two current windows. Codex returns one longest representative for the default account family and one for `codex_bengalfox` when present. |
| `window_count` | integer | Number of all current windows. |
| `error` | object/null | Redacted collection error. Messages are capped at 500 bytes. |
| `runtime` | object/null | Home and CPA ownership metadata. |
| `plan` | object/null | Provider subscription plan metadata derived by the collector (for example Codex `Pro 20x` or xAI `SuperGrok`). Shape: `{"name": "Pro 20x", "premium": true}`; optional `expires_at` is the provider-reported subscription end in RFC3339 UTC, distinct from quota reset and snapshot freshness. Collectors retain the last-known plan when optional subscription metadata is unavailable; an authoritative recognized free tier replaces a previous paid plan with `Free`. |

Quota window fields:

| Field | Type | Description |
| --- | --- | --- |
| `id` | string | Stable per-credential window ID. |
| `label`, `scope_id`, `currency` | string/null | Optional display metadata. |
| `scope` | string | `account`, `project`, `model`, `organization`, or `unknown`. |
| `mode` | string | `rolling`, `fixed`, `balance`, or `unknown`. |
| `status` | string | Window-level quota status. |
| `unit` | string | `requests`, `tokens`, `credits`, `currency`, `percentage`, or `unknown`. |
| `used`, `remaining`, `limit` | number/null | Normalized quantities. |
| `used_ratio`, `remaining_ratio` | number/null | Normalized ratios in `[0,1]`. |
| `is_unlimited` | boolean | Whether this window has no finite limit. |
| `reset_at` | string/null | Next reset boundary. |
| `window_seconds` | integer/null | Duration when it has a safe seconds representation. |
| `period_unit`, `period_value` | mixed | Structured display period. Unit is `minute`, `hour`, `day`, `week`, `month`, or `unknown`; `period_value` is positive for known units and `null` for `unknown`. |
| `source` | string | Window collection source. |
| `observed_at` | string | Actual window observation time. |

### GET `/quota/credentials`

Returns filtered, paginated current credential snapshots.

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `limit` | integer | `50` | Page size from 1 to 200. |
| `offset` | integer | `0` | Non-negative result offset. |
| `search` | string | none | Case-insensitive contains match over label, account, project, auth index, and provider. |
| `ids` | string/CSV | none | One or more exact, case-sensitive credential IDs for direct batch joins. ID-filtered reads load quota windows only for the requested credentials while `global_summary` remains unfiltered. |
| `provider` | string/CSV | none | One or more provider IDs. |
| `quota_status` | string/CSV | none | One or more quota statuses. |
| `freshness` | string/CSV | none | `fresh`, `stale`, or `never`. |
| `source` | string/CSV | none | `response_header`, `active_probe`, `mixed`, or `none`. |
| `credential_status` | string/CSV | none | One or more credential statuses. |
| `collection_status` | string/CSV | none | One or more collection statuses. |
| `sort` | string | `risk_desc` | `risk_desc`, `observed_at_desc`, `observed_at_asc`, `reset_at_asc`, `provider_asc`, or `label_asc`. `reset_at_asc` uses the returned `earliest_reset_at`, with `null` values last. |

`summary` and `facets` cover the complete filtered result before pagination. `global_summary` covers all visible credentials without list filters. `needs_attention` counts each credential once when it is non-healthy, non-fresh, partial, or failed.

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

Returns the same credential core object, every current window in stable order, optional provider-specific read-only detail metadata, collection metadata, and `generated_at`. Unknown or unsupported current credentials return HTTP `200`; missing, deleted, or invisible credentials return `404`.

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

`reset_credits` is `null` when the provider does not report this capability or no reliable observation is available. It is detail-only and is not included in `GET /quota/credentials` list items. `available_count` is the latest provider-reported number of currently available credits, `observed_at` is the time of that reset-credit observation, and `credits` contains the bounded, expiry-sorted list of currently available Codex rate-limit reset credits. When the usage summary supplies a positive count but the independent detail request fails, `available_count` remains current while `credits` is empty and `collection_status=partial`; older quantities and expired detail rows are not presented as current. Credit entries expose only status and timing metadata; provider reset-credit identifiers are not returned. This endpoint is read-only and does not consume a credit.

The scheduled quota collector scans once per minute. Normally, a credential is probed only when Home received usage for it during the previous 30 minutes and that usage is newer than the activity consumed by its last active probe. Exactly 30 minutes without usage is considered inactive. An active Devin quota cooldown is an exception: even without traffic, Home rechecks it hourly. A fresh probe with positive daily and weekly balances can release the exhausted scope early; missing or zero balances cannot. Home records activity at its exact receive time. A lease claim captures but does not consume the eligible activity watermark; the watermark is consumed only when a successful or failed probe result is persisted, so another Home can reclaim an abandoned expired lease while usage received during the probe remains pending. New usage does not bypass snapshot freshness, `next_probe_at`, an active DB lease, or quota retry backoff; it only makes the credential eligible for the next otherwise-due scheduled probe. Activity watermarks are internal runtime state and are not exposed by these APIs.

Usage activity is attributed to the active DB credential resolved from `auth_index`, so a delegated executor's reported provider does not suppress scheduled collection; provider-specific passive observations still require the reported provider to match the credential provider. When a scheduled scan finds an expired `collecting` lease without a recoverable recent-activity watermark, it clears the lease and returns the collection to `idle` without issuing another upstream request.

### POST `/quota/collect`

Starts an asynchronous on-demand quota collection round and returns how many credentials were accepted into the local collector queue. This is the only quota endpoint that is not read-only. On-demand jobs share the same process-wide provider concurrency controls as scheduled collection and are deduplicated per credential while queued or running.

Request body (all fields optional; an empty body collects every eligible credential):

| Field | Type | Description |
| --- | --- | --- |
| `credential_ids` | string array | Only these credential IDs are collected. |
| `providers` | string array | Only these providers are collected: `claude`, `antigravity`, `codex`, `kimi`, `xai`, `meta`; `grok` is accepted as an alias for `xai`, and `muse` is accepted as an alias for `meta`. Other values return `400`. Both filters combine with AND semantics. |

Response `202`:

```json
{
  "accepted": 2,
  "running": true
}
```

`accepted` counts eligible credentials newly queued by this request. Disabled, collector-unsupported, and already queued/running local credentials are skipped; an execution cooldown neither triggers nor blocks quota collection. The scheduled collector still requires recent unconsumed usage and honors snapshot freshness, `next_probe_at`, quota retry backoff, and the DB probe lease, so a cooling credential with no new requests is not probed continuously. When a queued job reaches a concurrency slot it force-claims the DB probe lease: an active lease is still respected, but the scheduled collector's activity and scheduling gates do not suppress the requested attempt. Collection only updates the quota snapshot and does not clear the execution cooldown. The collection round runs in the background; read updated snapshots through `GET /quota/credentials` after it finishes. When the runtime has no quota collector wired, the route returns `404` with `QUOTA_RECOLLECT_UNSUPPORTED` and `capabilities.quota_recollect` is `false`.


Quota endpoint validation errors use:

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

Invalid filters, sorts, or pagination return `400`; missing credentials return `404`; temporary database/context unavailability returns `503`; other database read failures return `500`.

### Usage Observability Conventions

These endpoints read persisted `usage`, `billing_charge`, `api_key`, `user`, and `auth` data. Responses never return raw client access keys, provider API keys, OAuth tokens, cookies, authorization headers, complete payloads, or complete failure bodies. They may return `api_key_masked`, redacted `body_preview`, and payload summaries.

Canonical token accounting is available only when `capabilities.usage_token_breakdown_v2=true`. Clients must read that declared capability and must not infer support by probing a usage route or rebuilding a breakdown from the legacy token counters. While the capability is `false`, the server may already return `token_breakdown` objects for newly normalized rows, but the selected range can still contain historical rows awaiting backfill. The legacy `input_tokens`, `output_tokens`, `reasoning_tokens`, `cached_tokens`, `cache_read_tokens`, `cache_creation_tokens`, and `total_tokens` fields remain available for diagnostics and backward compatibility; they are not mutually exclusive and must not be stacked into a total.

`input_tokens` and `output_tokens` use one display rule across `/usage/overview` (`totals`, `trend[]`, `model_efficiency[]`, and `top`), `/usage/records`, `/usage/records/:id`, `/usage/export`, `/usage/aggregates`, `/usage/realtime` (`current_usage[]`), `/usage/session-tree`, and the `/request-events` list, detail, and export APIs. The rule matches `/billing/charges` and `/billing/overview`. When a usage row has v2 token accounting with `complete` quality, `input_tokens` includes uncached input, cache reads, and cache writes, and `output_tokens` includes non-reasoning and reasoning output. Pending backfills and `unclassified` or `inconsistent` rows keep the original counters. Aggregates sum this per-row value. `reasoning_tokens`, `cached_tokens`, `cache_read_tokens`, `cache_creation_tokens`, `total_tokens`, and `token_breakdown` are unchanged. In request and usage records (including exports), `performance.tps` divides the displayed `output_tokens` by the full request latency in seconds, without subtracting TTFT. TPS is null when latency or displayed output is not positive. This read-time conversion does not rewrite stored usage rows.

When enabled, `totals`, every `trend[]` bucket, every usage record, and every aggregate item include this schema:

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

All values are non-negative and the buckets are mutually exclusive. The enforced invariants are `input.total_tokens = uncached_tokens + cache_read_tokens + cache_write_tokens`, `output.total_tokens = non_reasoning_tokens + reasoning_tokens`, and `total_tokens = input.total_tokens + output.total_tokens + unclassified_tokens`. `quality` is `complete`, `unclassified`, or `inconsistent`. Contradictory upstream totals are not silently repaired: the authoritative total is placed in `unclassified_tokens` and quality becomes `inconsistent`. Legacy rows from known protocol families are normalized during ingestion or the resumable background backfill; unknown provider semantics remain `unclassified`. The backfill uses a persisted high-water cursor and PostgreSQL advisory lock, rechecks for late pre-v2 rows during mixed-version operation, does not modify historical billing charges, and enables the capability only after no pre-v2 rows remain.

The aggregate range parameters apply to `/usage/overview`, `/usage/aggregates`, `/usage/realtime`, `/usage/health/providers`, and `/usage/health/credentials`, and they also act as the base range for `/usage/records` and `/usage/export`. All usage ranges use the half-open interval `[from,to)`: `from` is included and `to` is excluded. A date-only `to` value is normalized to the next local midnight, so the selected calendar day remains fully included across DST transitions. `/usage/overview` and `/usage/aggregates` automatically fill a recent 24-hour window when `from` or `to` is missing; `/usage/records` and `/usage/export` do not fill a time range automatically.

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `from` | string | `to - 24h` for `/usage/overview` and `/usage/aggregates`; none for other endpoints | Start time. Supports `YYYY-MM-DD`, RFC3339, or Unix seconds. Date-only values are interpreted as 00:00:00 in `timezone`. |
| `to` | string | current time for `/usage/overview` and `/usage/aggregates`; none for other endpoints | Exclusive end time. Supports `YYYY-MM-DD`, RFC3339, or Unix seconds. Date-only values include the full day in `timezone` by using the next local midnight as the exclusive boundary. |
| `timezone` | string | `UTC` | Statistics timezone for date-only `from`/`to` and `day`/`week` trend buckets. |
| `provider` | string | none | Exact provider filter. |
| `model` | string | none | Fuzzy model filter. |
| `credential_type` | string | none | Execution credential type: `provider_api_key`, `oauth`, `file_auth`, `vertex`, or `unknown`. |
| `home_ip` | string | none | Home node IP. |
| `endpoint` | string | none | Fuzzy endpoint filter. |

Amount fields use the current Home billing credit/point unit. When billing is enabled and usage can be attributed to `billing_charge`, `amount` or `total_amount` returns a number, `currency` returns `credits`, and `billing_basis` returns `billing_charge`. When attribution is not reliable, amount fields return `null`; the API does not fabricate estimated charges.

Key `UsageRecordSummary` fields:

| Field | Type | Description |
| --- | --- | --- |
| `account_id` | string/null | Logical account ID configured for the upstream API key. |
| `upstream_origin` | string/null | Observed upstream origin without userinfo. |
| `upstream_endpoint` | string/null | Upstream method and path (path only for WebSocket), without query parameters. |
| `upstream_transport` | string/null | `http`, `websocket`, `websocket_relay`. |
| `upstream_request_id` | string/null | Upstream request ID parsed from the payload. |
| `session_id` | string/null | Session identifier associated with this turn. |
| `parent_session_id` | string/null | Parent session identifier for subagent/fork delegations. |
| `root_session_id` | string/null | Root session identifier representing the entire conversation or agent tree. |
| `event_type` | string/null | Normalized event type, parsed from payload fields or derived from the endpoint. |
| `upstream_status_code` | integer/null | Upstream status code parsed from structured usage columns or payload fields. |
| `source` | string/null | Source reported by CPA. An empty source returns `null`. A source matching the request's `api_key` uses the same masking format as `client.api_key_masked`. |
| `service_tier` | string/null | Usage payload service tier. |
| `reasoning_effort` | string/null | Usage payload reasoning effort. |
| `token_breakdown` | object | Canonical v2 mutually exclusive input/output/unclassified token buckets. Consume only when `capabilities.usage_token_breakdown_v2=true`. |
| `client.client_ip` | string/null | Caller IP associated with the usage payload. This is not treated as the CPA node IP. |
| `client.user_agent` | string/null | Caller User-Agent reported in the usage payload. |
| `credential.api_key_preview` | string/null | Redacted provider API key preview when available; raw keys are never returned. |
| `billing.balance_before` / `billing.balance_after` | number/null | Balance before and after the charge when linked to `billing_charge`. |
| `runtime.home_ip` / `runtime.home_port` | string/integer/null | Home node identity that persisted the usage record. |
| `runtime.cpa_node_id` / `runtime.cpa_ip` / `runtime.cpa_port` / `runtime.cpa_label` | mixed | CPA ownership fields. Home fills missing CPA node ID/IP from the trusted RESP/mTLS runtime identity when the CPA payload does not report them. |
| `runtime.request_log_available` | boolean | Whether the request log is locally present or can be downloaded through configured cluster forwarding. Remote availability is routability, not a remote file-existence guarantee. |
| `runtime.log_home_ip_required` | boolean | Whether request log download requires the Home IP. |

### GET `/usage/overview`

Returns a usage overview with the applied range, short-window live snapshot, totals, trends, default top groups, and activity buckets.

Query parameters in addition to aggregate range parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `interval` | string | `auto` | `minute`, `hour`, `day`, `week`, or `auto`. `day` and `week` buckets use `timezone`; response timestamps remain UTC RFC3339. A response is limited to 10,000 trend buckets. `auto` promotes to a coarser interval when needed; an explicit interval that exceeds the limit returns `400 invalid_interval_range`. |

Top-level response fields:

| Field | Type | Description |
| --- | --- | --- |
| `range` | object | Applied time range, timezone, and interval. |
| `live` | object | Recent short-window RPM, TPM, error rate, and latency. |
| `totals` | object | Request counts, success/failure counts, tokens, `token_breakdown`, amount, latency, and active subject counts. |
| `trend` | array | Contiguous trend buckets intersecting the applied half-open range at `interval`, including zero-request buckets. Every bucket contains `token_breakdown`; the first and last buckets may be partial. |
| `cost_breakdown` | array | Empty when reliable cost splitting is unavailable; the API does not fabricate indivisible cost details. |
| `model_efficiency` | array | Model efficiency list sorted by total tokens. |
| `top` | object | `users`, `client_keys`, `credentials`, `providers`, `models`, `endpoints`, and `errors`. |
| `activity` | array | Health activity series aligned one-for-one with the contiguous trend buckets. `status` is `empty` for zero requests, `healthy` below 5% errors, `degraded` from 5% to below 50% errors, and `unavailable` from 50% errors. |

### GET `/usage/records`

Returns the request record table with server-side pagination, filters, and sorting.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `limit` | integer | `50` | Maximum `200`. |
| `offset` | integer | `0` | Page offset. |
| `sort` | string | `timestamp_desc` | Supports `timestamp_desc`, `timestamp_asc`, `tokens_desc`, `tokens_asc`, `cost_desc`, `cost_asc`, `latency_desc`, `latency_asc`, and `failed_first`. |
| `search` | string | none | Fuzzy search across request ID, provider, model, endpoint, Home IP, CPA node ID/IP/label, username, masked key, and credential label. |
| `status` | string | none | `success` or `failed`. |
| `status_code` | integer | none | HTTP/failure status code. 2xx/3xx values match successful requests; other values match `fail_status_code`. |
| `request_id` | string | none | An 8-character value filters by literal request ID suffix; other lengths match exactly. Returns every matching record with its full `request_id`; `%` and `_` are not wildcards. |
| `session_id` / `parent_session_id` / `root_session_id` | string | none | Session hierarchy filter for turn, parent task, or root workflow. Matches both raw identifiers and canonical UUIDv8 projections. |
| `event_type` | string | none | Normalized event type filter. Common values include `completion`, `response`, `message`, `embedding`, and `stream`. |
| `cpa_node` | string | none | Fuzzy filter across structured CPA node ID, CPA IP, CPA label, and CPA port. |
| `user` / `user_id` | string / integer | none | Username or user ID. |
| `client_key` / `client_key_id` | string / integer | none | Client access key masked value, label, or ID. |
| `credential_id` / `auth_index` | string | none | Execution credential filter. |
| `executor_type` | string | none | Exact executor type filter. |
| `min_latency_ms` / `max_latency_ms` | integer | none | Latency range. |
| `min_amount` / `max_amount` | number | none | Billing amount range. |

The response contains `items`, `total`, `limit`, `offset`, `sort`, and `sortable_fields`. `items[]` is a redacted request summary with legacy `tokens`, canonical `token_breakdown`, `performance`, `client`, `credential`, `billing`, `runtime`, and optional `error`.

### GET `/usage/records/:id`

Returns one usage detail. `id` is the usage ID.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `include_payload` | boolean | `false` | Return a redacted payload summary. |
| `include_logs` | boolean | `false` | Return up to 20 redacted log lines when a local request log is found. Remote nodes or missing files return an empty array. |

The response contains `record`, `payload_summary`, `log_excerpt`, and `related`. `payload_summary` only contains `method`, `stream`, `message_count`, and `tool_count`; raw payloads are never returned. `related.request_log` contains `request_id`, `home_ip`, `home_port`, `available`, and `download_url` with the same local-file and remote-forwarding availability semantics as the request event APIs.

### GET `/usage/session-tree`

Returns the hierarchical session tree and request timelines on demand for a given session, root session, or request ID.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `session_id` / `root_session_id` / `request_id` / `id` | string | none | The identifier to look up (supports raw names, prefixed IDs, or canonical UUIDv8). If a `request_id`, `id`, or subagent `session_id` is supplied, the endpoint resolves the root session and returns the full hierarchy. |

The response contains `root_session_id`, `total_sessions`, `total_requests`, `total_tokens`, and `tree[]`. Each tree node includes aggregated token metrics (`input_tokens` and `output_tokens` follow the usage display rule), first/last seen timestamps, failure counts, optional subagent node metadata (`node_kind`, `is_fork`, `is_compaction`), child sessions (`children[]`), and request turns (`timeline[]`).

### GET `/usage/aggregates`

Returns server-side aggregate rankings after full-result sorting.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `group_by` | string | required | `user`, `client_key`, `credential`, `provider`, `model`, `endpoint`, `home_ip`, `executor_type`, or `status_code`. |
| `metric` | string | `request_count` | `request_count`, `total_tokens`, `total_amount`, `failed_count`, `avg_latency_ms`, or `p95_latency_ms`. |
| `direction` | string | `desc` | `desc` or `asc`. |
| `limit` | integer | `20` | Maximum `100`. |
| `offset` | integer | `0` | Page offset. |

The response contains `group_by`, `metric`, `direction`, `items`, `total`, `limit`, `offset`, and `sortable_metrics`. Every `items[]` entry includes canonical `token_breakdown` in addition to the legacy token counters.

### GET `/usage/export`

Exports redacted request records for the current records filters.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `format` | string | `csv` | `csv` or `jsonl`. |
| records filters | mixed | none | Same as `GET /usage/records`. When `limit` is omitted, the endpoint exports at most `10000` rows by default; explicit `limit` values are also capped at `10000`. |

Responses are attachments. CSV uses `text/csv; charset=utf-8`; JSONL uses `application/x-ndjson`.

Export fields are flattened redacted summaries. In addition to core record response fields, they include `error_status_code`, `error_message`, `error_body_preview`, `request_log_available`, and `log_home_ip_required`. Token accounting v2 is exported as `token_breakdown_schema_version`, `token_breakdown_quality`, `token_breakdown_total_tokens`, the four `token_breakdown_input_*` fields, the three `token_breakdown_output_*` fields, and `token_breakdown_unclassified_tokens`.

### GET `/request-events`

Returns the request event list for the management UI. This endpoint is DB-backed and read-only. It reads persisted usage observability records and does not read or consume `/observability/usage/queue`.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `from` / `to` / `timezone` | string | none / `UTC` | Same as `/usage/records`. |
| `limit` / `offset` | integer | `50` / `0` | Server-side pagination. `limit` is capped at `200`. |
| `sort` | string | `timestamp_desc` | Supports `timestamp_desc`, `timestamp_asc`, `latency_desc`, `latency_asc`, `tokens_desc`, `tokens_asc`, `cost_desc`, `cost_asc`, and `failed_first`. |
| `search` | string | none | Fuzzy search across request ID, provider, model, endpoint, Home IP, CPA node ID/IP/label, username, masked key, and credential label. |
| `request_id` | string | none | An 8-character value filters by literal request ID suffix; other lengths match exactly. Matching requests remain separate records with full IDs, including when their final 8 characters are identical. |
| `session_id` / `parent_session_id` / `root_session_id` | string | none | Session hierarchy filter for turn, parent task, or root workflow. Matches both raw identifiers and canonical UUIDv8 projections. |
| `event_type` | string | none | Event type filter. The value is parsed from `event_type`/`type` payload fields or derived from the endpoint. Common values are `completion`, `response`, `message`, `embedding`, and `stream`. |
| `status` / `status_code` | string / integer | none | `success`, `failed`, or status code filter. |
| `provider` / `model` | string | none | Exact provider filter and fuzzy model filter. |
| `home_ip` | string | none | Home node filter. |
| `cpa_node` | string | none | Fuzzy filter across structured CPA node ID, CPA IP, CPA label, and CPA port. Home fills missing CPA node ID/IP from the trusted RESP/mTLS runtime identity when available. |
| `credential_id` / `auth_index` | string | none | Execution credential filter. |
| `user` | string | none | Username or user ID search. |
| `client_key` | string | none | Client access key masked value, label, or ID search. |
| `min_latency_ms` / `max_latency_ms` | integer | none | Latency range. |

The response contains `items`, `total`, `limit`, `offset`, and `sort`. `items[]` is a request event object with these key fields:

| Field | Type | Description |
| --- | --- | --- |
| `id` | string | Stable event ID in the `evt_<usage_id>` format. |
| `session_id` / `parent_session_id` / `root_session_id` | string/null | Session hierarchy identity fields for agent/subagent and multi-turn workflows. |
| `event_type` | string | Event type, parsed from the payload first and derived from the endpoint when absent. |
| `status` / `failed` / `status_code` / `upstream_status_code` | mixed | Request success/failure state and HTTP status. Successful requests default to `status_code=200` when no explicit status is available. |
| `provider` / `model` / `original_model` / `model_alias` / `endpoint` | mixed | Model and routing metadata. |
| `runtime.home_ip` / `runtime.home_port` / `runtime.home_id` | mixed | Home node that persisted the usage record. `home_id` is `home_ip:home_port` when the port is available. |
| `runtime.cpa_node_id` / `runtime.cpa_ip` / `runtime.cpa_port` / `runtime.cpa_label` | mixed | CPA ownership metadata. Home fills missing CPA node ID/IP from the trusted RESP/mTLS runtime identity when the CPA payload does not report them. |
| `source` | string/null | Source reported by CPA, as in `/usage/records`. |
| `credential` | object | Execution credential type, ID, auth index, provider, label, source, and redacted `api_key_preview`. |
| `client` | object | User, client key ID/label, redacted `client_key_masked`, and caller client IP. |
| `error` | object | Redacted error status, upstream status, reason, message, and body preview. |
| `tokens` / `performance` / `billing` | object | Token, latency/TTFT/TPS, and billing metadata. `tokens.input_tokens` and `tokens.output_tokens` follow the usage display rule in Usage Observability Conventions; list, detail, and export responses use the same values. |
| `token_breakdown` | object | Canonical v2 mutually exclusive input/output/unclassified token buckets, the same object as `/usage/records`. Consume only when `capabilities.usage_token_breakdown_v2=true`; otherwise read the legacy `tokens` counters. |
| `related.request_log` | object | Request log link metadata, including `home_ip` and `home_port` when available. Local availability is checked against the filesystem. For a remote Home, `available=true` and `download_url` mean cluster forwarding is configured and the download can be attempted. |

### GET `/request-events/filter-options`

Returns compact option lists for the request event filter UI. It accepts the same filters as `GET /request-events`, ignores pagination parameters, and returns distinct values from the filtered result set.

Response fields:

| Field | Type | Description |
| --- | --- | --- |
| `event_types` | array | Distinct normalized event types. |
| `providers` | array | Distinct providers. |
| `models` | array | Distinct models. |
| `home_ips` | array | Distinct Home IPs. |
| `cpa_nodes` | array | Distinct CPA labels, node IDs, or IPs. |
| `status_codes` | array | Distinct HTTP/upstream status codes encoded as strings for UI select controls. |

### GET `/request-events/:id`

Returns a single request event. `id` accepts either `evt_<usage_id>` or the raw usage ID.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `include_payload` | boolean | `false` | Return a redacted payload summary. Raw payloads are never returned. |
| `include_logs` | boolean | `false` | Return up to 20 redacted log lines when a local request log is found. |
| `include_related` | boolean | `false` | Compatibility parameter. The event object always includes `related`. |

The response contains `event`, `payload_summary`, and `log_excerpt`. `event` has the same shape as list items. `payload_summary.body_preview` is always `null` to avoid exposing request bodies. Log excerpts are local-only; remote logs are downloaded through `related.request_log.download_url` instead.

### GET `/request-events/export`

Exports request events for the current filters. Supports `format=csv` and `format=jsonl`; responses are attachments named `request-events.csv` or `request-events.jsonl`.

This endpoint accepts the same filters and sort parameter as `GET /request-events`, ignores pagination parameters, and exports at most `10000` rows. Export fields are flattened redacted summaries of list event objects, including Home/CPA, credential, client, error, token, performance, billing, and request log link fields.

### GET `/usage/realtime`

Returns a short-window realtime snapshot suitable for management panel polling.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `window_seconds` | integer | `900` | Statistics window. |
| `bucket_seconds` | integer | `60` | Velocity bucket size. |
| `group_by` | string | `model` | `model`, `provider`, `client_key`, or `credential`. |

Aggregate range parameters are also supported. The response contains `velocity`, `latency_distribution`, and `current_usage` grouped by `group_by`.

### GET `/usage/health/providers`

Returns recent-window health status by provider. Supports `window_seconds` and aggregate range parameters.

`items[]` contains `id`, `label`, `status`, `provider`, `recent_success_count`, `recent_failed_count`, `recent_error_rate`, `last_error_at`, `last_error_status`, `last_error_message`, `next_retry_at`, `avg_latency_ms`, and `p95_latency_ms`. `next_retry_at` comes from execution credential retry/cooldown metadata and is `null` when attribution is unavailable. `status` is `healthy`, `degraded`, `unavailable`, or `unknown`.

### GET `/usage/health/credentials`

Returns recent-window health status by execution credential. Parameters are the same as provider health. The response `subject` is `credential`, and `items[].credential_type` comes from usage/auth metadata. When credential metadata marks a credential as `disabled` or `unavailable`, `status` returns that state first.

### GET `/request-logs`

Returns the request log index. The index is generated from usage records. Local records are checked against the current Home filesystem; remote records are marked routable when cluster forwarding is configured.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `request_id` | string | none | An 8-character value filters by literal request ID suffix; other lengths match exactly. Select a candidate by its full `request_id` before downloading its log. |
| `home_ip` | string | none | Home node filter. |
| `from` / `to` | string | none | Time range. |
| `provider` / `model` | string | none | Provider/model filter. |
| `status` / `status_code` | string / integer | none | Status filter. |
| `limit` / `offset` | integer | `50` / `0` | Pagination. |
| `search` | string | none | DB-side fuzzy search across request ID, model, provider, and status. Numeric timestamps or `.log` file name searches are matched against local file names within at most `10000` base records. |

`items[]` contains `id`, `request_id`, `timestamp`, `home_ip`, `home_port`, `file_name`, `size_bytes`, `available`, `provider`, `model`, `status`, and `download_url`. Local files return exact availability, file name, and size. Remote records return `available=true` and a non-empty `download_url` when cluster forwarding is configured; `file_name` and `size_bytes` can be `null` because the current Home does not inspect the remote filesystem. Actual downloads use `GET /observability/logs/requests/:id`, and generated URLs include both `home_ip` and `home_port` when available. The download remains authoritative and can return `404` if a remote file was deleted or `502` if the target Home is unavailable.

### GET `/observability/usage/queue`

Pops the oldest queued usage records.

Query parameters:

| Query | Type | Default | Description |
| --- | --- | --- | --- |
| `count` | positive integer | `1` | Number of records to pop. |

Example response:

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

Use GET to read the cluster-wide per-transaction logging switch. PUT `{"enabled":true,"duration":600}` enables it for 1–86400 seconds (default 600). PUT `{"enabled":false}` disables it. Changes propagate on the next cluster event poll. Restarting a node does not reset the shared expiration.

Both return `{"enabled":true,"effective":false,"expires_at":"2026-12-19T04:00:00Z"}`. `enabled` is the unexpired cluster setting. `effective` also requires global Debug on the responding node. This endpoint never changes Debug. While disabled or expired, `expires_at` is null. Summary and warning policies are unchanged.

### GET `/observability/logs`

Returns application log records from the database `log` table.

Each returned `request_id` is the final 8 characters of the stored ID (shorter IDs are unchanged), so existing runtime-log interfaces display the short ID without frontend changes. The database and usage APIs retain the full request ID. Different log records may share the same display ID; use each record's `id` as its row identity.

Query parameters:

| Query | Type | Description |
| --- | --- | --- |
| `home_ip` | string | Optional Home node IP filter. |
| `client_ip` | string | Optional CPA client IP filter. |
| `request_id` | string | Optional request ID filter against stored IDs. An 8-character value matches the literal suffix; other lengths match exactly. Returns all matching log records with short display IDs; `%` and `_` are not wildcards. |
| `level` | string | Optional log level filter. |
| `search` | string | Optional case-insensitive contains match over the log `line` content. When set, the response includes a `search` field echoing the applied value so clients can detect support. |
| `after` | integer or RFC3339 | Optional timestamp lower bound. |
| `before` | integer or RFC3339 | Optional timestamp upper bound. |
| `anchor_id` | positive integer | Optional inclusive ingestion ID ceiling (`id <= anchor_id`). Reuse the server-returned value for historical pages; this is independent of timestamp ordering. |
| `before_id` | positive integer | Optional exclusive cursor record ID for loading older records in `(timestamp DESC, id DESC)` order. |
| `after_id` | positive integer | Optional exclusive cursor record ID for tailing newer records in `(timestamp DESC, id DESC)` order. |
| `limit` | integer | Maximum returned record count. Default is `100`, maximum is `1000`. |
| `offset` | integer | Pagination offset. Default is `0`. |

Cursor pagination is available on the v8 route only. When `anchor_id` is omitted, the server captures the maximum stored log ID and returns it as `anchor_id` (omitted when the entire log table is empty). The ceiling may belong to a record outside the current filters or page; never infer it from the first returned record. Reuse it with `offset`, or with `before_id` and `offset=0`, to exclude subsequently assigned IDs even if their timestamps are older. All filters and cursor bounds are intersected; results always use `(timestamp DESC, id DESC)` order. `before_id` and `after_id` are exclusive chronological positions, not ingestion ID comparisons. `total` counts the matching rows after all bounds, before `limit` and `offset`; a `before_id` response therefore reports the remaining older rows, not the original list total. Supplied `before_id` and `after_id` values are echoed in the response.

Each request reads its ceiling, count, cursor timestamps, and rows from one consistent database snapshot. The ID ceiling does not retain a database snapshot across requests: deletions, database restores, and PostgreSQL transactions that had already allocated lower IDs but commit later can change the bounded set. Timestamp cursors support chronological navigation; `after_id` alone does not guarantee delivery of late-arriving records with older timestamps.

Cursor IDs must fit the database's signed 64-bit ID range (and the server's `uint` range). Invalid values return HTTP `400` with `invalid_anchor_id`, `invalid_before_id`, or `invalid_after_id`. A missing `before_id` or `after_id` record returns HTTP `409` with `log_cursor_expired`; refresh the list and restart pagination instead of retrying that cursor. Database read failures return HTTP `500` with `log_load_failed`. The `anchor_id` ceiling remains usable if the record with that ID is deleted.

Example response:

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

Deletes all application log records from the shared database `log` table. In a cluster deployment, this clears records for every Home and CPA node; it does not delete or truncate local log files. The `removed` response field is the number of deleted database rows.

Input: none.

Example response:

```json
{
  "success": true,
  "message": "Logs cleared successfully",
  "removed": 3
}
```

### GET `/observability/logs/errors`

Lists `error-*.log` files when detailed request logging is disabled. Returns an empty list when detailed request logging is enabled.

Input: none.

Example response:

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

Downloads a request error log file.

Path parameters:

| Path | Type | Description |
| --- | --- | --- |
| `name` | string | Filename that starts with `error-` and ends with `.log`; slashes are rejected. |

Response: file attachment.

### GET `/observability/logs/requests/:id`

Downloads a Home request log file from that Home's local `logs` directory. `home_ip` identifies which Home owns the file, and optional `home_port` disambiguates Home nodes that share the same IP. When the target is not the current Home, the current Home forwards the request to the target Home over an internal mTLS-only cluster route. Files are matched by request ID, and the file system remains the source of truth, so deleted files return `404`.

Storage and usage correlation retain the full request ID. Downloads use `<id>.log` as the literal filename suffix for both full IDs and short display IDs. When multiple files match, Home returns the file with the most recent modification time.

Path parameters:

| Path | Type | Description |
| --- | --- | --- |
| `id` | string | Full stored request ID or an 8-character display ID; slashes are rejected. |

Query parameters:

| Query | Type | Description |
| --- | --- | --- |
| `home_ip` | string | Required Home node IP that owns the request log. |
| `home_port` | integer | Optional Home node port. Recommended when multiple Home nodes can share the same IP. |

Response: file attachment.

## Models

### GET `/models?scope=available|static`

Returns model definitions from either the current runtime registry or the static model catalog.

Each model includes `providers`, the authoritative provider identifiers used by `usage.provider`
and Billing model-price rules. Available v8 models additionally include `billing_models`, an array
of `{"provider": "z-ai", "model": "glm-5.3-flash"}` execution identities resolved per credential.
A public `id` such as `team/MY-MODEL` can map to multiple upstream models, including multiple models
under the same provider. Billing editors must use these pairs instead of the public `id` or the
merged display `name`. Targets are unique and sorted by provider/model; an empty array means no
billing identity could be resolved and must not be replaced with an alias-based guess.

Available models include `route_source`. Home sets it to `credential` for a registry route and
to `acp` for a route published by an enabled ACP plugin. For an ACP route, `id` is the public
ID and the single `billing_models` entry identifies the plugin and its full registered model ID.
A credential alias can share both of those identifiers with a plugin. Its winning route carries
`route_source: "credential"`. Static models omit the field.

The v8 Copilot and Devin static catalogs also include `billing_models`. For example, a Copilot
entry with catalog `id` `claude-fable-5` has the billing pair
`{"provider":"copilot","model":"copilot/claude-fable-5"}`. The Devin entry `swe-2` has the billing
model `devin/swe-2`. Billing editors merge static and available entries by billing pair.
When an older Home omits this field, editors can qualify the native Copilot and Devin static IDs
with their provider prefix. Other static models use `(providers[], id)`. Clients must not derive Billing providers from
`type`, `owned_by`, or a static catalog group name, and must omit records without a safe Billing
identity. This metadata does not rewrite existing price rules or historical charges.

Provider implementations must register every executor identifier that can appear in
`usage.provider` under the same normalized runtime registry provider key. Adding or renaming an
executor identifier requires updating the registry mapping and this model contract together.

Query parameters:

| Query | Type | Required | Description |
| --- | --- | --- | --- |
| `scope` | string | no | `available` returns models currently registered by active credentials. `static` returns static model definitions. Default: `available`. Aliases: `source`, `mode`, `type`. |
| `channel` | string | no | Static-only filter for one channel. Alias: `provider`. |

Supported `scope` aliases:

| Value | Behavior |
| --- | --- |
| `available`, `active`, `current` | Return currently available runtime models. |
| `static`, `all-static`, `definitions` | Return static model definitions. |

Example available response:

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

Example static response:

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

Available model metadata reflects configured `display-name`, positive `max-context-length`, and explicit `thinking` values after credential persistence. OpenAI-compatible models also publish configured input/output modalities and use type `openai-image` when `image` is true. OAuth alias `display-name` overrides are reflected in runtime catalog entries. Thinking levels are normalized, and operational model JSON keeps `zero_allowed` / `dynamic_allowed`; it does not use the config tree's hyphenated field names. Static queries still describe the built-in catalog rather than per-credential overrides.

### GET `/routing/model-definitions/:channel`

Returns static model metadata for one channel. For `antigravity` and channels with active OAuth plugin model discovery, pre-exclusion native model candidates discovered from active credentials are merged with any static or plugin-declared entries while preserving static metadata.
Returned model entries include the same authoritative `providers` field described above.
For `copilot` and `devin`, returned model `id` values are namespace-prefixed (`copilot/<id>`, `devin/<id>`) to match OAuth exclusion and alias rules before aliases and credential prefixes.

Supported channels:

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

Path or query parameters:

| Path/query | Type | Required | Description |
| --- | --- | --- | --- |
| `channel` | string | yes | Channel name. `x-ai` and `grok` are aliases for `xai`; `muse` aliases `meta`. `kimi-ai` uses the Kimi catalog with its own provider identity. |

Example response:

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

Unknown channel response:

```json
{ "error": "unknown channel", "channel": "bad-channel" }
```

## Channel Groups

Channel groups narrow the set of credentials available to a client API key. An empty `channels` array normally adds no restriction. Dedicated keys remain linked to one credential. Pool keys stay within their owner’s private credentials. Deleting the final channel can block both types.

Downstream model listings fetched through CPA with a client API key expose only models registered by enabled credentials within that key's credential and model scopes, including model-specific channel bindings. Both scopes are intersected; when a restricted scope has no matching credential/model, Home returns an empty catalog, never the global catalog. CPA returns HTTP 200 with an empty list in the requested client format for a valid empty Home catalog. Authentication failures, policy lookup failures, and malformed catalog responses remain errors rather than being converted to empty lists. Policy lookup failures return an error. Filtering precedes model deduplication and capability aggregation. Temporary cooldowns and concurrency saturation do not remove otherwise permitted models from the catalog. Management model catalogs are unchanged.

### GET `/channel-groups`

Example response:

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

Returns one channel group:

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

Creates a channel group.

Example request:

```json
{
  "channel_name": "team-a",
  "disabled": false
}
```

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `channel_name` | string | yes | Group name. Alias: `name`. |
| `disabled` | boolean | no | Disabled state. Default: `false`. |
| `enabled` | boolean | no | Inverse alias of `disabled`. If both are present, they must agree. |

Response: `{ "channel_group": ... }`.

### PUT/PATCH `/channel-groups/:id`

Updates a channel group. The request fields are the same as `POST /channel-groups`; all fields are optional.

Response: `{ "channel_group": ... }`.

### DELETE `/channel-groups/:id`

Home soft-deletes the group and its details and removes the group ID from key and model-detail `channels` in one transaction. For ordinary keys, removing the final channel restores inheritance. For dedicated and private pool keys, deleting the final key channel blocks the key. Deleting the final model-detail channel sets `channels_removed` on that detail and prevents it from granting access to that model. Explicitly configure the affected channels again to reset the restriction. Home retains unrelated bindings and disabled groups, publishes a config event when bindings change and refreshes the local configuration.

On upgrade, startup migration also removes historical references to soft-deleted channel groups. Unknown group IDs are not silently removed.

Response:

```json
{ "status": "ok" }
```

### GET `/channel-group-credential-candidates`

Lists OAuth and provider API-key identities for the binding editor. Each item has the canonical `auth_id` to submit, a display name and optional `provider` and `state`. Deleted and noncanonical records are excluded. Disabled and temporarily unavailable credentials carry their state so the editor can explain why they cannot be selected.

```json
{ "credential_candidates": [{ "auth_id": "auth-db-id", "display_name": "Team A", "provider": "codex" }] }
```

### GET `/channel-group-details`

Lists channel group detail rows.

Query parameters:

| Query | Type | Description |
| --- | --- | --- |
| `channel_group_id` | integer | Filter by group ID. Aliases: `channel-group-id`, `group_id`, `group-id`. |
| `auth_id` | string | Filter by auth ID. Alias: `auth-id`. |
| `include` | string | Set to `credential` to include a credential summary on each binding. |

Example response:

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

With `include=credential`, each row gains a `credential` object with the same fields as a candidate. The stored binding `auth_id` must match the credential's `uuid`, `id` and `index` exactly. The display name prefers the credential label, then the compatibility provider name, with email labels masked. An unnamed credential uses its original ID. Optional state in priority order is `deleted`, `disabled`, or `unavailable`. An absent state means none of those flags apply. Dispatch also depends on the request and runtime policies. Credential deletion is independent of the binding row's `deleted_at`.

A completed lookup with no confirmed identity returns `credential: null`. If the metadata lookup fails, the server still returns the binding rows, omits their `credential` fields and sets the top-level `credential_metadata_unavailable: true`. A basic request or an older server that ignores the parameter returns the original shape.

### GET `/channel-group-details/:id`

Supports the same `include=credential` parameter and metadata states as the list.

Returns one detail row:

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

Creates a channel-group-to-auth binding.

Example request:

```json
{
  "channel_group_id": 1,
  "auth_id": "auth-db-id"
}
```

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `channel_group_id` | integer | yes | Existing channel group ID. |
| `auth_id` | string | yes | Auth record ID. |

Response: `{ "channel_group_detail": ... }`.

### PUT/PATCH `/channel-group-details/:id`

Updates a detail row.

Example request:

```json
{
  "channel_group_id": 2,
  "auth_id": "other-auth-id"
}
```

All fields are optional, but a supplied `channel_group_id` must be greater than `0`.

Response: `{ "channel_group_detail": ... }`.

### DELETE `/channel-group-details/:id`

Soft-deletes the detail row.

Response:

```json
{ "status": "ok" }
```

## Model Groups

Model groups limit which models a client API key can use. An empty `model_groups` array normally adds no model restriction. Dedicated and private pool keys with `model_groups_removed` set remain blocked.

Each model group detail may also contain `channels`, an array of channel group IDs that limits which credentials can execute that model. Empty or omitted `channels` inherits the client API key's existing credential scope and preserves legacy behavior. A non-empty value resolves the enabled credentials in those channel groups and intersects them by auth ID with the API key's own `channels` scope. If the API key does not restrict channels, the model-specific scope applies directly. If the resulting credential set is empty, dispatch fails closed rather than falling back to unrestricted credentials.

When the same model occurs in multiple model groups selected by an API key, Home unions all non-empty model-specific `channels` bindings. Duplicate details with empty `channels` do not cancel an explicit restriction. Disabled or deleted model/channel groups do not contribute eligible credentials.

### GET `/model-groups`

Example response:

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

Returns one model group:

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

Creates a model group.

Example request:

```json
{
  "group_name": "premium-models",
  "disabled": false
}
```

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `group_name` | string | yes | Group name. Alias: `name`. |
| `disabled` | boolean | no | Disabled state. Default: `false`. |
| `enabled` | boolean | no | Inverse alias of `disabled`. If both are present, they must agree. |

Response: `{ "model_group": ... }`.

### PUT/PATCH `/model-groups/:id`

Updates a model group. The request fields are the same as `POST /model-groups`; all fields are optional.

Response: `{ "model_group": ... }`.

### DELETE `/model-groups/:id`

Soft-deletes the model group and its details, and atomically removes its ID from API key `model_groups`, including soft-deleted keys. Other bindings, key identity, and user ownership are preserved. Removing the last model group restores ordinary key access. Dedicated and private pool keys remain blocked until an administrator explicitly resets the model groups. A config event is published when bindings change, and the local runtime config is refreshed. Disabled groups are not removed.

On upgrade, startup migration also removes historical references to soft-deleted model groups. Unknown group IDs are not silently removed.

Response:

```json
{ "status": "ok" }
```

### GET `/model-group-details`

Lists model group detail rows.

Query parameters:

| Query | Type | Description |
| --- | --- | --- |
| `model_group_id` | integer | Filter by model group ID. Aliases: `model-group-id`, `group_id`, `group-id`. |
| `model_id` | string | Filter by canonical model ID. Alias: `model-id`. Matching is case-insensitive and ignores a trailing request-option suffix on either the query or a legacy stored record. |

Example response:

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

Returns one detail row:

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

Creates a model-group-to-model binding.

Example request:

```json
{
  "model_group_id": 1,
  "model_id": "gpt-5.5",
  "channels": [2, 3]
}
```

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `model_group_id` | integer | yes | Existing model group ID. |
| `model_id` | string | yes | Canonical model ID allowed by this group. A trailing request-option suffix such as `(high)` is stripped on write and is not part of the model identity. |
| `channels` | array of positive integer | no | Channel group IDs allowed to execute this model. ID `0` is rejected with HTTP `400`. Empty or omitted inherits the API key credential scope. |

Response: `{ "model_group_detail": ... }`.

### PUT/PATCH `/model-group-details/:id`

Updates a detail row.

Example request:

```json
{
  "model_group_id": 2,
  "model_id": "gpt-5.5-mini",
  "channels": [4]
}
```

All fields are optional, but a supplied `model_group_id` must be greater than `0`. Supplying `channels: []` removes the model-specific credential restriction and restores inherited behavior.

Response: `{ "model_group_detail": ... }`.

### DELETE `/model-group-details/:id`

Soft-deletes the detail row.

Response:

```json
{ "status": "ok" }
```

## OAuth Model Rules

### `/config/oauth/excluded-models`

`GET` returns the provider-keyed object directly. `PUT` replaces the whole object; `PATCH` merges providers while replacing each submitted provider list. Both use this body shape:

```json
{ "claude": ["claude-opus-4.5"], "codex": ["*-preview"], "acp": ["agy/*-preview"] }
```

`PUT /config/oauth/excluded-models/claude` accepts a raw string array. `DELETE /config/oauth/excluded-models/claude` removes only that provider; deleting `/config/oauth/excluded-models` removes the whole map. These rules apply to OAuth/file credentials; upstream API-key groups use their own `excluded-models`. A credential with its own non-empty `excluded_models` uses that list instead of these global rules; every other credential picks up changes here on the next config reload without rewriting credentials.

The `acp` entry also filters every ACP plugin's catalog and local dispatch for all client API keys. See [Plugin Store](#plugin-store) for matching rules.

Upgrade note: earlier Home versions merged these global rules into each OAuth credential when it was saved. The database version 7 startup migration rebuilds every OAuth credential's stored exclusions from its own `excluded_models`, removing those merged copies. Invalid stored `excluded_models` values do not block the migration: as with runtime loading, valid rules are kept and invalid entries are ignored with a warning. This upgrade requires downtime: stop every older Home node before starting the new version, and do not run older and newer nodes against the same database at the same time. A still-running older node can write the merged copies back, and PostgreSQL does not rerun the migration afterwards.

### `/config/oauth/model-alias`

`GET` returns the channel-keyed object directly. `PUT` replaces the whole object; `PATCH` merges channels and replaces submitted channel arrays:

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

| Field | Type | Meaning |
| --- | --- | --- |
| `name` | string | Upstream model identifier. |
| `alias` | string | Client-facing model identifier. |
| `display-name` | string | Optional trimmed catalog label; empty preserves the upstream display name. |
| `fork` | boolean | Keeps the original model available as well as the alias. |
| `force-mapping` | boolean | Uses the mapped upstream name in response model fields. |

To edit one channel, use `/config/oauth/model-alias/claude` with a raw alias array. To remove it, use `DELETE` on that path. v8 does not use the v0 `items`, `channel`, `provider`, or `aliases` wrappers. Writes return `{"status":"ok","config-version":8}`. As elsewhere in the config tree, `null` is retained rather than interpreted as deletion.

For namespaced channels (`copilot`, `devin`), exclusions and alias `name` match the public provider-qualified source ID (for example `copilot/gpt-5.3-codex` or `devin/swe-2`), and `alias` is published verbatim (Home does not automatically prepend `copilot/` or `devin/`; configure `alias: "copilot/friendly"` explicitly if you want a `copilot/` prefix). Credential prefixes are applied after aliases: when prefixes are optional, an explicit published alias wins over a colliding prefixed copy; when `force-model-prefix` is enabled, only credential-prefixed routes are published. With `force-mapping: true`, responses use the configured `alias` (including any explicit prefix written in `alias`, without the credential prefix).

When a downstream request uses an upstream model ID that is published under an alias, Home may append up to three visible public model IDs to an `auth_not_found` or `model_not_found` error, including a missing-price rejection. Hints cover API-key and OAuth aliases, include required credential prefixes, and respect the client key's credential, model, and model-specific channel scopes. Disabled credentials and unpublished or excluded models are omitted; a policy lookup failure omits the hint. The error code and routing rules remain unchanged.

## Config Field Reference

The following paths use the v8 config layout. `/config` and `/config.yaml` support both settings and upstream provider credentials; OAuth auth files use `/credentials`. Client access keys are managed through `/access/api-keys`.

| Field | Type | Description |
| --- | --- | --- |
| `server.host` | string | Service bind host/interface. |
| `server.port` | integer | CPA service listen port distributed by Home; defaults to `8317` when omitted. |
| `server.allow-host` | array of string | RESP client IP allowlist. Empty list allows all hosts. |
| `server.tls.enable` | boolean | Enable HTTPS. |
| `server.tls.cert` | string | TLS certificate path. |
| `server.tls.key` | string | TLS private key path. |
| `server.trusted-proxies` | array of string | Explicit reverse-proxy IP/CIDR allowlist used for forwarded client addresses. Empty trusts none; trust-all networks are rejected; restart after changes. |
| `management.allow-remote` | boolean | Allows non-localhost Management API requests when true. |
| `management.secret-key` | string | Management key. In local config mode, plaintext is hashed at startup. |
| `management.disable-control-panel` | boolean | Disables the embedded panel routes: `/`, `/index.html`, `/management.html`, `/user.html`, and `/assets/*`. |
| `management.disable-auto-update-panel` | boolean | Legacy compatibility flag; embedded panel assets are not updated at runtime. |
| `management.panel-github-repository` | string | Legacy compatibility field for the embedded panel source repository. |
| `user-email.enabled` | boolean | Enables verified-email registration and password recovery when all mail settings are valid. |
| `user-email.public-user-url` | string | Absolute public user-panel URL used in verify/reset links; production requires HTTPS. |
| `user-email.from-address` | string | SMTP envelope/header mailbox without a display name. |
| `user-email.from-name` | string | Optional safe display name for user email. |
| `user-email.sender.type` | string | Mail sender type; currently only `smtp`. |
| `user-email.sender.smtp.host` | string | SMTP host. Non-loopback hosts require STARTTLS. |
| `user-email.sender.smtp.port` | integer | SMTP port; implicit TLS port `465` is unsupported. |
| `user-email.sender.smtp.username` | string | Optional SMTP username. |
| `user-email.sender.smtp.password-env` | string | Environment variable containing the SMTP password; the secret is not stored in config. |
| `user-email.sender.smtp.starttls` | boolean | Requires STARTTLS with TLS 1.2 or newer. |
| `user-email.verification-token-ttl` | string | Positive Go duration for verification tokens. |
| `user-email.reset-token-ttl` | string | Positive Go duration for password-reset tokens. |
| `oauth.auth-dir` | string | Import/export auth directory; not a Home runtime storage backend. |
| `requests.proxy-url` | string | Global outbound proxy URL. |
| `requests.tls-handshake-timeout-seconds` | integer | Bounds upstream TLS handshakes made by CPA's shared uTLS client in seconds. Applies to both the Claude Code Anthropic transport and the Chrome ChatGPT/Codex transport; starts after TCP/proxy connection establishment and does not bound dialing or proxy CONNECT. Default `0` disables it. |
| `multimedia.disable-image-generation` | boolean or `"chat"` / `"passthrough"` | `false` enables image generation; `true` disables it globally; `"chat"` disables image generation on non-image endpoints; `"passthrough"` neither injects nor strips `image_generation` there, while keeping dedicated image endpoints enabled. |
| `routing.force-model-prefix` | boolean | Requires explicit model prefixes for prefixed credentials. |
| `observability.logs.request-log` | boolean | Enables detailed request logging. |
| `access.api-keys` | array of string | String-list projection of the live client-key table; replacement removes omitted keys. Use `/access/api-keys` for ownership, groups, and limits. |
| `requests.passthrough-headers` | boolean | Passes upstream response headers to downstream clients. |
| `requests.streaming.keepalive-seconds` | integer | SSE heartbeat interval in seconds; `<=0` disables it. |
| `requests.streaming.bootstrap-retries` | integer | Streaming retries before first byte; `<=0` disables it. |
| `requests.streaming.send-keepalive-before-ft` | boolean | Sends SSE heartbeats before the first token arrives when `keepalive-seconds > 0`. |
| `requests.nonstream-keepalive-interval` | integer | Blank-line keepalive interval for non-streaming responses. |
| `observability.logs.debug` | boolean | Enables debug logging/features. |
| `observability.pprof.enable` | boolean | Enables pprof server. |
| `observability.pprof.addr` | string | pprof listen address. |
| `server.commercial-mode` | boolean | Reduces high-overhead middleware behavior under high concurrency. |
| `observability.logs.logging-to-file` | boolean | Writes app logs to files instead of stdout. |
| `observability.logs.logs-max-total-size-mb` | integer | Per-node local log file size limit in MB for every Home and CPA node; `0` disables cleanup. Each Home checks its `logs/` directory at startup and every minute using the latest cluster-synchronized config, deleting the oldest `.log`/`.log.gz` files first. Does not limit database records or container stdout logs. |
| `observability.logs.error-logs-max-files` | integer | Retained request error log file count. |
| `plugins.enabled` | boolean | Enables trusted in-process plugins on Home and downstream CPA nodes. |
| `plugins.dir` | string | Local plugin artifact directory used by each node. |
| `plugins.store-sources` | array of string | Additional plugin store registry URLs. The built-in official registry is always included. |
| `plugins.configs` | object | Per-plugin config keyed by plugin ID. Store installs write a pinned `store` manifest under each plugin entry. Home-mode CPA nodes download store entries from that manifest; Home downloads and loads them only when `load-in-home: true` is explicitly set. |
| `observability.usage.usage-statistics-enabled` | boolean | Enables in-memory usage aggregation. Home normalizes this to `true` in v8 writes and in downstream CPA configuration. |
| `observability.usage.redis-usage-queue-retention-seconds` | integer | Usage queue retention window. Default `60`, max `3600`. |
| `routing.cooldown.disable-cooling` | boolean | Prevents ordinary request errors (including API key 401 and `model_not_supported`) and 429 quota failures from starting a Home cooldown, unless a credential/provider overrides the global setting. Forced cooldown rules still apply; disabling cooling does not bypass credential refresh or re-enable a disabled credential. This Home-local value is persisted and applied on reload; config sent to downstream CPA nodes is independently forced to `true`. |
| `oauth.auth-auto-refresh-workers` | integer | Overrides auth auto-refresh worker count. |
| `routing.retry.request-retry` | integer | Used by the CPA execution layer: additional retry rounds after the first credential round is exhausted on HTTP 403, 408, 429, 500, 502, 503, or 504. Round `0` is the initial round; additional round `r` only admits credentials whose effective `request-retry` is at least `r`. An explicit non-negative credential/provider override takes precedence; an omitted or negative override inherits this global value, and explicit `0` admits only round `0`. Home returns `request_retry` as the maximum applicable value for the current candidate set, which is only the CPA request-level outer limit; Home applies the per-credential round filter separately. New CPA-to-Home RESP payloads carry an explicit `retry_round: 0` in the initial round, increment it for additional rounds, and exclude credentials already tried in the current round; legacy payloads without these fields retain the count-based cap for compatibility. |
| `routing.retry.max-retry-credentials` | integer | Maximum different credentials tried in each credential retry round after round filtering; `<=0` means all available credentials in that round. Credentials skipped by this cap still age according to their effective retry window, so this setting does not guarantee that every credential receives the configured number of actual attempts. |
| `routing.retry.max-retry-interval` | integer | Maximum remaining cooldown in seconds that CPA may wait before starting a new credential retry round. A round waits only when at least one eligible credential will recover within this threshold; credentials with a longer remaining cooldown do not trigger it. `<=0` permits only rounds that can start immediately without a cooldown wait. |
| `quota-exceeded.switch-project` | boolean | Switches Gemini project on quota errors. |
| `quota-exceeded.switch-preview-model` | boolean | Switches to preview model on quota errors. |
| `oauth.providers.antigravity.antigravity-credits` | boolean | Uses Antigravity credits as last-resort Claude fallback. |
| `routing.strategy` | string | `round-robin`, `weighted-round-robin`, or `fill-first`. |
| `routing.session-affinity` | boolean | Database-backed session-sticky credential routing, shared across Home nodes using the same database. Bindings survive config reloads and restarts; unavailable credentials may be reselected. Upgrade all Home nodes to enable cluster-wide consistency. |
| `routing.session-affinity-ttl` | string | Session-to-auth idle timeout, renewed by successful dispatches. Default: `1h`. |
| `routing.session-affinity-subagents` | optional boolean | Controls Home parent-credential inheritance for unbound child sessions. Ordinary children inherit within the same provider/model; Guardian requests (`X-Openai-Subagent: guardian`, case-insensitive) can inherit the parent session's latest live selection across models on eligible real providers. Existing child bindings take precedence. Default: `true`; ignored when `session-affinity` is disabled. `false` uses normal credential selection without clearing existing child bindings or disabling fork, compaction, and content-hash fallbacks; it does not force a different credential from the parent. Applies on config reload. Upgrade all Home nodes before relying on this switch cluster-wide. CPA must forward fork/compaction markers (`node_kind` / `X-Node-Kind`) when they are not present in the original headers. |
| `oauth.providers.antigravity.signature-cache-enabled` | boolean pointer | Enables Antigravity thinking signature cache validation. |
| `oauth.providers.antigravity.signature-bypass-strict` | boolean pointer | Controls strictness of Antigravity signature bypass. |
| `oauth.providers.antigravity.sensitive-words` | array of string | Words to obfuscate in system instructions. |
| `oauth.providers.antigravity.sensitive-words-replace` | object string to string | Target-to-replacement string map applied to system instructions (empty string deletes the matched phrase). |
| `oauth.providers.antigravity.sensitive-patterns-replace` | array of `{pattern, replacement}` | Ordered Go RE2 regex replacements applied to system instructions (empty `replacement` deletes matches). |
| `api-keys.gemini` | array of groups | Upstream gemini groups with `keys`; see the provider configuration section. |
| `api-keys.interactions` | array of groups | Upstream interactions groups with `keys`; see the provider configuration section. |
| `api-keys.codex` | array of groups | Upstream codex groups with `keys`; see the provider configuration section. |
| `api-keys.codex[].models[].support-configuration-update` | boolean | Enables Responses `configuration_update` for this configured model only; defaults to `false`. |
| `api-keys.xai` | array of groups | Upstream xai groups with `keys`; see the provider configuration section. |
| `api-keys.meta` | array of groups | Upstream meta groups with `keys`; see the provider configuration section. |
| `oauth.providers.codex.header-defaults.user-agent` | string | Default Codex User-Agent. |
| `oauth.providers.codex.header-defaults.beta-features` | string | Default Codex websocket beta features header. |
| `api-keys.claude` | array of groups | Upstream claude groups with `keys`; see the provider configuration section. |
| `upstream.claude.header-defaults.user-agent` | string | Default Claude User-Agent. |
| `upstream.claude.header-defaults.package-version` | string | Default Claude package version. |
| `upstream.claude.header-defaults.runtime-version` | string | Default Claude runtime version. |
| `upstream.claude.header-defaults.os` | string | Default Claude OS fingerprint. |
| `upstream.claude.header-defaults.arch` | string | Default Claude architecture fingerprint. |
| `upstream.claude.header-defaults.timeout` | string | Default Claude timeout header. |
| `upstream.claude.header-defaults.stabilize-device-profile` | boolean pointer | Enables stable Claude device profile baseline. |
| `api-keys.openai-compatibility` | array of groups | Upstream openai-compatibility groups with `keys`; see the provider configuration section. |
| `api-keys.vertex` | array of groups | Upstream vertex groups with `keys`; see the provider configuration section. |
| `oauth.excluded-models` | object string to array of string | Per-provider model exclusions for OAuth/file credentials. The `acp` entry also filters all local ACP plugin routes. |
| `oauth.model-alias` | object string to array of `OAuthModelAlias` | Per-channel OAuth model aliases. |
| `oauth.model-alias.*[].force-mapping` | boolean | When true, response model fields use the mapped upstream model name. |
| `requests.payload.default` | array of `PayloadRule` | Sets missing JSON payload params. |
| `requests.payload.default-raw` | array of `PayloadRule` | Sets missing raw JSON payload params. |
| `requests.payload.override` | array of `PayloadRule` | Overrides JSON payload params. |
| `requests.payload.override-raw` | array of `PayloadRule` | Overrides raw JSON payload params. |
| `requests.payload.replace` | array of `PayloadReplaceRule` | Ordered literal or Go RE2 replacements in selected message text or existing string fields; executed by CPA. |
| `requests.payload.filter` | array of `PayloadFilterRule` | Removes JSON payload paths. |

Guardian selection history is database-backed and shared across Home nodes, config reloads, and restarts. Only successful dispatch/admission while `session-affinity-subagents` is enabled advances selection order; completion/usage reports and parent lookups do not. When disabled, dispatch keeps ordinary sticky bindings but stops maintaining Guardian history and removes the touched binding from that history. Re-enabling resumes recording subsequent selections; selections made while disabled are not reconstructed. Inherited credentials must still belong to the current request's eligible candidate set. Guardian bindings may reuse a lower-priority eligible credential; cold selection still uses normal priority rules. Fork/compaction requests do not use Guardian cross-model inheritance. Schema version 19 adds the Guardian columns and lookup index through the normal startup migration. Version 18 portable snapshots remain supported. Expiring selection metadata and internal per-session counters use the existing `session_affinity` table, without a separate table (all excluded from portable snapshots); pre-upgrade bindings acquire selection metadata on their next successful dispatch. Upgrade all Home nodes before relying on cross-node Guardian inheritance.

### Additional v8 Fields

These fields supplement the reference above. Settings under `oauth.providers` apply to OAuth credentials; API-key options are documented in the upstream group schema.

| Field | Type | Description |
| --- | --- | --- |
| `config-version` | integer | Canonical layout version `8`. |
| `management.base-url` | string | Optional public management base URL. |
| `server.discovery.enabled` | boolean | Enables CPA mDNS advertising; default `false`. |
| `server.discovery.service-name` | string | Optional DNS-SD instance name. |
| `server.discovery.service-type` | string | DNS-SD service type; default `_ai-gateway._tcp`. |
| `server.discovery.subtypes` | string array | Advertised API protocol subtypes. |
| `server.discovery.interfaces.include` / `exclude` | string array | Network-interface filters. |
| `server.discovery.auth-required` | optional boolean | Advertised client-auth requirement; defaults to `true`. |
| `server.discovery.advertise-management` | boolean | Advertises management endpoints; defaults to `false`. |
| `credentials.concurrency` | object | Home-owned limiter lifecycle and release tuning. Revision fields are read-only; see the configuration section. |
| `credentials.in-flight` | object | Observation snapshot, staleness, size, and staging limits. |
| `routing.cooldown.save-cooldown-status` | boolean | CPA compatibility setting; Home runtime cooldown state is DB-backed. |
| `routing.cooldown.status-code` | integer | HTTP status used by CPA for cooldown responses (400–599, default 429). |
| `routing.cooldown.transient-error-cooldown-seconds` | integer | CPA transient-error cooldown setting carried with configuration. |
| `oauth.providers.aistudio.ws-auth` | boolean | Compatibility only; normalized to `false`, never distributed to CPA. `/v1/ws` is unavailable in Home mode. |
| `oauth.request-scoped-errors` | provider-to-rule-array object | OAuth request-scoped error overrides. |
| `upstream.codex.disable-codex-cloaking` | boolean | Disables forcing official identity headers for Codex OAuth and API-key requests. |
| `upstream.codex.stream-bootstrap-buffering` | boolean | Buffers pre-generation frames to allow failover before committing a stream; default `false`. |
| `upstream.codex.stream-bootstrap-timeout` | duration string | Optional time ceiling for bootstrap buffering; `0` keeps only frame/byte bounds. |
| `client.codex.optimize-multi-agent-v2` | boolean | Optimizes official Codex multi-agent requests. |
| `upstream.codex.orphan-delegation-compatibility` | boolean | Enables compatibility for orphan delegation outputs. |
| `upstream.codex.model-level-cooling` | boolean | Scopes Codex quota cooldown to a model. |
| `upstream.codex.response-steering` | boolean | Enables full-duplex Codex WebSocket response steering. |
| `oauth.providers.codex.live-media-relay.enabled` | boolean | Enables the Codex Live WebRTC relay. |
| `oauth.providers.codex.live-media-relay.max-sessions` | integer | Relay session limit. |
| `oauth.providers.codex.live-media-relay.disable-private-remote-ips` | boolean | Rejects private remote media addresses when enabled. |
| `oauth.providers.codex.live-media-relay.public-ip` | string | Advertised relay address. |
| `oauth.providers.codex.live-media-relay.udp-port-min` / `udp-port-max` | integer | Relay UDP port range. |
| `oauth.providers.codex.live-media-relay.ice-servers` | object array | Each entry has `urls` and optional `username` / `credential`; JSON reads redact the latter two. |
| `oauth.providers.devin.model-level-cooling` | boolean | Limits daily/weekly exhaustion to the reporting model. Enabling it also releases siblings from an existing account quota without clearing their own cooldowns. |
| `upstream.claude.model-level-cooling` | boolean | Scopes Claude quota cooldown to a model. |
| `upstream.claude.tool-search` | boolean | Enables Codex client `tool_search` on Claude Responses routes (Anthropic native tool search where supported); default `false` keeps the pre-tool-search behavior. |
| `upstream.claude.disable-claude-cloak-mode` | boolean | Disables Claude cloaking on OAuth and opted-in API-key CLI profiles. |
| `upstream.claude.disable-cloaking-model-list` | boolean | Disables model-ID cloaking in Anthropic model-list responses. |
| `upstream.claude.header-defaults.timezone` | string | Additional Claude header fingerprint default. |
| `oauth.providers.antigravity.connection-pool.enabled` | optional boolean | Enables upstream pooling; default `false`. |
| `oauth.providers.antigravity.connection-pool.idle-conn-timeout` | duration string | Idle timeout, default `30s`, capped at `210s`. |
| `oauth.providers.antigravity.connection-pool.max-idle-conns-per-host` | optional integer | Idle connections per host per credential; default `2`. |
| `upstream.xai.inject-x-search` | boolean | Injects native `x_search` when absent from the request. |
| `oauth.providers.devin.sensitive-words` | string array | Words used to strip matching lines in system prompts. |
| `oauth.providers.devin.sensitive-words-replace` | object string to string | Target-to-replacement string map applied to system prompts (empty string deletes the matched phrase). |
| `oauth.providers.devin.sensitive-patterns-replace` | array of `{pattern, replacement}` | Ordered Go RE2 regex replacements applied to system prompts (empty `replacement` deletes matches). |
| `oauth.model-alias.*[].display-name` | string | Optional catalog display-name override. |
| `multimedia.gpt-image-2-base-model` | string | Base model used for GPT Image 2 requests. |
| `multimedia.video-result-auth-cache-ttl` | duration string | Video-result credential association lifetime. |
| `plugins.auth-revision` | integer | Home-owned plugin-store auth revision; read-only. |

`multimedia.disable-image-generation` accepts `false`, `true`, `"chat"`, or `"passthrough"`. `"chat"` removes/disables image generation on non-image routes while keeping dedicated image routes available; `"passthrough"` leaves client-supplied `image_generation` unchanged and does not inject it on non-image routes.

Removed v8 fields: `codex.identity-confuse` / `oauth.providers.codex.identity-confuse` and `routing.claude-code-session-affinity` are rejected by v8 writes. Migration removes identity-confuse and maps the old affinity flag to `routing.session-affinity`, preserving an enabled value when either old or current flag was true. The old `codex.live-media-relay.allow-private-remote-ips` setting migrates to the inverse `disable-private-remote-ips`; an explicit canonical value takes precedence.

Payload nested structure:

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

Use `PUT /config/requests/payload/replace` with a rule array to replace this section, or `PATCH /config/requests/payload` with `{"replace": [...]}` to preserve sibling sections. Home validates and stores the rules without applying them; upgrade downstream CPA nodes to v8.0.77 or later before using regex, `system`/`developer` roles, or path targets.

- **Role target:** Set `target.role` to `user`, `system`, or `developer` and choose positive, one-based `positions` within that role or `all: true`, not both. Roles refer to the final upstream request: a top-level system instruction counts as one message, and developer text merged into system must be selected as `system`. Each message text block is processed independently; images, tool results, and thinking blocks are not modified by role targets.
- **Path target:** Set `target.paths` to a non-empty list of gjson-style paths relative to the provider payload root. Do not combine it with `role`, `positions`, or `all`. Only existing string fields are edited, regardless of role. Missing and non-string values are skipped; objects and arrays are not traversed recursively. Each resolved path is processed at most once per rule.
- **Replacements:** Each entry is either a case-sensitive literal pair such as `{"old label":"new label"}` (non-empty source), or a Go RE2 pair such as `{"pattern":"(item)-([0-9]+)","replacement":"${1}_${2}"}`. An empty destination deletes matches. CPA skips an invalid regex entry with a warning and still runs the other entries. Structurally invalid rules are rejected before database writes.

Rules and their replacements run in list order after overrides and before filters. Model conditions use the same fields as other payload rules.

Example `PUT /config/requests/payload/replace` body: this Codex rule targets every function tool's `description` and the `metadata.description` field. It applies literal replacements and deletions, rewrites `User-42` as `account-42`, and removes `<debug>...</debug>` blocks, including multiline blocks.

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

`PayloadModelRule` fields:

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Target model name or wildcard pattern. |
| `protocol` | string | Current translator protocol/provider format matcher, such as `openai`, `responses`, `gemini`, `claude`, `codex`, or `antigravity`. |
| `from-protocol` | string | Source protocol matcher used when a request was translated from another protocol. |
| `headers` | object string to string | Request header matchers. Every configured header must be present and its value must match the configured wildcard pattern. |
| `match` | array of object | Payload JSON path/value conditions that must match. Paths use the same gjson/sjson-style path syntax as payload params. |
| `not-match` | array of object | Payload JSON path/value conditions that must not match. |
| `exist` | array of string | Payload JSON paths that must exist and not be `null`. |
| `not-exist` | array of string | Payload JSON paths that must be missing or `null`. |

## Migration from the Removed v0 API

The tables below map removed paths relative to `/v0/management` to supported paths relative to `/v8/management`. The v0 entries are migration references, not available endpoints. Existing operational response shapes are retained unless the v8 sections above say otherwise. Home resources such as `/nodes`, `/topology`, `/users`, `/capabilities`, `/credentials/*` concurrency operations, `/quota/*`, `/usage/*`, `/request-events`, `/request-logs`, `/billing/*`, `/proxy/*`, model/channel groups, `/models`, and `/plugin-store-auth` keep their names under v8. `/user` and plugin asset URLs are not renamed.

### Operational Route Mapping

| v0 | v8 |
| --- | --- |
| `/api-call` | `/requests/api-call` |
| `/api-key-usage` | `/observability/usage/api-keys` |
| `/api-keys` | `/access/api-keys` |
| `/auth-files` | `/credentials` |
| `/auth-files/download` | `/credentials/download` |
| `/auth-files/fields` | `/credentials/fields` |
| `/auth-files/model-states` | `/credentials/model-states` |
| `/auth-files/models` | `/credentials/models` |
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

| v0 OAuth start | v8 OAuth start |
| --- | --- |
| `/anthropic-auth-url` | `/oauth/auth-url?provider=claude` |
| `/codex-auth-url` | `/oauth/auth-url?provider=codex` |
| `/antigravity-auth-url` | `/oauth/auth-url?provider=antigravity` |
| `/kimi-auth-url` | `/oauth/auth-url?provider=kimi` (or `kimi-ai` for that domain) |
| `/xai-auth-url` | `/oauth/auth-url?provider=xai` |
| `/devin-auth-url` | `/oauth/auth-url?provider=devin` |
| `/meta-auth-url` | `/oauth/auth-url?provider=meta` |
| `/<plugin-provider>-auth-url` | `/oauth/auth-url?provider=<plugin-provider>` |

Update OAuth callback URLs to `/v8/management/oauth/callback`. The v8 callback accepts GET and POST and validates the pending state without a management key; the old callback URL is no longer accepted.

### Configuration Layout Mapping

Each row names a legacy config field/root and its canonical v8 tree location. JSON leaf writes use raw values, and tree reads return raw values. A v0 `{"value":true}` becomes `true` at the selected v8 leaf.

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
| `codex` | `upstream.codex` (shared), `client.codex.optimize-multi-agent-v2`, `oauth.providers.codex` (OAuth-only) |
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

`plugins`, `user-email`, the canonical session-affinity settings under `routing`, and `quota-exceeded.switch-project` / `switch-preview-model` retain their names. `quota-exceeded.antigravity-credits` moves into the Antigravity OAuth provider subtree. Upstream arrays become grouped `api-keys.<provider>` lists; compatibility `api-key-entries` becomes `keys`. The client-key string list moves from the legacy config array `api-keys` to `access.api-keys`; replacing it still reconciles the live key table. Rich key records use the `/access/api-keys` resource API.

Startup/import parsing accepts legacy and mixed layouts. When both versions of a field exist, explicit v8 presence wins, including `false`, `0`, and empty collections. Historical v8 provider/client paths and request bodies remain accepted as aliases; writes use the canonical layout and still reject unknown fields. Retain read-only revisions and credential IDs when using subtree PATCH/PUT or a complete replacement.

### Request Body Migration

Use the V8 configuration tree routes, not the removed flat leaf/provider endpoints. Provider credentials use `api-keys.<provider>` groups with `keys`. V8 `PUT /config` and `PUT /config.yaml` replace the complete configuration, including omitted credential families; use subtree writes for partial updates. V8 config-tree PATCH preserves `null` as a value; use DELETE to remove a subtree. Preserve read-only revisions and credential IDs as described above.
