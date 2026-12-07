// Package pgtest connects tests to the two Postgres servers named by
// TABLEDIFF_PG_A and TABLEDIFF_PG_B.
package pgtest

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// URLs returns the two server URLs. It skips the test when they are unset,
// except in CI, where a silent skip would hide a broken workflow.
func URLs(t testing.TB) (a, b string) {
	t.Helper()
	a, b = os.Getenv("TABLEDIFF_PG_A"), os.Getenv("TABLEDIFF_PG_B")
	if a == "" || b == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TABLEDIFF_PG_A and TABLEDIFF_PG_B must be set in CI")
		}
		t.Skip("TABLEDIFF_PG_A / TABLEDIFF_PG_B not set")
	}
	return a, b
}

// Conns opens one connection to each server and closes them when the test ends.
func Conns(t testing.TB) (a, b *pgx.Conn) {
	t.Helper()
	ua, ub := URLs(t)
	return connect(t, ua), connect(t, ub)
}

func connect(t testing.TB, url string) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(ctx) })
	return c
}
