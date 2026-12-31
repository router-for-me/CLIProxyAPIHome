# CLIProxyAPIHome User API

[简体中文](api_CN.md) · [Management API](../management/api.md)

Use these endpoints to sign in, manage your credentials and API keys, and view available models and charges. The Management API uses `/v8/management`. The User API keeps its `/user` prefix.

**Base URL** `https://<host>:<port>/user`. All relative paths use this base. The examples assume HTTPS. Use the scheme, host and port of your Home listener or reverse proxy. Home listens on port `8327` by default. See [deployment](#deployment-and-email-configuration) for details.

Start with [GET /capabilities](#get-capabilities), choose a [sign-in method](#registration-and-sign-in), then read the profile with [GET /me](#get-me).

## Quick navigation

| Task | Sections |
| --- | --- |
| Get started | [Authentication](#authentication) · [Response conventions](#response-conventions) · [Endpoint index](#endpoint-index) |
| Sign-in and account security | [Capabilities](#capabilities) · [Registration and sign-in](#registration-and-sign-in) · [Account and email](#account-and-email) · [TOTP authentication](#totp-authentication) · [Passkeys](#passkeys) |
| Connect accounts | [My credentials and OAuth](#my-credentials-and-oauth) · [API keys](#api-keys) |
| Models and spending | [Model catalog](#model-catalog) · [Billing and charges](#billing-and-charges) |
| Deployment | [Deployment and email configuration](#deployment-and-email-configuration) |

## Authentication

Public endpoints in the index accept requests without a session. All others require the user token returned at registration or sign-in. Use an API key for CPA model requests and a management key for the Management API.

```http
Authorization: Bearer <USER_TOKEN>
```

User tokens are RS256 JWTs signed by the cluster root CA. Replacing the root CA, changing or resetting the password, or enabling or disabling the account invalidates existing tokens. This includes password changes by administrators. Save the new token after changing your password. Sign in again after a password reset.

JSON request bodies are limited to 1 MiB. Passwords preserve leading and trailing spaces. New passwords can contain at most 72 UTF-8 bytes.

## Response conventions

Most simple writes and deletions return the following object on success.

```json
{ "status": "ok" }
```

### Session response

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

### Error handling

Use the HTTP status and `error` to handle failures. The `message` field contains a hint and reads `internal server error` for 5xx responses.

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

### Response headers

| Header | Description |
| --- | --- |
| `x-cpa-home-version` | Home build version. |
| `x-cpa-home-commit` | Home build commit. |
| `x-cpa-home-build-date` | Home build date. |

## Endpoint index

Select an operation to see its request and response. Paths are relative to `/user`.

| Method | Path | Operation | Authentication |
| --- | --- | --- | --- |
| `GET` | `/capabilities` | [Check features and OAuth providers](#get-capabilities) | Public |
| `POST` | `/register` | [Register and sign in](#post-register) | Public |
| `POST` | `/login` | [Sign in with a password](#post-login) | Public |
| `POST` | `/login/totp` | [Sign in with a password and TOTP](#post-logintotp) | Public |
| `POST` | `/login/passkey/begin` | [Start passkey sign-in](#post-loginpasskeybegin) | Public |
| `POST` | `/login/passkey/options` | [Start passkey sign-in (alias)](#post-loginpasskeybegin) | Public |
| `POST` | `/login/passkey` | [Complete passkey sign-in](#post-loginpasskey) | Public |
| `GET` | `/me` | [Get your profile](#get-me) | User token |
| `POST` | `/password` | [Change your password](#postpatch-password) | User token |
| `PATCH` | `/password` | [Change your password](#postpatch-password) | User token |
| `PUT` | `/email` | [Set or replace your email address](#put-email) | User token |
| `DELETE` | `/email` | [Remove your email address](#delete-email) | User token |
| `POST` | `/email/verification` | [Send a verification email](#post-emailverification) | User token |
| `POST` | `/email/verify` | [Verify your email address](#post-emailverify) | Public |
| `POST` | `/password/forgot` | [Request a password reset email](#post-passwordforgot) | Public |
| `POST` | `/password/reset` | [Reset your password](#post-passwordreset) | Public |
| `GET` | `/totp` | [Get TOTP setup data](#get-totp) | User token |
| `POST` | `/totp/show` | [Get TOTP setup data (alias)](#post-totpshow) | User token |
| `POST` | `/totp` | [Enable TOTP](#post-totp) | User token |
| `POST` | `/totp/bind` | [Enable TOTP (alias)](#post-totpbind) | User token |
| `DELETE` | `/totp` | [Disable TOTP](#delete-totp) | User token |
| `POST` | `/passkeys/begin` | [Start passkey registration](#post-passkeysbegin) | User token |
| `POST` | `/passkey/begin` | [Start passkey registration (alias)](#post-passkeysbegin) | User token |
| `POST` | `/passkeys/options` | [Start passkey registration (alias)](#post-passkeysbegin) | User token |
| `POST` | `/passkey/options` | [Start passkey registration (alias)](#post-passkeysbegin) | User token |
| `POST` | `/passkeys` | [Register a passkey](#post-passkeys) | User token |
| `POST` | `/passkey` | [Register a passkey (alias)](#post-passkeys) | User token |
| `DELETE` | `/passkeys/:id` | [Delete a passkey by ID](#delete-passkeysid) | User token |
| `DELETE` | `/passkeys` | [Delete a passkey](#delete-passkeysid) | User token |
| `DELETE` | `/passkey/:id` | [Delete a passkey by ID (alias)](#delete-passkeysid) | User token |
| `DELETE` | `/passkey` | [Delete a passkey (alias)](#delete-passkeysid) | User token |
| `POST` | `/oauth/start` | [Authorize a private credential](#post-oauthstart) | User token |
| `POST` | `/oauth/callback` | [Submit an OAuth callback](#post-oauthcallback) | User token |
| `GET` | `/oauth/status` | [Check authorization status](#get-oauthstatus-and-delete-oauthsession) | User token |
| `DELETE` | `/oauth/session` | [Cancel an authorization session](#get-oauthstatus-and-delete-oauthsession) | User token |
| `POST` | `/credentials/:id/reauthorize` | [Reauthorize a credential](#post-credentialsidreauthorize) | User token |
| `GET` | `/credentials` | [List private credentials](#get-credentials-and-credentialsid) | User token |
| `GET` | `/credentials/:id` | [Get a credential and its quota](#get-credentials-and-credentialsid) | User token |
| `PATCH` | `/credentials/:id` | [Enable or disable a credential](#status-deletion-and-quota-collection) | User token |
| `POST` | `/credentials/:id/quota` | [Request quota collection](#status-deletion-and-quota-collection) | User token |
| `DELETE` | `/credentials/:id` | [Delete a credential and revoke its key](#status-deletion-and-quota-collection) | User token |
| `GET` | `/credentials/:id/key` | [Get the dedicated key](#dedicated-keys) | User token |
| `POST` | `/credentials/:id/key/rotate` | [Rotate the dedicated key](#dedicated-keys) | User token |
| `POST` | `/private-pool/key` | [Create a private pool key](#private-pool-key) | User token |
| `GET` | `/private-pool/key` | [Get your private pool key](#private-pool-key) | User token |
| `POST` | `/private-pool/key/rotate` | [Rotate your private pool key](#private-pool-key) | User token |
| `DELETE` | `/private-pool/key` | [Revoke your private pool key](#private-pool-key) | User token |
| `GET` | `/api-keys` | [List ordinary API keys](#get-api-keys) | User token |
| `POST` | `/api-keys` | [Create a ordinary API key](#post-api-keys) | User token |
| `POST` | `/api-key` | [Create a ordinary API key (alias)](#post-api-keys) | User token |
| `PATCH` | `/api-keys` | [Update a ordinary API key](#patch-api-keys) | User token |
| `PATCH` | `/api-key` | [Update a ordinary API key (alias)](#patch-api-keys) | User token |
| `PATCH` | `/api-keys/:id` | [Update a ordinary API key by ID](#patch-api-keysid) | User token |
| `PATCH` | `/api-key/:id` | [Update a ordinary API key by ID (alias)](#patch-api-keysid) | User token |
| `DELETE` | `/api-keys` | [Delete a ordinary API key](#delete-api-keys) | User token |
| `DELETE` | `/api-key` | [Delete a ordinary API key (alias)](#delete-api-keys) | User token |
| `DELETE` | `/api-keys/:id` | [Delete a ordinary API key by ID](#delete-api-keysid) | User token |
| `DELETE` | `/api-key/:id` | [Delete a ordinary API key by ID (alias)](#delete-api-keysid) | User token |
| `GET` | `/models` | [Browse the public model catalog](#get-models) | Public |
| `GET` | `/models/accessible` | [Check accessible models and pricing](#get-modelsaccessible) | User token |
| `GET` | `/billing/overview` | [Get your billing overview](#get-billingoverview) | User token |
| `GET` | `/billing/charges` | [List your charges](#get-billingcharges) | User token |

## Capabilities

### GET `/capabilities`

Reports available email features, model catalog support and OAuth providers for private credentials. The response omits SMTP settings, OAuth client secrets and user data.

**Example response**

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

`model_catalog` is always `true` on a Home build that serves `/user/models`. It is absent on older builds. Clients should read it instead of calling the catalog route and treating a `404` as an outage.

The top-level `oauth_providers` array lists available providers for [private credentials](#my-credentials-and-oauth). `google-ultra` requires `client-id`, `client-secret` and `client-version` under `oauth.providers.google-ultra`. Older versions may omit this array.

## Registration and sign-in

The enabled authentication methods determine the result of a password sign-in. To use a passkey, start at [POST /login/passkey/begin](#post-loginpasskeybegin).

| State | Behavior |
| --- | --- |
| Passkey enabled with TOTP enabled | Plain password login returns `401 passkey_required`. `/login/passkey` and `/login/totp` are both accepted. |
| Passkey enabled without TOTP | Plain password login returns `401 passkey_required`. Use `/login/passkey`. |
| TOTP enabled without passkey | Plain password login returns `401 totp_required`. Use `/login/totp`. |
| No passkey and no TOTP | Plain password login returns a bearer token. |

### POST `/register`

Creates a user account, stores a bcrypt password hash, and returns a bearer token.

**Example request**

```json
{
  "username": "alice",
  "password": "secret",
  "email": "alice@example.com"
}
```

**Fields**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `username` | string | yes | Username. Also accepts `user_name`, `user-name`. |
| `password` | string | yes | Plaintext password used to create the stored password hash. |
| `email` | string | no | Optional email. Accepted only when `email_registration` is true. It is normalized and starts unverified. It does not reserve ownership until verification succeeds. |

**Response**  See the [session response](#session-response). When an email is supplied, Home applies verification-delivery limits and attempts to queue a message asynchronously. An already-owned address or a limited request is accepted without sending. Registration success does not mean the email is verified or ready for recovery.

All registration attempts are limited per source IP and globally, including username-only registration. Verification delivery has its own target-email limits. A limited response is `429 registration_rate_limited` with `Retry-After`.

**Common errors**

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

Logs in with username and password when the user has no passkey and no TOTP.

**Example request**

```json
{
  "username": "alice",
  "password": "secret"
}
```

**Response**  See the [session response](#session-response).

**Common errors**

| `error` | `message` |
| --- | --- |
| `invalid_credentials` | `invalid credentials` |
| `passkey_required` | `passkey is required` |
| `totp_required` | `totp code is required` |

### POST `/login/totp`

Logs in with username, password, and TOTP code. This route is accepted when TOTP is enabled, even if the user also has passkeys. For passkey-only users, this route returns `401 passkey_required`.

**Example request**

```json
{
  "username": "alice",
  "password": "secret",
  "totp_code": "123456"
}
```

**Fields**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `username` | string | yes | Username. Also accepts `user_name`, `user-name`. |
| `password` | string | yes | User password. |
| `totp_code` | string | yes | TOTP code. Also accepts `totp-code`, `totp`, `code`. |

**Response**  See the [session response](#session-response).

**Common errors**

| `error` | `message` |
| --- | --- |
| `passkey_required` | `passkey is required` |
| `totp_not_enabled` | `totp is not enabled` |
| `invalid_totp` | `invalid totp code` |
| `invalid_credentials` | `invalid credentials` |

### POST `/login/passkey/begin`

Send the username to obtain a WebAuthn sign-in challenge. This public endpoint also accepts `POST /login/passkey/options`.

```json
{"username":"alice"}
```

The response supplies a `challenge_id` for this operation and the same options in `publicKey` and `options.publicKey`. Keep `challenge_id` and pass `publicKey` to the browser.

Use a secure WebAuthn context and keep the same origin throughout the operation. User verification is required. The examples use native JSON conversion methods. Older browsers can use a compatible WebAuthn library to convert binary fields.

**Browser example**  `begin` holds the JSON response from the preceding step.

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

Send the preceding `body` as JSON. Use the same `username` as in the first step and include the complete browser assertion in `credential`. Success returns the [session response](#session-response).

| HTTP | `error` | Action |
| --- | --- | --- |
| 400 | `invalid_body` | Check `username`, `challenge_id` and `credential`. |
| 401 | `invalid_credentials` | Check the username and account status. |
| 401 | `invalid_passkey` | The challenge expired or verification failed. Start again. |
| 500 | `passkey_begin_failed` | Home could not start the ceremony. Check the registered passkeys and site origin. |

[Back to endpoint index](#endpoint-index)

## Account and email

### GET `/me`

Returns the authenticated user's profile from the bearer token.

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

**Example response**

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

**Common errors**

| `error` | `message` |
| --- | --- |
| `bearer_token_required` | `bearer token is required` |
| `invalid_token` | `invalid token` |

### POST/PATCH `/password`

Changes the authenticated user's password.

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

**Example request**

```json
{
  "new_password": "new-secret"
}
```

**Fields**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `new_password` | string | yes | New plaintext password. Also accepts `new-password`. |

**Response**  The [session response](#session-response) contains a new `token` and `expires_at`. Changing the password increments the session version and invalidates all previous tokens, including the one used for this request. Replace the stored session with the new one in a single operation.

TOTP and passkey data are not changed.

### Email verification and password recovery

Email addresses are optional. Home stores a normalized lowercase address, but User API responses expose only `email_status`.

When email is disabled, registration with a nonempty email address returns `409 email_feature_unavailable`. The endpoints `PUT /email`, `POST /email/verification`, and `POST /password/forgot` return `404 email_feature_unavailable`. Users can still remove an address or redeem valid verification and reset tokens.

Only a verified email is a unique ownership claim. Multiple active accounts may temporarily hold the same unverified address, so an unauthenticated registration cannot permanently squat somebody else's email and registration/update responses do not reveal whether another account already owns it.

Home returns the normal accepted result but suppresses verification mail when another active account already owns the address. The first account that verifies an unclaimed address owns it atomically. Later conflicting verification links receive the same generic invalid-or-expired response.

| Field | Type | Description |
| --- | --- | --- |
| `configured` | boolean | An email is currently stored. |
| `verified` | boolean | Ownership of the current email version has been verified. |
| `masked` | string | Privacy-safe display value such as `a***@example.com`. Empty when no email is configured. |
| `recovery_ready` | boolean | The email is verified and the current mail configuration is usable. |

Changing the email immediately clears verification, increments the email version, invalidates outstanding verify/reset tokens, and supersedes pending mail jobs. Submitting the exact same normalized address is idempotent and preserves verification.

### PUT `/email`

Adds or replaces the authenticated user's email. Requires a bearer token and an enabled email capability.

```json
{ "email": "new@example.com" }
```

Success returns `200` with `{ "status": "ok", "user": ... }`. The new address appears as unverified in `user.email_status`. After saving the address, call [POST /email/verification](#post-emailverification) to send the verification email.

**Common errors**

| `error` | `message` |
| --- | --- |
| `invalid_email` | `email is invalid` |
| `email_feature_unavailable` | `email feature is unavailable` |
| `email_update_rate_limited` | `email update rate limit exceeded` |

### DELETE `/email`

Removes the authenticated user's stored email. This route remains available when the email capability is disabled so a user can always remove optional personal data. Removing an email increments the email version, invalidates outstanding verify/reset tokens, supersedes pending mail jobs, and releases the address for another active user.

Success returns `200 { "status": "ok", "user": ... }`. Repeating the request when no email is configured is idempotent.

### POST `/email/verification`

Queues a verification message for the authenticated user's current unverified email. No request body is required.

**Success**

```http
HTTP/1.1 202 Accepted
```

```json
{ "status": "accepted" }
```

An already verified address returns an idempotent `200 { "status": "ok" }`. Registration's initial verification message and manual resends share the same limiter. Requests have a true 60-second cooldown and are additionally limited per user, target email, source IP, and globally. A limited manual resend returns `429 verification_rate_limited` with an exact `Retry-After` value.

| `error` | `message` |
| --- | --- |
| `email_not_configured` | `email is not configured` |
| `verification_rate_limited` | `verification request rate limit exceeded` |

### POST `/email/verify`

Consumes a short-lived, single-use email-verification token. The emailed UI link should first show an explicit confirmation screen and only call this POST after the user confirms, so link scanners do not consume the token.

```json
{ "token": "base64url-token" }
```

Returns `200 { "status": "ok" }` on success.

Home returns the same error if the verification token is invalid, expired, already used, superseded, or tied to an older email address, or if another account owns the address.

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

Home returns the following error if the reset token is invalid, expired, already used, superseded, or tied to an older email address.

```json
{ "error": "invalid_or_expired_token", "message": "password reset link is invalid or expired" }
```

[Back to endpoint index](#endpoint-index)

## TOTP authentication

Read the setup parameters, add the account to an authenticator, then submit the secret and code. A newly generated secret replaces the old one only after successful binding.

### GET `/totp`

Returns TOTP setup data for the authenticated user. If TOTP is already enabled and `regenerate` is not true, the existing secret is returned.

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

**Query parameters**

| Query | Type | Description |
| --- | --- | --- |
| `issuer` | string | Optional issuer for the otpauth URL. |
| `regenerate` | boolean | Generate a new setup secret instead of returning the current secret. |

**Example response**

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

**Example request**

```json
{
  "issuer": "CLIProxyAPIHome",
  "regenerate": true
}
```

**Response**  Same shape as `GET /totp`.

### POST `/totp`

Verifies and stores a TOTP secret for the authenticated user.

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

**Example request**

```json
{
  "secret": "BASE32SECRET",
  "code": "123456"
}
```

**Fields**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `secret` | string | yes | Base32 TOTP secret from `/totp`. |
| `code` | string | yes | Current TOTP code. Also accepts `totp_code`, `totp-code`, `totp`. |
| `issuer` | string | no | Issuer stored in TOTP metadata. Defaults to `CLIProxyAPIHome`. |

Success returns `200` with `status: "ok"` and the updated `user`. The `user.totp_enabled` field is `true`. Keep using the current token.

**Common errors**

| `error` | `message` |
| --- | --- |
| `invalid_totp` | `invalid totp code` |
| `invalid_body` | `secret and code are required` |

### POST `/totp/bind`

Alias of `POST /totp`.

### DELETE `/totp`

Deletes the authenticated user's TOTP configuration.

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

No request body.

Success returns `200` with `status: "ok"` and the updated `user`. The `user.totp_enabled` field is `false`. Keep using the current token.

**Common errors**

| `error` | `message` |
| --- | --- |
| `bearer_token_required` | `bearer token is required` |
| `invalid_token` | `invalid token` |

[Back to endpoint index](#endpoint-index)

## Passkeys

Sign in to register or delete passkeys. Find registered IDs in `user.passkeys` from [GET /me](#get-me). To sign in with an existing passkey, [request a login challenge](#post-loginpasskeybegin).

### POST `/passkeys/begin`

Send `{}` with the user token to obtain WebAuthn registration options. Aliases are `POST /passkey/begin`, `POST /passkeys/options` and `POST /passkey/options`.

The response supplies a `challenge_id` for this operation and the same options in `publicKey` and `options.publicKey`. Keep `challenge_id` and pass `publicKey` to the browser.

**Browser example**  `begin` holds the JSON response from the preceding step.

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

Submit the preceding `body` with the same user token. `POST /passkey` is an alias.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `challenge_id` | string | yes | Identifier for this registration challenge. |
| `credential` | object | yes | Complete registration credential from the browser, including `id`, `rawId`, `type` and `response`. |
| `name` | string | no | Display name for the passkey. |

**Example response**

```json
{
  "status": "ok",
  "passkey": {
    "id": "passkey-1", "name": "Laptop",
    "created_at": "2026-06-02T10:05:00Z", "updated_at": "2026-06-02T10:05:00Z"
  }
}
```

Missing challenge or credential data returns `400 invalid_body`. On `401 invalid_passkey`, start registration again. Both sign-in and registration accept `challenge-id`, `session_id`, `session-id` and `state` as aliases for `challenge_id`.

### DELETE `/passkeys/:id`

Delete a passkey using `user.passkeys[].id`. `DELETE /passkeys?id=…` also works. Singular paths `/passkey/:id` and `/passkey` are aliases. The path ID takes precedence over the query `id`, then the JSON fields `passkey_id`, `passkey-id` or `id`.

**Example response**

```json
{ "status": "ok" }
```

**Common errors**

| `error` | `message` |
| --- | --- |
| `not_found` | `passkey not found` |
| `invalid_body` | `passkey id is required` |

[Back to endpoint index](#endpoint-index)

## My credentials and OAuth

These paths use the `/user` base and a valid `Authorization: Bearer <user token>`. Use HTTPS, keep the token out of URLs and discard cached responses on logout. Home obtains the owner from the authenticated session. A missing, public or foreign credential or a foreign OAuth state returns `404`. Request fields cannot select a user, proxy, token, raw credential or key binding.

- **Browser flow**  Start → open the authorization page → submit the callback → read the credential.
- **Device flow**  Start → open the verification page → poll the status → read the credential.

### POST `/oauth/start`

Send `POST /oauth/start` with a body such as `{"provider":"claude"}`. Omitting `provider` selects `codex`. Choose a provider from `oauth_providers` in `GET /capabilities`, then use the returned `flow` to decide what to display. Keep `state` only for the current login.

| `flow` | Built-in providers | User action |
| --- | --- | --- |
| `browser` | `codex`, `claude`, `antigravity`, `xai`, `devin`, `google-ultra` | Open `url`, authorize and submit the redirect URL. |
| `device` | `kimi`, `kimi-ai`, `meta`, `copilot` | Open `url`, enter `user_code` if prompted and check the session status. |

Each new account login reserves one SOCKS5 slot. Accounts belonging to the same user can use different exits. Success commits the credential, its binding and its automatically generated dedicated key together. Failure, cancellation or expiry releases that reservation. Renewal reuses the original slot even on a full proxy. Disabling a credential keeps its slot. Deleting it frees the slot. Only an administrator can move or release a binding. The sign-in page uses the browser’s own network.

**Browser login** returns an authorization URL. This Codex example abbreviates the URL and state.

```json
{"status":"pending","provider":"codex","flow":"browser","state":"example-state","url":"https://auth.openai.com/oauth/authorize?state=example-state&…","expires_at":"2026-12-28T10:20:00Z"}
```

**Device login** runs on the Home node that started the session. Home polls the provider and keeps the internal `device_code` private. Kimi and Kimi AI may include the code in `url` and omit `user_code`. Open the URL as returned, including its query parameters. Clients should poll the session status and skip `/oauth/callback`. Start a new login if that node restarts before authorization completes.

```json
{"status":"pending","provider":"copilot","flow":"device","state":"example-state","url":"https://github.com/login/device","user_code":"ABCD-EFGH","expires_at":"2026-12-28T10:15:00Z"}
```

### POST `/oauth/callback`

Copy the complete redirect URL even if the local page cannot load. Send it in the JSON body of `POST /oauth/callback`. The scheme, host, port and path must match the login's `redirect_uri`. The URL must contain exactly one matching `state`. Codex accepts both `http://localhost:1455/auth/callback` and `http://127.0.0.1:1455/auth/callback`. Alternatively send `state` and exactly one of `code` or `error`. Keep authorization codes out of Home request URLs, logs and persistent browser storage.

```json
{"state":"example-state","redirect_url":"http://localhost:1455/auth/callback?code=example-code&state=example-state"}
```

A successful callback returns the credential ID. A repeated callback reads the current result.

```json
{"status":"complete","provider":"codex","credential_id":"b35c8a12-8f6c-484b-90b8-4ecfa08500be"}
```

A repeated callback can return `200` with the current session state. Only `complete` indicates success.

On success, reveal the dedicated key using the credential ID. Send the key to CPA as a Bearer key. Use the User API session token only for the user workspace.

### GET `/oauth/status` and DELETE `/oauth/session`

**Status and cancellation** work for both flows. `GET /oauth/status?state=example-state` returns `status`, `provider`, `credential_id` and `expires_at`. Possible states are `starting`, `pending`, `exchanging`, `complete`, `error` and `cancelled`. A pending login lasts up to 20 minutes or the provider's shorter lifetime. Completed results remain queryable for one minute. Check the credential list if polling returns `404`. `DELETE /oauth/session?state=example-state` cancels an active login and returns `{"status":"ok"}`.

Check `status` when polling. For a new login, `credential_id` is an empty string until completion. Renewal sessions carry the original credential ID from the start.

| `status` | Client action |
| --- | --- |
| `starting`, `pending`, `exchanging` | Keep waiting. Submit a browser callback only while the session is `pending`. |
| `complete` | Stop polling and read the credential using `credential_id`. |
| `error`, `cancelled` | Stop polling. Start a new login to retry. Background device login failures report only the status without a specific error code. |

### POST `/credentials/:id/reauthorize`

Use `supports_reauthorization` from the credential list or detail response to decide whether to offer a new sign-in on the existing credential. This field is independent of `service_available`.

**Renewal** uses `POST /credentials/:id/reauthorize` with `{}`. Home selects the original provider and preserves the credential ID, owner, enabled state, dedicated key and exit. It clears obsolete authentication errors while preserving independent quota and execution cooldowns. Follow the same browser callback or device polling steps as for the initial login.

**Kimi and Kimi AI** support a new device login on the original domain. A credential cannot switch between `kimi.com` and `kimi.ai`. Send `{}` to use the stored domain. If the body includes `domain` or `channel`, each must match the original credential. Open the full `url` and check the account before granting access.

Neither Kimi provider supplies a stable account ID, so Home cannot confirm that both logins belong to the same account. On success the existing dedicated key will use the account you just authorized. Home rejects reuse of a grant bound to another credential.

Other providers still require the same account and any recorded email and organization must match. Meta identifies the account by the email returned by the provider. If the grant or assigned proxy changes while you sign in, restart from the credential list. A failed or cancelled attempt leaves the stored credential and its key intact.

### GET `/credentials` and `/credentials/:id`

`GET /credentials` returns `{"items":[…]}`. `GET /credentials/:id` returns a single item. This example shows a normalized quota window. Unknown times and quantities can be `null`. `account_id` is an empty string when no displayable identifier is available. Quota collection depends on provider support.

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

List and detail responses share the same fields. Timestamps use RFC 3339. Use `disabled` for the enable switch and `service_available` for the current availability indicator.

| Field | Type | Meaning |
| --- | --- | --- |
| `status` | string | Credential state. One of `unknown`, `active`, `pending`, `refreshing`, `error`, `disabled`. |
| `disabled` | boolean | Whether someone explicitly disabled the credential. |
| `supports_reauthorization` | boolean | Whether this credential supports signing in again in place. |
| `service_available` | boolean | True when the assigned proxy is available and its URL matches, the dedicated key exists and the credential passes the overall scheduling check. A cooldown can temporarily block an enabled credential. Model, group, concurrency and billing restrictions still apply at request time. |
| `quota.status` | string | `healthy`, `low`, `exhausted`, `unknown`, `error` (collection error) or `unsupported`. |
| `quota.freshness` | string | `never` for no observation, `fresh` for a current snapshot or `stale` for expired or invalidated data. |
| `quota.observed_at`, `quota.reset_at` | string or null | Observation time and earliest reset time. |
| `quota.windows` | array | May be empty. Each window has the fields below. |

| Window field | Type | Meaning |
| --- | --- | --- |
| `id`, `status` | string | Window identifier and individual status. Uses the same status values as `quota.status`. |
| `unit` | string | Measurement unit such as `requests`, `tokens`, `credits`, `currency`, `percentage` or `unknown`. |
| `limit`, `used`, `remaining` | number or null | Total, used and remaining amounts. Keep unknown values distinct from zero. |
| `used_ratio`, `remaining_ratio` | number or null | Used and remaining fractions from 0 to 1. A value of `0.75` means 75%. |
| `is_unlimited` | boolean | Whether the window has unlimited capacity. |
| `reset_at`, `window_seconds` | string or null, integer or null | Window reset time and duration in seconds. |

### Status, deletion and quota collection

| Operation | Result |
| --- | --- |
| `PATCH /credentials/:id` with `{"disabled":true}` or `{"disabled":false}` | Changes the enabled state. Returns `200` and `{"status":"ok"}`. |
| `POST /credentials/:id/quota` | Queues a fresh observation. `202 {"accepted":1}` means queued. Zero means no additional job was queued. Read `GET /credentials/:id` again after collection. |
| `DELETE /credentials/:id` | Revokes its key and deletes the credential and quota snapshot. Returns `200 {"status":"ok"}`. |

### Credential and login errors

Use the HTTP status and the response's `error` field. All 5xx responses here use `internal server error` for `message`. User responses contain no proxy configuration, upstream tokens, PKCE verifier or credential file.

| HTTP | `error` | Client action |
| --- | --- | --- |
| 400 | `reauthorization_unsupported` | The credential does not support renewal or lacks identity information required by the provider. |
| 400 | `unsupported_provider` | Reload the provider list from `/capabilities`. |
| 400 | `invalid_callback`, `oauth_denied` | Check the redirect and state for invalid callbacks. After a denial, start a new login to retry. |
| 400 | `disabled_required` | Supply a boolean `disabled` when changing the enabled state. |
| 404 | `not_found` | The resource is missing, inaccessible or expired. Refresh the credential list. |
| 409 | `account_conflict` | The account is already linked, the identity differs, or the original grant changed during sign-in. |
| 409 | `oauth_session_inactive` | The session changed state. Check its status and restart after a terminal failure. |
| 429 | `oauth_session_limit` | Each user can have four active logins including renewals. Wait for one to finish or cancel it. |
| 500 | `credential_operation_failed` | The operation failed. Read the current state before retrying a write. |
| 502 | `oauth_start_failed`, `oauth_exchange_failed` | Login initiation or token exchange failed. Start a new login. |
| 503 | `device_login_capacity_exhausted` | Each Home process allows 64 simultaneous user device logins. Retry later. Browser logins are unaffected. |
| 503 | `account_capacity_exhausted` | No proxy slot is available for a new account. Wait for capacity or contact the administrator. |
| 503 | `account_service_unavailable` | Check whether the credential is enabled. Ask the administrator to check the binding and collection service if needed. |

For deployment, migration and CPA egress limitations, see the [management guide](../management/api.md#private-credentials-and-fixed-proxies).

[Back to endpoint index](#endpoint-index)

## API keys

Send `Authorization: Bearer <API Key>` to CPA. Use the user session token to manage keys through the User API.

| `key_type` | Generated prefix | Dispatch scope |
| --- | --- | --- |
| `public` | `sk_public_` | Ordinary keys use the public pool only. |
| `dedicated` | `sk_private_` | OAuth creates a dedicated key for a single credential. |
| `private_pool` | `sk_pool_` | Only private credentials owned by the signed-in user. |

By default both private key types work at zero balance, even when public spending limits are exhausted. The report shows usage at model list prices without consuming credits or opening a public spending window. An administrator can enable standard charging for both types in [billing settings](../management/api.md#get-billingsettings). Public keys keep their existing rules.

Generated prefixes help identify new keys. Existing keys and custom values keep working. Use the returned `key_type` for classification. Creating or changing a custom value with another type's reserved prefix returns `400 invalid_api_key_prefix`.

### Dedicated keys

Dedicated keys are separate from the editable `/api-keys` list. A dedicated key can dispatch only its linked credential. Channel and model groups can narrow this permission. An empty intersection denies access. Disabling the credential, a cooldown, exhausted quota or an unavailable exit does not grant access to other accounts. Existing ordinary keys retain public access only. Model listings apply the same scope. `/billing/overview` and `/billing/charges` remain scoped to the authenticated owner.

| Operation | Result |
| --- | --- |
| `GET /credentials/:id/key` | Returns `{"id":24,"key_type":"dedicated","api_key":"sk_private_example"}`. Do not persist the revealed key in a UI cache. |
| `POST /credentials/:id/key/rotate` | Returns the same shape and key ID with a new secret. The previous secret immediately loses dispatch access. Update clients before their next call. |

### Private pool key

Each user can opt into one private pool key to use several of their own OAuth accounts. The following operations require the User API session token and no request body. Home derives the owner from the session. Send `Authorization: Bearer <API key>` to CPA for model requests. Keep the key secret. Any client holding it can use the eligible accounts in the pool.

| Operation | Result |
| --- | --- |
| `POST /private-pool/key` | Creates the key and returns `200 {"id":25,"key_type":"private_pool","api_key":"sk_pool_example"}`. An existing key returns `409 api_key_exists`. |
| `GET /private-pool/key` | Reveals the current key in the same format. |
| `POST /private-pool/key/rotate` | Replaces the secret while retaining the ID and group settings. The old secret immediately loses access. |
| `DELETE /private-pool/key` | Revokes the pool key and returns `200 {"status":"ok"}`. Credentials, dedicated keys and usage history remain intact. |

Reading, rotating or deleting a missing key returns `404 not_found`. Users may create the key before connecting accounts. New credentials join automatically. Disabled and deleted credentials leave the eligible set. Deleting the last credential retains the pool key.

Home applies the requested model, the pool key's own channel and model groups, and the existing concurrency, session affinity and retry rules. If an account is cooling down or out of quota, Home can select another eligible member. An empty pool fails the request without falling back to public credentials or another user.

If one exit becomes unavailable, the pool key can still use eligible credentials on other exits.

### Ordinary keys

The following endpoints manage only your ordinary keys. Administrators manage client keys under `/access/api-keys` and upstream provider keys under `/config/api-keys` on the Management API. The write endpoints also accept the singular aliases `/api-key` and `/api-key/:id`.

For updates and deletions, use the record ID to keep keys out of URLs. Home looks for `id` in the path, query, then JSON body, in that order. The first supplied ID must be a positive integer or Home returns `400 invalid_id`.

Creating or updating a key with a deleted channel group or model group returns `400 invalid_access_group`. If a create, update, or delete request returns `500 reload_failed`, the database write has already committed. Check [GET /api-keys](#get-api-keys) before retrying.

### GET `/api-keys`

Lists ordinary API keys owned by the authenticated user. Manage dedicated keys under `/credentials` and the private pool key under `/private-pool/key`.

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

**Example response**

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

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

**Example request**

```json
{
  "api_key": "client-key",
  "channels": [1],
  "model_groups": [2]
}
```

**Fields**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `api_key` | string | no | Client API key. Also accepts `api-key`, `key`, `value`. |
| `channels` | array of integer | no | Channel group IDs. Empty or omitted means non-restrictive. |
| `model_groups` | array of integer | no | Model group IDs. Also accepts `model-groups`. Empty or omitted means non-restrictive. |

**Example response**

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

Updates one of your ordinary keys. Without an `id`, Home selects the first nonempty value from the JSON fields `old`, `api_key`, `api-key`, `key`, followed by the query parameters `api_key`, `api-key`, `key`, `value`.

**Example request**

```json
{
  "id": 1,
  "api_key": "new-client-key",
  "channels": [],
  "model_groups": []
}
```

**Fields**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | conditionally | API key record ID. |
| `api_key` | string | conditionally | Replacement key when `id` is supplied. Otherwise it identifies the existing key. Also accepts `api-key` and `key`. |
| `value` | string | no | In the body, `value` supplies a replacement only with an `id`. Using this field as the only selector returns `400 invalid_body`. |
| `old` | string | conditionally | Target API key value. |
| `new` | string | no | New API key value. |
| `new_api_key` | string | no | New API key value. Also accepts `new-api-key`. |
| `channels` | array of integer | no | Replacement channel group IDs. |
| `model_groups` | array of integer | no | Replacement model group IDs. Also accepts `model-groups`. |

For a replacement, Home gives precedence to the first supplied field among `new_api_key`, `new-api-key`, and `new`. To replace a key by its current value, send `{"old":"current-key","new":"replacement-key"}`.

**Response**  Same shape as `POST /api-keys`.

**Common errors**

| `error` | `message` |
| --- | --- |
| `not_found` | `record not found` |
| `invalid_body` | `api key id or value is required` |
| `api_key_exists` | `api key already exists` |

### PATCH `/api-keys/:id`

Updates an ordinary key by record ID. See [PATCH /api-keys](#patch-api-keys) for the request body. The alias is `PATCH /api-key/:id`.

**Path parameters**

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | yes | `api_key.id`. Must be greater than `0`. |

**Response**  Same shape as `POST /api-keys`.

### DELETE `/api-keys`

Deletes one of your ordinary keys. Use the query parameters below or send `id`, `old`, `api_key`, `api-key`, or `key` in the JSON body. Only the query string accepts `value` as a selector.

**Query parameters**

| Query | Type | Description |
| --- | --- | --- |
| `id` | integer | API key record ID. |
| `api_key` | string | API key value. |
| `api-key` | string | Alias of `api_key`. |
| `key` | string | Alias of `api_key`. |
| `value` | string | Alias of `api_key`. |

**Example response**

```json
{ "status": "ok" }
```

### DELETE `/api-keys/:id`

Deletes an ordinary key by record ID. The alias is `DELETE /api-key/:id`.

**Path parameters**

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | yes | `api_key.id`. Must be greater than `0`. |

**Response**

```json
{ "status": "ok" }
```

[Back to endpoint index](#endpoint-index)

## Model catalog

`GET /models` lists publicly offered models. `GET /models/accessible` uses the signed-in user’s keys, groups and billing settings to show accessible models, prices and recent performance.

Neither response includes Management API data, credential identities, node identities, routing details, price rule identifiers, price rule sources, price rule notes, or any other user's data.

When several credentials publish the same model ID, the catalog uses the most recently registered definition for fields such as `display_name` and `context_length`. If credential or channel restrictions apply, Home selects that definition from the clients visible to the caller. Each request still uses the limits of its selected credential.

Home also reads model metadata from v8 upstream groups and individual key settings. `display-name`, positive `max-context-length`, and explicit `thinking` are carried into the runtime catalog. OpenAI-compatible models can additionally specify `image`, `input-modalities`, and `output-modalities`. OAuth aliases can override `display-name`. These settings affect the existing User API response fields rather than adding a new `/v8/user` route. Credential options such as `weight` and `is-compat` are not exposed as user model fields.

### Three-state model capabilities

Model metadata is reported as an explicit state rather than an empty value, because a model nobody described must not be presented as a model that lacks the capability.

| State | Meaning |
| --- | --- |
| `known` / `supported` | The upstream provider or cluster configuration stated this. |
| `unsupported` | The model published its parameter list and this capability was not in it. |
| `unknown` | Nothing has described this model. Render it as "not published", not as absence of the capability. |

The same rule governs price and availability.

- A model with no enabled price rule is `unpublished`. It is not free, and it is not priced at zero.
- A model with fewer observations than the window's minimum is `insufficient_data`. It is not 100% available.

### GET `/models`

Returns the public catalog of models served by public credentials and local executors.

No headers are required.

**Example response**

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

**Model fields**

| Field | Type | Description |
| --- | --- | --- |
| `id` | string | The literal model identifier to send in an API request. Never translated or reformatted. |
| `display_name` | string | Optional human-readable name from the runtime catalog, including configured `display-name` overrides. Omitted when the catalog has no name. |
| `description` | string | Optional short description supplied by the upstream. |
| `version` | string | Optional upstream version string. |
| `owned_by` | string | Optional upstream owner. |
| `type` | string | Optional model type, for example `chat`. |
| `providers[]` | array | Provider identifiers that can serve this model. These are the same identifiers used on usage records and price rules. |
| `context_length` | number | Maximum input tokens. Includes positive configured `max-context-length`. Otherwise normalizes catalog `context_length` and `inputTokenLimit`. Omitted when unknown. |
| `max_output_tokens` | number | Maximum output tokens. Omitted when unknown. Normalizes `max_completion_tokens` and `outputTokenLimit`. |
| `modalities` | object | See below. |
| `capabilities` | object | See below. |

**`modalities`**

| Field | Type | Description |
| --- | --- | --- |
| `status` | string | `known` or `unknown`. |
| `input[]` | array | Accepted modalities, for example `text`, `image`, `audio`. Present only when `status` is `known`. |
| `output[]` | array | Produced modalities. Present only when `status` is `known`. |

The catalog lists `text`, `image`, `audio`, and `video` as modalities. It omits document formats such as PDF because providers describe document input inconsistently.

Modalities come from the runtime model registry. Built-in entries use the curated model catalog (`models.json`) and provider manifests such as `codex_client_models.json`. V8 OpenAI-compatible model definitions can publish explicit `input-modalities` and `output-modalities`. A model with no published modality metadata reports `status: "unknown"`. Values are lower-cased and de-duplicated before they are returned. Clients must not infer "text only" from missing metadata.

Leaving a model undescribed is a normal outcome, not a gap to be filled in later with a guess. A handful of models whose vendor documents context length and speed but never input types are expected to report `unknown` indefinitely. That is the catalog working as intended, not a backlog item.

**`capabilities`**

| Field | Type | Description |
| --- | --- | --- |
| `reasoning.status` | string | `supported`, `unsupported`, or `unknown`. |
| `reasoning.levels[]` | array | Optional reasoning effort levels the model accepts. |
| `reasoning.modes[]` | array | Optional client work modes declared by the model, such as `ultra` and `persistent`. These are not `reasoning.effort` values. |
| `reasoning.budget` | object | Optional thinking budget with `min`, `max`, `can_disable`, `dynamic`. Individual keys are omitted when the model did not state them. |
| `tool_calling.status` | string | `supported`, `unsupported`, or `unknown`. |
| `structured_output.status` | string | `supported`, `unsupported`, or `unknown`. Whether the model can be constrained to a caller-supplied schema. Resolved server-side from the parameter list. Clients must not re-derive it. |
| `parameters[]` | array | Optional request parameters the model accepts. |
| `generation_methods[]` | array | Optional upstream generation methods. |

Configured thinking levels are trimmed, lowercased, and deduplicated before reaching the registry. `none` enables zero-budget support and `auto` enables dynamic-budget support. The response keeps the existing `capabilities.reasoning` shape. Config keys such as `zero-allowed` / `dynamic-allowed` are not response field names.

The public catalog omits `pricing` and `availability`. After signing in, use `GET /models/accessible` for prices and availability.

### GET `/models/accessible`

Returns the subset of the catalog the authenticated user's own API keys are allowed to call, with price and observed availability attached.

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

**Example response**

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

| Field | Type | Description |
| --- | --- | --- |
| `restricted` | boolean | `true` if the user has no keys or every key has credential, channel, or model restrictions. An unrestricted ordinary key still covers public credentials only. |
| `api_key_count` | number | How many API keys the user holds. |
| `reason` | string | `unrestricted`, `model_groups`, `credentials` (including dedicated keys, private pools and channel restrictions), or `no_api_keys`. |

The list combines the models allowed by each owned key after applying its credential and group restrictions. An ordinary key with no group restrictions still excludes private credentials. A user without a key sees no accessible models. The public catalog and shared availability samples exclude private accounts.

`pricing` is a ladder, not a scalar, because a charge resolves by service tier and then by input size.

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

A price of `0` explicitly marks a free component, such as free cache reads. If the model has no enabled pricing rule, Home returns `"status": "unpublished"` and omits `providers`.

Discount metadata is not returned in this version. Clients must not derive, infer, or display a discount from these fields.

`availability` summarizes observed behaviour over a rolling window.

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
| `output_tokens_per_second` | number | Sum of output tokens divided by sum of full request latencies (seconds), for successful requests with positive output and latency. Complete v2 accounting includes reasoning tokens in output. Other rows use the original reported output count. |
| `first_observed_at` / `last_observed_at` | string | RFC3339 bounds of the observations actually found, which can be much narrower than the window. `last_observed_at` may also appear on an `insufficient_data` model. |

When `status` is `insufficient_data`, no rate, latency, or throughput is published. Clients must render this as "not enough data", never as full availability. The summary is cluster-wide model health and is cached briefly in-process. It contains no per-user request data.

For a published ACP route, pricing uses the plugin ID as the provider. At the same rule specificity, the full registered model ID takes precedence over its public `acp/` ID. Each service tier's ladder includes fallback prices for input lengths where a higher-priority rule does not apply. Availability counts local ACP executions under the public ID, including requests with reasoning suffixes.

[Back to endpoint index](#endpoint-index)

## Billing and charges

Both endpoints require a user token and return only the current user’s data.

User billing responses do not include admin notes, global totals, model price management data, proxy-pool data, raw API keys, masked API keys, price snapshots, matched price rules, endpoint, `balance_before`, or other users' data.

User billing `from` and `to` query parameters accept `YYYY-MM-DD`, RFC3339, or Unix seconds and use the half-open interval `[from,to)`. Unix-second values must be between `2000-01-01T00:00:00Z` and `9999-12-31T23:59:59Z`. Millisecond timestamps are rejected. A date-only `to` becomes the next UTC midnight so the whole ending UTC day is included.

Explicit timestamp `to` values are exact exclusive boundaries and are not expanded. Clients that need a full natural day outside UTC should send RFC3339 boundaries from local midnight to the next local midnight, for example `2026-06-10T00:00:00+08:00` through `2026-06-11T00:00:00+08:00`.

### GET `/billing/overview`

Returns the authenticated user's billing overview.

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

**Query parameters**

| Parameter | Type | Description |
| --- | --- | --- |
| `from` | string | Optional start time in `YYYY-MM-DD`, RFC3339, or Unix seconds. |
| `to` | string | Optional exclusive end time. Date-only values include the full UTC day by using the next UTC midnight. Explicit timestamps are preserved exactly. |

**Example response**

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

**Overview fields**

| Field | Type | Description |
| --- | --- | --- |
| `current_balance` | number | Current authenticated user balance. |
| `total_usage_amount` | number | Rated usage in the selected range, including independent private requests. |
| `private_usage_amount` | number | Usage of dedicated and private pool keys, including paid requests. |
| `public_usage_amount` | number | Other usage, including historical records without key type information. |
| `debited_amount` | number | Credits actually deducted by requests in this range. |
| `today_spend` | number | Standard charges in the requested range, excluding independent usage. |
| `month_spend` | number | Standard charges in the requested range, excluding independent usage. |
| `top_models[]` | array | Models ranked by usage including independent private requests, with `id`, `label`, `amount`, and `request_count`. |

### GET `/billing/charges`

Charge queries normalize `input_tokens` and `output_tokens` at read time. When the associated usage has v2 token accounting with `complete` quality, input includes uncached input, cache reads, and cache writes. Output includes non-reasoning and reasoning tokens. Pending backfills, non-complete accounting, and missing usage retain the original charge snapshot counters. This presentation conversion does not rewrite stored records or change amounts, price snapshots, balances, or price-band selection.

Lists the authenticated user's billing charges.

**Request headers**

```http
Authorization: Bearer user.jwt.token
```

**Query parameters**

| Parameter | Type | Description |
| --- | --- | --- |
| `from` | string | Optional start time in `YYYY-MM-DD`, RFC3339, or Unix seconds. |
| `to` | string | Optional exclusive end time. Date-only values include the full UTC day by using the next UTC midnight. Explicit timestamps are preserved exactly. |
| `limit` | integer | Optional page size. Default `50`, max `200`. Invalid non-positive or non-integer values return `400`. |
| `offset` | integer | Optional page offset. Default `0`. Negative or non-integer values return `400`. |

**Response**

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

**Charge item fields**

| Field | Type | Description |
| --- | --- | --- |
| `id` | string | Charge record ID. |
| `created_at` | string | Charge creation time. |
| `provider` | string | Provider name. |
| `model` | string | Model name. |
| `input_tokens` | integer | Input tokens. |
| `output_tokens` | integer | Output tokens. |
| `amount` | number | Usage value at the effective price. Independent usage uses list prices even if the user has a discount. |
| `key_type` | string | `public`, `dedicated`, `private_pool` or empty for historical records. |
| `billing_scope` | string | `standard` for regular billing or `private` for independent usage. |
| `debited_amount` | number | Credits deducted by the request. Zero for independent usage. |
| `balance_after` | number | Authenticated user's balance after the charge. |
| `request_id` | string | Request ID associated with the charge. |

**Common errors**

| `error` | `message` |
| --- | --- |
| `bearer_token_required` | `bearer token is required` |
| `invalid_token` | `invalid token` |
| `invalid_from` | `from must be YYYY-MM-DD, RFC3339, or unix seconds` |
| `invalid_to` | `to must be YYYY-MM-DD, RFC3339, or unix seconds` |
| `invalid_time_range` | `from must not be after to` |
| `invalid_limit` | `limit must be a positive integer` |
| `invalid_offset` | `offset must be a non-negative integer` |

[Back to endpoint index](#endpoint-index)

## Deployment and email configuration

Home uses `-addr` first, then `node.port` in `cluster.yaml`. The `server.port` setting applies only to CPA nodes. Home stores accounts, tokens, mail jobs, passkeys and API keys in the database. Key changes publish a configuration update for dispatch.

### User email settings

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

**Configuration rules**

- `public-user-url` must be an absolute HTTPS URL. Plain HTTP is accepted only for `localhost` or a loopback IP.
- `from-address` must be one mailbox without a display name.
- The first sender implementation is SMTP. Every non-loopback SMTP host must use `starttls: true`. Home requires TLS 1.2 or newer and does not support implicit TLS on port 465. If `username` is configured, `password-env` must name a non-empty environment variable. The password is not stored in `config.yaml`.
- `verification-token-ttl` and `reset-token-ttl` must be positive Go duration strings.
- Missing or invalid settings keep the email capability disabled without preventing Home from starting.
- `user-email` is Home-only configuration and is not forwarded to downstream CPA nodes.
- Home ignores forwarded client-IP headers by default. When an explicit reverse proxy fronts Home, list only that proxy's exact IP addresses or CIDRs in v8 `server.trusted-proxies` (legacy `trusted-proxies`). Trust-all networks are rejected, and changes require a restart. This keeps IP-based registration and recovery limits correct without allowing direct clients to spoof their address.
- Disabling the feature keeps existing email state in the database but stops new email changes, verification requests, and recovery requests. Previously issued verify/reset tokens can still be consumed until they expire or are invalidated.
