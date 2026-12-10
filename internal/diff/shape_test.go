package diff

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Amag1n3/tablediff/internal/harness"
	"github.com/Amag1n3/tablediff/internal/pgtest"
)

var shapeSeeds = flag.Int("shape.seeds", 1, "seeds per key kind in TestShapeIndependence")

// shapes are the factor/leaf pairs the answer must not depend on: the
// defaults, the widest preset, the smallest legal split, and an odd pair
// that divides nothing evenly.
var shapes = []Options{
	{Factor: 16, Leaf: 1024},
	{Factor: 32, Leaf: 16384},
	{Factor: 2, Leaf: 1},
	{Factor: 3, Leaf: 7},
}

// touch rewrites note on the target rows whose key-order rank satisfies pred,
// and on its first and last row, so a pattern always reaches the key extremes.
func touch(ctx context.Context, conn *pgx.Conn, p *harness.Pair, pred string) error {
	keys := strings.Join(p.KeyCols, ", ")
	var on []string
	for _, k := range p.KeyCols {
		on = append(on, "t."+k+" = r."+k)
	}
	_, err := conn.Exec(ctx, fmt.Sprintf(`UPDATE %[1]s t SET note = coalesce(t.note, '') || 'x'
		FROM (SELECT %[2]s, row_number() OVER (ORDER BY %[2]s) rn, count(*) OVER () n FROM %[1]s) r
		WHERE %[3]s AND (r.rn = 1 OR r.rn = r.n OR %[4]s)`, p.Target, keys, strings.Join(on, " AND "), pred))
	return err
}

// TestShapeIndependence checks that factor and leaf only change how fast the
// diff is found. After planted differences, it piles on scattered sparse,
// clustered and dense changes, and at each step every shape must return
// exactly the FULL OUTER JOIN answer. Raise -shape.seeds for a long run.
func TestShapeIndependence(t *testing.T) {
	ctx := context.Background()
	ua, ub := pgtest.URLs(t)
	a, b := pgtest.Conns(t)
	src, dst := pool(t, ua, srcSession), pool(t, ub, dstSession)
	requireSessions(t, src, dst)

	patterns := []struct{ name, pred string }{
		{"planted", "false"},
		{"sparse", "r.rn % 97 = 5"},
		{"clustered", "(r.rn / 40) % 11 = 3"},
		{"dense", "r.rn % 3 = 0"},
	}
	for _, k := range harness.KeyKinds {
		if k == harness.KeyText { // refused, see TestGate
			continue
		}
		for seed := uint64(1); seed <= uint64(*shapeSeeds); seed++ {
			c := harness.Case{Key: k, Seed: seed, Rows: 1500}
			p, err := harness.Build(ctx, a, c)
			if err != nil {
				t.Fatal(err)
			}
			if err := harness.Mirror(ctx, a, b, p); err != nil {
				t.Fatal(err)
			}
			for _, pat := range patterns {
				if pat.pred != "false" {
					for _, conn := range []*pgx.Conn{a, b} {
						if err := touch(ctx, conn, p, pat.pred); err != nil {
							t.Fatal(err)
						}
					}
				}
				truth, err := harness.Oracle(ctx, a, p)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("%s %s: %d differing rows", c, pat.name, len(truth))
				for _, s := range shapes {
					opt := Defaults
					opt.Factor, opt.Leaf = s.Factor, s.Leaf
					rows, err := Tables(ctx, Side{src, p.Source}, Side{dst, p.Target}, opt)
					if err != nil {
						t.Fatalf("%s %s %d/%d: %v", c, pat.name, s.Factor, s.Leaf, err)
					}
					got := map[string]harness.Kind{}
					for _, r := range rows {
						got[harness.KeyString(r.Key)] = harness.Kind(r.Kind)
					}
					if len(got) != len(rows) || !maps.Equal(got, truth) {
						t.Errorf("%s %s factor=%d leaf=%d: got %d rows, want %d (duplicates: %v)", c, pat.name, s.Factor, s.Leaf, len(got), len(truth), len(got) != len(rows))
					}
				}
			}
			harness.Drop(ctx, a, p)
			harness.Drop(ctx, b, p)
		}
	}
}
