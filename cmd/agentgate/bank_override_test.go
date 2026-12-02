package main

import (
	"context"
	"strings"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/bank"
)

// bank list and bank show say when a payment carries the duplicate override.
func TestBankListAndShowShowTheOverride(t *testing.T) {
	c := newCLI(t)
	ctx := context.Background()
	store := bank.NewStore(c.pool)
	for _, over := range []bool{true, false} {
		key := "plain"
		if over {
			key = "dup"
		}
		if _, _, err := store.Create(ctx, bank.Payment{AccountID: c.acct, AgentID: "ag", IdemKey: key, Fingerprint: key, RecipientID: "r", Amount: 1_000_000_000,
			State: bank.Received, Method: bank.MethodACH, DuplicateOverride: over}, "t", nil); err != nil {
			t.Fatal(err)
		}
	}
	out, err := c.run("bank", "list")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.HasSuffix(strings.Fields(lines[0])[len(strings.Fields(lines[0]))-1], "OVERRIDE") {
		t.Fatalf("list:\n%s", out)
	}
	yes := 0
	for _, l := range lines[1:] {
		if f := strings.Fields(l); f[len(f)-1] == "yes" {
			yes++
		} else if f[len(f)-1] != "-" {
			t.Fatalf("override column: %q", l)
		}
	}
	if yes != 1 {
		t.Fatalf("want one override row:\n%s", out)
	}
	id := ""
	for _, l := range lines[1:] {
		if f := strings.Fields(l); f[len(f)-1] == "yes" {
			id = f[0]
		}
	}
	show, err := c.run("bank", "show", id)
	if err != nil || !strings.Contains(show, "duplicate_override") {
		t.Fatalf("show: %v\n%s", err, show)
	}
}

// show prints every note that applies: the override, the unconfirmed submission and the alarm.
func TestBankShowPrintsAllNotes(t *testing.T) {
	c := newCLI(t)
	ctx := context.Background()
	store := bank.NewStore(c.pool)
	p, _, err := store.Create(ctx, bank.Payment{AccountID: c.acct, AgentID: "ag", IdemKey: "n", Fingerprint: "n", RecipientID: "r", Amount: 1_000_000_000,
		State: bank.Received, Method: bank.MethodRTP, DuplicateOverride: true}, "t", nil)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := store.Note(ctx, p.ID, "t", nil, bank.Change{Unconfirmed: &yes, Alarm: bank.AlarmUnconfirmed}); err != nil {
		t.Fatal(err)
	}
	out, err := c.run("bank", "show", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"duplicate_override", "submission unconfirmed", "ALARM     unconfirmed_timeout"} {
		if !strings.Contains(out, want) {
			t.Fatalf("show lacks %q:\n%s", want, out)
		}
	}
	list, _ := c.run("bank", "list")
	if !strings.Contains(list, "(unconfirmed)(ALARM)") {
		t.Fatalf("list:\n%s", list)
	}
}

// bank resolve ends a held payment by hand; it needs a name and exactly one of --adopt / --fail.
func TestBankResolveCLI(t *testing.T) {
	c := newCLI(t)
	ctx := context.Background()
	store := bank.NewStore(c.pool)
	p, _, err := store.Create(ctx, bank.Payment{AccountID: c.acct, AgentID: "ag", IdemKey: "h", Fingerprint: "h", RecipientID: "r", Amount: 1_000_000_000,
		State: bank.AwaitingBankApproval, Method: bank.MethodRTP}, "t", nil)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := store.Note(ctx, p.ID, "t", nil, bank.Change{Unconfirmed: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.run("bank", "resolve", p.ID, "--by", "bob"); err == nil {
		t.Fatal("resolved with neither --adopt nor --fail")
	}
	if _, err := c.run("bank", "resolve", p.ID, "--adopt", "x", "--fail", "--by", "bob"); err == nil {
		t.Fatal("resolved with both")
	}
	if _, err := c.run("bank", "resolve", p.ID, "--adopt", "x", "--by", "bob"); err == nil {
		t.Fatal("adopted with no bank rail configured")
	}
	out, err := c.run("bank", "resolve", p.ID, "--fail", "--by", "bob")
	if err != nil || !strings.Contains(out, "failed") {
		t.Fatalf("%v %q", err, out)
	}
	if got, _ := store.Get(ctx, p.ID); got.State != bank.Failed || got.Rule != "resolved_failed" {
		t.Fatalf("%+v", got)
	}
}
