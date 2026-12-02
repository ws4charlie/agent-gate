package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/bank"
	"github.com/ws4charlie/agent-gate/internal/card"
	"github.com/ws4charlie/agent-gate/internal/ledger"
)

// cardFlags are the gateway flags of the card side. The Mercury token is read
// from the environment only (AG_MERCURY_TOKEN): a flag would show up in the
// process list.
type cardFlags struct {
	on                *bool
	baseURL, account  *string
	reconcileInterval *time.Duration
}

func addCardFlags(c *common) cardFlags {
	return cardFlags{
		on:                c.fs.Bool("cards", envBool("AG_CARDS"), "turn on the Mercury card side: POST /v1/card/purchases and the reconciler (default $AG_CARDS, off; sandbox only)"),
		baseURL:           c.fs.String("card-base-url", envOr("AG_MERCURY_BASE_URL", bank.SandboxBaseURL), "Mercury API base URL for cards (default $AG_MERCURY_BASE_URL, the sandbox)"),
		account:           c.fs.String("card-account", os.Getenv("AG_MERCURY_ACCOUNT"), "Mercury account id the cards are on (default $AG_MERCURY_ACCOUNT)"),
		reconcileInterval: c.fs.Duration("card-reconcile", cardInterval(5*time.Minute), "how often to read Mercury's card transactions (default $AG_CARD_RECONCILE, 5m)"),
	}
}

func cardEnv(base string) string {
	if bank.IsSandbox(base) {
		return "sandbox"
	}
	return "production"
}

// newCardService wires the card side for the gateway and the CLI.
func newCardService(base, account string, pool *pgxpool.Pool, led *ledger.Postgres, ag *agents.Store, log *slog.Logger) (*card.Service, *card.Mercury, error) {
	rail, err := card.NewMercury(card.MercuryConfig{BaseURL: base, AccountID: account, Token: os.Getenv("AG_MERCURY_TOKEN")})
	if err != nil {
		return nil, nil, fmt.Errorf("cards: %w (set AG_MERCURY_TOKEN and the Mercury account)", err)
	}
	return &card.Service{Env: cardEnv(base), Store: card.NewStore(pool), Rail: rail, Ledger: led, Charges: ag, Approvals: approval.NewStore(pool),
		MercuryAccount: account, Log: log}, rail, nil
}

// cardsProductionGuard refuses the card side on a Mercury URL that is not the
// sandbox, unless AG_CARDS_PRODUCTION=true says it is meant.
func cardsProductionGuard(base string) error {
	if bank.IsSandbox(base) || envBool("AG_CARDS_PRODUCTION") {
		return nil
	}
	return fmt.Errorf("the Mercury base URL %q is not the sandbox; set AG_CARDS_PRODUCTION=true to use the card side on the live account on purpose", base)
}

func usdToCents(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%q is not an amount in dollars", s)
	}
	return int64(math.Round(v * 100)), nil
}

