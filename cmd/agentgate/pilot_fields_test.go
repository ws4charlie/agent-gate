package main

import (
	"context"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/audit"
	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/x402"
)

// The gateway's audit rows name the version of this binary.
func TestAuditStoreRecordsVersion(t *testing.T) {
	defer func(v string) { version = v }(version)
	version = "787cc4c"
	s := auditStore(dbtest.New(t))
	ctx := context.Background()
	if err := s.Write(ctx, audit.Event{RequestID: "r"}, audit.Extra{}); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.ByRequest(ctx, "r"); err != nil || len(rows) != 1 || rows[0].Version != "787cc4c" {
		t.Fatalf("%+v %v", rows, err)
	}
}

// On the public chains the reconciler decides a release at the safe block; sim keeps its own rule.
func TestReconcilerReadsTheSafeBlockOnPublicChains(t *testing.T) {
	ctx := context.Background()
	vaultSignerEnv(t)
	t.Setenv(x402.EnvAllowMainnet, "1")
	for _, c := range []struct {
		f    PaymentsFile
		id   uint64
		safe bool
	}{
		{PaymentsFile{Network: "base", MaxTxUSD: "0.05"}, x402.BaseChainID, true},
		{PaymentsFile{Network: "base-sepolia"}, x402.BaseSepoliaChainID, true},
		{PaymentsFile{Network: "sim", ChainQueryURL: "http://127.0.0.1:1"}, 0, false},
	} {
		if c.id != 0 {
			t.Setenv("AG_RPC_URL", fakeBaseNode(t, c.id, "USD Coin", "USD Coin"))
		}
		_, served, err := startPayments(ctx, c.f)
		if err != nil {
			t.Fatalf("%s: %v", c.f.Network, err)
		}
		command, err := paymentsLookup(ctx, c.f)
		if err != nil {
			t.Fatalf("%s: %v", c.f.Network, err)
		}
		if (served.(*x402.AuthLookup).Safe != nil) != c.safe || (command.(*x402.AuthLookup).Safe != nil) != c.safe {
			t.Errorf("%s: safe-block reader in serve %v, in reconcile %v, want %v", c.f.Network,
				served.(*x402.AuthLookup).Safe != nil, command.(*x402.AuthLookup).Safe != nil, c.safe)
		}
	}
}
