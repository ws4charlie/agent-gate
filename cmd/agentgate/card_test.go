package main

import "testing"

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
