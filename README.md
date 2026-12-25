# AgentGate

English | [中文](README.zh-CN.md)

A gateway between AI agents and everything that costs money. Every model call, tool call and payment is authorized, metered, limited and logged.

An agent that can spend money can also be hijacked by text in a tool result, so a bare API key with a budget is not enough. AgentGate keeps the keys, gives each agent a scoped identity, and checks every spend against a ledger and a policy before it happens.

Two rules carry the design:

- **Reserve before you spend.** The worst-case cost is held first, then settled to the real cost or released.
- **Screen before you sign.** A payment refused by policy never reaches the wallet's key.

## Architecture

<p align="center">
<a href="docs/sdk.md"><img src="docs/images/arch-agent.png" width="48%" alt="Agent"></a><a href="docs/policy.md"><img src="docs/images/arch-operator.png" width="24%" alt="Operator"></a><br>
<img src="docs/images/arch-down.png" width="72%" alt=""><br>
<a href="docs/gateway.md"><img src="docs/images/arch-gateway.png" width="48%" alt="Gateway"></a><a href="docs/ledger.md"><img src="docs/images/arch-postgres.png" width="24%" alt="Postgres"></a><br>
<img src="docs/images/arch-split.png" width="72%" alt=""><br>
<a href="docs/policy.md"><img src="docs/images/arch-policy.png" width="24%" alt="Policy"></a><a href="docs/ledger.md"><img src="docs/images/arch-ledger.png" width="24%" alt="Ledger"></a><a href="docs/runs.md"><img src="docs/images/arch-runs.png" width="24%" alt="Runs"></a><br>
<img src="docs/images/arch-merge.png" width="72%" alt=""><br>
<a href="docs/gateway.md"><img src="docs/images/arch-models.png" width="24%" alt="Models"></a><a href="docs/tools.md"><img src="docs/images/arch-tools.png" width="24%" alt="Tools"></a><a href="docs/payments.md"><img src="docs/images/arch-payments.png" width="24%" alt="Payments"></a><br>
<img src="docs/images/arch-out.png" width="72%" alt=""><br>
<a href="docs/gateway.md"><img src="docs/images/arch-providers.png" width="24%" alt="Model providers"></a><a href="docs/tools.md"><img src="docs/images/arch-mcp.png" width="24%" alt="MCP tools"></a><a href="docs/payments.md"><img src="docs/images/arch-chain.png" width="24%" alt="Blockchain"></a>
</p>

Click a box to open its page.

## How it works

<p align="center"><img src="docs/images/request-flow.png" width="68%" alt="Every request is authenticated, checked by policy, held, executed, settled and audited. Refusals, failures and crashes all end with the funds settled or returned."></p>

It is one Go process and one Postgres database. Operators use a CLI, or a local console, that writes to the database directly, so the gateway has no HTTP route an agent could use to approve its own requests.

Read more about each part. Each page takes a minute or two:

| Area | What it does |
|---|---|
| [Gateway](docs/gateway.md) | Sits between agents and model providers |
| [Ledger](docs/ledger.md) | Holds the money first, then charges the real cost |
| [Policy](docs/policy.md) | Sets what each agent may do and spend |
| [Tools](docs/tools.md) | Controls tool access and screens what comes back |
| [Payments](docs/payments.md) | Pays for tools in USDC, trusting the chain over the tool |
| [Bank rail](docs/bank.md) | Pays bank recipients by ACH through Mercury (sandbox), queued for human approval |
| [Cards](docs/cards.md) | Issues and registers Mercury cards, approves purchases first, matches spend afterwards |
| [Runs](docs/runs.md) | Groups one job's steps so you can read or stop them together |
| [Console](docs/console.md) | A local page to watch agents, change their limits and run tasks |
| [Console API](docs/console-api.md) | The product console's read API: OIDC sign-in, roles, one tenant's data only |
| [Python SDK](docs/sdk.md) | A small client for scripts and agents |
| [Telemetry](docs/telemetry.md) | Reports every model and tool call as standard OpenTelemetry spans |
| [Testing](docs/testing.md) | How it's tested without spending money |
| [Registry](docs/registry.md) | Lists the models, tools and agents allowed to exist, with owner and purpose, and shows what runs unlisted |
| [Infrastructure](docs/infra.md) | The GCP deployment as Terraform, checked by policy in CI |
| [Identity](docs/identity.md) | When an agent should use a certificate and when an API key, and how to make a key safer |

## Try it

You need Go and a running Postgres. This demo uses a fake model provider and a throwaway database, so it needs no keys and no network.

```bash
demo/phase1.sh
```

To keep the gateway and the console running on your own machine, fill in `.env` from `.env.example` and use one script to start, stop or restart them:

```bash
scripts/agentgate-local up
```

