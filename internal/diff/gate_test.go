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
	gateNoRR  = flag.Bool("gate.no-range-recheck", false, "run TestGate with -no-range-recheck")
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
	o.NoRangeRecheck = *gateNoRR
	o.Leaf = []int{8, 64, 1024}[seed%3]
	o.Factor = []int{2, 4, 16}[seed/3%3]
	return o
}

type tally struct{ cases, refused, planted, fp, missed, wrongKind, unstable int }

// trapsFired is what keeps the gate honest: a harness that quietly stopped
// planting differences or equal-but-different noise would score 0 and 0.
// noise sums Pair.Noise over the run.
func trapsFired(planted int, noise map[string]int) error {
	if planted == 0 {
		return errors.New("the run planted no differences")
	}
	if unfired := harness.UnfiredTraps(noise); len(unfired) > 0 {
		return fmt.Errorf("these noise traps were never planted, so the gate did not test them: %v", unfired)
	}
	return nil
}

func TestTrapsFired(t *testing.T) {
	if err := trapsFired(0, nil); err == nil {
		t.Error("no planted differences and no noise passed")
	}
	if err := trapsFired(10, nil); err == nil {
		t.Error("no noise passed")
	}
	all := map[string]int{}
	for _, tr := range harness.Traps {
		all[tr] = 1
	}
	if err := trapsFired(0, all); err == nil {
		t.Error("no planted differences passed")
	}
	if err := trapsFired(10, all); err != nil {
		t.Errorf("full run failed: %v", err)
	}
}

// The two sides must really run under different session settings, or the
// "hostile settings" half of the gate tests nothing.
func requireSessions(t *testing.T, src, dst *pgxpool.Pool) {
	t.Helper()
	for name, want := range map[string]map[string]string{"source": srcSession, "target": dstSession} {
		p := src
		if name == "target" {
			p = dst
		}
		for param, v := range want {
			var got string
			if err := p.QueryRow(context.Background(), "SELECT current_setting($1)", param).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if !strings.EqualFold(got, v) {
				t.Fatalf("%s session has %s=%q, want %q", name, param, got, v)
			}
		}
	}
}

// TestGate is the week-1 kill gate: across every key kind and many seeds,
// the differ must report exactly the oracle's rows. Run more seeds with
//
//	go test ./internal/diff -run TestGate -v -args -gate.seeds=100
func TestGate(t *testing.T) {
	ctx := context.Background()
	ua, ub := pgtest.URLs(t)
	a, b := pgtest.Conns(t)
	src, dst := pool(t, ua, srcSession), pool(t, ub, dstSession)
	requireSessions(t, src, dst)
	noise := map[string]int{}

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
			noiseInCase := 0
			for trap, n := range p.Noise {
				noise[trap] += n
				noiseInCase += n
			}
			if noiseInCase == 0 {
				t.Fatalf("%s planted no noise rows: the harness stopped producing equal-but-different values", c)
			}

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
	planted := 0
	for _, x := range totals {
		planted += x.planted
	}
	if err := trapsFired(planted, noise); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "seeds %d..%d\n%-10s %6s %8s %8s %4s %7s %10s %9s\n", *gateFirst, *gateFirst+uint64(*gateSeeds)-1,
		"key", "cases", "refused", "planted", "fp", "missed", "wrongKind", "unstable")
	for _, k := range harness.KeyKinds {
		x := totals[k]
		fmt.Fprintf(&sb, "%-10s %6d %8d %8d %4d %7d %10d %9d\n", k, x.cases, x.refused, x.planted, x.fp, x.missed, x.wrongKind, x.unstable)
	}
	fmt.Fprintf(&sb, "noise rows planted: %v\n", noise)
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
