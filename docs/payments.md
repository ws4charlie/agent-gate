# Payments

[中文](zh/payments.md)

Some tools charge per use, typically a few cents a call. The gateway can pay on the agent's behalf, so the agent needs no crypto setup. Ordinary tools aren't affected. Only tools built to charge take part.

<p align="center"><img src="images/payments.png" width="60%" alt="A payment goes through policy, then the wallet, then the chain. If it fails, the chain decides."></p>

## The basics

- **USDC:** a digital dollar. One USDC is meant to be worth one US dollar.
- **Blockchain:** a public record of who holds what, which anyone can read.
- **Wallet:** holds the private key that authorizes spending. On a chain, ours sits in QuorumVault, a separate wallet service, away from the agents and from the gateway: the gateway asks it to sign each approved payment. On the simulated chain used by the demo and fast tests, the gateway signs with a throw-away key it makes at start, since nothing there has value.
- **x402:** an open standard for charging over the web. The tool answers with HTTP 402 and a price, and the caller repeats the request with payment attached.

USDC also lets a wallet pay by signature. The wallet doesn't send the money itself. It signs a note that says "pay this tool three cents", much like writing a check. The tool cashes it on the blockchain and covers the network fee.

Payments are off until the gateway gets a payments config (`--payments`); start from [demo/payments.example.json](../demo/payments.example.json).

## One payment, step by step

1. The gateway calls the tool. The tool answers with 402 and a price.
2. The gateway holds that amount in the ledger.
3. Policy decides. If the answer is no, the hold is released and nothing is signed.
4. The wallet signs, and the gateway repeats the request with the signature.
5. The tool checks the signature and cashes it. USDC moves to the tool.
6. The tool returns its result, and the ledger turns the hold into a charge.

## The wallet signs only after policy passes

This is built into the code's structure: the signing path can't run without proof of approval, and each proof covers one payment. The wallet also has a cap per transaction, so a mistake in policy still can't drain it.

## The chain decides whether the money moved

Once signed, the tool can cash the check until the signature expires. It might report a failure and cash it a minute later, so a failure report proves nothing.

| Tool's report | What we do |
|---|---|
| Success | Charge |
| Anything else | Keep the hold until the signature expires, then check the blockchain: charge if the money moved, release if it didn't |

Charging and releasing are ledger entries, so nothing is sent back on the blockchain. A tool gains nothing by claiming a payment it didn't collect, and the reconciliation report would show it if one did.

On Base and Base Sepolia the gateway's clock is not enough to say the signature has expired: a node that lags would report "not moved" about a time before the money left. So a hold is released only when the chain's own `safe` block (one already anchored on L1) is later than the expiry and still shows the payment unused. If the node doesn't serve that block, the hold stays and the log says so.

The cost is that a failed payment takes a few minutes to come back. We accept that, because the alternative is giving back money that has already left.

## LiteScraper, the demo seller

Our wallet works on testnets unless mainnet is switched on, and real paid tools want real money. So the repository includes a paid search tool, LiteScraper, to play the seller.

It charges the agent in test USDC, which goes to our own address, then runs the search on Firecrawl with an ordinary API key. The results are real, but Firecrawl never sees a payment or a signature.

This proves the payment path works on a public network. It doesn't prove it works with a seller we don't control.

## Base mainnet: off unless you switch it on

The code can pay on Base mainnet (`network: base`, chain id 8453) for a small, capped mainnet pilot. No mainnet payment has been made yet. Every one of these must hold, or the process refuses to start:

- `AG_ALLOW_MAINNET` is exactly `1` for the gateway, the paid tool and the console API. `true` or `yes` counts as off. In Helm, set `mainnet.allow: true`.
- `max_tx_usd` is set, above 0 and at most `0.05`. The signer itself also refuses more than $0.05 there.
- `AG_RPC_URL` is set and the node reports chain id 8453.
- QuorumVault signs. A key held by the gateway still signs only on the simulated chain.

On mainnet the signer pays only in Circle's USDC, and never to the paying wallet itself. The paid tool does not offer anything above $0.05. It reads the token's name, version and domain separator from the contract at start, and stops if they don't agree: the mainnet token's signing name differs from the testnet one, and a signature over the wrong name is worthless.

An RPC URL usually carries a provider key, so start-up and payment errors never print it.

## Renewing the Vault certificate

Each Gate has its own 30-day client certificate from QuorumVault. To renew it:

1. `agentgate vault cert csr --key new.key --csr new.csr` makes a fresh key (never printed) and prints the request.
2. Paste the request into the Vault console's certificate wizard (an admin does this) and save the certificate it returns.
3. `agentgate vault cert install --key new.key --cert-in gate.crt` checks that the certificate fits the key, carries Gate's identity (`business/agentgate-<slug>`, or the older shared `business/agentgate`), is a client certificate, chains to `AG_VAULT_CA` and is valid now. Only then does it write the key and certificate to `AG_VAULT_KEY` and `AG_VAULT_CERT`. If anything is wrong, nothing on disk changes.

A running Gate reloads the pair by itself; no restart. It never uses a certificate whose key doesn't match, so a reload that catches the two files mid-update just keeps the current certificate until the pair is complete.

## Good to know

- Mainnet is an explicit opt-in: without `AG_ALLOW_MAINNET=1` the gateway, the paid tool and the signer all refuse it. See [above](#base-mainnet-off-unless-you-switch-it-on).
- An agent's balance is a number in our ledger, while the USDC in the wallet is the money itself. A payment needs both.
- All agents share one wallet: budgets are separate, funds aren't.
- anvil is chain id 31337 and Base Sepolia is 84532, so nothing signed on a local anvil node is valid on Base Sepolia. The gateway and the paid tool read the id from the node at start-up and refuse an anvil at any other id; start it with `anvil --chain-id 31337`.
- On a local anvil chain the paid tool deploys its own mock USDC, unless `--token` (`AG_PAIDTOOL_TOKEN`) names a token that already exists there; the gateway pays in whatever token the tool asks for.
