package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/bank"
	"github.com/ws4charlie/agent-gate/internal/ledger"
)

// mercuryFlags are the gateway flags and env vars of the bank rail. The token
// is read from the environment only (AG_MERCURY_TOKEN):
// a flag would show up in the process list.
type mercuryFlags struct {
	on                      *bool
	baseURL, account, proxy *string
	poll                    *time.Duration
}

func addMercuryFlags(c *common) mercuryFlags {
	return mercuryFlags{
		on:      c.fs.Bool("mercury", envBool("AG_MERCURY"), "turn on the Mercury bank rail (ACH and wire): POST /v1/bank/payments and the poller (default $AG_MERCURY, off; sandbox only)"),
		baseURL: c.fs.String("mercury-base-url", envOr("AG_MERCURY_BASE_URL", bank.SandboxBaseURL), "Mercury API base URL (default $AG_MERCURY_BASE_URL, the sandbox)"),
		account: c.fs.String("mercury-account", os.Getenv("AG_MERCURY_ACCOUNT"), "Mercury checking account id payments are paid from (default $AG_MERCURY_ACCOUNT)"),
		proxy:   c.fs.String("mercury-proxy", os.Getenv("AG_MERCURY_PROXY"), "egress proxy URL for Mercury calls (default $AG_MERCURY_PROXY; empty: direct)"),
		poll:    c.fs.Duration("mercury-poll", envDuration("AG_MERCURY_POLL", 30*time.Second), "how often to ask Mercury about payments that are not final (default $AG_MERCURY_POLL, 30s)"),
	}
}

func envDuration(k string, d time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return d
}

// newBankService wires the bank rail for the gateway.
func newBankService(f mercuryFlags, pool *pgxpool.Pool, led *ledger.Postgres, ag *agents.Store, q *approval.Queue, log *slog.Logger) (*bank.Service, error) {
	rail, err := bank.NewMercury(bank.MercuryConfig{BaseURL: *f.baseURL, AccountID: *f.account, Token: os.Getenv("AG_MERCURY_TOKEN"), Proxy: *f.proxy})
	if err != nil {
		return nil, fmt.Errorf("--mercury: %w (set AG_MERCURY_TOKEN and --mercury-account)", err)
	}
	env := "production"
	if bank.IsSandbox(*f.baseURL) {
		env = "sandbox"
	}
	// Payments an older binary left after the migration (no tag history) are marked, once, at start.
	mctx, mcancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer mcancel()
	store := bank.NewStore(pool)
	if n, err := store.MarkUntagged(mctx); err != nil {
		log.Warn("bank: could not mark untagged payments", "err", err)
	} else if n > 0 {
		log.Warn("bank: payments with no tag history are held with an alarm until resolved (agentgate bank resolve)", "count", n)
	}
	// Say at start whether real-time payments are possible on this account.
	ectx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if ok, err := rail.CanSend(ectx, bank.MethodRTP); err != nil {
		log.Warn("mercury rtp eligibility unknown; real-time payments are refused until it can be read", "err", err)
	} else {
		log.Info("mercury rtp eligibility", "can_send_real_time_payments", ok)
	}
	return &bank.Service{Env: env, Store: store, Rail: rail, Ledger: led, Charges: ag, Approvals: q.Store, Log: log}, nil
}

