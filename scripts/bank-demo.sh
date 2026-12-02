#!/usr/bin/env bash
# Bank rail demo against Mercury's SANDBOX (fake money). Needs a Postgres
# (DATABASE_URL) and these in the environment:
#   AG_MERCURY_TOKEN                         the sandbox token; never printed here
#   AG_MERCURY_ACCOUNT                       checking account id to pay from
#   DEMO_RECIPIENT_ID                        an ACH recipient id in that sandbox org
#   DEMO_WIRE_RECIPIENT_ID                   optional: a recipient with domestic wire details; turns on Demo W
# Optional: DEMO_WAIT (seconds to wait for a human at Mercury, default 60),
#           DEMO_PORT (default 18095).
#
# Demo A: a normal ACH. Gate allows it, files it at Mercury, and it waits for a
#         human to approve it in the Mercury dashboard. Exits 0 if nobody does.
# Demo B: an ACH over the agent's limit. Refused on the spot, audit row, no call to Mercury.
# Demo W: a domestic wire (only with DEMO_WIRE_RECIPIENT_ID). Above the agent's approval
#         threshold, so a Gate human approves it (the script does it as "demo"), then it is
#         filed at Mercury with its purpose and waits for approval there, like Demo A.
# Demo C: runs only if A was approved and sent: a simulated ACH return.
set -euo pipefail
cd "$(dirname "$0")/.."

: "${DATABASE_URL:?set DATABASE_URL}"
: "${AG_MERCURY_ACCOUNT:?set AG_MERCURY_ACCOUNT}"
: "${DEMO_RECIPIENT_ID:?set DEMO_RECIPIENT_ID}"
[ -n "${AG_MERCURY_TOKEN:-}" ] || { echo "set AG_MERCURY_TOKEN (sandbox token)"; exit 1; }
WIRE_RCPT=${DEMO_WIRE_RECIPIENT_ID:-}
WAIT=${DEMO_WAIT:-60}
PORT=${DEMO_PORT:-18095}
WORK=$(mktemp -d)
trap 'kill "${GW:-}" 2>/dev/null || true; rm -rf "$WORK"' EXIT
AG="$WORK/agentgate"
go build -o "$AG" ./cmd/agentgate

"$AG" migrate >/dev/null
# The registry check is on in this demo, so the rail's tool must be approved.
"$AG" registry add tool mercury/ach --owner demo --purpose "ACH through Mercury sandbox" --status approved >/dev/null

[ -z "$WIRE_RCPT" ] || "$AG" registry add tool mercury/wire --owner demo --purpose "Domestic wire through Mercury sandbox" --status approved >/dev/null

ACCT=$("$AG" account create --name "bank-demo-$$")
"$AG" account deposit --account "$ACCT" --amount 1000 >/dev/null
TOOLS=mercury/ach PAYEES=$DEMO_RECIPIENT_ID
[ -z "$WIRE_RCPT" ] || { TOOLS=mercury/ach,mercury/wire; PAYEES=$DEMO_RECIPIENT_ID,$WIRE_RCPT; }
KEY=$("$AG" agent create --account "$ACCT" --name "bank-demo-$$" --models '*' --tools "$TOOLS" \
  --payees "$PAYEES" --daily 100 --approval-over 50 2>/dev/null)

AG_LISTEN="127.0.0.1:$PORT" "$AG" serve --mercury --mercury-poll 5s --registry-enforce >"$WORK/gateway.log" 2>&1 &
GW=$!
for _ in $(seq 50); do curl -fs "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 && break; sleep 0.2; done

pay() { # amount idempotency-key
  curl -s -X POST "http://127.0.0.1:$PORT/v1/bank/payments" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
    -d "{\"recipient_id\":\"$DEMO_RECIPIENT_ID\",\"amount_usd\":\"$1\",\"idempotency_key\":\"$2\",\"memo\":\"bank demo\"}"
}
wire() { # amount idempotency-key
  curl -s -X POST "http://127.0.0.1:$PORT/v1/bank/payments" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
    -d "{\"recipient_id\":\"$WIRE_RCPT\",\"amount_usd\":\"$1\",\"idempotency_key\":\"$2\",\"memo\":\"bank demo\",\"method\":\"wire\",\"purpose\":{\"category\":\"vendor\",\"additional_info\":\"bank demo\"}}"
}
field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }

echo "== Demo A: a normal \$1.00 ACH"
A=$(pay 1.00 "demo-a-$$-$(date +%s)")
echo "$A"
PID=$(echo "$A" | field payment_id)
[ -n "$PID" ] || { echo "no payment id; gateway log:"; cat "$WORK/gateway.log"; exit 1; }

echo
echo "== Demo B: a \$150 ACH, over this agent's \$100 daily limit"
pay 150 "demo-b-$$-$(date +%s)"
echo
if [ -n "$WIRE_RCPT" ]; then
  # Mercury blocks the same amount to the same recipient by the same method within 24 hours.
  # Amounts used in the last 24 h are kept in a state file, and each run picks one not on it
  # (above the $50 threshold, and with Demo A's $1 inside the $100 daily limit).
  USED="${XDG_STATE_HOME:-$HOME/.local/state}/agentgate/bank-demo-wire-amounts"
  mkdir -p "$(dirname "$USED")"; touch "$USED"
  NOW=$(date +%s)
  awk -v now="$NOW" 'now - $1 < 86400' "$USED" >"$USED.tmp" && mv "$USED.tmp" "$USED"
  while :; do
    CENTS=$((5100 + (RANDOM * 32768 + RANDOM) % 4800))
    WAMT="$((CENTS / 100)).$(printf '%02d' $((CENTS % 100)))"
    grep -q " $WAMT\$" "$USED" || break
  done
  echo "$NOW $WAMT" >>"$USED"
  WKEY="demo-w-$$-$(date +%s)"
  echo
  echo "== Demo W: a \$$WAMT domestic wire, above the \$50 approval threshold"
  W=$(wire "$WAMT" "$WKEY")
  echo "$W"
  AID=$(echo "$W" | field approval_id)
  if [ -n "$AID" ]; then
    echo "-- a Gate human approves it, and the agent repeats the same request"
    "$AG" approve allow "$AID" --by demo
    W=$(wire "$WAMT" "$WKEY")
    echo "$W"
    echo "   (the 24-hour duplicate check at Mercury runs when the request is filed, not at approval)"
  fi
fi
"$AG" bank list

echo
echo "== Waiting up to ${WAIT}s for a human to approve request $(echo "$A" | field mercury_request_id) in the Mercury sandbox dashboard"
end=$((SECONDS + WAIT))
state=awaiting_bank_approval
while [ $SECONDS -lt $end ]; do
  state=$("$AG" bank show "$PID" | awk '$1=="state"{print $2}')
  case "$state" in sent|settled|cancelled|failed|returned) break ;; esac
  sleep 5
done
echo "state: $state"
"$AG" bank show "$PID"

case "$state" in
  sent|settled)
    echo
    echo "== Demo C: simulated ACH return (the sandbox cannot produce a real one)"
    "$AG" bank simulate-return "$PID" --code R01
    "$AG" bank show "$PID"
    "$AG" account balance --account "$ACCT" ;;
  awaiting_bank_approval)
    echo
    echo "waiting for Mercury approval in the dashboard: nobody approved in ${WAIT}s. Gate keeps tracking it while the gateway runs."
    echo "(The token's own user cannot approve; a second Mercury user is needed. See docs/bank.md.)" ;;
esac
exit 0
