package main

import (
	"context"
	"io"
	"strings"
	"testing"
)

func TestCardsProductionGuard(t *testing.T) {
	const live = "https://api.mercury.com/api/v1/"
	t.Setenv("AG_CARDS_PRODUCTION", "")
	if err := cardsProductionGuard(live); err == nil {
		t.Error("the card side started on a URL that is not the sandbox")
	}
	if err := cardsProductionGuard("https://api-sandbox.mercury.com/api/v1/"); err != nil {
		t.Error(err)
	}
	t.Setenv("AG_CARDS_PRODUCTION", "true")
	if err := cardsProductionGuard(live); err != nil {
		t.Error("AG_CARDS_PRODUCTION=true says it is meant:", err)
	}
}

// Every subcommand that talks to Mercury is guarded, not only serve.
func TestCardSubcommandsRefuseALiveBaseURLUnlessMeant(t *testing.T) {
	t.Setenv("AG_CARDS_PRODUCTION", "")
	for _, args := range [][]string{
		{"register", "some-card", "--kind", "agent_card", "--account", "a", "--mercury-base-url", "https://api.mercury.com/api/v1/"},
		{"reconcile", "--mercury-base-url", "https://api.mercury.com/api/v1/"},
		{"issue", "--name", "n", "--account", "a", "--idempotency-key", "k", "--mercury-base-url", "https://api.mercury.com/api/v1/"},
	} {
		err := cardCmd(context.Background(), args, io.Discard)
		if err == nil || !(strings.Contains(err.Error(), "AG_CARDS_PRODUCTION") || strings.Contains(err.Error(), "not the sandbox")) {
			t.Errorf("%s: %v", args[0], err)
		}
	}
}
