package db

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/ws4charlie/agent-gate/migrations"
)

func TestSplitStatements(t *testing.T) {
	got := splitStatements(noTxMarker + "\n-- why\n\nDROP INDEX CONCURRENTLY IF EXISTS a;\nCREATE INDEX CONCURRENTLY a\n  ON t (x);\n")
	if len(got) != 2 || !strings.HasPrefix(got[0], "DROP INDEX") || !strings.Contains(got[1], "ON t (x);") {
		t.Fatalf("got %q", got)
	}
}

// A no-transaction migration may hold only statements that are safe to run
// again from the start (a failure part-way leaves earlier ones applied).
func TestNoTxMigrationsAreRerunnable(t *testing.T) {
	files, _ := fs.Glob(migrations.FS, "*.sql")
	n := 0
	for _, f := range files {
		body, _ := fs.ReadFile(migrations.FS, f)
		if !strings.HasPrefix(string(body), noTxMarker+"\n") {
			continue
		}
		n++
		for _, s := range splitStatements(string(body)) {
			s = strings.TrimSpace(s)
			if !strings.HasPrefix(s, "DROP INDEX CONCURRENTLY IF EXISTS ") && !strings.HasPrefix(s, "CREATE INDEX CONCURRENTLY ") {
				t.Errorf("%s: %q is not a rerunnable concurrent index statement", f, s)
			}
		}
	}
	if n == 0 {
		t.Fatal("no no-transaction migration found; the check would prove nothing")
	}
}
