# CLIProxyAPIHome User API

This document describes the current DB-backed User API exposed by CLIProxyAPIHome. The User API is separate from the Management API and does not use the Management API secret key.

The v8 upgrade changes the [Management API](../management/api.md) to `/v8/management`; the User API remains under `/user` with the same authentication and resource paths. `/user/api-keys` manages the signed-in user's client access keys. Upstream provider-key groups belong to Management API `/config/api-keys`, and administrator access-key operations use `/access/api-keys` relative to the management base.

Base URL:

```text
http://<host>:<port>/user
```

Home examples usually use port `8327`. An explicit `-addr` takes precedence; otherwise Home uses `node.port` from `cluster.yaml`. The v8 runtime config `server.port` is distributed to CPA nodes and does not configure the Home listener.

## Runtime Model

User records, optional email state, one-time security tokens, mail jobs, API keys, TOTP settings, and passkey entries are stored in the database-backed cluster repository. The `/user/*` route group is registered only when Home is running with the database-backed runtime route set.

API key changes made through the User API update the same `api_key` table used by Home dispatch and publish a config refresh event.

## User Email Configuration

Verified email and password recovery are optional and disabled by default. A usable configuration enables all three capability flags returned by `GET /capabilities`.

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

Configuration rules:

- `public-user-url` must be an absolute HTTPS URL. Plain HTTP is accepted only for `localhost` or a loopback IP.
- `from-address` must be one mailbox without a display name.
- The first sender implementation is SMTP. Every non-loopback SMTP host must use `starttls: true`; Home requires TLS 1.2 or newer and does not support implicit TLS on port 465. If `username` is configured, `password-env` must name a non-empty environment variable; the password is not stored in `config.yaml`.
- `verification-token-ttl` and `reset-token-ttl` must be positive Go duration strings.
- Missing or invalid settings keep the email capability disabled without preventing Home from starting.
- `user-email` is Home-only configuration and is not forwarded to downstream CPA nodes.
- Home ignores forwarded client-IP headers by default. When an explicit reverse proxy fronts Home, list only that proxy's exact IP addresses or CIDRs in v8 `server.trusted-proxies` (legacy `trusted-proxies`); trust-all networks are rejected, and changes require a restart. This keeps IP-based registration and recovery limits correct without allowing direct clients to spoof their address.
- Disabling the feature keeps existing email state in the database but stops new email changes, verification requests, and recovery requests. Previously issued verify/reset tokens can still be consumed until they expire or are invalidated.

## Authentication

