package consoleapi

import (
	"context"
	"strings"
	"testing"
	"time"
)

// G8: each payment row carries vault_credential_id, the Gate credential of the
// QuorumVault attempt recorded on that payment's own audit row (migration
// 0014: at most one attempt per request, on the request's own row). Rule: the
// value is read from the row itself, never joined from another row, so two
// rows (a retry is a new request with its own row) never share or swap ids.
// null when Vault was not asked: bank rows, rows from before 0014, refusals
// before signing. A Vault refusal carries the credential id if it was recorded.
func TestPaymentRowsCarryVaultCredentialID(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	now := time.Now().UTC()
	ins := func(req, acct, agent, status, vOut, vCred string, at time.Time) {
		t.Helper()
		var cred, out *string
		if vCred != "" {
			cred = &vCred
		}
		if vOut != "" {
			out = &vOut
		}
		if _, err := r.pool.Exec(ctx, `INSERT INTO audit_events (request_id, account_id, agent_id, kind, provider, model, status,
			cost_nanos, upstream_id, at, vault_credential_id, vault_outcome) VALUES ($1,$2,$3,'payment','x402','echo',$4,10000000,'0xtx',$5,$6,$7)`,
			req, acct, agent, status, at, cred, out); err != nil {
			t.Fatal(err)
		}
	}
	ins("vc-signed", "acme-a1", "acme-bot", "ok", "signed", "cred-signed", now)
	ins("vc-refused", "acme-a1", "acme-bot", "policy_denied", "refused", "cred-refused", now.Add(-time.Second))
	ins("vc-refused-nocred", "acme-a1", "acme-bot", "policy_denied", "refused", "", now.Add(-2*time.Second))
	ins("vc-predenied", "acme-a1", "acme-bot", "policy_denied", "", "", now.Add(-3*time.Second))
	ins("vc-retry-1", "acme-a1", "acme-bot", "ok", "signed", "cred-retry-1", now.Add(-4*time.Second))
	ins("vc-retry-2", "acme-a1", "acme-bot", "ok", "signed", "cred-retry-2", now.Add(-5*time.Second))
	ins("vc-other-tenant", "globex-g1", "globex-bot", "ok", "signed", "cred-globex-secret", now.Add(-6*time.Second))

	res := r.do("GET", "/console/v1/payments?limit=200", r.idp.token("acme", "viewer"), "", "")
	if res.code != 200 {
		t.Fatalf("the list failed: %d %s", res.code, res.body)
	}
	if strings.Contains(res.body, "cred-globex-secret") {
		t.Error("another tenant's credential id is visible")
	}
	page := decode[struct {
		Payments []map[string]any `json:"payments"`
	}](t, res.body)
	byID := map[string]any{}
	rows, err := r.pool.Query(ctx, `SELECT 'x402:' || id, request_id FROM audit_events WHERE request_id LIKE 'vc-%'`)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for rows.Next() {
		var id, req string
		_ = rows.Scan(&id, &req)
		ids[id] = req
	}
	rows.Close()
	for _, p := range page.Payments {
		v, present := p["vault_credential_id"]
		if !present {
			t.Fatalf("row %v has no vault_credential_id key", p["id"])
		}
		if req, ok := ids[p["id"].(string)]; ok {
			byID[req] = v
		}
		if p["rail"] == "bank" && v != nil {
			t.Errorf("bank row %v has vault_credential_id %v", p["id"], v)
		}
	}
	for req, want := range map[string]any{"vc-signed": "cred-signed", "vc-refused": "cred-refused", "vc-refused-nocred": nil,
		"vc-predenied": nil, "vc-retry-1": "cred-retry-1", "vc-retry-2": "cred-retry-2"} {
		if got, ok := byID[req]; !ok {
			t.Errorf("%s not listed", req)
		} else if got != want {
			t.Errorf("%s: vault_credential_id %v, want %v", req, got, want)
		}
	}
	if _, ok := byID["vc-other-tenant"]; ok {
		t.Error("another tenant's payment is listed")
	}
	// The globex tenant sees its own id, and only that.
	g := r.do("GET", "/console/v1/payments?limit=200", r.idp.token("globex", "viewer"), "", "")
	if !strings.Contains(g.body, "cred-globex-secret") || strings.Contains(g.body, "cred-signed") {
		t.Errorf("globex's view is wrong: %s", g.body)
	}
}
