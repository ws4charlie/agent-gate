# Cards

[中文](zh/cards.md)

The card side is the **buying** side of the same Mercury account: the company pays for API credits, cloud and software with Mercury cards. Gate keeps three things apart: **issuing** a card, **controlling spend**, and **reconciling** it afterwards.

Mercury is **sandbox only** (fake money) for now. The card side is off unless you turn it on.

```text
issue / register  ->  before the purchase (Gate)  ->  at the swipe (Mercury)  ->  after the spend (reconcile)
```

## Which cards, and who issues them

| Kind | What it is | Who issues it | How Gate gets it |
|---|---|---|---|
| `debit_virtual` | A regular virtual debit card | Gate, through Mercury's API (`issued_by: gate_api`) | `agentgate card issue` |
| `agent_card` | Mercury's separate Agent Card product | A **person**, in Mercury's dashboard or app (`issued_by: person`) | `agentgate card register` |

An agent cannot create an Agent Card, raise its limit or unfreeze it, and neither can Gate. Gate only **registers** an existing card: it reads the card back from Mercury and refuses a card whose type is not the kind you claimed. No code path issues an Agent Card or changes any card's limit, freeze or status at Mercury.

For each card Gate stores the Mercury card id, the **last four digits**, the kind, who issued it, the status and Mercury's limit **as read back**. **Never** the full number, the CVV or the expiry: Mercury hands those out only through a separate reveal call, which Gate never makes. A test reads every card table and the log and fails if a card number, CVV or expiry is in any of them.

```bash
agentgate card issue --name "api credits" --account <gate account> --idempotency-key <key> --limit-usd 500 --period month
agentgate card register <mercury_card_id> --kind agent_card --account <gate account>
agentgate card list
```

The idempotency key is required: running `issue` again with the same key returns the first card and never creates a second. If an attempt was lost without an answer, Gate cannot know whether Mercury made a card, so a retry with that key is refused: look for the card in Mercury and `register` it, or use a new key. `register` also refuses a card that is not on the configured Mercury account.

Issuing is refused unless the Mercury base URL is the sandbox, until production is turned on deliberately. The cardholder is `--user-id` (or `$AG_MERCURY_CARD_USER`); with neither, Gate uses the organisation's only user, and never creates one.

## Three layers of spend control

They are different layers. Do not read one as the other.

### 1. Before the purchase: Gate

When Gate itself starts a purchase, the agent asks first: `POST /v1/card/purchases` with `{card_id, amount_usd, merchant, purpose, idempotency_key}`. Gate decides like any other payment: tool `mercury/card`, network `card`, the **merchant** as the payee, then the registry, policy, budget, and a Gate human above the approval threshold.

- Refused: `403` (or `429` for a budget or Gate's card limit), with the rule and an audit row.
- Above the threshold: `202 approval_required`. A person runs `agentgate approve allow <id> --by <name>` and the agent repeats the same request.
- Allowed: `200` with the purchase in state `expected`. Gate **records the expected spend** against the agent's budget and moves no money. The swipe happens somewhere else.

There is no second-user bank approval for a card purchase. That step belongs to ACH and is not used here.

### 2. At the swipe: Mercury

When the card is used, **Mercury** enforces the card's own limit and merchant rules. For an Agent Card a person sets the limit, per day, week or month. Gate cannot see or stop an individual swipe.

Before a purchase Gate re-reads the card's status from Mercury when its stored status is older than five minutes. A freeze made inside that window, or while Mercury cannot be reached, is not seen by Gate; Mercury itself still declines the swipe.

Gate can hold its own per-card limit (`--gate-limit-usd` with `--gate-period`). That is **a Gate policy number**: it caps what Gate will approve for the card in a period. It is not a block on swipes. Registering a card and setting a Gate limit does not mean Gate can stop every swipe.

### 3. After the spend: reconcile

The reconciler reads the account's card transactions from Mercury (every five minutes in the gateway, or `agentgate card reconcile` once). It matches each swipe to a purchase Gate approved by **card, amount and time window**, plus the **merchant** when Mercury gives one. Each result goes to an append-only event chain with an audit row:

| Result | Meaning |
|---|---|
| `matched` | The swipe belongs to an approved purchase. The budget charge is closed at the real amount. |
| `unmatched` | A swipe Gate never approved. This is the alert: it is logged as a warning and listed by `agentgate card unmatched`. A swipe on a card Gate never registered is recorded too, with its own alert and count. |
| purchase still `expected` | No swipe yet. It waits for seven days, then moves to `expired` and its budget estimate is given back. |

Only one reconciler runs at a time (a database lock), and a swipe that was matched is never changed to another purchase.

Two purchases of the same amount are matched one each, oldest first, and the merchant breaks a tie. A swipe after the window ended is `unmatched`, not a late match.

## Turn it on

```bash
export AG_MERCURY_TOKEN=...          # from the environment only
export AG_MERCURY_ACCOUNT=<checking account id>
agentgate registry add tool mercury/card --owner <team> --purpose "Company purchases by card" --status approved
agentgate serve --cards              # or AG_CARDS=true
```

Other settings: `--card-base-url` (`AG_MERCURY_BASE_URL`, default the sandbox), `--card-account`, `--card-reconcile` (`AG_CARD_RECONCILE`, default 5m). Without `--cards` the routes answer 404 and nothing else changes. The token is never logged or stored, and an error from Mercury is reduced to its HTTP status and error code before it is shown or logged.

`--cards` with a base URL that is not the sandbox refuses to start unless `AG_CARDS_PRODUCTION=true` says it is meant.

Each purchase has a zero-amount marker hold, because the budget charge and the approval both hang on a hold. It is made through the ledger like any hold, reserves no money and changes no balance. The ledger's own reconciler leaves it alone while the purchase is open, so a late swipe is still counted in the budget.

A purchase never waits forever. A denied approval makes it `refused`, an expired approval or an approval lost in a crash makes it `failed`, and a request that vanished before its decision is `failed` after five minutes. Asking again with the same key says which (`403`, `409`, or `410` for a purchase that expired with no swipe). An idempotency key belongs to one agent: another agent sending the same key gets its own decision.

## What the sandbox can and cannot show

| | Sandbox |
|---|---|
| Issue a virtual debit card through the API, read it back, store last four and limit | Can, **with a token that has card scope** |
| Register a person-made Agent Card | Can, with the same scope |
| Gate's pre-purchase decision, approval, budget, audit | Can: it does not need Mercury |
| Read the account's card transactions | Can, but the sandbox has none |
| A real card swipe, and the webhook for it | **Cannot** |

The matcher is therefore proved with `Fake` tests: a match, an unmatched swipe, a purchase with no swipe yet, two purchases of the same amount. On 2026-12-01 the sandbox token in use answered `403 tokenNotInScope` to issuing, reading cards and listing users, so the issuing step has not run against the sandbox: the token needs card scope first.

## What January's live run will verify

The webhook receiver is out of scope here. **January, live**, with real bills:

- one real card purchase: Gate's pre-purchase check when Gate starts it, Mercury's limit at the swipe, and the swipe matched back to the purchase and the audit chain;
- a swipe nobody asked Gate about, to see the `unmatched` alert fire;
- Mercury's real transaction shape for card spend (merchant name, amount sign, status changes), which the sandbox cannot produce;
- webhooks in place of polling;
- two things this version does not do: it does not re-check a swipe it already matched if Mercury later changes its amount or reverses it, and every pass re-reads the last 30 days of transactions, which will cost more on a busy account.