// bankCmd: bank list | show <payment_id> | simulate-return <payment_id> [--code R01].
func bankCmd(ctx context.Context, args []string, stdout io.Writer) error {
	const subs = "list | show <payment_id> | simulate-return <payment_id> [--code R01] | resolve <payment_id> (--adopt <mercury_request_id> | --fail) --by <name>"
	if len(args) == 0 {
		return errors.New("bank: need " + subs)
	}
	sub, rest := args[0], args[1:]
	var pos []string
	for len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		pos, rest = append(pos, rest[0]), rest[1:]
	}
	want := map[string]int{"list": 0, "show": 1, "simulate-return": 1, "resolve": 1}
	n, ok := want[sub]
	if !ok {
		return fmt.Errorf("bank: unknown subcommand %q (want %s)", sub, subs)
	}
	if len(pos) != n {
		return fmt.Errorf("bank %s: need %d id argument(s)", sub, n)
	}
	c := newCommon("bank " + sub)
	code := c.fs.String("code", "R01", "ACH return code to record (simulate-return; ACH payments only: a wire has no return window)")
	base := c.fs.String("mercury-base-url", envOr("AG_MERCURY_BASE_URL", bank.SandboxBaseURL), "Mercury API base URL; simulate-return is refused unless it is the sandbox")
	limit := c.fs.Int("limit", 50, "how many payments to list (list)")
	adopt := c.fs.String("adopt", "", "resolve: the Mercury request id that is this held payment's (its method, recipient and amount must match)")
	failIt := c.fs.Bool("fail", false, "resolve: end this held payment as failed and free its hold")
	by := c.fs.String("by", "", "resolve: who is deciding (default $AG_APPROVER, else the OS user)")
	acct := c.fs.String("mercury-account", os.Getenv("AG_MERCURY_ACCOUNT"), "resolve --adopt: the Mercury account the request is on (default $AG_MERCURY_ACCOUNT)")
	if err := c.fs.Parse(rest); err != nil {
		return err
	}
	if sub == "simulate-return" && !bank.IsSandbox(*base) {
		return errors.New("bank simulate-return: refused, the Mercury base URL is not the sandbox; a real return comes from the bank")
	}
	_, pool, err := c.open(ctx, rest)
	if err != nil {
		return err
	}
	defer pool.Close()
	st := bank.NewStore(pool)
	switch sub {
	case "list":
		ps, err := st.List(ctx, *limit)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "PAYMENT\tMETHOD\tSTATE\tAMOUNT\tRECIPIENT\tMERCURY REQUEST\tRULE\tCREATED\tOVERRIDE")
		for _, p := range ps {
			fmt.Fprintf(tw, "%s\t%s\t%s\t$%s\t%s\t%s\t%s\t%s\t%s\n", p.ID, p.Method.Norm(), stateMark(p), p.Amount, p.RecipientID, p.RequestID, p.Rule, p.CreatedAt.UTC().Format(time.RFC3339), overrideMark(p))
		}
		return tw.Flush()
	case "show":
		p, err := st.Get(ctx, pos[0])
		if err != nil {
			return fmt.Errorf("bank show: no payment %q", pos[0])
		}
		evs, err := st.Events(ctx, p.ID)
		if err != nil {
			return err
		}
		purpose := ""
		if p.Untagged {
			purpose += "untagged  filed before requests carried a tag: it cannot be looked up, so nothing is resent; resolve it by hand\n"
		}
		if p.SubmitUnconfirmed {
			purpose += "submission unconfirmed: the bank gave no clear answer; the payment stays held and Gate asks the bank before anything is sent again\n"
		}
		if p.DuplicateOverride {
			purpose += "override  duplicate_override (Mercury's 24-hour guard is skipped; filed only after a Gate approval)\n"
		}
		if p.Alarm != "" {
			at := ""
			if p.AlarmAt != nil {
				at = " at " + p.AlarmAt.UTC().Format(time.RFC3339)
			}
			purpose += "ALARM     " + p.Alarm + at + ": a person has to check this payment at the bank; nothing was changed\n"
		}
		if !p.Purpose.IsZero() {
			purpose += fmt.Sprintf("purpose   %s %s\n", p.Purpose.Category, p.Purpose.AdditionalInfo)
		}
		fmt.Fprintf(stdout, "payment   %s\nmethod    %s\n%sstate     %s\nagent     %s\namount    $%s\nrecipient %s\nmercury   request %s txn %s\nhold      %s\n\n",
			p.ID, p.Method.Norm(), purpose, p.State, p.AgentID, p.Amount, p.RecipientID, dash(p.RequestID), dash(p.TxnID), dash(p.HoldID))
		for _, e := range evs {
			from := string(e.From)
			if from == "" {
				from = "-"
			}
			fmt.Fprintf(stdout, "%2d  %s  %s -> %s  by %s  %s\n", e.Seq, e.At.UTC().Format("15:04:05"), from, e.To, e.Actor, e.Detail)
		}
		return nil
	case "resolve":
		who := approver(*by)
		if who == "" {
			return errors.New("bank resolve: cannot tell who you are; pass --by")
		}
		svc := &bank.Service{Store: st, Ledger: ledger.New(pool), Charges: agents.NewStore(pool)}
		if *adopt != "" { // reading the request needs the bank
			rail, err := bank.NewMercury(bank.MercuryConfig{BaseURL: *base, AccountID: *acct, Token: os.Getenv("AG_MERCURY_TOKEN")})
			if err != nil {
				return fmt.Errorf("bank resolve --adopt: %w (set AG_MERCURY_TOKEN and --mercury-account)", err)
			}
			svc.Rail = rail
		}
		p, err := svc.Resolve(ctx, pos[0], *adopt, *failIt, who)
		if err != nil {
			return fmt.Errorf("bank %w", err)
		}
		fmt.Fprintf(stdout, "payment %s is now %s (resolved by %s)\n", p.ID, p.State, who)
		return nil
	default: // simulate-return
		led := ledger.New(pool)
		svc := &bank.Service{Store: st, Ledger: led, Charges: agents.NewStore(pool)}
		p, err := svc.Return(ctx, pos[0], *code, "simulated-return")
		if err != nil {
			return fmt.Errorf("bank simulate-return: %w", err)
		}
		fmt.Fprintf(stdout, "payment %s is now %s (simulated ACH return %s; the sandbox cannot produce a real one)\n", p.ID, p.State, *code)
		return nil
	}
}

// overrideMark is the list column for duplicate_override.
func overrideMark(p bank.Payment) string {
	if p.DuplicateOverride {
		return "yes"
	}
	return "-"
}

// stateMark is the state, with a note when the bank has not confirmed the request.
func stateMark(p bank.Payment) string {
	st := string(p.State)
	if p.SubmitUnconfirmed {
		st += "(unconfirmed)"
	}
	if p.Alarm != "" {
		st += "(ALARM)"
	}
	return st
}
