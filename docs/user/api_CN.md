# CLIProxyAPIHome 用户 API

[English](api.md) · [管理 API](../management/api_CN.md)

通过用户 API 登录、管理个人凭证与 API Key、查询模型和消费记录。用户接口使用 `/user`，管理接口使用 `/v8/management`。

**基础地址** `https://<host>:<port>/user`。文中的相对路径均以此地址为准。示例使用 HTTPS，接入时请按 Home 或反向代理的实际配置填写协议、主机和端口。Home 的默认端口为 `8327`。详见[部署说明](#部署与邮件配置)。

首次接入可先调用 [GET /capabilities](#get-capabilities)，再选择[登录方式](#注册与登录)。登录后，通过 [GET /me](#get-me) 读取账号信息。

## 快速导航

| 任务 | 章节 |
| --- | --- |
| 开始接入 | [认证](#认证) · [通用响应](#通用响应) · [接口索引](#接口索引) |
| 登录与账号安全 | [系统能力](#系统能力) · [注册与登录](#注册与登录) · [账号与邮箱](#账号与邮箱) · [TOTP 双重验证](#totp-双重验证) · [通行密钥](#通行密钥) |
| 接入上游账号 | [我的凭证与 OAuth](#我的凭证与-oauth) · [API Key 管理](#api-key-管理) |
| 模型与消费 | [模型目录](#模型目录) · [计费与消费记录](#计费与消费记录) |
| 部署 | [部署与邮件配置](#部署与邮件配置) |

## 认证

接口索引中标为“公开”的接口无需登录。其余接口使用注册或登录返回的用户令牌。调用 CPA 模型接口时使用 API Key，管理 Home 时使用管理密钥。

```http
Authorization: Bearer <USER_TOKEN>
```

用户令牌是由集群根 CA 签名的 RS256 JWT。更换根 CA、修改或重置密码（含管理员修改）、禁用或重新启用账号都会使原令牌失效。用户主动修改密码后应保存响应中的新令牌。重置密码后需重新登录。

JSON 请求体大小上限为 1 MiB。密码保留首尾空白，新密码最多 72 个 UTF-8 字节。

## 通用响应

简单写入和删除成功时通常返回以下对象。

```json
{ "status": "ok" }
```

### 登录响应

```json
{
  "token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9...",
  "expires_at": "2026-06-02T10:00:00Z",
  "user": {
    "id": 1,
    "username": "alice",
    "credits": 0,
    "totp_enabled": false,
    "passkey_count": 0,
    "email_status": {
      "configured": true,
      "verified": false,
      "masked": "a***@example.com",
      "recovery_ready": false
    },
    "created_at": "2026-06-02T10:00:00Z",
    "updated_at": "2026-06-02T10:00:00Z"
  }
}
```

### 错误处理

客户端按 HTTP 状态和 `error` 判断错误。`message` 提供提示，5xx 响应统一使用 `internal server error`。

```json
{ "error": "invalid_credentials", "message": "invalid credentials" }
```

| `error` | `message` |
| --- | --- |
| `bearer_token_required` | `bearer token is required` |
| `invalid_token` | `invalid token` |
| `passkey_required` | `passkey is required` |
| `totp_required` | `totp code is required` |
| `invalid_body` | `username is required` |

### 响应头

| 响应头 | 说明 |
| --- | --- |
| `x-cpa-home-version` | Home 构建版本。 |
| `x-cpa-home-commit` | Home 构建提交。 |
| `x-cpa-home-build-date` | Home 构建日期。 |

## 接口索引

点击操作名称查看请求和响应。路径相对于 `/user`。

| 方法 | 路径 | 操作 | 认证 |
| --- | --- | --- | --- |
| `GET` | `/capabilities` | [查询可用功能与 OAuth 供应商](#get-capabilities) | 公开 |
| `POST` | `/register` | [注册并登录](#post-register) | 公开 |
| `POST` | `/login` | [使用密码登录](#post-login) | 公开 |
| `POST` | `/login/totp` | [使用密码和 TOTP 登录](#post-logintotp) | 公开 |
| `POST` | `/login/passkey/begin` | [获取通行密钥登录挑战](#post-loginpasskeybegin) | 公开 |
| `POST` | `/login/passkey/options` | [获取登录挑战（别名）](#post-loginpasskeybegin) | 公开 |
| `POST` | `/login/passkey` | [完成通行密钥登录](#post-loginpasskey) | 公开 |
| `GET` | `/me` | [查看个人资料](#get-me) | 用户令牌 |
| `POST` | `/password` | [修改密码](#postpatch-password) | 用户令牌 |
| `PATCH` | `/password` | [修改密码](#postpatch-password) | 用户令牌 |
| `PUT` | `/email` | [设置或替换邮箱](#put-email) | 用户令牌 |
| `DELETE` | `/email` | [移除邮箱](#delete-email) | 用户令牌 |
| `POST` | `/email/verification` | [发送验证邮件](#post-emailverification) | 用户令牌 |
| `POST` | `/email/verify` | [验证邮箱](#post-emailverify) | 公开 |
| `POST` | `/password/forgot` | [申请密码重置邮件](#post-passwordforgot) | 公开 |
| `POST` | `/password/reset` | [重置密码](#post-passwordreset) | 公开 |
| `GET` | `/totp` | [获取 TOTP 设置](#get-totp) | 用户令牌 |
| `POST` | `/totp/show` | [获取 TOTP 设置（别名）](#post-totpshow) | 用户令牌 |
| `POST` | `/totp` | [绑定 TOTP](#post-totp) | 用户令牌 |
| `POST` | `/totp/bind` | [绑定 TOTP（别名）](#post-totpbind) | 用户令牌 |
| `DELETE` | `/totp` | [解除 TOTP 绑定](#delete-totp) | 用户令牌 |
| `POST` | `/passkeys/begin` | [获取通行密钥注册挑战](#post-passkeysbegin) | 用户令牌 |
| `POST` | `/passkey/begin` | [获取注册挑战（别名）](#post-passkeysbegin) | 用户令牌 |
| `POST` | `/passkeys/options` | [获取注册挑战（别名）](#post-passkeysbegin) | 用户令牌 |
| `POST` | `/passkey/options` | [获取注册挑战（别名）](#post-passkeysbegin) | 用户令牌 |
| `POST` | `/passkeys` | [完成通行密钥注册](#post-passkeys) | 用户令牌 |
| `POST` | `/passkey` | [完成注册（别名）](#post-passkeys) | 用户令牌 |
| `DELETE` | `/passkeys/:id` | [按 ID 删除通行密钥](#delete-passkeysid) | 用户令牌 |
| `DELETE` | `/passkeys` | [删除通行密钥](#delete-passkeysid) | 用户令牌 |
| `DELETE` | `/passkey/:id` | [按 ID 删除通行密钥（别名）](#delete-passkeysid) | 用户令牌 |
| `DELETE` | `/passkey` | [删除通行密钥（别名）](#delete-passkeysid) | 用户令牌 |
| `POST` | `/oauth/start` | [发起私有凭证授权](#post-oauthstart) | 用户令牌 |
| `POST` | `/oauth/callback` | [提交 OAuth 回调](#post-oauthcallback) | 用户令牌 |
| `GET` | `/oauth/status` | [查询授权状态](#get-oauthstatus-与-delete-oauthsession) | 用户令牌 |
| `DELETE` | `/oauth/session` | [取消授权会话](#get-oauthstatus-与-delete-oauthsession) | 用户令牌 |
| `POST` | `/credentials/:id/reauthorize` | [重新授权已有凭证](#post-credentialsidreauthorize) | 用户令牌 |
| `GET` | `/credentials` | [列出私有凭证](#get-credentials-与-credentialsid) | 用户令牌 |
| `GET` | `/credentials/:id` | [查看凭证和额度](#get-credentials-与-credentialsid) | 用户令牌 |
| `PATCH` | `/credentials/:id` | [启用或停用凭证](#启停删除与额度采集) | 用户令牌 |
| `POST` | `/credentials/:id/quota` | [请求采集额度](#启停删除与额度采集) | 用户令牌 |
| `DELETE` | `/credentials/:id` | [删除凭证并撤销专属 Key](#启停删除与额度采集) | 用户令牌 |
| `GET` | `/credentials/:id/key` | [查看专属 Key](#专属-key) | 用户令牌 |
| `POST` | `/credentials/:id/key/rotate` | [轮换专属 Key](#专属-key) | 用户令牌 |
| `POST` | `/private-pool/key` | [创建私有池 Key](#私有池-key) | 用户令牌 |
| `GET` | `/private-pool/key` | [查看私有池 Key](#私有池-key) | 用户令牌 |
| `POST` | `/private-pool/key/rotate` | [轮换私有池 Key](#私有池-key) | 用户令牌 |
| `DELETE` | `/private-pool/key` | [撤销私有池 Key](#私有池-key) | 用户令牌 |
| `GET` | `/api-keys` | [列出普通 Key](#get-api-keys) | 用户令牌 |
| `POST` | `/api-keys` | [创建普通 Key](#post-api-keys) | 用户令牌 |
| `POST` | `/api-key` | [创建普通 Key（别名）](#post-api-keys) | 用户令牌 |
| `PATCH` | `/api-keys` | [修改普通 Key](#patch-api-keys) | 用户令牌 |
| `PATCH` | `/api-key` | [修改普通 Key（别名）](#patch-api-keys) | 用户令牌 |
| `PATCH` | `/api-keys/:id` | [按 ID 修改普通 Key](#patch-api-keysid) | 用户令牌 |
| `PATCH` | `/api-key/:id` | [按 ID 修改普通 Key（别名）](#patch-api-keysid) | 用户令牌 |
| `DELETE` | `/api-keys` | [删除普通 Key](#delete-api-keys) | 用户令牌 |
| `DELETE` | `/api-key` | [删除普通 Key（别名）](#delete-api-keys) | 用户令牌 |
| `DELETE` | `/api-keys/:id` | [按 ID 删除普通 Key](#delete-api-keysid) | 用户令牌 |
| `DELETE` | `/api-key/:id` | [按 ID 删除普通 Key（别名）](#delete-api-keysid) | 用户令牌 |
| `GET` | `/models` | [浏览公开模型目录](#get-models) | 公开 |
| `GET` | `/models/accessible` | [查询可用模型和价格](#get-modelsaccessible) | 用户令牌 |
| `GET` | `/billing/overview` | [查看个人计费概览](#get-billingoverview) | 用户令牌 |
| `GET` | `/billing/charges` | [查询个人扣费记录](#get-billingcharges) | 用户令牌 |

## 系统能力

### GET `/capabilities`

返回当前 Home 支持的邮箱功能、模型目录和私有凭证 OAuth 供应商。响应不包含 SMTP 配置、OAuth 客户端密钥或用户数据。

**响应示例**

```json
{
  "capabilities": {
    "email_registration": true,
    "email_verification": true,
    "password_recovery": true,
    "model_catalog": true
  },
  "oauth_providers": ["codex", "claude", "antigravity", "xai", "devin", "google-ultra", "kimi", "kimi-ai", "meta", "copilot"],
  "server_info": {
    "home_version": "v1.2.3",
    "home_commit": "abcdef0",
    "home_build_date": "2026-07-20"
  }
}
```

当 `user-email.enabled` 为 false，或邮件配置不完整/无效时，三个邮箱相关标志都为 `false`。旧版 Home 可能因没有该接口而返回 `404`。

在提供 `/user/models` 的 Home 版本上，`model_catalog` 恒为 `true`。旧版本不会返回该字段。客户端应读取该标志来决定是否展示模型目录，而不是直接调用目录接口并把 `404` 当作故障处理。

顶层 `oauth_providers` 列出当前可用于[添加私有凭证](#我的凭证与-oauth)的供应商。`google-ultra` 需要配置 `oauth.providers.google-ultra` 下的 `client-id`、`client-secret` 和 `client-version`。旧版 Home 可能省略这个数组。

## 注册与登录

密码登录的结果取决于账号启用的认证方式。通行密钥登录从 [POST /login/passkey/begin](#post-loginpasskeybegin) 开始。

| 状态 | 行为 |
| --- | --- |
| 已启用通行密钥且已启用 TOTP | 普通密码登录返回 `401 passkey_required`。`/login/passkey` 和 `/login/totp` 都可登录。 |
| 已启用通行密钥但未启用 TOTP | 普通密码登录返回 `401 passkey_required`。使用 `/login/passkey`。 |
| 未启用通行密钥但已启用 TOTP | 普通密码登录返回 `401 totp_required`。使用 `/login/totp`。 |
| 未启用通行密钥且未启用 TOTP | 普通密码登录返回用户令牌。 |

### POST `/register`

创建用户账号并返回登录令牌。Home 使用 bcrypt 保存密码哈希。

**请求示例**

```json
{
  "username": "alice",
  "password": "secret",
  "email": "alice@example.com"
}
```

**字段说明**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `username` | string | 是 | 用户名。别名为 `user_name`, `user-name`。 |
| `password` | string | 是 | 明文密码，Home 仅保存哈希值。 |
| `email` | string | 否 | 可选邮箱。仅在 `email_registration` 为 true 时接受。会先归一化并以未验证状态保存，验证成功前不会占用唯一所有权。 |

**响应**　[登录响应](#登录响应)。提供邮箱时，Home 会先执行验证投递限流，再尝试异步排队。地址已被拥有或请求已受限时仍接受注册，但不会发送邮件。注册成功不代表邮箱已验证或已可用于找回。

所有注册尝试（包括仅使用用户名的注册）都会按来源 IP 和全局维度限流。验证邮件投递另有目标邮箱维度限制。被限制时返回 `429 registration_rate_limited` 与 `Retry-After`。

**常见错误**

| `error` | `message` |
| --- | --- |
| `user_exists` | `user already exists` |
| `email_feature_unavailable` | `email feature is unavailable` |
| `invalid_email` | `email is invalid` |
| `invalid_body` | `password is required` |
| `invalid_password` | `password exceeds the 72-byte bcrypt limit` |
| `request_too_large` | `request body exceeds 1048576 bytes` |
| `registration_rate_limited` | `registration rate limit exceeded` |

### POST `/login`

当用户未启用通行密钥且未启用 TOTP 时，使用用户名和密码登录。

**请求示例**

```json
{
  "username": "alice",
  "password": "secret"
}
```

**响应**　[登录响应](#登录响应)。

**常见错误**

| `error` | `message` |
| --- | --- |
| `invalid_credentials` | `invalid credentials` |
| `passkey_required` | `passkey is required` |
| `totp_required` | `totp code is required` |

### POST `/login/totp`

使用用户名、密码和 TOTP 验证码登录。只要用户启用了 TOTP，即使同时有通行密钥，也可以使用此接口登录。仅启用通行密钥的用户调用此接口会返回 `401 passkey_required`。

**请求示例**

```json
{
  "username": "alice",
  "password": "secret",
  "totp_code": "123456"
}
```

**字段说明**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `username` | string | 是 | 用户名。别名为 `user_name`, `user-name`。 |
| `password` | string | 是 | 用户密码。 |
| `totp_code` | string | 是 | TOTP 验证码。别名为 `totp-code`, `totp`, `code`。 |

**响应**　[登录响应](#登录响应)。

**常见错误**

| `error` | `message` |
| --- | --- |
| `passkey_required` | `passkey is required` |
| `totp_not_enabled` | `totp is not enabled` |
| `invalid_totp` | `invalid totp code` |
| `invalid_credentials` | `invalid credentials` |

### POST `/login/passkey/begin`

公开接口。提交用户名，获取 WebAuthn 登录挑战。`POST /login/passkey/options` 是同一接口的别名。

```json
{"username":"alice"}
```

响应中的 `challenge_id` 标识本次操作，`publicKey` 与 `options.publicKey` 内容相同。保留 `challenge_id`，将 `publicKey` 交给浏览器。

请使用支持 WebAuthn 的安全上下文，确保开始和完成操作时使用同一来源。浏览器需要执行用户验证。下例使用原生 JSON 转换方法，旧浏览器可用兼容库转换二进制字段。

**浏览器示例**　`begin` 为上一步的 JSON 响应。

```js
const publicKey = PublicKeyCredential.parseRequestOptionsFromJSON(begin.publicKey)
const credential = await navigator.credentials.get({ publicKey })
const body = {
  username: "alice",
  challenge_id: begin.challenge_id,
  credential: credential.toJSON()
}
```

### POST `/login/passkey`

将上例生成的 `body` 作为 JSON 提交。`username` 必须与发起挑战时一致，`credential` 为浏览器返回的完整断言对象。成功返回 [登录响应](#登录响应)。

| HTTP | `error` | 处理方式 |
| --- | --- | --- |
| 400 | `invalid_body` | 检查 `username`、`challenge_id`、`credential`。 |
| 401 | `invalid_credentials` | 检查用户名和账号状态。 |
| 401 | `invalid_passkey` | 挑战过期或验证失败，重新获取挑战。 |
| 500 | `passkey_begin_failed` | 无法创建挑战。检查账号已绑定的通行密钥及站点来源。 |

[返回接口索引](#接口索引)

## 账号与邮箱

### GET `/me`

根据用户令牌返回当前认证用户的信息。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**响应示例**

```json
{
  "status": "ok",
  "user": {
    "id": 1,
    "username": "alice",
    "credits": 0,
    "totp_enabled": false,
    "passkey_count": 1,
    "email_status": {
      "configured": true,
      "verified": true,
      "masked": "a***@example.com",
      "recovery_ready": true
    },
    "passkeys": [
      {
        "id": "passkey-1",
        "name": "MacBook Touch ID",
        "created_at": "2026-06-02T10:05:00Z",
        "updated_at": "2026-06-02T10:05:00Z"
      }
    ],
    "created_at": "2026-06-02T10:00:00Z",
    "updated_at": "2026-06-02T10:10:00Z"
  }
}
```

**常见错误**

| `error` | `message` |
| --- | --- |
| `bearer_token_required` | `bearer token is required` |
| `invalid_token` | `invalid token` |

### POST/PATCH `/password`

修改当前认证用户的密码。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**请求示例**

```json
{
  "new_password": "new-secret"
}
```

**字段说明**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `new_password` | string | 是 | 新明文密码。别名为 `new-password`。 |

**响应**　[登录响应](#登录响应)，包含新的 `token` 与 `expires_at`。密码更新会递增用户会话版本，因此本次请求使用的用户令牌和其他所有旧用户令牌都会失效。客户端应立即保存返回的新会话。

TOTP 与通行密钥数据不会被修改。

### 邮箱验证与密码找回

邮箱是可选字段。Home 保存归一化后的小写地址，但用户 API 响应只暴露 `email_status`。

邮箱功能关闭时，注册请求携带非空邮箱会返回 `409 email_feature_unavailable`。`PUT /email`、`POST /email/verification` 和 `POST /password/forgot` 返回 `404 email_feature_unavailable`。仍可移除邮箱或使用尚未失效的验证和重置令牌。

只有已验证邮箱才构成唯一所有权声明。多个有效账号可以暂时保存同一个未验证地址，因此匿名注册不能永久抢占他人的邮箱，注册/更新响应也不会泄露该地址是否已被其他账号拥有。若地址已由其他有效账号拥有，Home 仍返回已受理的响应，但不会发送验证邮件。首个成功验证尚未被占用地址的账号会原子取得所有权。之后发生冲突的验证链接统一返回“无效或已过期”。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `configured` | boolean | 当前是否已保存邮箱。 |
| `verified` | boolean | 当前邮箱版本是否已完成所有权验证。 |
| `masked` | string | 例如 `a***@example.com` 的隐私安全展示值。未配置时为空。 |
| `recovery_ready` | boolean | 邮箱已验证且当前邮件配置可用。 |

修改邮箱会立即清除验证状态、递增邮箱版本、撤销未完成的验证和重置令牌，并将待处理邮件任务标记为已失效。提交完全相同的归一化地址是幂等操作，不会清除验证状态。

### PUT `/email`

添加或替换当前认证用户的邮箱。需要用户令牌，并要求邮箱功能已启用。

```json
{ "email": "new@example.com" }
```

成功返回 `200` 和 `{ "status": "ok", "user": ... }`。`user.email_status` 显示新地址尚未验证。保存地址后，调用 [POST /email/verification](#post-emailverification) 发送验证邮件。

**常见错误**

| `error` | `message` |
| --- | --- |
| `invalid_email` | `email is invalid` |
| `email_feature_unavailable` | `email feature is unavailable` |
| `email_update_rate_limited` | `email update rate limit exceeded` |

### DELETE `/email`

删除当前认证用户保存的邮箱。即使邮箱功能已关闭，该接口仍保持可用，确保用户始终可以删除可选个人信息。删除邮箱会递增邮箱版本、撤销未完成的验证和重置令牌、将待处理邮件任务标记为已失效，并释放该地址供其他活动用户使用。

成功返回 `200 { "status": "ok", "user": ... }`。未配置邮箱时重复调用是幂等操作。

### POST `/email/verification`

为当前认证用户的未验证邮箱排队发送验证邮件。无需请求体。

**成功**

```http
HTTP/1.1 202 Accepted
```

```json
{ "status": "accepted" }
```

邮箱已经验证时，幂等返回 `200 { "status": "ok" }`。注册时的首次验证邮件与手动重发共用 60 秒冷却时间，并同时按用户、目标邮箱、来源 IP 和全局维度限制。手动重发被限制时返回 `429 verification_rate_limited`，`Retry-After` 为实际剩余秒数。

| `error` | `message` |
| --- | --- |
| `email_not_configured` | `email is not configured` |
| `verification_rate_limited` | `verification request rate limit exceeded` |

### POST `/email/verify`

使用短期有效且只能使用一次的邮箱验证令牌。邮件中的 UI 链接应先展示明确确认页面，只有用户确认后才调用此 POST，避免邮件安全扫描器直接使用令牌。

```json
{ "token": "base64url-token" }
```

成功返回 `200 { "status": "ok" }`。

验证令牌无效、已过期、已使用、已被替换、邮箱版本不匹配，或该邮箱已被其他账号占用时，接口返回以下错误。

```json
{ "error": "invalid_or_expired_token", "message": "verification link is invalid or expired" }
```

### POST `/password/forgot`

接收邮箱地址。如果存在符合条件且已验证的账号，则排队发送重置邮件。邮箱功能启用后，所有可解析请求都返回完全相同的状态与响应体，无论邮箱缺失、非法、未知、未验证、已限流，还是邮件暂时无法入队。

```json
{ "email": "alice@example.com" }
```

```http
HTTP/1.1 202 Accepted
```

```json
{
  "status": "accepted",
  "message": "If an eligible account matches, password reset instructions will be sent."
}
```

Home 会在入队前执行目标邮箱五分钟冷却，以及 IP、邮箱小时级和全局限流。同时将受理响应补齐到最短处理时长，以降低符合条件与不符合条件账号之间的耗时差异。所有受理响应都应展示相同的确认提示。全局邮箱功能关闭时，该接口返回 `404 email_feature_unavailable`。

### POST `/password/reset`

使用短期有效且只能使用一次的重置令牌并设置新密码。

```json
{
  "token": "base64url-token",
  "new_password": "new-secret"
}
```

也接受 `new-password` 别名。成功返回 `200 { "status": "ok" }`，递增会话版本，并撤销所有旧用户登录令牌、其他未使用重置令牌与排队中的密码重置邮件任务。认证用户修改密码或管理员更新密码时也会执行相同的重置令牌与队列任务撤销。密码重置不会返回登录会话。TOTP 与通行密钥保持不变，下次登录时仍继续生效。

重置令牌无效、已过期、已使用、已被替换或邮箱版本不匹配时，接口返回以下错误。

```json
{ "error": "invalid_or_expired_token", "message": "password reset link is invalid or expired" }
```

[返回接口索引](#接口索引)

## TOTP 双重验证

先读取设置参数，在验证器中添加账号，再提交密钥和验证码完成绑定。生成新密钥后，只有绑定成功才会替换旧密钥。

### GET `/totp`

返回当前认证用户的 TOTP 设置。如果 TOTP 已启用且 `regenerate` 不是 true，则返回现有密钥。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**查询参数**

| 查询参数 | 类型 | 说明 |
| --- | --- | --- |
| `issuer` | string | otpauth URL 的可选签发方。 |
| `regenerate` | boolean | 生成新的设置密钥，而不是返回当前密钥。 |

**响应示例**

```json
{
  "secret": "BASE32SECRET",
  "otp_auth_url": "otpauth://totp/CLIProxyAPIHome:alice?...",
  "issuer": "CLIProxyAPIHome",
  "period": 30,
  "digits": 6,
  "algorithm": "SHA1",
  "enabled": false
}
```

### POST `/totp/show`

`GET /totp` 的 POST 别名。接受同样的用户令牌和可选 JSON 字段。

**请求示例**

```json
{
  "issuer": "CLIProxyAPIHome",
  "regenerate": true
}
```

**响应**　同 `GET /totp`。

### POST `/totp`

校验并保存当前认证用户的 TOTP 密钥。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**请求示例**

```json
{
  "secret": "BASE32SECRET",
  "code": "123456"
}
```

**字段说明**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `secret` | string | 是 | 来自 `/totp` 的 Base32 TOTP 密钥。 |
| `code` | string | 是 | 当前 TOTP 验证码。别名为 `totp_code`, `totp-code`, `totp`。 |
| `issuer` | string | 否 | 存入 TOTP 元数据的签发方。默认为 `CLIProxyAPIHome`。 |

成功返回 `200`，包含 `status: "ok"` 和更新后的 `user`。`user.totp_enabled` 为 `true`。继续使用当前登录令牌。

**常见错误**

| `error` | `message` |
| --- | --- |
| `invalid_totp` | `invalid totp code` |
| `invalid_body` | `secret and code are required` |

### POST `/totp/bind`

`POST /totp` 的别名。

### DELETE `/totp`

删除当前认证用户的 TOTP 配置。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**请求体**　无。

成功返回 `200`，包含 `status: "ok"` 和更新后的 `user`。`user.totp_enabled` 为 `false`。继续使用当前登录令牌。

**常见错误**

| `error` | `message` |
| --- | --- |
| `bearer_token_required` | `bearer token is required` |
| `invalid_token` | `invalid token` |

[返回接口索引](#接口索引)

## 通行密钥

登录后可注册或删除通行密钥。通过 [GET /me](#get-me) 的 `user.passkeys` 获取已注册的密钥 ID。使用已注册的密钥登录时，先[获取登录挑战](#post-loginpasskeybegin)。

### POST `/passkeys/begin`

使用用户令牌提交 `{}`，获取 WebAuthn 注册选项。别名为 `POST /passkey/begin`、`POST /passkeys/options`、`POST /passkey/options`。

响应中的 `challenge_id` 标识本次操作，`publicKey` 与 `options.publicKey` 内容相同。保留 `challenge_id`，将 `publicKey` 交给浏览器。

**浏览器示例**　`begin` 为上一步的 JSON 响应。

```js
const publicKey = PublicKeyCredential.parseCreationOptionsFromJSON(begin.publicKey)
const credential = await navigator.credentials.create({ publicKey })
const body = {
  name: "Laptop",
  challenge_id: begin.challenge_id,
  credential: credential.toJSON()
}
```

### POST `/passkeys`

使用同一用户令牌提交上例中的 `body`。`POST /passkey` 是兼容别名。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `challenge_id` | string | 是 | 本次注册挑战的标识。 |
| `credential` | object | 是 | 浏览器生成的完整注册凭证，包含 `id`、`rawId`、`type` 和 `response` 等字段。 |
| `name` | string | 否 | 通行密钥的显示名称。 |

**响应示例**

```json
{
  "status": "ok",
  "passkey": {
    "id": "passkey-1", "name": "Laptop",
    "created_at": "2026-06-02T10:05:00Z", "updated_at": "2026-06-02T10:05:00Z"
  }
}
```

缺少挑战标识或凭证时返回 `400 invalid_body`。验证失败返回 `401 invalid_passkey`，请重新发起注册。登录和注册均接受 `challenge-id`、`session_id`、`session-id`、`state` 作为 `challenge_id` 的别名。

### DELETE `/passkeys/:id`

按 `user.passkeys[].id` 删除当前用户的通行密钥。也支持 `DELETE /passkeys?id=…`。单数路径 `/passkey/:id` 和 `/passkey` 是兼容别名。选择顺序为路径 `id`、查询参数 `id`、JSON 请求体中的 `passkey_id`、`passkey-id` 或 `id`。

**响应示例**

```json
{ "status": "ok" }
```

**常见错误**

| `error` | `message` |
| --- | --- |
| `not_found` | `passkey not found` |
| `invalid_body` | `passkey id is required` |

[返回接口索引](#接口索引)

## 我的凭证与 OAuth

以下路径均以 `/user` 为前缀，并要求有效的 `Authorization: Bearer <用户登录令牌>`。请使用 HTTPS，退出登录时清除客户端缓存。Home 从登录上下文取得用户身份。请求参数不能指定所有者、代理、原始凭证、令牌或 Key 绑定。查询不存在的凭证、公共凭证、他人的凭证或 OAuth 会话均返回 `404`。

- **浏览器授权**　启动 → 打开授权页 → 提交回调 → 读取凭证。
- **设备码授权**　启动 → 打开验证页 → 轮询状态 → 读取凭证。

### POST `/oauth/start`

调用 `POST /oauth/start`，例如提交 `{"provider":"claude"}`。省略 `provider` 时默认使用 `codex`。请从 `GET /capabilities` 的 `oauth_providers` 选择供应商，按启动响应的 `flow` 展示后续步骤。仅在本次授权中保留 `state`。

| `flow` | 内置供应商 | 用户操作 |
| --- | --- | --- |
| `browser` | `codex`、`claude`、`antigravity`、`xai`、`devin`、`google-ultra` | 打开 `url`，授权后提交回调地址。 |
| `device` | `kimi`、`kimi-ai`、`meta`、`copilot` | 打开 `url`，如有 `user_code` 则按提示输入，随后查询授权状态。 |

每次添加账号时，Home 都会为该凭证单独预占一个 SOCKS5 代理名额。同一用户的多个账号可能使用不同的代理。授权成功时一起保存凭证、代理绑定和自动生成的专属 Key。失败、取消或过期释放本次预占。重新授权沿用该凭证的代理，即使代理已满也无需额外名额。停用凭证保留名额，删除凭证释放名额。只有管理员可以更换或解除代理绑定。浏览器打开供应商授权页面时使用用户自己的网络。

**浏览器授权**以 Codex 为例，以下地址和状态值已缩写。

```json
{"status":"pending","provider":"codex","flow":"browser","state":"example-state","url":"https://auth.openai.com/oauth/authorize?state=example-state&…","expires_at":"2026-12-28T10:20:00Z"}
```

**设备码授权**由发起登录的 Home 节点在后台轮询供应商。Kimi 和 Kimi AI 的验证码可能已经包含在 `url` 中，此时响应可省略 `user_code`，请保留查询参数并直接打开完整链接。客户端只需查询授权状态，无需调用 `/oauth/callback`。Home 不会返回内部 `device_code`。如果该节点在授权完成前重启，请重新发起登录。

```json
{"status":"pending","provider":"copilot","flow":"device","state":"example-state","url":"https://github.com/login/device","user_code":"ABCD-EFGH","expires_at":"2026-12-28T10:15:00Z"}
```

### POST `/oauth/callback`

浏览器跳转后，即使本机页面无法打开，也可以复制完整地址。在 `POST /oauth/callback` 的 JSON 请求体中提交该地址。协议、主机、端口和路径必须匹配本次授权的 `redirect_uri`，且地址中的 `state` 必须唯一并与本次授权一致。

Codex 兼容 `http://localhost:1455/auth/callback` 和 `http://127.0.0.1:1455/auth/callback`。也可以直接提交 `state` 加 `code` 或 `error`，后两项只能选一项。请勿把授权码放入 Home 请求 URL、日志或浏览器持久化存储。

```json
{"state":"example-state","redirect_url":"http://localhost:1455/auth/callback?code=example-code&state=example-state"}
```

成功时返回凭证 ID。重复回调只读取当前结果。

```json
{"status":"complete","provider":"codex","credential_id":"b35c8a12-8f6c-484b-90b8-4ecfa08500be"}
```

重复提交回调可能返回 `200` 和当前会话状态，只有 `complete` 表示授权成功。

成功后使用凭证 ID 查看并复制专属 Key。客户端调用 CPA 时将专属 Key 作为 Bearer 凭证。用户中心的登录令牌仅用于用户 API。

### GET `/oauth/status` 与 DELETE `/oauth/session`

**状态与取消**适用于两种流程。`GET /oauth/status?state=example-state` 返回 `status`、`provider`、`credential_id` 和 `expires_at`。状态包括 `starting`、`pending`、`exchanging`、`complete`、`error`、`cancelled`。

授权会话最长有效 20 分钟，供应商指定更短期限时以较短者为准。成功结果保留 1 分钟。轮询返回 `404` 时可刷新凭证列表确认结果。调用 `DELETE /oauth/session?state=example-state` 可取消进行中的授权，返回 `{"status":"ok"}`。

轮询时以 `status` 判断结果。新增授权完成前，`credential_id` 为空字符串。重新授权从开始就携带原凭证 ID。

| `status` | 客户端处理 |
| --- | --- |
| `starting`、`pending`、`exchanging` | 继续等待。浏览器授权只在 `pending` 时提交回调。 |
| `complete` | 停止轮询，用 `credential_id` 读取凭证。 |
| `error`、`cancelled` | 停止轮询。重试时重新发起授权。设备码流程的后台失败只返回状态，不提供具体错误码。 |

### POST `/credentials/:id/reauthorize`

凭证列表和详情中的 `supports_reauthorization` 表示能否在原凭证上重新登录。这个字段与当前是否可调度的 `service_available` 互相独立。

**重新授权**使用 `POST /credentials/:id/reauthorize` 和 `{}`。Home 沿用原供应商，保留凭证 ID、所有者、启停状态、专属 Key 和代理，清理已失效的认证错误，并保留仍有效的额度和执行冷却。沿用首次登录的浏览器回调或设备码轮询流程。

**Kimi 和 Kimi AI** 可以在原域名下重新完成设备授权。`kimi.com` 和 `kimi.ai` 不能互换。请求体传 `{}` 即可沿用原域名。若传入 `domain` 或 `channel`，各字段都必须与原域名匹配。直接打开返回的完整 `url`，确认账号后授权。

两种 Kimi 授权都缺少稳定账号标识，Home 无法确认两次登录属于同一账号。成功后原专属 Key 将使用这次登录的账号。Home 会拒绝已绑定其他凭证的同一份授权。

其他供应商仍须匹配原账号、已有的邮箱和组织信息。Meta 使用上游返回的邮箱识别账号。登录期间授权或代理绑定发生变化时，请回到凭证列表重新发起。失败或取消不会改动原凭证和专属 Key。

### GET `/credentials` 与 `/credentials/:id`

`GET /credentials` 返回 `{"items":[…]}`。`GET /credentials/:id` 返回单条记录。下例展示了一个额度窗口，未知时间或数值可能为 `null`。部分供应商没有可展示的 `account_id`，此时返回空字符串。额度采集取决于供应商支持情况。

```json
{
  "id":"b35c8a12-8f6c-484b-90b8-4ecfa08500be","name":"owner@example.org",
  "provider":"codex","account_id":"account-1","status":"active","disabled":false,
  "supports_reauthorization":true,
  "service_available":true,"created_at":"2026-12-28T10:07:00Z","last_refreshed_at":null,
  "api_key_id":24,"key_type":"dedicated","masked_key":"••••abcd",
  "quota":{"status":"healthy","freshness":"fresh","observed_at":"2026-12-28T10:09:00Z",
    "reset_at":"2026-12-28T15:00:00Z",
    "windows":[{
      "id":"primary","status":"healthy","unit":"percentage","is_unlimited":false,
      "limit":null,"used":null,"remaining":null,"used_ratio":0.25,"remaining_ratio":0.75,
      "window_seconds":18000,"reset_at":"2026-12-28T15:00:00Z"
    }]}
}
```

列表与详情使用相同字段。时间均为 RFC 3339 字符串。界面应按 `disabled` 显示启停开关，按 `service_available` 显示当前可用性。

| 字段 | 类型 | 含义 |
| --- | --- | --- |
| `status` | string | 凭证状态，取值为 `unknown`、`active`、`pending`、`refreshing`、`error`、`disabled`。 |
| `disabled` | boolean | 是否已手动停用。 |
| `supports_reauthorization` | boolean | 是否可对这条凭证发起重新授权。 |
| `service_available` | boolean | 绑定代理可用且地址匹配、专属 Key 存在、凭证通过整体调度检查时为 `true`。冷却等因素可使已启用的凭证暂时不可用。具体模型、分组、并发和计费限制仍在请求时检查。 |
| `quota.status` | string | `healthy` 正常、`low` 偏低、`exhausted` 耗尽、`unknown` 未知、`error` 采集异常、`unsupported` 不支持。 |
| `quota.freshness` | string | `never` 暂无观测、`fresh` 有效、`stale` 已过期或失效。 |
| `quota.observed_at`、`quota.reset_at` | string 或 null | 快照观测时间和最早重置时间。 |
| `quota.windows` | array | 可为空数组。下表列出每个窗口的字段。 |

| 窗口字段 | 类型 | 含义 |
| --- | --- | --- |
| `id`、`status` | string | 窗口标识和该窗口的状态。状态枚举同 `quota.status`。 |
| `unit` | string | 计量单位，如 `requests`、`tokens`、`credits`、`currency`、`percentage`、`unknown`。 |
| `limit`、`used`、`remaining` | number 或 null | 总量、已用量、剩余量。保留未知值与零的区别。 |
| `used_ratio`、`remaining_ratio` | number 或 null | 已用和剩余比例，范围为 0–1，`0.75` 表示 75%。 |
| `is_unlimited` | boolean | 该窗口是否不限量。 |
| `reset_at`、`window_seconds` | string 或 null、integer 或 null | 窗口重置时间和窗口长度（秒）。 |

### 启停、删除与额度采集

| 操作 | 结果 |
| --- | --- |
| `PATCH /credentials/:id`，提交 `{"disabled":true}` 或 `{"disabled":false}` | 启停凭证，返回 `200 {"status":"ok"}`。 |
| `POST /credentials/:id/quota` | 请求新一轮采集。`202 {"accepted":1}` 表示已排队，零表示没有新增任务。采集完成后重新调用 `GET /credentials/:id` 查看快照。 |
| `DELETE /credentials/:id` | 撤销 Key，删除凭证及额度快照，返回 `200 {"status":"ok"}`。 |

### 凭证与授权错误

按 HTTP 状态和响应中的 `error` 字段处理错误。5xx 的 `message` 统一为 `internal server error`。用户接口不返回代理配置、上游令牌、PKCE 验证值或原始凭证文件。

| HTTP | `error` | 处理建议 |
| --- | --- | --- |
| 400 | `reauthorization_unsupported` | 凭证不支持重新授权，或缺少供应商要求的身份信息。 |
| 400 | `unsupported_provider` | 从 `/capabilities` 重新获取可用供应商。 |
| 400 | `invalid_callback`、`oauth_denied` | 回调无效时核对地址和状态。用户拒绝后如需重试，请重新授权。 |
| 400 | `disabled_required` | 启停请求必须传布尔字段 `disabled`。 |
| 404 | `not_found` | 资源不存在、无权访问或会话已过期。刷新凭证列表。 |
| 409 | `account_conflict` | 账号已绑定、身份不匹配或登录期间原授权已发生变化。 |
| 409 | `oauth_session_inactive` | 会话状态已改变。重新查询状态，终止后重新发起授权。 |
| 429 | `oauth_session_limit` | 每人最多同时进行 4 次授权，含重新授权。等待或取消已有会话。 |
| 500 | `credential_operation_failed` | 操作失败。重试写入前重新读取当前状态。 |
| 502 | `oauth_start_failed`、`oauth_exchange_failed` | 启动授权或换取令牌失败，重新发起授权。 |
| 503 | `device_login_capacity_exhausted` | 每个 Home 进程最多同时处理 64 个用户设备登录。稍后重试，浏览器登录不受此限制。 |
| 503 | `account_capacity_exhausted` | 新增账号没有可用代理名额。等待释放或联系管理员扩容。 |
| 503 | `account_service_unavailable` | 当前服务不可用。检查凭证启停状态，必要时联系管理员检查绑定与采集服务。 |

部署、升级和 CPA 网络出口限制见[管理端文档](../management/api_CN.md#私有凭证与固定代理)。

[返回接口索引](#接口索引)

## API Key 管理

调用 CPA 时，将 API Key 放入 `Authorization: Bearer <API Key>`。在用户中心管理密钥时，使用用户登录令牌。

| `key_type` | 自动生成的前缀 | 调度范围 |
| --- | --- | --- |
| `public` | `sk_public_` | 普通 Key 只使用公共凭证池。 |
| `dedicated` | `sk_private_` | OAuth 成功时生成的专属 Key 只使用绑定的单个凭证。 |
| `private_pool` | `sk_pool_` | 私有池 Key 只使用当前用户的私有凭证。 |

两类私有 Key 默认在零余额或公共消费限额用尽时仍可使用。报表按模型原价展示用量，不扣余额，也不启动或占用公共消费窗口。管理员可以在[计费设置](../management/api_CN.md#get-billingsettings)中为两类私有 Key 统一开启标准计费。公共 Key 的规则保持不变。

前缀方便识别新生成的 Key。已有 Key 和自定义值继续有效，请以接口返回的 `key_type` 为准。新建或更改自定义值时，使用其他类型的保留前缀会返回 `400 invalid_api_key_prefix`。

### 专属 Key

专属 Key 与 `/api-keys` 中可编辑的普通 Key 分开管理。专属 Key 只能调度对应的单个凭证，权限与渠道组、模型组取交集，交集为空时拒绝访问。禁用、冷却、额度耗尽或服务不可用时不会切换账号。普通 Key 只能访问公共池。模型列表使用相同的访问范围。`/billing/overview` 和 `/billing/charges` 只返回登录用户的使用与消费数据。

| 操作 | 结果 |
| --- | --- |
| `GET /credentials/:id/key` | 返回 `{"id":24,"key_type":"dedicated","api_key":"sk_private_example"}`。请勿在前端持久化明文。 |
| `POST /credentials/:id/key/rotate` | 返回相同格式和 Key ID，使用新密钥。旧密钥立即失去调度权限，下次请求前需更新客户端。 |

### 私有池 Key

每个用户可按需创建一把私有池 Key，使用同一把 Key 调用自己授权的多个账号。用户登录令牌用于管理下列接口。请求无需正文，Home 从登录状态确定所有者。向 CPA 发起模型请求时，使用 `Authorization: Bearer <API Key>`。请妥善保管，持有私有池 Key 的客户端可以使用池中所有符合条件的账号。

| 操作 | 结果 |
| --- | --- |
| `POST /private-pool/key` | 创建并返回 `200 {"id":25,"key_type":"private_pool","api_key":"sk_pool_example"}`。已存在时返回 `409 api_key_exists`。 |
| `GET /private-pool/key` | 查看当前 Key，返回格式同创建。 |
| `POST /private-pool/key/rotate` | 轮换密钥，保留 Key ID 和分组设置。旧密钥立即失效。 |
| `DELETE /private-pool/key` | 撤销私有池 Key，返回 `200 {"status":"ok"}`。保留凭证、单凭证专属 Key 和历史用量。 |

未创建或已撤销时，查看、轮换或删除返回 `404 not_found`。可在 OAuth 之前创建私有池 Key。新增凭证自动入池，停用和删除后移出可调度范围。删除最后一个凭证会保留池 Key。调度按请求模型和池 Key 自身的渠道组、模型组筛选，沿用现有的并发、会话亲和与重试规则。某个账号进入冷却、额度耗尽或所用代理不可用时，私有池 Key 可继续使用其他符合条件的账号。无匹配账号时请求失败，不会回退到公共池或其他用户的凭证。

### 普通 Key

下列接口仅管理自己的普通 Key。管理员通过 `/access/api-keys` 管理客户端密钥，通过 `/config/api-keys` 配置上游供应商密钥。`/api-key` 和 `/api-key/:id` 分别是对应写入接口的单数别名。

更新或删除时建议使用记录 ID，避免在 URL 中传递密钥。Home 依次读取路径、查询参数和 JSON 请求体中的 `id`，取第一个提供的值。ID 必须为正整数，否则返回 `400 invalid_id`。

创建或更新时引用已删除的渠道组或模型组会返回 `400 invalid_access_group`。创建、更新或删除后若返回 `500 reload_failed`，数据库写入已完成，请先调用 [GET /api-keys](#get-api-keys) 确认结果再决定是否重试。

### GET `/api-keys`

列出当前认证用户拥有的普通 API Key。专属 Key 在 `/credentials` 下管理，私有池 Key 在 `/private-pool/key` 下管理。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**响应示例**

```json
{
  "api_keys": [
    {
      "id": 1,
      "key_type": "public",
      "api-key": "client-key",
      "api_key": "client-key",
      "channels": [1],
      "model_groups": [2],
      "created_at": "2026-06-02T10:00:00Z",
      "updated_at": "2026-06-02T10:00:00Z"
    }
  ],
  "items": [
    {
      "id": 1,
      "key_type": "public",
      "api-key": "client-key",
      "api_key": "client-key",
      "channels": [1],
      "model_groups": [2],
      "created_at": "2026-06-02T10:00:00Z",
      "updated_at": "2026-06-02T10:00:00Z"
    }
  ]
}
```

### POST `/api-keys`

为当前用户创建普通 Key。省略 `api_key` 时，Home 自动生成以 `sk_public_` 开头的 Key。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**请求示例**

```json
{
  "api_key": "client-key",
  "channels": [1],
  "model_groups": [2]
}
```

**字段说明**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `api_key` | string | 否 | 客户端 API Key。别名为 `api-key`, `key`, `value`。 |
| `channels` | 整数数组 | 否 | 渠道组 ID。空数组或省略表示不限制。 |
| `model_groups` | 整数数组 | 否 | 模型组 ID。别名为 `model-groups`。空数组或省略表示不限制。 |

**响应示例**

```json
{
  "api_key": {
    "id": 1,
    "key_type": "public",
    "api-key": "client-key",
    "api_key": "client-key",
    "channels": [1],
    "model_groups": [2],
    "created_at": "2026-06-02T10:00:00Z",
    "updated_at": "2026-06-02T10:00:00Z"
  }
}
```

### PATCH `/api-keys`

修改自己的普通 Key。没有 `id` 时，依次从请求体的 `old`、`api_key`、`api-key`、`key` 和查询参数的 `api_key`、`api-key`、`key`、`value` 中选取首个非空值定位原 Key。

**请求示例**

```json
{
  "id": 1,
  "api_key": "new-client-key",
  "channels": [],
  "model_groups": []
}
```

**字段说明**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | integer | 条件必填 | API Key 记录 ID。 |
| `api_key` | string | 条件必填 | 提供 `id` 时表示新值，省略 `id` 时用于定位原 Key。别名为 `api-key`、`key`。 |
| `value` | string | 否 | 请求体中的 `value` 仅在指定 `id` 时用作新值。只传此字段定位原 Key 会返回 `400 invalid_body`。 |
| `old` | string | 条件必填 | 目标 API Key 值。 |
| `new` | string | 否 | 新 API Key 值。 |
| `new_api_key` | string | 否 | 新 API Key 值。别名为 `new-api-key`。 |
| `channels` | 整数数组 | 否 | 替换渠道组 ID。 |
| `model_groups` | 整数数组 | 否 | 替换模型组 ID。别名为 `model-groups`。 |

替换密钥时优先使用 `new_api_key`、`new-api-key`、`new` 中首个已提供的字段。按原值更新时可提交 `{"old":"current-key","new":"replacement-key"}`。

**响应**　同 `POST /api-keys`。

**常见错误**

| `error` | `message` |
| --- | --- |
| `not_found` | `record not found` |
| `invalid_body` | `api key id or value is required` |
| `api_key_exists` | `api key already exists` |

### PATCH `/api-keys/:id`

按记录 ID 修改普通 Key。请求体见 [PATCH /api-keys](#patch-api-keys)。`PATCH /api-key/:id` 是兼容别名。

**路径参数**

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | integer | 是 | `api_key.id`。必须大于 `0`。 |

**响应**　同 `POST /api-keys`。

### DELETE `/api-keys`

删除自己的普通 Key。可用下列查询参数，也可在 JSON 请求体中传入 `id`、`old`、`api_key`、`api-key` 或 `key`。按值定位时，`value` 仅支持查询参数。

**查询参数**

| 查询参数 | 类型 | 说明 |
| --- | --- | --- |
| `id` | integer | API Key 记录 ID。 |
| `api_key` | string | API Key 值。 |
| `api-key` | string | `api_key` 的别名。 |
| `key` | string | `api_key` 的别名。 |
| `value` | string | `api_key` 的别名。 |

**响应示例**

```json
{ "status": "ok" }
```

### DELETE `/api-keys/:id`

按记录 ID 删除普通 Key。`DELETE /api-key/:id` 是兼容别名。

**路径参数**

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `id` | integer | 是 | `api_key.id`。必须大于 `0`。 |

**响应**

```json
{ "status": "ok" }
```

[返回接口索引](#接口索引)

## 模型目录

`GET /models` 公开展示提供的模型。`GET /models/accessible` 根据登录用户的 API Key、分组和计费设置，返回可调用的模型、价格与近期表现。

两个响应都不包含管理 API 数据、凭证身份、节点身份、路由细节、价格规则 ID、价格规则来源、价格规则备注，以及任何其他用户的数据。

多个凭证发布相同模型 ID 时，目录使用最近一次注册的模型定义展示 `display_name`、`context_length` 等字段。存在凭证或渠道限制时，Home 只从调用方可见的凭证中选择该定义。实际请求仍按调度选中的凭证执行其限制。

Home 还会从 v8 上游分组或密钥的模型配置读取元数据。`display-name`、正数 `max-context-length` 和显式 `thinking` 会进入运行时目录。OpenAI 兼容模型还可声明 `image`、`input-modalities`、`output-modalities`。OAuth 别名可覆盖 `display-name`。这些设置影响现有用户 API 响应字段，不新增 `/v8/user` 路由。`weight`、`is-compat` 等凭证选项不作为用户模型字段返回。

### 模型能力的三种状态

模型元数据使用以下状态区分已支持、明确不支持和暂未公布的能力。

| 状态 | 含义 |
| --- | --- |
| `known` / `supported` | 上游供应商或集群配置明确声明了该能力。 |
| `unsupported` | 模型公布了参数列表，而该能力不在其中。 |
| `unknown` | 没有任何来源描述过该模型。显示为“未公布”，避免误标为“不支持”。 |

**价格与可用性**

- 没有启用价格规则的模型是 `unpublished`。它不是免费的，也不是价格为 0。
- 观测样本少于窗口最小值的模型是 `insufficient_data`。它不是 100% 可用。

### GET `/models`

返回由公共凭证和本地执行器提供的公开模型目录。

无需任何请求头。

**响应示例**

```json
{
  "models": [
    {
      "id": "gpt-4.1-mini",
      "display_name": "GPT-4.1 mini",
      "description": "Fast general purpose model.",
      "type": "chat",
      "providers": ["openai"],
      "context_length": 128000,
      "max_output_tokens": 16384,
      "modalities": {
        "status": "known",
        "input": ["text", "image"],
        "output": ["text"]
      },
      "capabilities": {
        "reasoning": { "status": "supported", "levels": ["low", "medium", "high"] },
        "tool_calling": { "status": "supported" },
        "structured_output": { "status": "supported" },
        "parameters": ["tools", "temperature", "reasoning_effort", "response_format"]
      }
    }
  ],
  "total": 1
}
```

**模型字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 发起 API 请求时使用的字面量模型标识符。不得翻译或改写。 |
| `display_name` | string | 运行时目录的可选可读名称，包括配置的 `display-name` 覆盖值。目录没有名称时省略。 |
| `description` | string | 可选的上游简介。 |
| `version` | string | 可选的上游版本号。 |
| `owned_by` | string | 可选的上游归属方。 |
| `type` | string | 可选的模型类型，例如 `chat`。 |
| `providers[]` | array | 能够提供该模型的供应商标识符，与用量记录和价格规则中使用的标识符一致。 |
| `context_length` | number | 最大输入 Token 数，包含正数配置 `max-context-length`。否则归一目录的 `context_length` 与 `inputTokenLimit`。未知时省略。 |
| `max_output_tokens` | number | 最大输出 Token 数。未知时不返回。归一 `max_completion_tokens` 与 `outputTokenLimit`。 |
| `modalities` | object | 见下。 |
| `capabilities` | object | 见下。 |

**`modalities`**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `status` | string | `known` 或 `unknown`。 |
| `input[]` | array | 支持的输入模态，例如 `text`、`image`、`audio`。仅在 `status` 为 `known` 时出现。 |
| `output[]` | array | 支持的输出模态。仅在 `status` 为 `known` 时出现。 |

支持的模态包括 `text`、`image`、`audio` 和 `video`。不同供应商对文档输入的描述不一致，目录统一省略 PDF 等文档格式。

模态数据来自运行时模型注册表。内置条目使用人工维护的模型目录（`models.json`）和 `codex_client_models.json` 等厂商清单。v8 OpenAI 兼容模型定义还可显式提供 `input-modalities` 与 `output-modalities`。没有公布模态信息的模型返回 `status: "unknown"`。返回前会做小写化与去重，客户端不能将元数据缺失理解为“仅支持文本”。

某个模型没有被描述是正常结果，不是待补的缺口，更不该事后用推测填上。少数只公开了上下文与速度、从未说明输入类型的模型预计将长期返回 `unknown`。这是目录按设计工作，不是待办事项。

**`capabilities`**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `reasoning.status` | string | `supported`、`unsupported` 或 `unknown`。 |
| `reasoning.levels[]` | array | 可选的推理强度级别。 |
| `reasoning.modes[]` | array | 可选，模型声明的客户端工作模式，例如 `ultra`、`persistent`。它们不是 `reasoning.effort` 的取值。 |
| `reasoning.budget` | object | 可选的思考预算，含 `min`、`max`、`can_disable`、`dynamic`。模型未声明的键不会出现。 |
| `tool_calling.status` | string | `supported`、`unsupported` 或 `unknown`。 |
| `structured_output.status` | string | `supported`、`unsupported` 或 `unknown`。表示模型能否被约束为调用方给定的结构。该判定在服务端根据参数列表完成，客户端不得自行推导。 |
| `parameters[]` | array | 可选的请求参数列表。 |
| `generation_methods[]` | array | 可选的上游生成方法。 |

配置的推理级别在进入注册表前会去除首尾空白、转小写并去重。`none` 启用零预算支持，`auto` 启用动态预算支持。响应仍使用原有 `capabilities.reasoning` 结构。配置键 `zero-allowed` / `dynamic-allowed` 不是响应字段名。

公开目录省略 `pricing` 和 `availability`。登录后可从 `GET /models/accessible` 查询价格和可用性。

### GET `/models/accessible`

返回当前认证用户的 API Key 实际可以调用的模型子集，并附带价格与观测到的可用性。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**响应示例**

```json
{
  "models": [
    {
      "id": "gpt-4.1-mini",
      "display_name": "GPT-4.1 mini",
      "providers": ["openai"],
      "context_length": 128000,
      "max_output_tokens": 16384,
      "modalities": { "status": "known", "input": ["text", "image"], "output": ["text"] },
      "capabilities": { "reasoning": { "status": "supported" }, "tool_calling": { "status": "supported" } },
      "pricing": {
        "status": "published",
        "providers": [
          {
            "provider": "openai",
            "tiers": [
              {
                "service_tier": "*",
                "is_default": true,
                "rungs": [
                  {
                    "min_input_tokens": 0,
                    "input_price_per_million": 0.4,
                    "output_price_per_million": 1.6,
                    "cache_read_price_per_million": 0.1,
                    "cache_write_price_per_million": 0.5,
                    "request_price": 0
                  },
                  {
                    "min_input_tokens": 128000,
                    "input_price_per_million": 0.8,
                    "output_price_per_million": 3.2,
                    "cache_read_price_per_million": 0.2,
                    "cache_write_price_per_million": 1,
                    "request_price": 0
                  }
                ]
              }
            ]
          }
        ]
      },
      "availability": {
        "status": "observed",
        "window": {
          "from": "2026-07-25T00:00:00Z",
          "to": "2026-08-01T00:00:00Z",
          "hours": 168,
          "min_samples": 10
        },
        "sample_count": 240,
        "success_count": 236,
        "failed_count": 4,
        "availability_rate": 0.9833,
        "avg_latency_ms": 2140.5,
        "avg_ttft_ms": 318.2,
        "output_tokens_per_second": 42.17,
        "first_observed_at": "2026-07-25T04:11:02Z",
        "last_observed_at": "2026-08-01T09:52:44Z"
      }
    }
  ],
  "total": 1,
  "access": {
    "restricted": false,
    "api_key_count": 2,
    "reason": "unrestricted"
  }
}
```

**`access`**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `restricted` | boolean | 没有 Key，或每个 Key 都有凭证、渠道或模型限制时为 `true`。无分组限制的普通 Key 仍只允许使用公共凭证。 |
| `api_key_count` | number | 用户持有的 API Key 数量。 |
| `reason` | string | `unrestricted`、`model_groups`、`credentials`（含专属 Key、私有池 Key 和渠道限制）或 `no_api_keys`。 |

列表合并当前用户各个 Key 在应用凭证与分组限制后可访问的模型。未配置分组的普通 Key 也不能访问私有凭证。没有 Key 时可访问列表为空。公共目录及共享可用性样本排除私有账号。

`pricing` 按服务层级和输入规模提供阶梯价格。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `status` | string | `published` 或 `unpublished`。 |
| `providers[]` | array | 每个既能提供该模型、又存在启用价格规则的供应商一项。指向无法提供该模型的供应商的规则会被排除，因为它们不构成报价。 |
| `providers[].provider` | string | 供应商标识符。 |
| `providers[].tiers[]` | array | 每个服务层级一项。 |
| `providers[].tiers[].service_tier` | string | 层级名称，通配层级为 `*`。 |
| `providers[].tiers[].is_default` | boolean | 仅在 `*` 层级上出现且为 `true`。请求未指定层级、或指定了没有定价的层级时按该层级计费。 |
| `providers[].tiers[].rungs[]` | array | 按 `min_input_tokens` 升序。请求按其满足的最后一个阶梯计价。 |
| `rungs[].min_input_tokens` | number | 该阶梯生效的输入 Token 阈值。 |
| `rungs[].input_price_per_million` | number | 每百万输入 Token 的价格。 |
| `rungs[].output_price_per_million` | number | 每百万输出 Token 的价格。 |
| `rungs[].cache_read_price_per_million` | number | 每百万缓存读取 Token 价格。 |
| `rungs[].cache_write_price_per_million` | number | 每百万缓存写入 Token 价格。 |
| `rungs[].request_price` | number | 每次请求的固定价格。 |

已定价且免费的分项会显式返回 `0`。例如，缓存读取价格为 `0` 表示该项免费。模型没有启用的计价规则时返回 `"status": "unpublished"`，并省略 `providers`。

本版本不返回折扣元数据。客户端不得从上述字段推导、推断或展示折扣。

`availability` 汇总滚动窗口内观测到的实际表现。

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `status` | string | `observed` 或 `insufficient_data`。 |
| `window.from` / `window.to` | string | 观测窗口的 RFC3339 边界，半开区间 `[from,to)`。 |
| `window.hours` | number | 窗口长度（小时）。当前为 `168`。 |
| `window.min_samples` | number | 发布可用率所需的最小观测数。当前为 `10`。 |
| `sample_count` | number | 窗口内的观测数。始终返回，包括为 `0` 时。 |
| `success_count` / `failed_count` | number | 仅在 `status` 为 `observed` 时出现。 |
| `availability_rate` | number | 成功数除以观测数，保留四位小数。**仅在 `status` 为 `observed` 时出现。** |
| `avg_latency_ms` | number | 可测量的成功请求的端到端平均延迟。无可测量样本时不返回。 |
| `avg_ttft_ms` | number | 平均首 Token 时间。仅流式响应上报，因此可能在 `avg_latency_ms` 存在时缺失。 |
| `output_tokens_per_second` | number | 对输出量和耗时均为正的成功请求，用总输出 Token 数除以请求总耗时之和（秒）。完整的 v2 核算将推理 Token 计入输出，其余记录使用原始上报的输出计数。 |
| `first_observed_at` / `last_observed_at` | string | 实际观测的 RFC3339 时间边界，可能远窄于窗口。`insufficient_data` 的模型也可能带有 `last_observed_at`。 |

`status` 为 `insufficient_data` 时不返回可用率、延迟与吞吐。客户端必须渲染为"数据不足"，绝不能渲染为完全可用。该汇总是集群级的模型健康度，在进程内做短时缓存，不包含任何单个用户的请求数据。

已发布的 ACP 路由使用插件 ID 作为计价供应商。匹配精度相同的规则时，完整注册模型 ID 优先于带 `acp/` 的公开 ID。每个服务档位的价格阶梯都包含实际生效的回退价格，包括输入长度未达到高优先级规则门槛的情况。可用率按公开 ID 汇总本地 ACP 调用，包括带推理后缀的请求。

[返回接口索引](#接口索引)

## 计费与消费记录

两个接口都要求用户令牌，只返回当前用户的数据。

用户计费响应不包含管理员备注、全局汇总、模型价格管理数据、代理池数据、原始 API Key、脱敏 API Key、价格快照、匹配的价格规则、接口、`balance_before` 或其他用户的数据。

用户计费的 `from` 和 `to` 查询参数接受 `YYYY-MM-DD`、RFC3339 或 Unix 秒，并统一使用半开区间 `[from,to)`。Unix 秒值必须位于 `2000-01-01T00:00:00Z` 到 `9999-12-31T23:59:59Z` 之间。

毫秒时间戳会被拒绝。只有日期的 `to` 会转换为下一个 UTC 零点，从而完整包含结束 UTC 日期。显式时间戳形式的 `to` 是精确的排他上界，不会自动扩展。需要查询完整非 UTC 自然日的客户端应发送从本地零点到下一个本地零点的 RFC3339 边界，例如 `2026-06-10T00:00:00+08:00` 到 `2026-06-11T00:00:00+08:00`。

### GET `/billing/overview`

返回当前认证用户的计费概览。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**查询参数**

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `from` | string | 可选的开始时间，支持 `YYYY-MM-DD`、RFC3339 或 Unix 秒。 |
| `to` | string | 可选排他结束时间。纯日期通过使用下一个 UTC 零点完整包含当天，显式时间戳精确保留。 |

**响应示例**

```json
{
  "overview": {
    "current_balance": 18.75,
    "total_usage_amount": 1.25,
    "private_usage_amount": 0,
    "public_usage_amount": 1.25,
    "debited_amount": 1.25,
    "today_spend": 1.25,
    "month_spend": 1.25,
    "top_models": [
      {
        "id": "openai/gpt-4.1-mini",
        "label": "gpt-4.1-mini",
        "amount": 1.25,
        "request_count": 1
      }
    ]
  }
}
```

**概览字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `current_balance` | number | 当前认证用户余额。 |
| `total_usage_amount` | number | 查询范围内的全部用量金额，含独立统计的私有用量。 |
| `private_usage_amount` | number | 专属 Key 和私有池 Key 的用量金额，含开启计费时的用量。 |
| `public_usage_amount` | number | 其余用量金额，含未记录 Key 类型的历史数据。 |
| `debited_amount` | number | 查询范围内请求实际扣减的余额。 |
| `today_spend` | number | 查询范围内标准计费金额，不含独立统计的私有用量。 |
| `month_spend` | number | 查询范围内标准计费金额，不含独立统计的私有用量。 |
| `top_models[]` | array | 按用量金额排行，含独立统计的私有用量。字段为 `id`、`label`、`amount`、`request_count`。 |

### GET `/billing/charges`

查询扣费记录时，Home 统一计算 `input_tokens` 与 `output_tokens`。如果关联用量采用 v2 统计且质量为 `complete`，则输入包含未缓存输入、缓存读取与缓存写入，输出包含普通输出与推理 Token。尚未回填、非完整或缺失用量的记录保留扣费快照原值。此转换不改写数据库，不改变扣费金额、价格快照、余额或价格档位选择。

列出当前认证用户的扣费记录。

**请求头**

```http
Authorization: Bearer user.jwt.token
```

**查询参数**

| 参数 | 类型 | 说明 |
| --- | --- | --- |
| `from` | string | 可选的开始时间，支持 `YYYY-MM-DD`、RFC3339 或 Unix 秒。 |
| `to` | string | 可选排他结束时间。纯日期通过使用下一个 UTC 零点完整包含当天，显式时间戳精确保留。 |
| `limit` | integer | 可选分页大小。默认 `50`，最大 `200`。非法的非正数或非整数会返回 `400`。 |
| `offset` | integer | 可选分页偏移。默认 `0`。负数或非整数会返回 `400`。 |

**响应**

```json
{
  "items": [
    {
      "id": "charge_xxx",
      "created_at": "2026-06-10T10:00:00Z",
      "provider": "openai",
      "model": "gpt-4.1-mini",
      "input_tokens": 1000,
      "output_tokens": 500,
      "amount": 1.25,
      "key_type": "public",
      "billing_scope": "standard",
      "debited_amount": 1.25,
      "balance_after": 18.75,
      "request_id": "req_xxx"
    }
  ],
  "total": 1,
  "limit": 50,
  "offset": 0
}
```

**扣费条目字段**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | 扣费记录 ID。 |
| `created_at` | string | 扣费创建时间。 |
| `provider` | string | 供应商名称。 |
| `model` | string | 模型名称。 |
| `input_tokens` | integer | 输入 tokens。 |
| `output_tokens` | integer | 输出 tokens。 |
| `amount` | number | 用量金额。独立统计按模型原价计算，不受用户折扣影响。 |
| `key_type` | string | `public`、`dedicated`、`private_pool`，历史记录可为空字符串。 |
| `billing_scope` | string | `standard` 表示标准计费，`private` 表示独立统计。 |
| `debited_amount` | number | 此次请求实际扣减的余额，独立统计时为零。 |
| `balance_after` | number | 当前认证用户扣费后的余额。 |
| `request_id` | string | 与扣费关联的请求 ID。 |

**常见错误**

| `error` | `message` |
| --- | --- |
| `bearer_token_required` | `bearer token is required` |
| `invalid_token` | `invalid token` |
| `invalid_from` | `from must be YYYY-MM-DD, RFC3339, or unix seconds` |
| `invalid_to` | `to must be YYYY-MM-DD, RFC3339, or unix seconds` |
| `invalid_time_range` | `from must not be after to` |
| `invalid_limit` | `limit must be a positive integer` |
| `invalid_offset` | `offset must be a non-negative integer` |

[返回接口索引](#接口索引)

## 部署与邮件配置

Home 优先使用 `-addr`，其次使用 `cluster.yaml` 的 `node.port`。`server.port` 只配置 CPA 节点。Home 使用数据库存储账号、令牌、邮件任务、通行密钥和 API Key。修改 API Key 后，Home 发布配置更新并刷新调度。

### 用户邮件配置

邮箱验证与密码找回是可选能力，默认关闭。只有配置完整且可用时，`GET /capabilities` 返回的三个能力标志才会启用。

```yaml
user-email:
  enabled: true
  public-user-url: "https://home.example.com/user.html"
  from-address: "no-reply@example.com"
  from-name: "CLIProxyAPIHome"
  sender:
    type: "smtp"
    smtp:
      host: "smtp.example.com"
      port: 587
      username: "smtp-user"
      password-env: "HOME_USER_EMAIL_SMTP_PASSWORD"
      starttls: true
  verification-token-ttl: "24h"
  reset-token-ttl: "30m"
```

**配置规则**

- `public-user-url` 必须是绝对 HTTPS URL。只有 `localhost` 或回环 IP 可以使用明文 HTTP。
- `from-address` 必须是单个邮箱地址，不能带显示名称。
- Home 通过 SMTP 发送邮件。所有非回环 SMTP 主机都必须配置 `starttls: true`。Home 要求 TLS 1.2 或更高版本，暂不支持 465 端口的隐式 TLS。配置 `username` 时，`password-env` 必须指向非空环境变量。密码不会写入 `config.yaml`。
- `verification-token-ttl` 与 `reset-token-ttl` 必须是正数 Go 时长字符串。
- 配置缺失或无效时，邮箱功能保持关闭，但不会阻止 Home 启动。
- `user-email` 只属于 Home，不会下发到 CPA 节点。
- Home 默认忽略转发的客户端 IP 请求头。若 Home 前面有明确的反向代理，只在 v8 `server.trusted-proxies`（旧 `trusted-proxies`）中填写该 Nginx/Caddy/负载均衡器的精确 IP 或 CIDR。不允许填入涵盖所有来源的网段，修改后需要重启。这样既能让注册与找回限流识别真实来源，又不会允许直连客户端伪造地址。
- 关闭功能会保留数据库中的邮箱状态，但停止新的邮箱修改、验证请求和找回请求。已签发的验证和重置令牌在过期或撤销前仍可使用。
