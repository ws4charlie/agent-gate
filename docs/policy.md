# Policy

[中文](zh/policy.md)

An API key with a budget treats an agent as a billing line. We treat it like a bank customer: it has an identity, it has limits, and someone can freeze the account.

<p align="center"><img src="images/policy.png" width="60%" alt="Checks in order. The first failure decides."></p>

## What you control

- which models and tools it may use, who it may pay, and which on-chain assets it may pay with
- how much it may spend in a day, in a month and on one task
- how fast it may spend, which catches an agent stuck in a loop
- how large a single payment may be, on any rail
- how large a single spend can be before a person must approve it

Anything you don't list is refused, except assets: an empty asset list allows any asset, as before asset lists existed.

A limit that is not set means "no limit". A limit of 0 means nothing may be spent: `--daily 0` stops all daily spend, and `--daily none` (or leaving the flag out) sets no limit. Until migration 0017, a stored 0 meant "no limit"; that migration removed every such 0, so no agent's behaviour changed. Days and months are calendar days and months in UTC.

## Limits for a whole account

An account can have a policy of its own, with the same limits and lists. It applies to every agent of the account, on top of the agent's own policy, and the stricter of the two wins. The account's daily and monthly budgets count all of its agents together. Its other limits apply to each agent separately: an account velocity of $5 a minute lets every agent spend $5 a minute, it is not $5 for the account as a whole; the same holds for the task budget, the per-payment maximum and the approval threshold. An empty list on the account adds no restriction. Set it with the console API (`PUT /console/v1/policies/accounts/{id}`). An agent can't approve its own requests or switch off its limits, because that takes direct database access, which it never has.

## Rules run in order

The first rule that fails gives the answer. The agent is told which rule stopped it, so it can change course instead of retrying blindly. Yes and no decisions are both recorded.

| # | Check | Rule id | HTTP |
|---|---|---|---|
| 1 | killed or revoked | `agent_killed`, `agent_revoked` | 403 |
| 2 | tool, model, payee and asset lists | `scope_tool`, `scope_model`, `scope_payee`, `asset_not_allowed` | 403 |
| 3 | AI Registry (with `--registry-enforce`) | `registry_unapproved` | 403 |
| 4 | largest single payment | `max_per_payment` | 403 |
| 5 | spend per minute | `velocity` | 429 |
| 6 | task budget | `budget_task` | 429 |
| 7 | daily budget | `budget_daily` | 429 |
| 8 | monthly budget | `budget_monthly` | 429 |
| 9 | the account's daily and monthly budgets | `account_budget_daily`, `account_budget_monthly` | 429 |
| 10 | approval threshold | `approval_threshold` | 202, waits for a person |

"May not at all" comes before "not right now", the narrower window before the wider one, and a person is asked only about a request that would otherwise go through. The asset check uses the asset the paid tool names in its 402 and runs before anything is signed; a tool that names no usable asset is refused.

## Upgrading to the real zero (migration 0017)

Run the migration, then stop every old binary (gateway, CLI, old console) before anyone writes a policy. During the deploy two things can happen:

- An old binary writes a scope with a limit of 0, which to it means "no limit". New binaries see that this scope carries no format marker, read its 0 as "no limit", and log a warning naming the agent. Saving the agent's policy again with a new binary fixes it.
- An old gateway reads a real 0 that a new binary wrote as "no limit". So don't set any limit to 0 until the old gateways are gone.

## When a person must approve

The money stays held and the request waits for a decision. After a yes, the agent sends the same request again and it runs once. An approval covers only that request, can't be swapped for something else, and expires if nobody uses it.

## One command stops an agent

New requests are refused, and so is a request already in flight that has not been charged yet: it stops at its charge, before anything is signed or sent. Running model and tool calls are cut off within about a second. You pay for what already happened, including a payment that was charged before the kill.

## Keys expire and rotate

An API key can have an expiry date, set when the agent is created or changed later; by default it never expires. A key past its date is refused with the error `key_expired`. To replace a key without downtime, rotate it: the new key is shown once, and the old key keeps working for a grace period (24 hours unless you choose otherwise), but never past its own expiry. Only one old key is kept, so rotating again ends the earlier one. Turning the key off still refuses every key at once.

Before a key runs out, the gateway warns the operator. Once a key has less than seven days left, or a request uses an old key during its grace period, every response carries the header `X-AgentGate-Key-Expires` with the end time, and the gateway logs one warning per agent per hour. The key itself is never logged. `agentgate agent list` shows each agent's expiry.

## The same rules as Cedar policies

The rules also exist as [Cedar](https://www.cedarpolicy.com) policies kept in git, in `policies/cedar/`. `--cedar-policies` runs them beside the built-in rules on every decision, and each decision records both answers.

- **Shadow mode** (the default): the built-in rules decide and a Cedar failure never affects a request. Use it for a trial. `agentgate cedar shadow` shows how often the two agree.
- **Enforce mode** (`--cedar-enforce`, or `AG_CEDAR_ENFORCE=true`): Cedar decides, for every decision, including the kill and scope checks and the tool list. The built-in rules still run and their answer is recorded beside Cedar's, so `agentgate cedar shadow` keeps measuring agreement. If Cedar fails, the request is denied with the rule `cedar_error`; the gateway never falls back to the built-in rules. A payment that Cedar allows but the built-in rules do not is refused with `cedar_no_proof`, because only the built-in rules can issue the approval a signature needs.

`--cedar-enforce` without `--cedar-policies` stops the gateway at startup. To go back to shadow mode, remove `AG_CEDAR_ENFORCE` and restart.

## Where the limits are soft

- **Account velocity and task limits apply to each agent separately.** An account's per-minute and per-task limits cap each agent's own counter; only the account's daily and monthly budgets add up all its agents. This is a decision, not an oversight.
- **Task budgets rely on the client.** The client names the task, so a hostile agent can invent a new one for each call.
- **Budget checks use an estimate.** If our price table is out of date or a request is very large, one call can occasionally land over budget. The account balance is the real ceiling.
