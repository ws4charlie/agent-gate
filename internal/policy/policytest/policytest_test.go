package policytest_test

import (
	"testing"

	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/policy/policytest"
)

// An edit that changes only what it carries passes. (Each caller's test,
// mutation-proven, shows that a reset of another field fails.)
func TestCheckEditPassesAnHonestEdit(t *testing.T) {
	policytest.CheckEdit(t, []string{"Payees"}, func(sc *policy.Scope) error { sc.Payees = nil; return nil })
}
