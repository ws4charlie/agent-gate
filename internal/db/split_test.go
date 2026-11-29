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

func TestNoTxStatementsRefuses(t *testing.T) {
	m := noTxMarker + "\n"
	for _, c := range []struct {
		name, body string
		noTx, ok   bool
	}{
		{"plain migration", "CREATE TABLE t (x int);\n", false, true},
		{"drop + create", m + "DROP INDEX CONCURRENTLY IF EXISTS a;\nCREATE INDEX CONCURRENTLY a ON t (x);\n", true, true},
		{"unique, multi-line", m + "create unique index concurrently a\n  on t (x);\n", true, true},
		{"drop without concurrently", m + "DROP INDEX IF EXISTS a;\n", true, true},
		{"CRLF marker", noTxMarker + "\r\nCREATE INDEX CONCURRENTLY a ON t (x);\r\n", true, false},
		{"CR later", m + "CREATE INDEX CONCURRENTLY a ON t (x);\r\n", true, false},
		{"marker with extra text", noTxMarker + " please\nCREATE INDEX CONCURRENTLY a ON t (x);\n", true, false},
		{"table change", m + "ALTER TABLE t ADD COLUMN y int;\n", true, false},
		{"index without concurrently", m + "CREATE INDEX a ON t (x);\n", true, false},
		{"drop without if exists", m + "DROP INDEX CONCURRENTLY a;\n", true, false},
		{"two statements on one line", m + "CREATE INDEX CONCURRENTLY a ON t (x); DROP TABLE t;\n", true, false},
		{"smuggled after a comment", m + "CREATE INDEX CONCURRENTLY a ON t (x);\n-- x\nDELETE FROM t;\n", true, false},
		{"empty", m + "-- nothing\n", true, false},
	} {
		_, noTx, err := noTxStatements(c.body)
		if noTx != c.noTx || (err == nil) != c.ok {
			t.Errorf("%s: noTx=%v err=%v, want noTx=%v ok=%v", c.name, noTx, err, c.noTx, c.ok)
		}
	}
}
