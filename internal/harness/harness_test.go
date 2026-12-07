package harness

import (
	"context"
	"errors"
	"maps"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Amag1n3/tablediff/internal/pgtest"
)

// The planted set is what the generator meant to do; the oracle is what
// Postgres says the tables hold. They must agree exactly, or the harness
// itself is wrong and scoring the differ against it means nothing.
func TestOracleMatchesPlanted(t *testing.T) {
	ctx := context.Background()
	a, b := pgtest.Conns(t)
	for _, k := range KeyKinds {
		// Tables are named by kind and seed, and go test runs packages in
		// parallel against the same servers, so stay clear of the seeds
		// internal/diff uses (1 and up).
		for seed := uint64(1_000_001); seed <= 1_000_008; seed++ {
			c := Case{Key: k, Seed: seed, Rows: 2000}
			t.Run(c.String(), func(t *testing.T) {
				p, err := Build(ctx, a, c)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { Drop(ctx, a, p); Drop(ctx, b, p) })
				got, err := Oracle(ctx, a, p)
				if err != nil {
					t.Fatal(err)
				}
				if unfired := UnfiredTraps(p.Noise); len(unfired) > 0 {
					t.Fatalf("traps never fired in a %d-row pair: %v", c.Rows, unfired)
				}
				if !maps.Equal(got, p.Planted) {
					t.Fatalf("oracle found %d differences, planted %d\n%s", len(got), len(p.Planted), mismatch(got, p.Planted))
				}
				if err := Mirror(ctx, a, b, p); err != nil {
					t.Fatal(err)
				}
				var srcN, dstN int
				if err := b.QueryRow(ctx, "SELECT count(*) FROM "+p.Target).Scan(&dstN); err != nil {
					t.Fatal(err)
				}
				if err := a.QueryRow(ctx, "SELECT count(*) FROM "+p.Target).Scan(&srcN); err != nil {
					t.Fatal(err)
				}
				if srcN != dstN {
					t.Fatalf("mirror copied %d rows, want %d", dstN, srcN)
				}
			})
		}
	}
}

func TestBuildIsReproducible(t *testing.T) {
	ctx := context.Background()
	a, _ := pgtest.Conns(t)
	c := Case{Key: KeyComposite, Seed: 1_000_042, Rows: 500}
	p1, err := Build(ctx, a, c)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := Build(ctx, a, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Drop(ctx, a, p2) })
	if !maps.Equal(p1.Planted, p2.Planted) || !maps.Equal(p1.Noise, p2.Noise) || p1.TargetZone != p2.TargetZone {
		t.Fatal("same case built different pairs")
	}
}

func TestUnfiredTraps(t *testing.T) {
	if got := UnfiredTraps(nil); len(got) != len(Traps) {
		t.Fatalf("empty noise reports %v, want every trap", got)
	}
	all := map[string]int{}
	for _, tr := range Traps {
		all[tr] = 1
	}
	if got := UnfiredTraps(all); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
	delete(all, TrapBpcharPad)
	if got := UnfiredTraps(all); len(got) != 1 || got[0] != TrapBpcharPad {
		t.Fatalf("got %v, want [%s]", got, TrapBpcharPad)
	}
}

func mismatch(got, want map[string]Kind) string {
	var out string
	for k, v := range want {
		if got[k] != v {
			out += "planted " + string(v) + " " + k + ", oracle says " + string(got[k]) + "\n"
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			out += "oracle found unplanted " + string(v) + " " + k + "\n"
		}
	}
	return out
}

// When the copy into the target fails, Mirror must still hand back a usable
// `from` connection and report the failure. An event trigger adds a CHECK
// that no row passes, but only to this test's target table.
func TestMirrorFailureLeavesSourceUsable(t *testing.T) {
	ctx := context.Background()
	a, b := pgtest.Conns(t)
	p, err := Build(ctx, a, Case{Key: KeyInt, Seed: 2_000_001, Rows: 500})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE OR REPLACE FUNCTION td_break_mirror() RETURNS event_trigger LANGUAGE plpgsql AS $$
		 DECLARE r record;
		 BEGIN
		   FOR r IN SELECT object_identity FROM pg_event_trigger_ddl_commands() WHERE object_identity LIKE '%td_int_2000001_dst' LOOP
		     EXECUTE 'ALTER TABLE ' || r.object_identity || ' ADD CONSTRAINT td_never CHECK (false) NOT VALID';
		   END LOOP;
		 END $$`,
		`DROP EVENT TRIGGER IF EXISTS td_break_mirror`,
		`CREATE EVENT TRIGGER td_break_mirror ON ddl_command_end WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION td_break_mirror()`,
	} {
		if _, err := b.Exec(ctx, stmt); err != nil {
			// CREATE FUNCTION is allowed for ordinary roles; CREATE/DROP
			// EVENT TRIGGER is not. Skip on any of these if we are not in CI.
			if permissionDenied(err) && os.Getenv("CI") == "" {
				t.Skip("needs superuser for event triggers")
			}
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		b.Exec(ctx, "DROP EVENT TRIGGER IF EXISTS td_break_mirror")
		b.Exec(ctx, "DROP FUNCTION IF EXISTS td_break_mirror()")
		Drop(ctx, a, p)
		Drop(ctx, b, p)
	})

	err = Mirror(ctx, a, b, p)
	if err == nil {
		t.Fatal("Mirror succeeded into a table that rejects every row")
	}
	t.Log(err)
	var one int
	if err := a.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatalf("source connection unusable after failed Mirror: %v", err)
	}
}

func permissionDenied(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "42501"
}
