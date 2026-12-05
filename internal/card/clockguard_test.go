package card

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The rig clock is fixed in the past. An approval store on the wall clock
// computes expires_at from today, so a test that passes today fails once the
// date moves (main went red on 2026-12-03 that way). Card tests must build
// approval stores only through rig.approvals().
func TestApprovalStoresUseTheRigClock(t *testing.T) {
	files, _ := filepath.Glob("*_test.go")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, "approval.NewStore(") && !strings.Contains(line, "s := approval.NewStore(r.pool)") {
				t.Errorf("%s:%d builds an approval store on the wall clock; use r.approvals()", f, i+1)
			}
		}
	}
}
