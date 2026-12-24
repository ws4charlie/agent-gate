# Bank rail

[中文](zh/bank.md)

An agent can ask Gate to pay a bank recipient by ACH, by domestic wire or by real-time payment (RTP). Gate checks its own policy first. Then it files the payment at the bank as a **request that waits for a human to approve it there**. Gate never sends money directly. It follows the payment through every state, writes each step to the audit trail, and handles an ACH return.

The bank is Mercury, **sandbox only** (fake money). The rail is off unless you turn it on.

## How a payment goes

```text
agent asks -> Gate policy -> Gate human (above the threshold) -> request at Mercury -> Mercury human approves -> sent -> settled
```

1. The agent calls `POST /v1/bank/payments` with `{recipient_id, amount_usd, idempotency_key, memo, method, purpose, duplicate_override}`. The amount is whole cents. `method` is `ach` (the default), `wire` or `rtp`; anything else is `400`.
2. Gate decides like any other payment, with tool `mercury/<method>`, network `<method>` and the recipient id as the payee. The agent's payee allowlist holds Mercury recipient ids. With the registry check on, each method's tool (`mercury/ach`, `mercury/wire`) needs its own approved registry entry. The allowlist, policy rules and budgets apply to every method the same way.
   - Refused: `403` (or `429` for a budget) with the rule, an audit row, nothing sent to Mercury.
   - Above the approval threshold: `202 approval_required`. A Gate human runs `agentgate approve allow <id> --by <name>`; the agent repeats the same request and the payment is filed.
   - Allowed: the money is held, the request is filed at Mercury, and the answer is `202 {payment_id, state: "awaiting_bank_approval", mercury_request_id}`.
3. A Mercury user approves or cancels the request in the Mercury dashboard. Gate polls (every 30 seconds by default) and moves the state.

The same `idempotency_key` is one payment. The same key with another method or purpose is `409 idempotency_method_conflict`, and with another `duplicate_override` it is `409 idempotency_override_conflict`. Neither makes a second payment. The payment row is created first, before any money is held, so two requests with the same key at once cannot both act: the second gets the stored answer (or `409 request_in_flight` while the first is still deciding), and the bank is not asked twice.

## States

`received` (the claim on the idempotency key, before the decision), `refused`, `awaiting_gate_approval`, `awaiting_bank_approval`, `bank_approved`, `sent`, `settled`, `cancelled`, `failed`, `returned`.

| Mercury says | Gate state | Ledger |
|---|---|---|
| request pending | `awaiting_bank_approval` | money held |
| request approved, transaction pending | `bank_approved` | held |
| transaction sent | `sent` | charged |
| transaction sent and posted | `settled` | charged |
| request cancelled or rejected, transaction cancelled, failed or blocked | `cancelled` or `failed` | hold released, budget freed |
| transaction failed or reversed after it was sent | `returned` | money credited back, budget freed |

A status Gate does not know is logged and the state is kept. Gate keeps watching a settled ACH for five days, the time an ACH return can take. A settled wire is not watched.

Once a payment can no longer come back (an ACH after those five days, a wire or RTP once settled), Gate closes its budget charge at the amount paid. The spend stays counted and nothing can free it. An RTP that was sent but never posted, whose alarm is older than 24 hours, is closed the same way, because Gate stops watching it then.

## Wire

A wire is a payment with `method: "wire"`. It needs a `purpose`, which Mercury requires for a domestic wire:

```json
{"method": "wire", "purpose": {"category": "vendor", "additional_info": "Acme Supplies"}}
```

