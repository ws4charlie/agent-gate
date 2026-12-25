# Console API

[中文](zh/console-api.md)

The console API is what the product console (allowra-console) reads from. It runs as its own process, `agentgate console-api`, next to the gateway, and reads the same database. It only reads: its database connections are read-only, and it never runs migrations.

## Who may call it

Every request carries an access token from your company's identity provider (OIDC). The API checks the token's signature against the provider's published keys, and checks its issuer, audience and expiry. Unsigned tokens, tokens signed with a shared secret, and keys the provider has withdrawn are refused. When the provider rotates its keys, the API picks up the new ones by itself.

A claim in the token gives the user's roles: Admin, Operator, Approver or Viewer. Keycloak's `realm_access.roles` works as well, and a user with none of these roles is a Viewer. When the identity provider's realm is shared with another product, set a role prefix (`AG_CONSOLE_API_ROLE_PREFIX`, e.g. `console-`): then only `console-admin`, `console-operator` and so on count, and a bare `admin` (the other product's) grants nothing. Keycloak's `realm_access.roles` is read only when the configured claim (`roles` by default) is empty, so with a prefix, put the console roles in that claim. The mapping in force is logged once at start, and a token with no known role is logged at debug level with its subject. Every role may read. Only an Operator or an Admin may change an agent or a policy, and only an Approver may decide an approval.

## Each customer sees only its own data

Another claim names the user's tenant, and a small file maps each tenant to the Gate accounts it owns. Every query filters by those accounts. A token with no tenant, or a tenant the file does not list, gets nothing. Asking for another tenant's agent gets "not found", the same answer as for an agent that does not exist. A test fills two tenants with data and checks that no endpoint ever returns the other tenant's rows.

## What it returns

- `me`: who you are, your roles, and your tenant's accounts.
- `overview`: spend today and this month, budget use per account, payments today by rail, open approvals, and alerts (low balance, killed agents, keys or the Vault client certificate expiring within 30 days).
- `agents`: each agent's status, spend today, budgets, allowlists, key expiry and the rails it used. Never a key.
- `payments`: every payment on both rails, newest first, a page at a time, with Gate's decision and QuorumVault's answer.
- `policies`: the limits and allowlists in force for one agent or one account.
- `vault/status`: what Gate itself recorded about signing through QuorumVault. It calls no Vault endpoint.
- `wallet`: what Gate's own wallet (QuorumVault MPC hot shard 1) holds on chain: its USDC and its gas. Only for the platform's own tenants; see below.

Pages hold at most 200 rows and cover at most 92 days.

## Changing agents

An Operator or Admin can kill and resume an agent, rename it, and replace its policy: the daily, monthly, per-task and per-minute limits, the largest single payment, the approval threshold, and the allowed models, tools, payees and assets. They can also replace an account's policy (`PUT /console/v1/policies/accounts/{id}`), which applies to every agent of the account; see [Policy](policy.md#limits-for-a-whole-account). A kill blocks the agent's next request on every rail, and also stops a request already in flight that has not been charged yet: it is refused at its charge, before anything is signed or sent to the bank. A request charged before the kill is cut off within about a second if it is a model or tool call; a payment charged before the kill may still complete.

Each agent has a version. A change must name the version it was based on (the `If-Match` header). If someone changed the agent in the meantime, the API refuses with the current state, so nobody overwrites a change they have not seen. A kill may skip this, so an emergency stop never fails.

Limits are dollar amounts as text, such as `"25.50"`. No limit is `null`. A limit of `"0"` is a real zero: nothing may be spent. To stop everything at once, kill the agent.

Payees are EVM addresses written in their checksummed form, or bank recipient ids. Assets are CAIP-19 ids, `eip155:<chain id>/erc20:<contract>`, or the pair `eip155:<chain id>:<contract>`; they are stored in lower case, and an empty list allows any asset. Unknown fields, oversized lists and malformed entries are refused.