## Status

| Verified | How |
|---|---|
| Ledger, gateway, policy, MCP gateway, payments | Tests in CI, with no secrets |
| Payments on a local chain | Local anvil node with a mock USDC, in CI |
| Payments on Base Sepolia | 138 testnet settlements as of 2026-11-12, counted on chain; the first one is below |
| Payments on Base Sepolia signed by QuorumVault | Settled on the public testnet: [transaction 1](https://sepolia.basescan.org/tx/0x5f444709722c569902ad135fdb17e122a8b8584f60d88ca97b4e099dca5340ce), [transaction 2](https://sepolia.basescan.org/tx/0x98595c4ca67db1daf0b32ad90770d49b7f2e62f4638ef3ae225fc4b0a556b65b) |
| Payments on Base mainnet | None yet. The code allows a small, capped mainnet pilot, [off by default](docs/payments.md#base-mainnet-off-unless-you-switch-it-on) |
| OpenRouter | Early live testing, with more to come |
| Real traffic | The author's own Claude Code and two research agents, since 2026-11-07; through a gateway on a GCP VM since 2026-11-08 |

**Dogfooding has started.** Over 7–8 November 2026 (UTC): 221 model calls; 101 paid tool calls, 2 of them refused before paying; $1.12 spent in all ($0.39 on models, $0.73 on tools); 11 requests refused; 8 tool outputs blocked by screening; 6 agents. These are the console's own numbers, each request counted once. So far it has paid only on testnets, and it runs as a single gateway process. See [Limits](docs/limits.md).

### Testnet settlement

This is **testnet** money with no real value. Nothing here is mainnet or production settlement.

On 2026-11-07 (UTC) the gateway paid for one tool call on Base Sepolia (chain id 84532): [settlement transaction](https://sepolia.basescan.org/tx/0x07682129c2aaa44875659058cd142457d9b065f411a39783c08ea04cacc96141). The tool charged $0.01, policy approved it, the wallet signed, and the tool cashed the signature on chain. That run used a key held by the gateway itself; since then, only QuorumVault signs on a chain.

| Role | Address |
|---|---|
| USDC (Circle test token) | [`0x036C…CF7e`](https://sepolia.basescan.org/address/0x036CbD53842c5426634e7929541eC2318f3dCF7e) |
| Payer wallet | [`0x9754…01E2`](https://sepolia.basescan.org/address/0x9754cA4033df6680B32a7f34a888Bec3E31c01E2) |
| Payee | [`0x7a88…75f7`](https://sepolia.basescan.org/address/0x7a889Db6Ebf3A876E6E2035017A2624814F475f7) |
| Gas payer | [`0x85f5…f659`](https://sepolia.basescan.org/address/0x85f51b4dE84e47aA439b5C0aE79BDe437571f659) |

We deployed no contract of our own. Settlement uses the transfer-by-signature function that USDC already has.

### QuorumVault credential

QuorumVault, a separate wallet service, signs a payment from a wallet that AgentGate governs only when the request carries a Gate credential: a short-lived permission for exactly that payment, signed by AgentGate with an Ed25519 key that is used for nothing else. The format is QuorumVault's written spec, and the shared test vectors in `testdata/gate-credential` prove both sides agree byte for byte. To make the key, run `agentgate gatecred keygen --kid <name>`: it writes the seed to `data/gate-cred.key` (mode 0600, never printed) and prints the kid and the public key. Set `AG_GATE_CRED_KID` to the kid, and give the kid and public key to QuorumVault's operators, who add them to their signed gate setting.

On a chain (`network` anvil, base-sepolia or base) the gateway signs x402 payments only through QuorumVault, and holds no key that can move money there. It needs the `AG_VAULT_*` connection settings (URL, wallet id, client certificate and key, CA, token URL, client id, client secret file), the Gate credential key above, `AG_VAULT_AUDIENCE` (the QuorumVault deployment name) and `AG_VAULT_WALLET_ADDRESS` (the address of the QuorumVault wallet); it refuses to start if any is missing. Policy decides first, as before: only an allowed payment gets a credential, bound to that one payment for at most 90 seconds (`AG_VAULT_CRED_TTL` can shorten it). If QuorumVault refuses, the agent gets `vault_refused` with QuorumVault's code, the money held for the payment is released, and trying again starts a new payment. If QuorumVault does not answer in time, the agent gets `vault_unavailable` and the money is released too; QuorumVault's fast-lane counters may still count that abandoned attempt. On `network: sim`, the in-process test chain where nothing has value, the gateway signs with a throw-away key it makes at start and logs its address. The old local-key settings `AG_SIGNER`, `AG_WALLET_KEY` and `AG_WALLET_KEY_FILE` are gone: if one is set, the gateway refuses to start.

## License

MIT
