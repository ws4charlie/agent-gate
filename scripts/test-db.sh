#!/bin/sh
# Run the Go tests the way CI does: Postgres required, never skipped.
# A test that needs the database skips (and so passes) when DATABASE_URL is
# unset; a local "all green" then proves nothing about SQL. This script refuses
# to run without a database and sets AG_REQUIRE_DB=1 so a missing or
# unreachable one fails. Usage: DATABASE_URL=... scripts/test-db.sh [go test args]
set -eu
: "${DATABASE_URL:?set DATABASE_URL to a Postgres (see .github/workflows/ci.yml); tests that need it would skip silently}"
export AG_REQUIRE_DB=1
[ $# -gt 0 ] || set -- ./...
exec go test -race -count=1 "$@"
