package consoleapi

import (
	"context"
	"testing"
	"time"
)

// G3a: each x402 payment row carries the chain its authorization was signed
// for, read from the ref on its hold, so the console picks the explorer per
// row. The same token address (Circle's USDC) on Base Sepolia and on the
// 31337 stand-in gives two different networks; a ref without a chain and a
// bank row give null.
func TestPaymentRowsCarryTheirNetwork(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	const usdc = "0x036CbD53842c5426634e7929541eC2318f3dCF7e"
	ref := func(chain string) string {
		s := `{"from":"0x0000000000000000000000000000000000000001","nonce":"0x00","value":"10000","validBefore":1,"token":"` + usdc + `"`
		if chain != "" {
			s += `,"chain":"` + chain + `"`
		}
		return s + `}`
	}
	now := time.Now().UTC()
	for _, c := range []struct{ hold, req, chain string }{
		{"net-hold-anvil", "net-req-anvil", "eip155:31337"},
		{"net-hold-sepolia", "net-req-sepolia", "eip155:84532"},
		{"net-hold-old", "net-req-old", ""},
	} {
		if _, err := r.pool.Exec(ctx, `INSERT INTO holds (id, account_id, idem_key, kind, amount_nanos, expires_at, provider, upstream_id, status)
			VALUES ($1, 'acme-a1', $1, 'payment', 1, $2, 'x402', $3, 'settled')`, c.hold, now.Add(time.Hour), ref(c.chain)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.pool.Exec(ctx, `INSERT INTO audit_events (request_id, account_id, agent_id, kind, provider, model, status, cost_nanos,
			upstream_id, hold_id, at) VALUES ($1, 'acme-a1', 'acme-bot', 'payment', 'x402', 'echo', 'ok', 10000000, '0xtx', $2, $3)`,
			c.req, c.hold, now); err != nil {
			t.Fatal(err)
		}
	}
	page := decode[struct {
		Payments []paymentView `json:"payments"`
	}](t, r.do("GET", "/console/v1/payments?limit=200", r.idp.token("acme", "viewer"), "", "").body)
	got := map[string]*string{}
	bankSeen := false
	for _, p := range page.Payments {
		if p.Rail == "bank" {
			bankSeen = true
			if p.Network != nil {
				t.Errorf("bank row %s has network %q", p.ID, *p.Network)
			}
			continue
		}
		got[p.ID] = p.Network
	}
	str := func(p *string) string {
		if p == nil {
			return "<null>"
		}
		return *p
	}
	var ids = map[string]string{}
	rows, err := r.pool.Query(ctx, `SELECT 'x402:' || id, request_id FROM audit_events WHERE request_id LIKE 'net-req-%'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, req string
		_ = rows.Scan(&id, &req)
		ids[req] = id
	}
	rows.Close()
	for req, want := range map[string]string{"net-req-anvil": "eip155:31337", "net-req-sepolia": "eip155:84532", "net-req-old": "<null>"} {
		if g := str(got[ids[req]]); g != want {
			t.Errorf("%s: network %s, want %s", req, g, want)
		}
	}
	if !bankSeen {
		t.Error("the seed has a bank row; none was listed")
	}
}
