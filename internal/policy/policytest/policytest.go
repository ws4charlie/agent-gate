// Package policytest holds test helpers for code that edits a policy.Scope.
package policytest

import (
	"reflect"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

// Full is a scope with every field set to a value no edit form sends, so a
// field an edit drops or resets shows. TestFullSetsEveryField keeps it full
// when policy.Scope grows.
func Full() policy.Scope {
	l := func(n money.Nanos) *money.Nanos { return policy.Limit(n) }
	return policy.Scope{
		Models: []string{"keep-model"}, Tools: []string{"keep-tool"}, Payees: []string{"keep-payee"},
		Assets:      []string{"eip155:7/erc20:0x00000000000000000000000000000000000000c7"},
		DailyBudget: l(701), MonthlyBudget: l(702), TaskBudget: l(703), VelocityPerMinute: l(704), ApprovalThreshold: l(705),
		MaxPerPayment: l(706), Schema: policy.ScopeSchema, Secrets: "keep-secrets",
	}
}

// CheckEdit applies edit to Full() and checks it: every field named in
// carried may change, and every other field of policy.Scope (found by
// reflection, so a field added later is covered too) must stay as it was.
func CheckEdit(t *testing.T, carried []string, edit func(*policy.Scope) error) policy.Scope {
	t.Helper()
	before, after := Full(), Full()
	if err := edit(&after); err != nil {
		t.Fatalf("edit: %v", err)
	}
	isCarried := map[string]bool{}
	for _, c := range carried {
		isCarried[c] = true
	}
	bv, av := reflect.ValueOf(before), reflect.ValueOf(after)
	for i := 0; i < bv.NumField(); i++ {
		name := bv.Type().Field(i).Name
		if bv.Field(i).IsZero() {
			t.Fatalf("policytest.Full leaves %s unset: give it a value no edit sends", name)
		}
		if !isCarried[name] && !reflect.DeepEqual(bv.Field(i).Interface(), av.Field(i).Interface()) {
			t.Errorf("the edit changed %s, which it does not carry: %v -> %v", name, bv.Field(i).Interface(), av.Field(i).Interface())
		}
	}
	return after
}