Public routes:

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/capabilities` | Reports optional User API capabilities. |
| `GET` | `/models` | Returns the public model catalog. |
| `POST` | `/register` | Creates a user and returns a bearer token. |
| `POST` | `/login` | Password login for users without passkey and without TOTP. |
| `POST` | `/login/totp` | Password plus TOTP login for users with TOTP enabled. |
| `POST` | `/login/passkey` | Passkey login. |
| `POST` | `/email/verify` | Consumes an email-verification token. |
| `POST` | `/password/forgot` | Accepts a generic password-recovery request. |
| `POST` | `/password/reset` | Consumes a reset token and sets a new password. |

All other `/user/*` routes require a bearer token returned by a successful register or login response.
The bearer token is an RS256 JWT signed with the cluster root CA private key and verified with the cluster root CA public key. Replacing the cluster root CA invalidates previously issued User API tokens.
Bearer tokens also carry the user's current session version. A successful password change, password reset, or Management API password update increments that version and invalidates older bearer tokens. Authenticated password changes return a replacement bearer session for the current client; password reset does not log the user in.
Password values are hashed and verified exactly as provided; leading and trailing whitespace is not trimmed. New bcrypt passwords are limited to 72 UTF-8 bytes.
User API JSON request bodies are limited to 1 MiB.

Supported request headers:

| Header | Value |
| --- | --- |
| `Authorization` | `Bearer <USER_TOKEN>` |

Login priority:

| State | Behavior |
| --- | --- |
| Passkey enabled with TOTP enabled | Plain password login returns `401 passkey_required`; `/login/passkey` and `/login/totp` are both accepted. |
| Passkey enabled without TOTP | Plain password login returns `401 passkey_required`; use `/login/passkey`. |
| TOTP enabled without passkey | Plain password login returns `401 totp_required`; use `/login/totp`. |
| No passkey and no TOTP | Plain password login returns a bearer token. |

Home also adds these response headers on User API routes:

| Header | Description |
| --- | --- |
| `x-cpa-home-version` | Home build version. |
| `x-cpa-home-commit` | Home build commit. |
| `x-cpa-home-build-date` | Home build date. |

## Response Conventions

Most successful delete or simple write operations return:

```json
{ "status": "ok" }
```

Successful login and register responses return:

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

User API handlers usually return both a machine-readable `error` code and a human-readable `message`:

```json
{ "error": "invalid_credentials", "message": "invalid credentials" }
```

Validation and authentication failures keep specific safe messages. Server-side `5xx` failures retain their machine-readable code but use the generic message `internal server error` so database and implementation details are not exposed publicly.

Common errors:

```json
{ "error": "bearer_token_required", "message": "bearer token is required" }
{ "error": "invalid_token", "message": "invalid token" }
{ "error": "passkey_required", "message": "passkey is required" }
{ "error": "totp_required", "message": "totp code is required" }
{ "error": "invalid_body", "message": "username is required" }
```

## Registered Routes

The table below is extracted from the User API route group registered by `internal/userapi/handler.go`.

| Method | Path |
| --- | --- |
| `GET` | `/capabilities` |
| `GET` | `/models` |
| `GET` | `/models/accessible` |
| `POST` | `/register` |
| `POST` | `/login` |
| `POST` | `/login/passkey/begin` |
| `POST` | `/login/passkey/options` |
| `POST` | `/login/totp` |
| `POST` | `/login/passkey` |
| `POST` | `/oauth/start` |
| `GET` | `/oauth/status` |
| `POST` | `/oauth/callback` |
| `DELETE` | `/oauth/session` |
| `GET` | `/credentials` |
| `GET` | `/credentials/:id` |
| `PATCH` | `/credentials/:id` |
| `DELETE` | `/credentials/:id` |
| `POST` | `/credentials/:id/quota` |
| `POST` | `/credentials/:id/reauthorize` |
| `GET` | `/credentials/:id/key` |
| `POST` | `/credentials/:id/key/rotate` |
| `POST` | `/private-pool/key` |
| `GET` | `/private-pool/key` |
| `POST` | `/private-pool/key/rotate` |
| `DELETE` | `/private-pool/key` |
| `GET` | `/me` |
| `PATCH` | `/password` |
| `POST` | `/password` |
| `POST` | `/password/forgot` |
| `POST` | `/password/reset` |
| `PUT` | `/email` |
| `DELETE` | `/email` |
| `POST` | `/email/verification` |
| `POST` | `/email/verify` |
| `GET` | `/totp` |
| `POST` | `/totp` |
| `POST` | `/totp/show` |
| `POST` | `/totp/bind` |
| `DELETE` | `/totp` |
| `GET` | `/billing/overview` |
| `GET` | `/billing/charges` |
| `GET` | `/api-keys` |
| `POST` | `/api-keys` |
| `POST` | `/api-key` |
| `PATCH` | `/api-keys` |
| `PATCH` | `/api-key` |
| `PATCH` | `/api-keys/:id` |
| `PATCH` | `/api-key/:id` |
| `DELETE` | `/api-keys` |
| `DELETE` | `/api-key` |
| `DELETE` | `/api-keys/:id` |
| `DELETE` | `/api-key/:id` |
| `POST` | `/passkeys/begin` |
| `POST` | `/passkey/begin` |
| `POST` | `/passkeys/options` |
| `POST` | `/passkey/options` |
| `POST` | `/passkeys` |
| `POST` | `/passkey` |
| `DELETE` | `/passkeys` |
| `DELETE` | `/passkey` |
| `DELETE` | `/passkeys/:id` |
| `DELETE` | `/passkey/:id` |

## Account

### GET `/capabilities`

Reports available email features, model catalog support and OAuth providers for private credentials. The response omits SMTP settings, OAuth client secrets and user data.

Example response:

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

The three email flags are `false` when `user-email.enabled` is false or the mail configuration is incomplete or invalid. Older Home versions may return `404` because this route does not exist.

`model_catalog` is always `true` on a Home build that serves `/user/models`; it is absent on older builds. Clients should read it instead of calling the catalog route and treating a `404` as an outage.

The top-level `oauth_providers` array lists available providers for [private credentials](#my-credentials-and-oauth). `google-ultra` requires `client-id`, `client-secret` and `client-version` under `oauth.providers.google-ultra`. Older versions may omit this array.

### POST `/register`

Creates a user account, stores a bcrypt password hash, and returns a bearer token.

Example request:

```json
{
  "username": "alice",
  "password": "secret",
  "email": "alice@example.com"
}
```

Fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `username` | string | yes | Username. Aliases: `user_name`, `user-name`. |
| `password` | string | yes | Plaintext password used to create the stored password hash. |
| `email` | string | no | Optional email. Accepted only when `email_registration` is true. It is normalized and starts unverified; it does not reserve ownership until verification succeeds. |

Response: login response shape. When an email is supplied, Home applies verification-delivery limits and attempts to queue a message asynchronously; an already-owned address or a limited request is accepted without sending. Registration success does not mean the email is verified or ready for recovery.

All registration attempts are limited per source IP and globally, including username-only registration. Verification delivery has its own target-email limits. A limited response is `429 registration_rate_limited` with `Retry-After`.

Common errors:

```json
{ "error": "user_exists", "message": "user already exists" }
{ "error": "email_feature_unavailable", "message": "email feature is unavailable" }
{ "error": "invalid_email", "message": "email is invalid" }
{ "error": "invalid_body", "message": "password is required" }
{ "error": "invalid_password", "message": "password exceeds the 72-byte bcrypt limit" }
{ "error": "request_too_large", "message": "request body exceeds 1048576 bytes" }
{ "error": "registration_rate_limited", "message": "registration rate limit exceeded" }
```

### POST `/login`

Logs in with username and password when the user has no passkey and no TOTP.

Example request:

```json
{
  "username": "alice",
  "password": "secret"
}
```

Response: login response shape.

Common errors:

```json
{ "error": "invalid_credentials", "message": "invalid credentials" }
{ "error": "passkey_required", "message": "passkey is required" }
{ "error": "totp_required", "message": "totp code is required" }
```

### POST `/login/totp`

Logs in with username, password, and TOTP code. This route is accepted when TOTP is enabled, even if the user also has passkeys. For passkey-only users, this route returns `401 passkey_required`.

Example request:

```json
{
  "username": "alice",
  "password": "secret",
  "totp_code": "123456"
}
```

Fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `username` | string | yes | Username. Aliases: `user_name`, `user-name`. |
| `password` | string | yes | User password. |
| `totp_code` | string | yes | TOTP code. Aliases: `totp-code`, `totp`, `code`. |

Response: login response shape.

Common errors:

```json
{ "error": "passkey_required", "message": "passkey is required" }
{ "error": "totp_not_enabled", "message": "totp is not enabled" }
{ "error": "invalid_totp", "message": "invalid totp code" }
```

### POST `/login/passkey`

Logs in with a passkey entry stored in `user.passkey`.

Example request:

```json
{
  "username": "alice",
  "passkey_id": "pk_xxx",
  "passkey_secret": "one-time-returned-secret"
}
```

The route can also compare an opaque JSON `credential` field if the passkey was created with a `credential` payload.

Fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `username` | string | yes | Username. Aliases: `user_name`, `user-name`. |
| `passkey_id` | string | yes | Passkey ID. Alias: `passkey-id`; `id` is also accepted. |
| `passkey_secret` | string | conditionally | Secret returned when the passkey was created. Alias: `secret`. |
| `credential` | object | conditionally | Opaque credential JSON used for exact comparison when no secret hash is stored. |

Response: login response shape.

Common errors:

```json
{ "error": "invalid_passkey", "message": "invalid passkey" }
{ "error": "invalid_body", "message": "username and passkey_id are required" }
```

### GET `/me`

Returns the authenticated user's profile from the bearer token.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Example response:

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

Common errors:

```json
{ "error": "bearer_token_required", "message": "bearer token is required" }
{ "error": "invalid_token", "message": "invalid token" }
```

### POST/PATCH `/password`

Changes the authenticated user's password.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Example request:

```json
{
  "new_password": "new-secret"
}
```

Fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `new_password` | string | yes | New plaintext password. Alias: `new-password`. |

Response: login response shape with a new `token` and `expires_at`. The password update increments the user session version, so the bearer token used for this request and all other older bearer tokens become invalid. The client must replace its current session atomically with the returned session.

TOTP and passkey data are not changed.

## Email Verification and Password Recovery

Email addresses are optional. Home stores a normalized lowercase address, but User API responses expose only `email_status`:

Only a verified email is a unique ownership claim. Multiple active accounts may temporarily hold the same unverified address, so an unauthenticated registration cannot permanently squat somebody else's email and registration/update responses do not reveal whether another account already owns it. Home returns the normal accepted result but suppresses verification mail when another active account already owns the address. The first account that verifies an unclaimed address owns it atomically; later conflicting verification links receive the same generic invalid-or-expired response.

| Field | Type | Description |
| --- | --- | --- |
| `configured` | boolean | An email is currently stored. |
| `verified` | boolean | Ownership of the current email version has been verified. |
| `masked` | string | Privacy-safe display value such as `a***@example.com`; empty when no email is configured. |
| `recovery_ready` | boolean | The email is verified and the current mail configuration is usable. |

Changing the email immediately clears verification, increments the email version, invalidates outstanding verify/reset tokens, and supersedes pending mail jobs. Submitting the exact same normalized address is idempotent and preserves verification.

### PUT `/email`

Adds or replaces the authenticated user's email. Requires a bearer token and an enabled email capability.

```json
{ "email": "new@example.com" }
```

Success returns `200` with `{ "status": "ok", "user": ... }`. The returned user contains the new unverified `email_status`. This route stores the address but does not itself queue a message; call `/email/verification` next.

Common errors:

```json
{ "error": "invalid_email", "message": "email is invalid" }
{ "error": "email_feature_unavailable", "message": "email feature is unavailable" }
{ "error": "email_update_rate_limited", "message": "email update rate limit exceeded" }
```

### DELETE `/email`

Removes the authenticated user's stored email. This route remains available when the email capability is disabled so a user can always remove optional personal data. Removing an email increments the email version, invalidates outstanding verify/reset tokens, supersedes pending mail jobs, and releases the address for another active user.

Success returns `200 { "status": "ok", "user": ... }`. Repeating the request when no email is configured is idempotent.

### POST `/email/verification`

Queues a verification message for the authenticated user's current unverified email. No request body is required.

Success:

```http
HTTP/1.1 202 Accepted
```

```json
{ "status": "accepted" }
```

An already verified address returns an idempotent `200 { "status": "ok" }`. Registration's initial verification message and manual resends share the same limiter. Requests have a true 60-second cooldown and are additionally limited per user, target email, source IP, and globally. A limited manual resend returns `429 verification_rate_limited` with an exact `Retry-After` value.

```json
{ "error": "email_not_configured", "message": "email is not configured" }
{ "error": "verification_rate_limited", "message": "verification request rate limit exceeded" }
```

### POST `/email/verify`

Consumes a short-lived, single-use email-verification token. The emailed UI link should first show an explicit confirmation screen and only call this POST after the user confirms, so link scanners do not consume the token.

```json
{ "token": "base64url-token" }
```

Success: `200 { "status": "ok" }`.

Expired, used, unknown, superseded, wrong-email-version, or already-owned-address tokens all use the same response:

```json
{ "error": "invalid_or_expired_token", "message": "verification link is invalid or expired" }
```

### POST `/password/forgot`

Accepts an email address and, when an eligible verified account matches, queues a reset message. Once email capability is enabled, every parseable request receives the same status and body whether the address is missing, invalid, unknown, unverified, rate-limited, or temporarily unable to enqueue mail.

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

Home applies a five-minute target-email cooldown plus per-IP, per-email-hourly, and global limits before enqueueing recovery mail. It also pads accepted responses to a minimum processing duration to reduce timing differences between eligible and ineligible accounts. Clients must still show the same confirmation UI for every accepted response. When the global email capability is disabled, this route returns `404 email_feature_unavailable`.

### POST `/password/reset`

Consumes a short-lived, single-use reset token and sets a new password.

```json
{
  "token": "base64url-token",
  "new_password": "new-secret"
}
```

`new-password` is accepted as an alias. Success returns `200 { "status": "ok" }`, increments the session version, and invalidates all older User API bearer tokens, outstanding reset tokens, and queued reset-mail jobs. Any authenticated or Management API password update performs the same reset-token and queued-job revocation. Password reset does not return a login session. TOTP and passkeys remain unchanged and continue to apply on the next login.

Invalid, expired, used, superseded, or wrong-email-version tokens all return:

```json
{ "error": "invalid_or_expired_token", "message": "password reset link is invalid or expired" }
```

## TOTP

### GET `/totp`

Returns TOTP setup data for the authenticated user. If TOTP is already enabled and `regenerate` is not true, the existing secret is returned.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Query parameters:

| Query | Type | Description |
| --- | --- | --- |
| `issuer` | string | Optional issuer for the otpauth URL. |
| `regenerate` | boolean | Generate a new setup secret instead of returning the current secret. |

Example response:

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

POST alias of `GET /totp`. Accepts the same bearer token and optional JSON fields.

Example request:

```json
{
  "issuer": "CLIProxyAPIHome",
  "regenerate": true
}
```

Response: same shape as `GET /totp`.

### POST `/totp`

Verifies and stores a TOTP secret for the authenticated user.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Example request:

```json
{
  "secret": "BASE32SECRET",
  "code": "123456"
}
```

Fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `secret` | string | yes | Base32 TOTP secret from `/totp`. |
| `code` | string | yes | Current TOTP code. Aliases: `totp_code`, `totp-code`, `totp`. |
| `issuer` | string | no | Issuer stored in TOTP metadata. Defaults to `CLIProxyAPIHome`. |

Response: same shape as `POST/PATCH /password`.

Common errors:

```json
{ "error": "invalid_totp", "message": "invalid totp code" }
{ "error": "invalid_body", "message": "secret and code are required" }
```

### POST `/totp/bind`

Alias of `POST /totp`.

### DELETE `/totp`

Deletes the authenticated user's TOTP configuration.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Request body: none.

Response: same shape as `POST/PATCH /password`; `user.totp_enabled` is `false` after a successful delete.

Common errors:

```json
{ "error": "bearer_token_required", "message": "bearer token is required" }
{ "error": "invalid_token", "message": "invalid token" }
```

## My credentials and OAuth

These paths use the `/user` base and a valid `Authorization: Bearer <user token>`. Use HTTPS, keep the token out of URLs and discard cached responses on logout. Home obtains the owner from the authenticated session. A missing, public or foreign credential or a foreign OAuth state returns `404`. Request fields cannot select a user, proxy, token, raw credential or key binding.

### Connect or renew an account

Send `POST /oauth/start` with a body such as `{"provider":"claude"}`. Omitting `provider` selects `codex`. Choose a provider from `oauth_providers` in `GET /capabilities`, then use the returned `flow` to decide what to display. Keep `state` only for the current login.

| `flow` | Built-in providers | User action |
| --- | --- | --- |
| `browser` | `codex`, `claude`, `antigravity`, `xai`, `devin`, `google-ultra` | Open `url`, authorize and submit the redirect URL. |
| `device` | `kimi`, `kimi-ai`, `meta`, `copilot` | Open `url`, enter `user_code` if prompted and check the session status. |

**Browser login** returns an authorization URL. This Codex example abbreviates the URL and state.

```json
{"status":"pending","provider":"codex","flow":"browser","state":"example-state","url":"https://auth.openai.com/oauth/authorize?state=example-state&…","expires_at":"2026-12-28T10:20:00Z"}
```

Copy the complete redirect URL even if the local page cannot load. Send it in the JSON body of `POST /oauth/callback`. The scheme, host, port and path must match the login's `redirect_uri`. The URL must contain exactly one matching `state`. Codex accepts both `http://localhost:1455/auth/callback` and `http://127.0.0.1:1455/auth/callback`. Alternatively send `state` and exactly one of `code` or `error`. Keep authorization codes out of Home request URLs, logs and persistent browser storage.

```json
{"state":"example-state","redirect_url":"http://localhost:1455/auth/callback?code=example-code&state=example-state"}
```

A successful callback returns the credential ID. A repeated callback reads the current result.

```json
{"status":"complete","provider":"codex","credential_id":"b35c8a12-8f6c-484b-90b8-4ecfa08500be"}
```

**Device login** runs on the Home node that started the session. Home polls the provider and keeps the internal `device_code` private. Kimi and Kimi AI may include the code in `url` and omit `user_code`. Open the URL as returned, including its query parameters. Clients should poll the session status and skip `/oauth/callback`. Start a new login if that node restarts before authorization completes.

```json
{"status":"pending","provider":"copilot","flow":"device","state":"example-state","url":"https://github.com/login/device","user_code":"ABCD-EFGH","expires_at":"2026-12-28T10:15:00Z"}
```

**Status and cancellation** work for both flows. `GET /oauth/status?state=example-state` returns `status`, `provider`, `credential_id` and `expires_at`. Possible states are `starting`, `pending`, `exchanging`, `complete`, `error` and `cancelled`. A pending login lasts up to 20 minutes or the provider's shorter lifetime. Completed results remain queryable for one minute. Check the credential list if polling returns `404`. `DELETE /oauth/session?state=example-state` cancels an active login and returns `{"status":"ok"}`.

On success, reveal the dedicated key using the credential ID. Send the key to CPA as a Bearer key. Use the User API session token only for the user workspace.

**Renewal** uses `POST /credentials/:id/reauthorize` with `{}`. Home selects the original provider and requires a matching identity. Renewal preserves the credential ID, owner, enabled state, key and exit. It clears obsolete authentication errors while preserving independent quota and execution cooldowns. Meta identifies the account by the email returned by the provider. Neither Kimi flow supplies a stable account ID. Home can detect reuse of the same grant but cannot match independent grants to an account. Normal token refresh preserves the binding. To sign in to Kimi again, add a new credential and use its new dedicated key. A different grant cannot overwrite the original credential.

Each new account login reserves one SOCKS5 slot. Accounts belonging to the same user can use different exits. Success commits the credential, its binding and its automatically generated dedicated key together. Failure, cancellation or expiry releases that reservation. Renewal reuses the original slot even on a full proxy. Disabling a credential keeps its slot. Deleting it frees the slot. Only an administrator can move or release a binding. The sign-in page uses the browser’s own network.

### Manage a private credential

`GET /credentials` returns `{"items":[…]}`. `GET /credentials/:id` returns a single item. This example shows a normalized quota window. Unknown times and quantities can be `null`. `account_id` is an empty string when no displayable identifier is available. Quota collection depends on provider support.

```json
{
  "id":"b35c8a12-8f6c-484b-90b8-4ecfa08500be","name":"owner@example.org",
  "provider":"codex","account_id":"account-1","status":"active","disabled":false,
  "service_available":true,"created_at":"2026-12-28T10:07:00Z","last_refreshed_at":null,
  "api_key_id":24,"key_type":"dedicated","masked_key":"••••abcd",
  "quota":{"status":"ok","freshness":"fresh","observed_at":"2026-12-28T10:09:00Z",
    "reset_at":"2026-12-28T15:00:00Z",
    "windows":[{"id":"primary","remaining_ratio":0.75,"window_seconds":18000,"reset_at":"2026-12-28T15:00:00Z"}]}
}
```

| Operation | Result |
| --- | --- |
| `PATCH /credentials/:id` with `{"disabled":true}` or `{"disabled":false}` | Changes the enabled state. Returns `200` and `{"status":"ok"}`. |
| `GET /credentials/:id` | Includes the stored `quota` object with the remaining amount or ratio and reset time for each window. |
| `POST /credentials/:id/quota` | Queues a fresh observation. `202 {"accepted":1}` means queued. Zero means no additional job was queued. Read `GET /credentials/:id` again after collection. |
| `GET /credentials/:id/key` | Returns `{"id":24,"key_type":"dedicated","api_key":"sk_private_example"}`. Do not persist the revealed key in a UI cache. |
| `POST /credentials/:id/key/rotate` | Returns the same shape and key ID with a new secret. The previous secret immediately loses dispatch access. Update clients before their next call. |
| `DELETE /credentials/:id` | Revokes its key and deletes the credential and quota snapshot. Returns `200 {"status":"ok"}`. |

Dedicated keys are separate from the editable `/api-keys` list. A dedicated key can dispatch only its linked credential. Channel and model groups can narrow this permission. An empty intersection denies access. Disabling the credential, a cooldown, exhausted quota or an unavailable exit does not grant access to other accounts. Existing ordinary keys retain public access only. Model listings apply the same scope. `/billing/overview` and `/billing/charges` remain scoped to the authenticated owner.

Each user may have up to 4 unexpired OAuth sessions in progress, including renewals. Excess requests return `429 oauth_session_limit`. Each Home process accepts up to 64 simultaneous device logins. When full, it returns `503 device_login_capacity_exhausted`; browser logins are unaffected.

`400 unsupported_provider` indicates an unknown or unconfigured provider. `502 oauth_start_failed` means Home could not start the login. `409 account_conflict` means the account is already linked or the renewal identity differs. `400 invalid_callback` means the state or redirect is invalid. A denial returns `400 oauth_denied`. An unsuccessful exchange can return `502 oauth_exchange_failed`. Start another login after a terminal error. `503 account_capacity_exhausted` requires more capacity for a new credential. `503 account_service_unavailable` requires restoration of the existing service. User responses contain no proxy configuration, OAuth tokens, PKCE verifier or credential file.

For deployment, migration and CPA egress limitations, see the [management guide](../management/api.md#private-credentials-and-fixed-proxies).

### Private pool key

Each user can opt into one private pool key to use several of their own OAuth accounts. The following operations require the User API session token and no request body. Home derives the owner from the session. Send `Authorization: Bearer <API key>` to CPA for model requests. Keep the key secret. Any client holding it can use the eligible accounts in the pool.

| `key_type` | Generated prefix | Dispatch scope |
| --- | --- | --- |
| `public` | `sk_public_` | Ordinary keys use the public pool only. |
| `dedicated` | `sk_private_` | OAuth creates a dedicated key for a single credential. |
| `private_pool` | `sk_pool_` | Only private credentials owned by the signed-in user. |

| Operation | Result |
| --- | --- |
| `POST /private-pool/key` | Creates the key and returns `200 {"id":25,"key_type":"private_pool","api_key":"sk_pool_example"}`. An existing key returns `409 api_key_exists`. |
| `GET /private-pool/key` | Reveals the current key in the same format. |
| `POST /private-pool/key/rotate` | Replaces the secret while retaining the ID and group settings. The old secret immediately loses access. |
| `DELETE /private-pool/key` | Revokes the pool key and returns `200 {"status":"ok"}`. Credentials, dedicated keys and usage history remain intact. |

Reading, rotating or deleting a missing key returns `404 not_found`. Users may create the key before connecting accounts. New credentials join automatically. Disabled and deleted credentials leave the eligible set. Deleting the last credential retains the pool key. Home applies the requested model, the pool key's own channel and model groups, and the existing billing, concurrency, session affinity and retry rules. If an account is cooling down or out of quota, Home can select another eligible member. An empty pool fails the request without falling back to public credentials or another user. If one exit becomes unavailable, the pool key can still use eligible credentials on other exits.

Generated prefixes help identify new keys. Existing keys and custom values keep working. Use the returned `key_type` for classification. Creating or changing a custom value with another type's reserved prefix returns `400 invalid_api_key_prefix`.

## Model Catalog

Model catalog routes are under the `/user` base path, so the full paths are `/user/models` and `/user/models/accessible`. `/user/models` is unauthenticated; `/user/models/accessible` requires the bearer token returned by `/user/register` or `/user/login`. Neither route accepts or requires a Management Key.

The two routes answer different questions. `/user/models` answers "what can this cluster serve", which a visitor may ask before holding an account. `/user/models/accessible` answers "what can I call, at what price, and how has it been behaving", which is specific to the caller's API keys and commercial terms.

Neither response includes Management API data, credential identities, node identities, routing details, price rule identifiers, price rule sources, price rule notes, or any other user's data.

When several credentials publish the same model ID, the catalog uses the most recently registered definition for fields such as `display_name` and `context_length`. If credential or channel restrictions apply, Home selects that definition from the clients visible to the caller. Each request still uses the limits of its selected credential.

In v8, model metadata can also come from configured upstream group/key models: `display-name`, positive `max-context-length`, and explicit `thinking` are carried into the runtime catalog. OpenAI-compatible models can additionally specify `image`, `input-modalities`, and `output-modalities`; OAuth aliases can override `display-name`. These settings affect the existing User API response fields rather than adding a new `/v8/user` route. Credential options such as `weight` and `is-compat` are not exposed as user model fields.

### Three-state reporting

Model metadata is reported as an explicit state rather than an empty value, because a model nobody described must not be presented as a model that lacks the capability:

| State | Meaning |
| --- | --- |
| `known` / `supported` | The upstream provider or cluster configuration stated this. |
| `unsupported` | The model published its parameter list and this capability was not in it. |
| `unknown` | Nothing has described this model. Render it as "not published", not as absence of the capability. |

The same rule governs price and availability:

- A model with no enabled price rule is `unpublished`. It is not free, and it is not priced at zero.
- A model with fewer observations than the window's minimum is `insufficient_data`. It is not 100% available.

### GET `/models`

Returns the public catalog of models served by public credentials and local executors.

No headers are required.

Example response:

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

Model fields:

| Field | Type | Description |
| --- | --- | --- |
| `id` | string | The literal model identifier to send in an API request. Never translated or reformatted. |
| `display_name` | string | Optional human-readable name from the runtime catalog, including configured `display-name` overrides. Omitted when the catalog has no name. |
| `description` | string | Optional short description supplied by the upstream. |
| `version` | string | Optional upstream version string. |
| `owned_by` | string | Optional upstream owner. |
| `type` | string | Optional model type, for example `chat`. |
| `providers[]` | array | Provider identifiers that can serve this model. These are the same identifiers used on usage records and price rules. |
| `context_length` | number | Maximum input tokens. Includes positive configured `max-context-length`; otherwise normalizes catalog `context_length` and `inputTokenLimit`. Omitted when unknown. |
| `max_output_tokens` | number | Maximum output tokens. Omitted when unknown; normalizes `max_completion_tokens` and `outputTokenLimit`. |
| `modalities` | object | See below. |
| `capabilities` | object | See below. |

`modalities`:

| Field | Type | Description |
| --- | --- | --- |
| `status` | string | `known` or `unknown`. |
| `input[]` | array | Accepted modalities, for example `text`, `image`, `audio`. Present only when `status` is `known`. |
| `output[]` | array | Produced modalities. Present only when `status` is `known`. |

The published vocabulary is `text`, `image`, `audio` and `video`. Document formats are not modalities and are not reported here: several providers list PDF as an accepted input type and the rest do not describe their inputs that way, so publishing it would compare providers on a distinction only some of them make.

Modalities come from the runtime model registry. Built-in entries use the curated model catalog (`models.json`) and provider manifests such as `codex_client_models.json`; v8 OpenAI-compatible model definitions can publish explicit `input-modalities` and `output-modalities`. A model with no published modality metadata reports `status: "unknown"`. Values are lower-cased and de-duplicated before they are returned; clients must not infer "text only" from missing metadata.

Leaving a model undescribed is a normal outcome, not a gap to be filled in later with a guess. A handful of models whose vendor documents context length and speed but never input types are expected to report `unknown` indefinitely; that is the catalog working as intended, not a backlog item.

`capabilities`:

| Field | Type | Description |
| --- | --- | --- |
| `reasoning.status` | string | `supported`, `unsupported`, or `unknown`. |
| `reasoning.levels[]` | array | Optional reasoning effort levels the model accepts. |
| `reasoning.modes[]` | array | Optional client work modes declared by the model, such as `ultra` and `persistent`. These are not `reasoning.effort` values. |
| `reasoning.budget` | object | Optional thinking budget with `min`, `max`, `can_disable`, `dynamic`. Individual keys are omitted when the model did not state them. |
| `tool_calling.status` | string | `supported`, `unsupported`, or `unknown`. |
| `structured_output.status` | string | `supported`, `unsupported`, or `unknown`. Whether the model can be constrained to a caller-supplied schema. Resolved server-side from the parameter list; clients must not re-derive it. |
| `parameters[]` | array | Optional request parameters the model accepts. |
| `generation_methods[]` | array | Optional upstream generation methods. |

Configured thinking levels are trimmed, lowercased, and deduplicated before reaching the registry. `none` enables zero-budget support and `auto` enables dynamic-budget support. The response keeps the existing `capabilities.reasoning` shape; config keys such as `zero-allowed` / `dynamic-allowed` are not response field names.

This route never includes `pricing` or `availability`. Their absence is the contract, not a missing value: an anonymous visitor is not entitled to the operator's commercial terms.

### GET `/models/accessible`

Returns the subset of the catalog the authenticated user's own API keys are allowed to call, with price and observed availability attached.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Example response:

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

`access`:

| Field | Type | Description |
| --- | --- | --- |
| `restricted` | boolean | `true` if the user has no keys or every key has credential, channel, or model restrictions. An unrestricted ordinary key still covers public credentials only. |
| `api_key_count` | number | How many API keys the user holds. |
| `reason` | string | `unrestricted`, `model_groups`, `credentials` (including dedicated keys, private pools and channel restrictions), or `no_api_keys`. |

The list combines the models allowed by each owned key after applying its credential and group restrictions. An ordinary key with no group restrictions still excludes private credentials. A user without a key sees no accessible models. The public catalog and shared availability samples exclude private accounts.

`pricing` is a ladder, not a scalar, because a charge resolves by service tier and then by input size:

| Field | Type | Description |
| --- | --- | --- |
| `status` | string | `published` or `unpublished`. |
| `providers[]` | array | One entry per provider that can both serve the model and has an enabled price rule for it. Rules naming a provider that cannot serve the model are excluded, because they are not offers. |
| `providers[].provider` | string | Provider identifier. |
| `providers[].tiers[]` | array | One entry per service tier. |
| `providers[].tiers[].service_tier` | string | Tier name, or `*` for the wildcard tier. |
| `providers[].tiers[].is_default` | boolean | Present and `true` on the `*` tier, which prices requests that name no tier or a tier nobody priced. |
| `providers[].tiers[].rungs[]` | array | Ascending by `min_input_tokens`. A request is priced by the last rung whose threshold it clears. |
| `rungs[].min_input_tokens` | number | Input token count at which this rung takes effect. |
| `rungs[].input_price_per_million` | number | Price per million input tokens. |
| `rungs[].output_price_per_million` | number | Price per million output tokens. |
| `rungs[].cache_read_price_per_million` | number | Price per million cache-read tokens. |
| `rungs[].cache_write_price_per_million` | number | Price per million cache-write tokens. |
| `rungs[].request_price` | number | Flat per-request price. |

A zero price component is emitted rather than omitted: a provider that does not bill for cache reads has stated that, and dropping the field would make it indistinguishable from a component nobody priced. A whole model with no enabled rule reports `"status": "unpublished"` and no `providers`.

Discount metadata is not returned in this version. Clients must not derive, infer, or display a discount from these fields.

`availability` summarizes observed behaviour over a rolling window:

| Field | Type | Description |
| --- | --- | --- |
| `status` | string | `observed` or `insufficient_data`. |
| `window.from` / `window.to` | string | RFC3339 bounds of the observation window, half-open `[from,to)`. |
| `window.hours` | number | Window length in hours. Currently `168`. |
| `window.min_samples` | number | Observations required before a rate is published. Currently `10`. |
| `sample_count` | number | Observations found in the window. Always present, including when it is `0`. |
| `success_count` / `failed_count` | number | Present only when `status` is `observed`. |
| `availability_rate` | number | Successes over samples, rounded to four decimals. **Present only when `status` is `observed`.** |
| `avg_latency_ms` | number | Mean end-to-end latency of measured successful requests. Absent when nothing was measurable. |
| `avg_ttft_ms` | number | Mean time to first token. Only streamed responses report it, so it can be absent while `avg_latency_ms` is present. |
| `output_tokens_per_second` | number | Sum of output tokens divided by sum of full request latencies (seconds), for successful requests with positive output and latency. Complete v2 accounting includes reasoning tokens in output; other rows use the original reported output count. |
| `first_observed_at` / `last_observed_at` | string | RFC3339 bounds of the observations actually found, which can be much narrower than the window. `last_observed_at` may also appear on an `insufficient_data` model. |

When `status` is `insufficient_data`, no rate, latency, or throughput is published. Clients must render this as "not enough data", never as full availability. The summary is cluster-wide model health and is cached briefly in-process; it contains no per-user request data.

For a published ACP route, pricing uses the plugin ID as the provider. At the same rule specificity, the full registered model ID takes precedence over its public `acp/` ID. Each service tier's ladder includes fallback prices for input lengths where a higher-priority rule does not apply. Availability counts local ACP executions under the public ID, including requests with reasoning suffixes.

## Billing

User billing routes are under the `/user` base path, so the full paths are `/user/billing/overview` and `/user/billing/charges`. Both routes require the existing bearer token returned by `/user/register` or `/user/login`, and responses are scoped to the authenticated bearer user only.

User billing responses do not include admin notes, global totals, model price management data, proxy-pool data, raw API keys, masked API keys, price snapshots, matched price rules, endpoint, `balance_before`, or other users' data.

User billing `from` and `to` query parameters accept `YYYY-MM-DD`, RFC3339, or Unix seconds and use the half-open interval `[from,to)`. Unix-second values must be between `2000-01-01T00:00:00Z` and `9999-12-31T23:59:59Z`; millisecond timestamps are rejected. A date-only `to` becomes the next UTC midnight so the whole ending UTC day is included. Explicit timestamp `to` values are exact exclusive boundaries and are not expanded. Clients that need a full natural day outside UTC should send RFC3339 boundaries from local midnight to the next local midnight, for example `2026-06-10T00:00:00+08:00` through `2026-06-11T00:00:00+08:00`.

### GET `/billing/overview`

Returns the authenticated user's billing overview.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Query parameters:

| Parameter | Type | Description |
| --- | --- | --- |
| `from` | string | Optional start time: `YYYY-MM-DD`, RFC3339, or Unix seconds. |
| `to` | string | Optional exclusive end time. Date-only values include the full UTC day by using the next UTC midnight; explicit timestamps are preserved exactly. |

Example response:

```json
{
  "overview": {
    "current_balance": 18.75,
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

Overview fields:

| Field | Type | Description |
| --- | --- | --- |
| `current_balance` | number | Current authenticated user balance. |
| `today_spend` | number | Spend value returned by the current billing overview query. |
| `month_spend` | number | Spend value returned by the current billing overview query. |
| `top_models[]` | array | Model spend entries with `id`, `label`, `amount`, and `request_count`. |

### GET `/billing/charges`

Charge queries normalize `input_tokens` and `output_tokens` at read time. When the associated usage has v2 token accounting with `complete` quality, input includes uncached input, cache reads, and cache writes; output includes non-reasoning and reasoning tokens. Pending backfills, non-complete accounting, and missing usage retain the original charge snapshot counters. This presentation conversion does not rewrite stored records or change amounts, price snapshots, balances, or price-band selection.

Lists the authenticated user's billing charges.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Query parameters:

| Parameter | Type | Description |
| --- | --- | --- |
| `from` | string | Optional start time: `YYYY-MM-DD`, RFC3339, or Unix seconds. |
| `to` | string | Optional exclusive end time. Date-only values include the full UTC day by using the next UTC midnight; explicit timestamps are preserved exactly. |
| `limit` | integer | Optional page size. Default `50`, max `200`. Invalid non-positive or non-integer values return `400`. |
| `offset` | integer | Optional page offset. Default `0`. Negative or non-integer values return `400`. |

Response shape:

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
      "balance_after": 18.75,
      "request_id": "req_xxx"
    }
  ],
  "total": 1,
  "limit": 50,
  "offset": 0
}
```

Charge item fields:

| Field | Type | Description |
| --- | --- | --- |
| `id` | string | Charge record ID. |
| `created_at` | string | Charge creation time. |
| `provider` | string | Provider name. |
| `model` | string | Model name. |
| `input_tokens` | integer | Input tokens. |
| `output_tokens` | integer | Output tokens. |
| `amount` | number | Charged amount. |
| `balance_after` | number | Authenticated user's balance after the charge. |
| `request_id` | string | Request ID associated with the charge. |

Common errors:

```json
{ "error": "bearer_token_required", "message": "bearer token is required" }
{ "error": "invalid_token", "message": "invalid token" }
{ "error": "invalid_from", "message": "from must be YYYY-MM-DD, RFC3339, or unix seconds" }
{ "error": "invalid_to", "message": "to must be YYYY-MM-DD, RFC3339, or unix seconds" }
{ "error": "invalid_time_range", "message": "from must not be after to" }
{ "error": "invalid_limit", "message": "limit must be a positive integer" }
{ "error": "invalid_offset", "message": "offset must be a non-negative integer" }
```

## API Keys

API key routes operate only on API keys bound to the authenticated `user.id`.

### GET `/api-keys`

Lists ordinary API keys owned by the authenticated user. Manage dedicated keys under `/credentials` and the private pool key under `/private-pool/key`.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Example response:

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

Creates an ordinary key for the authenticated user. Omitting `api_key` generates a key with the `sk_public_` prefix.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Example request:

```json
{
  "api_key": "client-key",
  "channels": [1],
  "model_groups": [2]
}
```

Fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `api_key` | string | no | Client API key. Aliases: `api-key`, `key`, `value`. |
| `channels` | array of integer | no | Channel group IDs. Empty or omitted means non-restrictive. |
| `model_groups` | array of integer | no | Model group IDs. Alias: `model-groups`; empty or omitted means non-restrictive. |

Example response:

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

### POST `/api-key`

Alias of `POST /api-keys`.

### PATCH `/api-keys`

Updates an API key owned by the authenticated user. The target can be selected by `id` or by API key value.

Example request:

```json
{
  "id": 1,
  "api_key": "new-client-key",
  "channels": [],
  "model_groups": []
}
```

Fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | conditionally | API key record ID. |
| `api_key` | string | conditionally | New API key when `id` is provided; target API key when no `id` is provided. Aliases: `api-key`, `key`, `value`. |
| `old` | string | conditionally | Target API key value. |
| `new` | string | no | New API key value. |
| `new_api_key` | string | no | New API key value. Alias: `new-api-key`. |
| `channels` | array of integer | no | Replacement channel group IDs. |
| `model_groups` | array of integer | no | Replacement model group IDs. Alias: `model-groups`. |

Response: same shape as `POST /api-keys`.

Common errors:

```json
{ "error": "not_found", "message": "record not found" }
{ "error": "invalid_body", "message": "api key id or value is required" }
{ "error": "api_key_exists", "message": "api key already exists" }
```

### PATCH `/api-key`

Alias of `PATCH /api-keys`.

### PATCH `/api-keys/:id`

Updates an API key owned by the authenticated user by numeric record ID.

Path parameters:

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | yes | `api_key.id`; must be greater than `0`. |

Response: same shape as `POST /api-keys`.

### PATCH `/api-key/:id`

Alias of `PATCH /api-keys/:id`.

### DELETE `/api-keys`

Deletes an API key owned by the authenticated user. The target can be selected by `id` or by API key value.

Query parameters:

| Query | Type | Description |
| --- | --- | --- |
| `id` | integer | API key record ID. |
| `api_key` | string | API key value. |
| `api-key` | string | Alias of `api_key`. |
| `key` | string | Alias of `api_key`. |
| `value` | string | Alias of `api_key`. |

Example response:

```json
{ "status": "ok" }
```

### DELETE `/api-key`

Alias of `DELETE /api-keys`.

### DELETE `/api-keys/:id`

Deletes an API key owned by the authenticated user by numeric record ID.

Path parameters:

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | yes | `api_key.id`; must be greater than `0`. |

Response:

```json
{ "status": "ok" }
```

### DELETE `/api-key/:id`

Alias of `DELETE /api-keys/:id`.

## Passkeys

Passkey routes operate on entries stored in `user.passkey`.

### POST `/passkeys`

Creates a passkey entry for the authenticated user. If no `id` is provided, Home generates one. If no `secret` or `credential` is provided, Home generates a one-time secret and returns it only in this response.

Headers:

```http
Authorization: Bearer user.jwt.token
```

Example request:

```json
{
  "name": "Laptop"
}
```

Fields:

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | string | no | Passkey ID. Aliases: `passkey_id`, `passkey-id`. |
| `name` | string | no | Display name. |
| `secret` | string | no | Secret to hash and store for passkey login. Alias: `passkey_secret`. |
| `credential` | object | no | Opaque credential JSON to store and compare during passkey login. |

Example response:

```json
{
  "passkey": {
    "id": "pk_xxx",
    "name": "Laptop",
    "created_at": "2026-06-02T10:00:00Z"
  },
  "secret": "one-time-returned-secret"
}
```

Common errors:

```json
{ "error": "passkey_exists", "message": "passkey already exists" }
```

### POST `/passkey`

Alias of `POST /passkeys`.

### DELETE `/passkeys`

Deletes a passkey entry for the authenticated user.

Query parameters:

| Query | Type | Description |
| --- | --- | --- |
| `id` | string | Passkey ID. |

Example response:

```json
{ "status": "ok" }
```

Common errors:

```json
{ "error": "not_found", "message": "passkey not found" }
{ "error": "invalid_body", "message": "passkey id is required" }
```

### DELETE `/passkey`

Alias of `DELETE /passkeys`.

### DELETE `/passkeys/:id`

Deletes a passkey entry for the authenticated user by ID.

Path parameters:

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | string | yes | Passkey ID. |

Response:

```json
{ "status": "ok" }
```

### DELETE `/passkey/:id`

Alias of `DELETE /passkeys/:id`.
