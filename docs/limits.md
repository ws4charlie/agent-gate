# Limits

[中文](zh/limits.md)

Here's what this project can't do, so you don't have to find out the hard way.

- **It has seen only a little real traffic.** Two days of the author's own agents, with the numbers in the [README](../README.md#status). All performance numbers still come from a controlled setup.
- **No mainnet payment has been made yet.** Payments have settled on a public testnet, but only at small scale. Base mainnet is refused unless you [switch it on](payments.md#base-mainnet-off-unless-you-switch-it-on), and then only for a small, capped mainnet pilot: at most $0.05 per payment.
- **Chain reorganisations aren't handled.** The paid tool reports success at the first receipt, and the reconciler reads the newest block, with no wait for confirmations. If the chain later drops that block, the ledger keeps the charge, or keeps the release of a payment that lands after all. Nothing corrects this by itself. `agentgate report --by agent --payments <file>` compares the ledger with the chain again and lists every disagreement. In the pilot the small caps limit what one could cost.
- **It runs as one process.** Several gateways could share the ledger safely, but the kill switch assumes one.
- **Its screening is shallow.** It stops common injection attacks, not a careful adversary. See [Tools](tools.md).
- **You need to protect the host.** Anyone who controls the machine has the provider keys and the database. Run it on a trusted network, behind a proxy that handles TLS.
- **It's deliberately small.** There's a console for one operator and a few people they let in, but no provider failover, load balancing or multi-tenant management.