Every change that went through is recorded in its own audit table with who made it, the tenant, the agent, the state before and after, and a request id. The change and its record commit together. The audit table holds committed changes only: a refused attempt (wrong role or tenant, an agent that does not exist, a stale or missing version, a bad body) is written to the log instead, one line with who, what, which agent and why, never the body. Reads run in read-only database sessions; changes use a separate session in one code path. To run the API without any changes, set `AG_CONSOLE_API_READ_ONLY`. The full description is [api/console-v1.yaml](../api/console-v1.yaml) (OpenAPI 3.1), and a test keeps it equal to the server.

## Approvals

A request above an agent's approval threshold waits for a person, with its money held (see [Policy](policy.md#when-a-person-must-approve)). `GET /console/v1/approvals` lists the tenant's queue, newest first: `status=waiting` (the default, exactly what the overview's `open_approvals` counts) or `status=decided`. Each entry shows the agent, the rail, the amount, the payee, the chain and asset of a payment, the threshold that was hit and the engine's reason.

Only the Approver role decides: `POST /console/v1/approvals/{id}/allow` or `/deny`, with an optional note of up to 280 characters. Admin does not imply Approver. A decision needs no `If-Match`: an entry goes from waiting to decided once, and a second decision, or one past the expiry, gets 409 with the entry as it is. The decision records `console:<sub>` as the approver and writes one audit row, with the note, in the same transaction.

An allow keeps the hold, and the agent's replay with the same `Idempotency-Key` runs once, still subject to every other rule. A deny releases the hold and nothing is paid. This is the same queue and the same effect as `agentgate approve allow|deny`. A person may not decide a request they caused; today no request records a human requester, so the check is in place but compares against no one.

## Gate's wallet

`GET /console/v1/wallet` reads the wallet Gate pays from straight from the chain, not from Vault: its address, the chain (CAIP-2), the USDC balance and the native (gas) balance. One read is kept for 30 seconds and shared by every request in that time, so many open consoles cost one call to the node. If a read fails, the last good value is shown with `stale: true` and the time it was read; if no read has ever worked, the answer is 503 `chain_unavailable`. A node that reports a different chain than the one configured counts as a failed read.

The overview raises a `low_balance` alert for "Gate wallet" from the same read, and one saying "balance unreadable" while no read has worked: when USDC is below $1 (`AG_CONSOLE_API_WALLET_MIN_USD`), or gas is below `AG_CONSOLE_API_WALLET_MIN_GAS_ETH` (off unless set: Gate signs payment authorizations, and the seller's facilitator pays the gas).

Only the platform's own tenants see the wallet and its alert, listed in `AG_CONSOLE_API_WALLET_TENANTS` (Helm: `consoleApi.wallet.tenants`); the list is empty by default, so no one sees it until set. The wallet pays for every customer, so its balance and its address show what all of them spend and whom they pay. Any other tenant gets 404, the same answer as for an unknown route, and so cannot tell whether a wallet exists. Set `AG_CONSOLE_API_WALLET_NETWORK` (anvil, base-sepolia, or base with `AG_ALLOW_MAINNET=1`), `AG_VAULT_WALLET_ADDRESS` and `AG_RPC_URL`, and on anvil the token address `AG_CONSOLE_API_WALLET_USDC`. The RPC URL is never logged. A USDC balance above about 9.2 billion USDC does not fit the API's money type: `usdc` then shows the largest value it holds and `usdc_saturated` is true; `usdc_atomic` is always exact, and the low-balance alert stays correct. In Helm, set `consoleApi.wallet.enabled`.

## Running it

Set the issuer, the audience, the tenants file and the console's origin; `.env.example` lists every setting. If the identity provider's certificate is signed by a private CA, give that CA as a PEM file in `AG_CONSOLE_API_ISSUER_CA` (Helm: `consoleApi.issuerCA`, from a Secret or ConfigMap key). It is trusted for the identity provider only, on top of the usual roots; nothing else in the process uses it. In Kubernetes, set `consoleApi.enabled` in the Helm chart. That adds a Deployment with its own Service and NetworkPolicy, which may reach only DNS, Postgres and the identity provider, and the chain RPC when `consoleApi.wallet.enabled` is set.
