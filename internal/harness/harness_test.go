package harness

import (
	"context"
	"maps"
	"testing"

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
	if !maps.Equal(p1.Planted, p2.Planted) || p1.Noise != p2.Noise || p1.TargetZone != p2.TargetZone {
		t.Fatal("same case built different pairs")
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