`category` is one of Mercury's payment categories (see [Mercury's API docs](https://docs.mercury.com/)). `additional_info` is required for `vendor`, `contractor` and `other`. A wire without a valid `purpose` is `400`, and so is a `purpose` on an ACH. The recipient must have domestic wire details at Mercury.

To turn wire on, approve its own registry entry:

```bash
agentgate registry add tool mercury/wire --owner <team> --purpose "Domestic wire through Mercury" --status approved
```

and put `mercury/wire` in the agent's tools. An agent that may use `mercury/ach` cannot wire.

After the request is filed a wire goes through the same states. These differ:

- A wire has no return window. Once it is `settled` Gate stops watching it and a late status changes nothing.
- A wire that fails, is blocked or is reversed before it is sent ends `failed`. After it was sent, it ends `returned` and the money is credited back.
- `simulate-return` is refused for a wire. A bad ending comes from the bank.

States that cannot occur for a wire: `returned` from `settled` (the only way to `returned` is from `sent`). Every other state can occur.

**Known trade-off:** because Gate stops watching a wire once it is `settled`, a wire that fails or is recalled after that is not detected. It needs a manual check at the bank.

## When the bank gives no clear answer

**The timeout rule.** A request to Mercury that gets no clear answer (a timeout, a 5xx, a dropped connection, a crash) is never read as "not paid" and never sent by another method. Every request carries its idempotency key (`ag-<payment id>`) in the external memo, which Mercury returns when it is looked up. The payment is marked unconfirmed before the request leaves, with a `submit_attempt` event in its chain, so a crash cannot lose the mark and a first attempt whose outcome is unknown leaves a trace, and the mark is cleared only by a clear answer or by finding the request. While it is set, `agentgate bank show` says so and the money stays held. On the next poll Gate asks Mercury for the request by its tag:

- **Found:** exactly one request has the tag. The payment goes on from there.
- **Not found:** Gate sends the same request again, under the same key and by the same method, so Mercury cannot take it twice.
- **Not sure:** a request that looks like it (same method, recipient and amount) but has no tag is never adopted. Two requests with the tag, or a lookup that fails, are never guessed at either. The payment stays held and nothing is sent. For a look-alike and for two matches an alarm is raised; a lookup that fails is tried again on the next poll.
- **Refused after an unclear answer:** if Mercury refuses the resend with a 4xx, the first request may already be there, so the payment is not failed. It stays held and an alarm is raised. Only a refusal of a first, clean attempt ends the payment `failed`.
- **Too long:** a payment unconfirmed for more than 15 minutes raises an alarm.

One sender files a payment's request at a time (a lease on the payment, given back only by its holder), so the request that created it and the poller cannot both send. A send is cut after 45 seconds and is not retried inside the Mercury client; the lease lasts the send timeout plus 30 seconds. Two payments can never share a Mercury request. A payment that has an alarm is asked about at most every ten minutes. After the bank has refused a resend (`rejected_after_unclear`) nothing more is ever sent for that payment, whatever other alarm follows.

**Ending a held payment by hand.** A person who has looked at the payment at the bank runs `agentgate bank resolve <payment_id> --adopt <mercury_request_id> --by <name>` or `--fail --by <name>`. `--adopt` reads the request and refuses it unless its method, recipient and amount match the payment and it carries no other payment's tag. `--fail` ends the payment `failed` and frees its hold. Both are written to the chain and the audit as `human:<name>`.

**The first live RTP.** Before relying on the lookup for an RTP, confirm that Mercury accepts and returns `externalMemo` for one: it was checked on an ACH and a wire request in the sandbox, not on an RTP, because the sandbox completes none. Until it is confirmed, an unconfirmed RTP ends in an alarm for a human.

**The tag is visible to the recipient.** It travels in `externalMemo`, which Mercury shows to the payee, so the recipient sees `ag-<payment id>` on the payment. It holds no other data. It was checked in the sandbox that Mercury accepts it and returns it on an ACH and on a wire request.

**Payments filed before requests carried a tag.** Until the tag existed, an ACH or wire request had no tag and no mark. A payment that was waiting for its request when the tag was introduced is marked untagged. Gate cannot look it up, so it never resends it and never adopts a look-alike: it is held with the alarm `untagged_payment`, and a person ends it with `agentgate bank resolve`. This applies to existing rows only. Gate also marks such rows when it starts, for a payment an older binary made after the migration ran; the marking is idempotent and touches only a payment with no tag history.

What differs by method stays as it was. An ACH keeps its return window. After it was sent, a failed or reversed ACH or wire still ends `returned` with a refund (the "no refund after sent" rule and its alarms are RTP's only).

## Real-time payments (RTP)

An RTP is a payment with `method: "rtp"`: tool `mercury/rtp`, network `rtp`, its own registry entry, and the same allowlist, budget and approval rules as the others. It takes no `purpose`. It shares the wire flow but not its assumptions: it settles at once and cannot be undone, so Gate reads its states in the strictest way.

**What it needs.** The paying account must be one at Mercury's partner bank for RTP (Column N.A.): Mercury reports it as `canSendRealTimePayments` on the account. And the recipient's bank must take RTP or FedNow. Gate reads the account flag when it starts (the log says `mercury rtp eligibility`) and again when the answer is ten minutes old. If it cannot refresh the answer, the last one holds for at most an hour, and then the flag counts as unknown. When the flag is false, `rtp` stays registered but a request is refused with `403 rtp_not_eligible`: nothing is held and Mercury is not called. When the flag is unknown, the answer is `503 rtp_eligibility_unknown`. Eligibility is checked again right before an approved RTP is filed; if the account has lost it, the payment ends `failed` with the rule `rtp_not_eligible`. If Mercury refuses a request with a 4xx, for example because the recipient's bank takes neither, the payment ends `failed` with the rule `rtp_refused`.

**The timeout rule.** It is the one rule for every method (ACH, wire and RTP): see "When the bank gives no clear answer" above. For an RTP it matters most, because the money cannot be called back.

**States.** The same as a wire up to `sent`: a failure before it is sent ends `failed`. After that:

- `sent` and `settled` are final: there is no return window and `simulate-return` is refused.
- If Mercury reports the payment as failed, reversed, blocked or cancelled after it was sent, or reports its request as rejected or cancelled, Gate does not refund, does not change the state and does not fail it. It raises an alarm once: the log says `ALARM`, the chain gets a note, the audit row says `bank_alarm` and the payment's alarm column says what (`agentgate bank list` and `show` show it). A person checks it at the bank.
- A settled RTP is still watched for 24 hours, for the alarm only. A sent payment that has an alarm is not polled once that window has passed.
- Cannot occur for an RTP: `returned`.

**An alarm changes nothing but the flag.** The alarm codes are `after_sent`, `request_rejected_after_sent`, `request_cancelled_after_sent`, `unmatched_candidate`, `ambiguous_lookup`, `unconfirmed_timeout` and `rejected_after_unclear`.

**The sandbox may not support RTP.** Mercury's documentation does not promise that an RTP completes in the sandbox. If it does not, the rules and the state mapping are covered by automated tests, and the live account is checked when it is open.

Each state change and its money (the hold, the debit, the release or the refund, and the budget) commit in one database transaction, so a crash leaves both or neither. The regular reconciler never touches the hold of a payment that is not final; only the bank poller settles or releases it.

Every state change writes one row to `bank_payment_events` (an append-only chain: payment, sequence, from, to, who, details) and one audit row, in the same transaction. The chain shows who asked, the amount and payee, the policy verdict and rule, the Gate approver, the Mercury reviewers and the final state. Read it with:

```bash
agentgate bank list
agentgate bank show <payment_id>
```

## Turn it on

```bash
export AG_MERCURY_TOKEN=...         # the sandbox token, from the environment only
export AG_MERCURY_ACCOUNT=<checking account id>
agentgate registry add tool mercury/ach --owner <team> --purpose "ACH through Mercury" --status approved   # and mercury/wire for wires, see Wire
agentgate serve --mercury           # or AG_MERCURY=true
```

Other settings: `--mercury-base-url` (`AG_MERCURY_BASE_URL`, default the sandbox), `--mercury-poll` (`AG_MERCURY_POLL`, default 30s), `--mercury-proxy` (`AG_MERCURY_PROXY`, see below). The log says `mercury bank rail on (sandbox)`. Without `--mercury` the route answers 404 and nothing else changes.

The token is never logged or stored. It should be a Mercury token that can request payments but not send them directly.

## The 24-hour duplicate guard

Mercury blocks a payment when the same account sent the same amount to the same recipient by the same method in the last 24 hours. A new idempotency key does not get around it. On the request path (what Gate uses) the check runs when the request is created, not when it is approved. Mercury refuses it with a 4xx, which Gate records as `bank_refused` (the payment ends `failed` and the hold is freed).

A deliberate repeat skips the check with Mercury's `duplicateCheckOverride`. Gate passes it only for a payment a Gate human approved, and records it in the audit. To ask for it, send `duplicate_override: true`:

- A payment with the override always waits for a Gate human, whatever the amount and the approval threshold. Any Gate human can approve it, with `agentgate approve allow <id> --by <name>` or in the console. The agent cannot.
- The approver sees why it waits: the approval's reason says `duplicate_override` (`agentgate approve list` shows it).
- The override is part of the payment. An approval given without it cannot file a payment with it, and the other way round. The same key with another override value is `409 idempotency_override_conflict`.
- Gate sends `duplicateCheckOverride` to Mercury only when it files the approved payment.
- The audit shows it. The decision row reads `require_approval` with the rule `duplicate_override`, and a second row records the approval. The `approval_required` event carries the same rule, and every event in the payment's chain shows `duplicate_override: true`, with the Gate approver. `agentgate bank list` and `show` show it too.

A weekly payment of the same amount is outside the window and needs no override.

## What the sandbox showed

- An approved ACH stays `pending` at Mercury, so Gate holds it at `bank_approved`. It never reached `sent` or `settled`.
- An approved domestic wire failed at Mercury with a generic error. Gate mapped it to `failed` and released the hold.
- The 24-hour guard did not fire for a second request while the first was still pending.
- An ACH request filed through Gate with the tag was accepted, and Mercury returned the tag as the request's memo.
- A wire request filed through Gate with the tag in `externalMemo` was accepted, and Mercury returned the tag as the request's memo.
- The sandbox account reports `canSendRealTimePayments: true`, but Mercury refused an RTP to the sandbox's RTP test recipient ("the recipient's routing number does not support real-time payments"). Gate ended it `failed` with the rule `rtp_refused` and freed the hold. No RTP completed in the sandbox.

So `sent` and `settled` are covered by automated tests only.

## Two demos

`scripts/bank-demo.sh` runs them against the sandbox. It needs `DATABASE_URL`, the token, `AG_MERCURY_ACCOUNT` and `DEMO_RECIPIENT_ID` (an ACH recipient in that sandbox). With `DEMO_WIRE_RECIPIENT_ID` (a recipient with domestic wire details) it also runs a wire: above the approval threshold, a Gate human approves, then it is filed with its purpose.

- **Demo A, a normal ACH.** A $1 payment passes policy, is filed at Mercury, and stops at `awaiting_bank_approval`. The script prints that it is waiting for approval in the Mercury dashboard and exits 0 if nobody approves. Gate carries on by itself once someone does: `sent`, then `settled`.
- **Demo B, over the limit.** A $150 payment for an agent with a $100 daily limit is refused at once (`budget_daily`), with an audit row and no call to Mercury.

## The two-person rule

Mercury does not let the user who created an API token approve that token's requests. Someone else with approval rights must do it. The sandbox organisation has one user today, so a demo payment cannot be approved yet. In production the organisation needs a second Mercury user with approve rights, added when the account is opened: without one a bank-side approval cannot finish. Until then a payment waits at `awaiting_bank_approval`, which is the point of the design: the agent cannot move money alone.

## The simulated return

A real ACH return is found by the poller: Mercury reports the transaction as reversed or failed after it was sent, and Gate moves the payment to `returned`, credits the money back and frees the budget.

**The sandbox cannot produce a return, so this step is simulated.** `agentgate bank simulate-return <payment_id> [--code R01]` runs the same code the poller uses, with the actor `simulated-return`. It works only on a sent or settled ACH payment (a wire is refused), and only on a payment whose own record says it was made on the sandbox. Each payment stores the bank it was made on, so a payment from a production gateway can never be simulated back.

## Production notes

**IP allowlist.** Mercury asks for the source IP on the token's allowlist only for direct send (`createTransaction`), which skips approval. Gate uses the request path (`request-send-money`), whose control is the approval in Mercury, and it needs no fixed egress IP. So no proxy is needed. `AG_MERCURY_PROXY` matters only if Gate ever moves to direct send. Confirm it in production against the real token and the endpoints Gate actually calls.

**Second approver.** Production needs a second Mercury user with approve rights, as above.

**Deploying.** Drain the old binary before migrations `0023` and `0024` run: a gateway that does not tag its requests must not keep creating ACH or wire payments after the migration. If one does, the payments it leaves have no tag history. Gate marks those rows when it starts (see above), and they are held with an alarm until a person resolves them.

Moving off the sandbox is a deliberate change: the base URL is set on purpose, the log then says `NOT the sandbox`, and `simulate-return` stays refused.
