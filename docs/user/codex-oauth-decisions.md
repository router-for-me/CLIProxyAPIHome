# Scheduling Decisions with Codex OAuth

To allow Home to select an existing Codex OAuth credential for `/v1/decisions`, include the JSON boolean `"decisions_enabled": true` in its auth record when importing or updating it. Home publishes the Decisions capability only for that credential's `gpt-6-luna` route and its aliases. The credential still needs upstream access, and CPA must also support Codex OAuth Decisions.

Omitting or clearing the flag removes Decisions eligibility. Normal Codex requests and Copilot Decisions are unaffected by the flag.

Home dispatches Decisions with the outer Codex OAuth access token, which is the token Home refreshes and tracks. The nested Sign in with ChatGPT (SIWC) credential is not included in Decisions dispatch.
