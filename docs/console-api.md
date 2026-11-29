# Console API

[中文](zh/console-api.md)

The console API is what the product console (allowra-console) reads from. It runs as its own process, `agentgate console-api`, next to the gateway, and reads the same database. It only reads: its database connections are read-only, and it never runs migrations.

## Who may call it

Every request carries an access token from your company's identity provider (OIDC). The API checks the token's signature against the provider's published keys, and checks its issuer, audience and expiry. Unsigned tokens, tokens signed with a shared secret, and keys the provider has withdrawn are refused. When the provider rotates its keys, the API picks up the new ones by itself.

A claim in the token gives the user's roles: Admin, Operator, Approver or Viewer. Keycloak's `realm_access.roles` works as well, and a user with none of these roles is a Viewer. Everything in this version is read-only, so every role may read every page.

## Each customer sees only its own data

Another claim names the user's tenant, and a small file maps each tenant to the Gate accounts it owns. Every query filters by those accounts. A token with no tenant, or a tenant the file does not list, gets nothing. Asking for another tenant's agent gets "not found", the same answer as for an agent that does not exist. A test fills two tenants with data and checks that no endpoint ever returns the other tenant's rows.

## What it returns

- `me`: who you are, your roles, and your tenant's accounts.
- `overview`: spend today and this month, budget use per account, payments today by rail, open approvals, and alerts (low balance, killed agents, keys or the Vault client certificate expiring within 30 days).
- `agents`: each agent's status, spend today, budgets, allowlists, key expiry and the rails it used. Never a key.
- `payments`: every payment on both rails, newest first, a page at a time, with Gate's decision and QuorumVault's answer.
- `policies`: the limits and allowlists in force for one agent or one account.
- `vault/status`: what Gate itself recorded about signing through QuorumVault. It calls no Vault endpoint.

Pages hold at most 200 rows and cover at most 92 days. The full description is [api/console-v1.yaml](../api/console-v1.yaml) (OpenAPI 3.1), and a test keeps it equal to the server.

## Running it

Set the issuer, the audience, the tenants file and the console's origin; `.env.example` lists every setting. In Kubernetes, set `consoleApi.enabled` in the Helm chart. That adds a Deployment with its own Service and NetworkPolicy, which may reach only DNS, Postgres and the identity provider.
