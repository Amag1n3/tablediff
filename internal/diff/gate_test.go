package diff

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Amag1n3/tablediff/internal/harness"
	"github.com/Amag1n3/tablediff/internal/pgtest"
)

var (
	gateSeeds = flag.Int("gate.seeds", 3, "seeds per key kind in TestGate")
	gateFirst = flag.Uint64("gate.first", 1, "first seed in TestGate")
)

// Session settings that change how values render as text. The encoding must
// not care, so the two sides get opposite ones.
var (
	srcSession = map[string]string{"TimeZone": "UTC", "DateStyle": "ISO, MDY", "extra_float_digits": "3"}
	dstSession = map[string]string{"TimeZone": "Pacific/Chatham", "DateStyle": "German, DMY", "extra_float_digits": "-15", "bytea_output": "escape"}
)

// Row counts and search shapes vary with the seed so small leaves, deep
// splits and binary splits all get exercised.
func rowsFor(seed uint64) int { return []int{100, 1500, 8000, 40000}[seed%4] }

func optionsFor(seed uint64) Options {
	o := Defaults
	o.Leaf = []int{8, 64, 1024}[seed%3]
	o.Factor = []int{2, 4, 16}[seed/3%3]
	return o
}

type tally struct{ cases, refused, planted, fp, missed, wrongKind, unstable int }

// TestGate is the week-1 kill gate: across every key kind and many seeds,
// the differ must report exactly the oracle's rows. Run more seeds with
//
//	go test ./internal/diff -run TestGate -v -args -gate.seeds=100
func TestGate(t *testing.T) {
	ctx := context.Background()
	ua, ub := pgtest.URLs(t)
	a, b := pgtest.Conns(t)
	src, dst := pool(t, ua, srcSession), pool(t, ub, dstSession)

	totals := map[harness.KeyKind]*tally{}
	for _, k := range harness.KeyKinds {
		tl := &tally{}
		totals[k] = tl
		for seed := *gateFirst; seed < *gateFirst+uint64(*gateSeeds); seed++ {
			c := harness.Case{Key: k, Seed: seed, Rows: rowsFor(seed)}
			p, err := harness.Build(ctx, a, c)
			if err != nil {
				t.Fatal(err)
			}
			if err := harness.Mirror(ctx, a, b, p); err != nil {
				t.Fatal(err)
			}
			truth, err := harness.Oracle(ctx, a, p)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(truth, p.Planted) {
				t.Fatalf("%s: harness oracle disagrees with planted set", c)
			}
			tl.cases++
			tl.planted += len(truth)

			rows, err := Tables(ctx, Side{src, p.Source}, Side{dst, p.Target}, optionsFor(seed))
			switch {
			case k == harness.KeyText && errors.Is(err, ErrUnsupported):
				tl.refused++
			case k == harness.KeyText:
				t.Errorf("%s: text key was not refused (err=%v)", c, err)
			case err != nil:
				t.Fatalf("%s: %v", c, err)
			default:
				fp, missed, wrong, unstable := score(rows, truth)
				tl.fp, tl.missed, tl.wrongKind, tl.unstable = tl.fp+fp, tl.missed+missed, tl.wrongKind+wrong, tl.unstable+unstable
				if fp+missed+wrong+unstable > 0 {
					t.Errorf("%s opts=%+v: fp=%d missed=%d wrongKind=%d unstable=%d", c, optionsFor(seed), fp, missed, wrong, unstable)
				}
			}
			harness.Drop(ctx, a, p)
			harness.Drop(ctx, b, p)
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "seeds %d..%d\n%-10s %6s %8s %8s %4s %7s %10s %9s\n", *gateFirst, *gateFirst+uint64(*gateSeeds)-1,
		"key", "cases", "refused", "planted", "fp", "missed", "wrongKind", "unstable")
	for _, k := range harness.KeyKinds {
		x := totals[k]
		fmt.Fprintf(&sb, "%-10s %6d %8d %8d %4d %7d %10d %9d\n", k, x.cases, x.refused, x.planted, x.fp, x.missed, x.wrongKind, x.unstable)
	}
	t.Log("\n" + sb.String())
}

func score(rows []Row, truth map[string]harness.Kind) (fp, missed, wrongKind, unstable int) {
	seen := map[string]bool{}
	for _, r := range rows {
		k := harness.KeyString(r.Key)
		seen[k] = true
		want, ok := truth[k]
		switch {
		case r.Kind == Unstable:
			unstable++
		case !ok:
			fp++
		case string(want) != string(r.Kind):
			wrongKind++
		}
	}
	for k := range truth {
		if !seen[k] {
			missed++
		}
	}
	return
}

func pool(t *testing.T, url string, session map[string]string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	maps.Copy(cfg.ConnConfig.RuntimeParams, session)
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}