// cardCmd: card issue | register | list | purchases | unmatched | reconcile.
func cardCmd(ctx context.Context, args []string, stdout io.Writer) error {
	const subs = "issue --name N --account A --idempotency-key K [--limit-usd N --period day|week|month] | register <mercury_card_id> --kind agent_card|debit_virtual --account A | list | purchases | unmatched | reconcile"
	if len(args) == 0 {
		return errors.New("card: need " + subs)
	}
	sub, rest := args[0], args[1:]
	var pos []string
	for len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		pos, rest = append(pos, rest[0]), rest[1:]
	}
	want, ok := map[string]int{"issue": 0, "register": 1, "list": 0, "purchases": 0, "unmatched": 0, "reconcile": 0}[sub]
	if !ok {
		return fmt.Errorf("card: unknown subcommand %q (want %s)", sub, subs)
	}
	if len(pos) != want {
		return fmt.Errorf("card %s: need %d id argument(s)", sub, want)
	}
	c := newCommon("card " + sub)
	acct := c.fs.String("account", "", "Gate account the card belongs to (issue, register)")
	idem := c.fs.String("idempotency-key", "", "issue: a key you choose; running issue again with the same key never creates a second card")
	name := c.fs.String("name", "", "card nickname (issue)")
	limit := c.fs.String("limit-usd", "", "Mercury's own spend limit in dollars, set when the card is issued (issue)")
	period := c.fs.String("period", "month", "the interval of that limit: day, week or month (issue)")
	gateLimit := c.fs.String("gate-limit-usd", "", "Gate's own limit for purchases it approves on this card, in dollars: a policy number, not a block on a swipe (issue, register)")
	gatePeriod := c.fs.String("gate-period", "month", "the period of Gate's limit: day, week or month (issue, register)")
	kind := c.fs.String("kind", "", "register: agent_card or debit_virtual; Gate checks it against what Mercury says")
	user := c.fs.String("user-id", os.Getenv("AG_MERCURY_CARD_USER"), "Mercury user who holds the card (issue; default $AG_MERCURY_CARD_USER, else the organisation's only user)")
	base := c.fs.String("mercury-base-url", envOr("AG_MERCURY_BASE_URL", bank.SandboxBaseURL), "Mercury API base URL; issuing is refused unless it is the sandbox")
	mAcct := c.fs.String("mercury-account", os.Getenv("AG_MERCURY_ACCOUNT"), "Mercury account id (default $AG_MERCURY_ACCOUNT)")
	n := c.fs.Int("limit", 50, "how many rows to list")
	if err := c.fs.Parse(rest); err != nil {
		return err
	}
	if sub == "issue" && !bank.IsSandbox(*base) {
		return card.ErrNotSandbox
	}
	if sub == "register" || sub == "reconcile" { // the other subcommands that talk to Mercury
		if err := cardsProductionGuard(*base); err != nil {
			return fmt.Errorf("card %s: %w", sub, err)
		}
	}
	_, pool, err := c.open(ctx, rest)
	if err != nil {
		return err
	}
	defer pool.Close()
	st := card.NewStore(pool)
	switch sub {
	case "list":
		cs, err := st.Cards(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "CARD\tLAST4\tKIND\tISSUED BY\tSTATUS\tMERCURY LIMIT\tGATE LIMIT\tENV\tACCOUNT")
		for _, k := range cs {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", k.ID, k.Last4, k.Kind, k.IssuedBy, k.Status,
				limitText(k.MercuryLimitCents, k.MercuryInterval), limitText(k.GateLimitCents, k.GatePeriod), k.Env, k.AccountID)
		}
		return tw.Flush()
	case "purchases":
		ps, err := st.Purchases(ctx, *n)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "PURCHASE\tSTATE\tAMOUNT\tMERCHANT\tCARD\tRULE\tMATCHED TXN\tCREATED")
		for _, p := range ps {
			fmt.Fprintf(tw, "%s\t%s\t$%d.%02d\t%s\t%s\t%s\t%s\t%s\n", p.ID, p.State, p.AmountCents/100, p.AmountCents%100, p.Merchant, p.CardID, dash(p.Rule), dash(p.MatchedTxn), p.CreatedAt.UTC().Format(time.RFC3339))
		}
		return tw.Flush()
	case "unmatched":
		ws, err := st.Swipes(ctx, true, *n)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "TRANSACTION\tCARD\tAMOUNT\tMERCHANT\tSWIPED\tFIRST SEEN")
		for _, w := range ws {
			fmt.Fprintf(tw, "%s\t%s\t$%d.%02d\t%s\t%s\t%s\n", w.TxnID, w.CardID, w.Cents/100, w.Cents%100, w.Merchant, w.SwipedAt.UTC().Format(time.RFC3339), w.FirstSeen.UTC().Format(time.RFC3339))
		}
		return tw.Flush()
	}

	// issue, register and reconcile talk to Mercury.
	svc, rail, err := newCardService(*base, *mAcct, pool, ledger.New(pool), agents.NewStore(pool), slog.New(slog.NewTextHandler(stdout, nil)))
	if err != nil {
		return err
	}
	gl, err := gateLimitFrom(*gateLimit, *gatePeriod)
	if err != nil {
		return err
	}
	switch sub {
	case "issue":
		if *name == "" {
			return errors.New("card issue: --name is required")
		}
		if *idem == "" {
			return errors.New("card issue: --idempotency-key is required, so that a retry cannot create a second card")
		}
		cents, err := usdToCents(*limit)
		if err != nil {
			return fmt.Errorf("card issue: --limit-usd: %w", err)
		}
		uid, err := rail.CardholderUser(ctx, *user)
		if err != nil {
			return err
		}
		k, err := svc.Issue(ctx, card.IssueIn{IdemKey: *idem, AccountID: *acct, Nickname: *name, UserID: uid, LimitCents: cents, Period: *period, Gate: gl})
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "issued %s card %s, last4 %s, Mercury limit %s, Gate limit %s (%s)\n", k.Kind, k.ID, k.Last4,
			limitText(k.MercuryLimitCents, k.MercuryInterval), limitText(k.GateLimitCents, k.GatePeriod), k.Env)
		return nil
	case "register":
		if *kind == "" {
			return errors.New("card register: --kind is required (agent_card or debit_virtual)")
		}
		k, err := svc.Register(ctx, *acct, pos[0], *kind, gl)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "registered %s card %s, last4 %s, status %s, Mercury limit %s, Gate limit %s\n", k.Kind, k.ID, k.Last4, k.Status,
			limitText(k.MercuryLimitCents, k.MercuryInterval), limitText(k.GateLimitCents, k.GatePeriod))
		return nil
	default: // reconcile
		rep, err := svc.Reconcile(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "read %d card transactions: %d matched, %d unmatched (swipes Gate never approved), %d purchases expired with no swipe\n",
			rep.Seen, rep.Matched, rep.Unmatched, rep.Expired)
		return nil
	}
}

func gateLimitFrom(usd, period string) (card.GateLimit, error) {
	cents, err := usdToCents(usd)
	if err != nil {
		return card.GateLimit{}, fmt.Errorf("--gate-limit-usd: %w", err)
	}
	return card.GateLimit{Cents: cents, Period: period}, nil
}

func limitText(cents *int64, period string) string {
	if cents == nil {
		return "none"
	}
	return fmt.Sprintf("$%d.%02d/%s", *cents/100, *cents%100, period)
}

func cardInterval(d time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv("AG_CARD_RECONCILE")); err == nil && v > 0 {
		return v
	}
	return d
}
